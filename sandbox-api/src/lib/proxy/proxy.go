package proxy

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/sirupsen/logrus"
)

var fileDirectiveRe = regexp.MustCompile(`\{\{file\(([^)]+)\)\}\}`)

const (
	refreshInterval      = 30 * time.Second
	defaultStateFilePath = "/tmp/sandbox-api-proxy-state.json"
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
	wiring.Lock()
	defer wiring.Unlock()
	wiring.ctx = ctx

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

	wireLocked(ctx, templates, port)
}

// wiring is what Start (or a later environment reload) set up. An environment
// reload consults it so the proxy variables it re-applies keep pointing at the
// local proxy instead of the raw {{file(...)}} template, which no client can
// use.
var wiring struct {
	sync.Mutex
	ctx       context.Context
	shim      *shim // the running local proxy, nil when there is none
	localURL  string
	fallback  bool // the token is resolved into the environment on a timer
	port      int
	templates []envTemplate
}

// wireLocked starts the local proxy for templates, or the environment refresh
// fallback when it cannot listen. The caller holds wiring.
func wireLocked(ctx context.Context, templates []envTemplate, port int) {
	if err := startShim(ctx, templates, port); err != nil {
		logrus.WithError(err).Error("proxy: could not start local proxy, falling back to environment token refresh")
		startEnvRefresh(ctx, templates, port)
	}
}

// AdoptEnvironment rewrites the proxy variables of an environment about to
// be applied to this process (an environment reload) the way Start rewrote
// them at boot. The host hands the guest its complete environment again, and
// with it HTTP(S)_PROXY as the raw {{file(...)}} template: applied as is, it
// would replace the local proxy address and break every process started
// afterwards.
//
//   - With the local proxy running, each variable carrying a directive is set
//     to its address. A new upstream (another proxy host, or credential file)
//     is adopted by the running proxy; open tunnels stay where they are.
//   - In the fallback mode, the token is resolved into the value, and the
//     refresh loop keeps it current.
//   - With nothing wired yet (the boot environment had no proxy), the local
//     proxy is started now, as Start would have.
//
// NO_PROXY and no_proxy, when present, keep the loopback hosts the local proxy
// depends on. Variables without a directive are left as they are, so an
// environment that drops the proxy, or sets a plain one, is applied as given.
func AdoptEnvironment(env map[string]string) {
	var templates []envTemplate
	for _, name := range proxyEnvNames {
		if t, ok := templateOf(name, env[name]); ok {
			templates = append(templates, t)
		}
	}
	if len(templates) == 0 {
		return
	}

	wiring.Lock()
	defer wiring.Unlock()

	if wiring.shim == nil && !wiring.fallback {
		ctx := wiring.ctx
		if ctx == nil {
			ctx = context.Background()
		}
		logrus.Info("proxy: environment reload brought proxy settings, starting the local proxy")
		wireLocked(ctx, templates, shimPort())
	} else {
		wiring.templates = mergeTemplates(wiring.templates, templates)
		if err := saveState(wiring.templates, wiring.port); err != nil {
			logrus.WithError(err).Warn("proxy: failed to persist proxy state")
		}
	}

	if wiring.shim != nil {
		if up, err := upstreamOf(templates); err != nil {
			logrus.WithError(err).Warn("proxy: reloaded proxy settings are invalid, keeping the current upstream")
		} else if current := wiring.shim.upstream(); up != current {
			logrus.Infof("proxy: environment reload moved the upstream proxy from %s to %s", current.Addr, up.Addr)
			wiring.shim.setUpstream(up)
		}
		for _, t := range templates {
			env[t.Name] = wiring.localURL
		}
		for _, name := range []string{"NO_PROXY", "no_proxy"} {
			if current, ok := env[name]; ok {
				env[name] = withLoopbackHosts(current)
			}
		}
		return
	}

	for _, t := range templates {
		resolved, err := resolve(t)
		if err != nil {
			logrus.WithError(err).Errorf("proxy: token resolve failed for %s", t.Name)
			continue
		}
		env[t.Name] = resolved
	}
}

// mergeTemplates replaces the templates of the names in next and keeps the
// others.
func mergeTemplates(current, next []envTemplate) []envTemplate {
	out := append([]envTemplate(nil), next...)
	for _, t := range current {
		replaced := false
		for _, n := range next {
			if n.Name == t.Name {
				replaced = true
				break
			}
		}
		if !replaced {
			out = append(out, t)
		}
	}
	return out
}

// upstreamOf derives the upstream proxy from the templates. They should all
// point at the same one; when they do not, the first wins.
func upstreamOf(templates []envTemplate) (upstreamProxy, error) {
	up, err := parseUpstream(templates[0])
	if err != nil {
		return upstreamProxy{}, err
	}
	for _, t := range templates[1:] {
		other, err := parseUpstream(t)
		if err != nil {
			return upstreamProxy{}, err
		}
		if other != up {
			logrus.Warnf("proxy: %s points at a different upstream than %s, using %s for both",
				t.Name, templates[0].Name, up.Addr)
		}
	}
	return up, nil
}

