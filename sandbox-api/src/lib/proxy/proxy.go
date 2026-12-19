package proxy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/sirupsen/logrus"
)

var fileDirectiveRe = regexp.MustCompile(`\{\{file\(([^)]+)\)\}\}`)

const refreshInterval = 30 * time.Second

// maxStateFileSize bounds what loadState reads; a real state file is a few
// hundred bytes.
const maxStateFileSize = 1 << 20

var (
	// The state names the file the local proxy reads as root and sends
	// upstream, so it lives in this API's state directory: only root can
	// write there, and archives neither export nor import it. Never /tmp,
	// where a workload user could plant it.
	defaultStateFilePath = "/var/lib/blaxel/proxy-state.json"
	// legacyStateFilePath is where earlier versions kept the state. It is
	// still read, with the same checks, so a hot upgrade keeps the local
	// proxy that running processes point at. It is left in place so a
	// rollback to such a version can restore the proxy too.
	legacyStateFilePath = "/tmp/sandbox-api-proxy-state.json"
)

type envTemplate struct {
	Name     string `json:"name"`
	Template string `json:"template"`
	FilePath string `json:"filePath"`
}

type proxyState struct {
	Version   int           `json:"version"`
	SavedAt   time.Time     `json:"savedAt"`
	Templates []envTemplate `json:"templates"`
	// Port is the loopback port the credential-injecting proxy listens on. It
	// is persisted so that a restarted sandbox-api rebinds the same port and
	// the HTTP(S)_PROXY value already inherited by running processes stays
	// valid.
	Port int `json:"port,omitempty"`
}

// proxyEnvNames lists every env-var spelling we check. Go's net/http honours
// both upper- and lowercase variants, so we handle all of them.
var proxyEnvNames = []string{
	"HTTP_PROXY", "http_proxy",
	"HTTPS_PROXY", "https_proxy",
}

// Start wires up outbound proxy authentication.
//
// The control plane injects HTTP(S)_PROXY with a {{file(...)}} directive in
// place of the password, pointing at the rotating workload identity token.
// Resolving that directive into the environment produces a snapshot that goes
// stale as soon as the token rotates and can never be updated for an
// already-running process, so instead a small proxy is started on loopback and
// HTTP(S)_PROXY is pointed at it. It reads the credential from disk on every
// request, so every consumer authenticates with the current token no matter
// when it was started.
//
// The configuration is persisted so restarts (hot-reload, upgrade) rebind the
// same port even though the env vars no longer contain the raw directive. If no
// directive is found and no state exists, Start is a no-op. If the loopback
// listener cannot be bound, Start falls back to resolving the token into the
// environment on a timer (the previous behaviour) so the sandbox keeps outbound
// connectivity.
func Start(ctx context.Context) {
	templates := collectTemplates(proxyEnvNames...)
	port := 0

	if len(templates) == 0 {
		state := loadState()
		if len(state.Templates) == 0 {
			return
		}
		logrus.Infof("proxy: restored %d template(s) from state file", len(state.Templates))
		templates = state.Templates
		port = state.Port
	}

	if port == 0 {
		port = shimPort()
	}

	if err := startShim(ctx, templates, port); err != nil {
		logrus.WithError(err).Error("proxy: could not start local proxy, falling back to environment token refresh")
		startEnvRefresh(ctx, templates, port)
	}
}

// startShim launches the loopback proxy and points every proxy env var at it.
func startShim(ctx context.Context, templates []envTemplate, port int) error {
	up, err := parseUpstream(templates[0])
	if err != nil {
		return err
	}
	for _, t := range templates[1:] {
		other, err := parseUpstream(t)
		if err != nil {
			return err
		}
		if other != up {
			logrus.Warnf("proxy: %s points at a different upstream than %s, using %s for both",
				t.Name, templates[0].Name, up.Addr)
		}
	}

	listeners, err := listenShim(port)
	if err != nil {
		return err
	}

	go (&shim{up: up}).serve(ctx, listeners...)

	// localhost rather than a literal address: the shim listens on both
	// loopback families, so a client is free to resolve it either way.
	localURL := fmt.Sprintf("http://localhost:%d", port)
	setWiring(localURL, false)
	for _, t := range templates {
		if err := os.Setenv(t.Name, localURL); err != nil {
			logrus.WithError(err).Warnf("proxy: failed to set %s", t.Name)
		}
	}

	ensureLoopbackBypass()

	addrs := make([]string, 0, len(listeners))
	for _, ln := range listeners {
		addrs = append(addrs, ln.Addr().String())
	}
	logrus.Infof("proxy: local proxy listening on %s, forwarding to %s with credentials from %s",
		strings.Join(addrs, " and "), up.Addr, up.TokenFile)

	if err := saveState(templates, port); err != nil {
		logrus.WithError(err).Warn("proxy: failed to persist proxy state")
	}
	return nil
}

