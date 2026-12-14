package proxy

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// resetWiring forgets what an earlier test wired and stops its local proxy
// when the test ends.
func resetWiring(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	clear := func() {
		wiring.Lock()
		wiring.ctx = nil
		wiring.shim = nil
		wiring.localURL = ""
		wiring.fallback = false
		wiring.port = 0
		wiring.templates = nil
		wiring.Unlock()
	}
	clear()
	t.Cleanup(func() {
		cancel()
		clear()
	})
	return ctx
}

// startWired boots the local proxy the way sandbox-api does at startup and
// returns its address.
func startWired(t *testing.T, proxyURL string) string {
	t.Helper()
	ctx := resetWiring(t)
	port := freePort(t)
	t.Setenv("SANDBOX_LOCAL_PROXY_PORT", strconv.Itoa(port))
	t.Setenv("SANDBOX_PROXY_STATE_FILE", filepath.Join(t.TempDir(), "state.json"))
	for _, name := range proxyEnvNames {
		t.Setenv(name, proxyURL)
	}
	t.Setenv("NO_PROXY", "")
	t.Setenv("no_proxy", "")

	Start(ctx)

	want := "http://localhost:" + strconv.Itoa(port)
	if got := os.Getenv("HTTPS_PROXY"); got != want {
		t.Fatalf("HTTPS_PROXY after Start = %q, want %q", got, want)
	}
	return want
}

func tokenFileIn(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(path, []byte("tok"), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestAdoptEnvironmentKeepsTheLocalProxy(t *testing.T) {
	template := "http://none:{{file(" + tokenFileIn(t) + ")}}@proxy.internal:3128"
	local := startWired(t, template)

	env := map[string]string{
		"HTTP_PROXY":  template,
		"http_proxy":  template,
		"HTTPS_PROXY": template,
		"https_proxy": template,
		"NO_PROXY":    "metadata.internal",
		"no_proxy":    "metadata.internal,localhost",
		"OTHER":       "value",
	}
	AdoptEnvironment(env)

	for _, name := range proxyEnvNames {
		if env[name] != local {
			t.Errorf("%s = %q, want the local proxy %q", name, env[name], local)
		}
	}
	if env["OTHER"] != "value" {
		t.Errorf("OTHER = %q, want it untouched", env["OTHER"])
	}
	for _, name := range []string{"NO_PROXY", "no_proxy"} {
		for _, host := range append([]string{"metadata.internal"}, loopbackHosts...) {
			if !strings.Contains(","+env[name]+",", ","+host+",") {
				t.Errorf("%s = %q, missing %s", name, env[name], host)
			}
		}
	}
}

func TestAdoptEnvironmentFollowsANewUpstream(t *testing.T) {
	tokenFile := tokenFileIn(t)
	local := startWired(t, "http://none:{{file("+tokenFile+")}}@proxy-a.internal:3128")

	env := map[string]string{
		"HTTPS_PROXY": "https://none:{{file(" + tokenFile + ")}}@proxy-b.internal:3129",
	}
	AdoptEnvironment(env)

	if env["HTTPS_PROXY"] != local {
		t.Fatalf("HTTPS_PROXY = %q, want the local proxy %q", env["HTTPS_PROXY"], local)
	}
	wiring.Lock()
	up := wiring.shim.upstream()
	wiring.Unlock()
	if up.Addr != "proxy-b.internal:3129" || !up.TLS {
		t.Fatalf("upstream = %+v, want the reloaded proxy-b.internal:3129 over TLS", up)
	}
}

func TestAdoptEnvironmentLeavesValuesWithoutADirective(t *testing.T) {
	startWired(t, "http://none:{{file("+tokenFileIn(t)+")}}@proxy.internal:3128")

	env := map[string]string{
		"HTTPS_PROXY": "http://plain-proxy:3128",
		"NO_PROXY":    "metadata.internal",
	}
	AdoptEnvironment(env)

	if env["HTTPS_PROXY"] != "http://plain-proxy:3128" {
		t.Errorf("HTTPS_PROXY = %q, want the plain value kept", env["HTTPS_PROXY"])
	}
	if env["NO_PROXY"] != "metadata.internal" {
		t.Errorf("NO_PROXY = %q, want it untouched when no proxy variable is rewritten", env["NO_PROXY"])
	}
}

func TestAdoptEnvironmentStartsTheLocalProxyWhenBootHadNone(t *testing.T) {
	resetWiring(t)
	port := freePort(t)
	t.Setenv("SANDBOX_LOCAL_PROXY_PORT", strconv.Itoa(port))
	t.Setenv("SANDBOX_PROXY_STATE_FILE", filepath.Join(t.TempDir(), "state.json"))

	env := map[string]string{
		"HTTPS_PROXY": "http://none:{{file(" + tokenFileIn(t) + ")}}@proxy.internal:3128",
	}
	AdoptEnvironment(env)

	want := "http://localhost:" + strconv.Itoa(port)
	if env["HTTPS_PROXY"] != want {
		t.Fatalf("HTTPS_PROXY = %q, want %q", env["HTTPS_PROXY"], want)
	}
	conn, err := net.Dial("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	if err != nil {
		t.Fatalf("local proxy not listening: %v", err)
	}
	conn.Close()
}

func TestAdoptEnvironmentResolvesTheTokenInFallbackMode(t *testing.T) {
	resetWiring(t)
	t.Setenv("SANDBOX_PROXY_STATE_FILE", filepath.Join(t.TempDir(), "state.json"))
	tokenFile := tokenFileIn(t)
	wiring.Lock()
	wiring.fallback = true
	wiring.Unlock()

	env := map[string]string{
		"HTTPS_PROXY": "http://none:{{file(" + tokenFile + ")}}@proxy.internal:3128",
	}
	AdoptEnvironment(env)

	if env["HTTPS_PROXY"] != "http://none:tok@proxy.internal:3128" {
		t.Fatalf("HTTPS_PROXY = %q, want the token resolved", env["HTTPS_PROXY"])
	}
	wiring.Lock()
	templates := wiring.templates
	wiring.Unlock()
	if len(templates) != 1 || templates[0].FilePath != tokenFile {
		t.Fatalf("refresh templates = %+v, want the reloaded one", templates)
	}
}