// startShim launches the loopback proxy and points every proxy env var at it.
// The caller holds wiring.
func startShim(ctx context.Context, templates []envTemplate, port int) error {
	up, err := upstreamOf(templates)
	if err != nil {
		return err
	}

	listeners, err := listenShim(port)
	if err != nil {
		return err
	}

	s := newShim(up)
	go s.serve(ctx, listeners...)

	// localhost rather than a literal address: the shim listens on both
	// loopback families, so a client is free to resolve it either way.
	localURL := fmt.Sprintf("http://localhost:%d", port)
	for _, t := range templates {
		if err := os.Setenv(t.Name, localURL); err != nil {
			logrus.WithError(err).Warnf("proxy: failed to set %s", t.Name)
		}
	}

	ensureLoopbackBypass()

	wiring.shim = s
	wiring.fallback = false
	wiring.localURL = localURL
	wiring.port = port
	wiring.templates = templates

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

	entries := withLoopbackHosts(current)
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

// withLoopbackHosts returns a NO_PROXY value that also lists every loopback
// host.
func withLoopbackHosts(current string) string {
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
	return entries
}

// startEnvRefresh is the fallback path: resolve the token into the environment
// and re-resolve it on a timer. Processes started before a rotation keep a
// stale credential, which is why it is only a fallback.
func startEnvRefresh(ctx context.Context, templates []envTemplate, port int) {
	for _, t := range templates {
		if err := resolveAndSet(t); err != nil {
			logrus.WithError(err).Errorf("proxy: initial token resolve failed for %s", t.Name)
		}
	}

	if err := saveState(templates, port); err != nil {
		logrus.WithError(err).Warn("proxy: failed to persist proxy state")
	}

	wiring.fallback = true
	wiring.shim = nil
	wiring.port = port
	wiring.templates = templates

	go refreshLoop(ctx)
}

func collectTemplates(names ...string) []envTemplate {
	var out []envTemplate
	for _, name := range names {
		if t, ok := templateOf(name, os.Getenv(name)); ok {
			out = append(out, t)
		}
	}
	return out
}

// templateOf returns the template of a proxy variable whose value carries one
// {{file(...)}} directive.
func templateOf(name, raw string) (envTemplate, bool) {
	if raw == "" {
		return envTemplate{}, false
	}
	matches := fileDirectiveRe.FindAllStringSubmatch(raw, -1)
	if matches == nil {
		return envTemplate{}, false
	}
	if len(matches) > 1 {
		logrus.Warnf("proxy: %s contains %d {{file(...)}} directives; only one is supported", name, len(matches))
		return envTemplate{}, false
	}
	logrus.Infof("proxy: detected {{file(...)}} directive in %s, will refresh token from %s", name, matches[0][1])
	return envTemplate{
		Name:     name,
		Template: raw,
		FilePath: matches[0][1],
	}, true
}

var mu sync.Mutex

// resolve returns the template with the token read from its file.
func resolve(t envTemplate) (string, error) {
	data, err := os.ReadFile(t.FilePath)
	if err != nil {
		return "", fmt.Errorf("read %s: %w", t.FilePath, err)
	}
	token := strings.TrimSpace(string(data))
	return fileDirectiveRe.ReplaceAllString(t.Template, token), nil
}

func resolveAndSet(t envTemplate) error {
	resolved, err := resolve(t)
	if err != nil {
		return err
	}
	mu.Lock()
	defer mu.Unlock()
	return os.Setenv(t.Name, resolved)
}

// refreshLoop re-resolves the current templates, which an environment reload
// may have replaced, on every tick.
func refreshLoop(ctx context.Context) {
	ticker := time.NewTicker(refreshInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			logrus.Info("proxy: token refresh stopped")
			return
		case <-ticker.C:
			wiring.Lock()
			templates := append([]envTemplate(nil), wiring.templates...)
			wiring.Unlock()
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
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return fmt.Errorf("create state dir: %w", err)
	}

	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0600); err != nil {
		return fmt.Errorf("write proxy state: %w", err)
	}
	if err := os.Rename(tmp, path); err != nil {
		os.Remove(tmp)
		return fmt.Errorf("rename proxy state: %w", err)
	}
	return nil
}

func loadState() proxyState {
	path := getStateFilePath()
	data, err := os.ReadFile(path)
	if err != nil {
		return proxyState{}
	}

	var state proxyState
	if err := json.Unmarshal(data, &state); err != nil {
		logrus.WithError(err).Warn("proxy: corrupt state file, ignoring")
		return proxyState{}
	}
	return state
}