// loopbackHosts must never be proxied: a client that sends a loopback request
// to the shim would have it forwarded to the upstream proxy, which cannot route
// back into the sandbox.
var loopbackHosts = []string{"localhost", "127.0.0.1", "::1"}

// ensureLoopbackBypass adds the loopback hosts to NO_PROXY. The control plane
// already sets them, but the shim's correctness depends on it, so it is
// enforced here rather than assumed.
func ensureLoopbackBypass() {
	current := os.Getenv("NO_PROXY")
	if current == "" {
		current = os.Getenv("no_proxy")
	}

	existing := make(map[string]bool)
	for _, entry := range strings.Split(current, ",") {
		existing[strings.TrimSpace(entry)] = true
	}

	entries := current
	for _, host := range loopbackHosts {
		if existing[host] {
			continue
		}
		if entries == "" {
			entries = host
		} else {
			entries += "," + host
		}
	}
	if entries == current {
		return
	}

	logrus.Infof("proxy: adding loopback hosts to NO_PROXY")
	for _, name := range []string{"NO_PROXY", "no_proxy"} {
		if err := os.Setenv(name, entries); err != nil {
			logrus.WithError(err).Warnf("proxy: failed to set %s", name)
		}
	}
}

// startEnvRefresh is the fallback path: resolve the token into the environment
// and re-resolve it on a timer. Processes started before a rotation keep a
// stale credential, which is why it is only a fallback.
func startEnvRefresh(ctx context.Context, templates []envTemplate, port int) {
	setWiring("", true)
	for _, t := range templates {
		if err := resolveAndSet(t); err != nil {
			logrus.WithError(err).Errorf("proxy: initial token resolve failed for %s", t.Name)
		}
	}

	if err := saveState(templates, port); err != nil {
		logrus.WithError(err).Warn("proxy: failed to persist proxy state")
	}

	go refreshLoop(ctx, templates)
}

func collectTemplates(names ...string) []envTemplate {
	var out []envTemplate
	for _, name := range names {
		raw := os.Getenv(name)
		if raw == "" {
			continue
		}
		matches := fileDirectiveRe.FindAllStringSubmatch(raw, -1)
		if matches == nil {
			continue
		}
		if len(matches) > 1 {
			logrus.Warnf("proxy: %s contains %d {{file(...)}} directives; only one is supported", name, len(matches))
			continue
		}
		out = append(out, envTemplate{
			Name:     name,
			Template: raw,
			FilePath: matches[0][1],
		})
		logrus.Infof("proxy: detected {{file(...)}} directive in %s, will refresh token from %s", name, matches[0][1])
	}
	return out
}

var mu sync.Mutex

func resolveAndSet(t envTemplate) error {
	data, err := os.ReadFile(t.FilePath)
	if err != nil {
		return fmt.Errorf("read %s: %w", t.FilePath, err)
	}
	token := strings.TrimSpace(string(data))
	resolved := fileDirectiveRe.ReplaceAllString(t.Template, token)
	mu.Lock()
	defer mu.Unlock()
	return os.Setenv(t.Name, resolved)
}

func refreshLoop(ctx context.Context, templates []envTemplate) {
	ticker := time.NewTicker(refreshInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			logrus.Info("proxy: token refresh stopped")
			return
		case <-ticker.C:
			for _, t := range templates {
				if err := resolveAndSet(t); err != nil {
					logrus.WithError(err).Warnf("proxy: failed to refresh token for %s", t.Name)
				}
			}
		}
	}
}

// --- state persistence ---

func getStateFilePath() string {
	if p := os.Getenv("SANDBOX_PROXY_STATE_FILE"); p != "" {
		return p
	}
	return defaultStateFilePath
}

func saveState(templates []envTemplate, port int) error {
	state := proxyState{
		Version:   2,
		SavedAt:   time.Now(),
		Templates: templates,
		Port:      port,
	}
	data, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal proxy state: %w", err)
	}

	path := getStateFilePath()
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return fmt.Errorf("create state dir: %w", err)
	}

	// A random name, created exclusively: a fixed name could be a symlink
	// planted by another user, and the write would follow it.
	tmp, err := os.CreateTemp(dir, filepath.Base(path)+".*.tmp")
	if err != nil {
		return fmt.Errorf("write proxy state: %w", err)
	}
	tmpFile := tmp.Name()
	_, err = tmp.Write(data)
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		os.Remove(tmpFile)
		return fmt.Errorf("write proxy state: %w", err)
	}
	if err := os.Rename(tmpFile, path); err != nil {
		os.Remove(tmpFile)
		return fmt.Errorf("rename proxy state: %w", err)
	}
	return nil
}

func loadState() proxyState {
	path := getStateFilePath()
	data, err := readStateFile(path)
	if errors.Is(err, fs.ErrNotExist) && path == defaultStateFilePath {
		data, err = readStateFile(legacyStateFilePath)
	}
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			logrus.WithError(err).Warn("proxy: ignoring untrusted state file")
		}
		return proxyState{}
	}

	var state proxyState
	if err := json.Unmarshal(data, &state); err != nil {
		logrus.WithError(err).Warn("proxy: corrupt state file, ignoring")
		return proxyState{}
	}
	return state
}

// readStateFile reads the state only if this process wrote it: a regular file,
// not a symlink or a hard link, owned by our uid and writable by no one else.
// Anything else could have been planted by a workload user to make the proxy
// send an arbitrary file to an arbitrary upstream.
func readStateFile(path string) ([]byte, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	switch {
	case !info.Mode().IsRegular():
		return nil, fmt.Errorf("%s is not a regular file", path)
	case !ok || int(st.Uid) != os.Geteuid():
		return nil, fmt.Errorf("%s is not owned by uid %d", path, os.Geteuid())
	case info.Mode().Perm()&0022 != 0:
		return nil, fmt.Errorf("%s is writable by group or others", path)
	case st.Nlink != 1:
		return nil, fmt.Errorf("%s has %d links", path, st.Nlink)
	}
	return io.ReadAll(io.LimitReader(f, maxStateFileSize))
}

// wiring is what Start set up at boot, read by an environment reload.
var wiring struct {
	sync.Mutex
	localURL string // the local proxy address, empty when it is not running
	fallback bool   // the token is resolved into the environment on a timer
}

func setWiring(localURL string, fallback bool) {
	wiring.Lock()
	defer wiring.Unlock()
	wiring.localURL = localURL
	wiring.fallback = fallback
}

// AdoptEnvironment rewrites the proxy variables of an environment about to be
// applied to this process (an environment reload) the way Start rewrote them
// at boot. The host hands the guest its complete environment again, with
// HTTP(S)_PROXY as the raw {{file(...)}} template: applied as is, it replaces
// the local proxy address and breaks every process started afterwards.
//
// With the local proxy running, each variable carrying a directive is set to
// its address, and NO_PROXY keeps the loopback hosts. In the fallback mode the
// token is resolved into the value. With nothing wired at boot, or for a
// variable without a directive, the environment is applied as given.
func AdoptEnvironment(env map[string]string) {
	wiring.Lock()
	localURL, fallback := wiring.localURL, wiring.fallback
	wiring.Unlock()
	if localURL == "" && !fallback {
		return
	}

	adopted := false
	for _, name := range proxyEnvNames {
		raw := env[name]
		matches := fileDirectiveRe.FindAllStringSubmatch(raw, -1)
		if len(matches) != 1 {
			continue
		}
		if localURL != "" {
			env[name] = localURL
			adopted = true
			continue
		}
		data, err := os.ReadFile(matches[0][1])
		if err != nil {
			logrus.WithError(err).Errorf("proxy: token resolve failed for %s", name)
			continue
		}
		env[name] = fileDirectiveRe.ReplaceAllString(raw, strings.TrimSpace(string(data)))
	}
	if !adopted {
		return
	}
	for _, name := range []string{"NO_PROXY", "no_proxy"} {
		if current, ok := env[name]; ok {
			env[name] = withLoopbackHosts(current)
		}
	}
}

// withLoopbackHosts returns the NO_PROXY value list with the loopback hosts
// the local proxy depends on added.
func withLoopbackHosts(list string) string {
	existing := make(map[string]bool)
	for _, entry := range strings.Split(list, ",") {
		existing[strings.TrimSpace(entry)] = true
	}
	for _, host := range loopbackHosts {
		if existing[host] {
			continue
		}
		if list == "" {
			list = host
		} else {
			list += "," + host
		}
	}
	return list
}
