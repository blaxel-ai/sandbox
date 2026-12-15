package proxy

import (
	"os"
	"path/filepath"
	"testing"
)

// An environment reload re-applies the host's proxy variables as the raw
// {{file(...)}} template. AdoptEnvironment keeps them usable the way Start
// wired them at boot.
func TestAdoptEnvironment(t *testing.T) {
	tokenFile := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tokenFile, []byte("tok\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	template := "http://none:{{file(" + tokenFile + ")}}@proxy.internal:3128"
	reloaded := func() map[string]string {
		return map[string]string{
			"HTTP_PROXY":  template,
			"HTTPS_PROXY": template,
			"NO_PROXY":    "example.internal",
			"OTHER":       "kept",
		}
	}
	t.Cleanup(func() { setWiring("", false) })

	t.Run("local proxy running", func(t *testing.T) {
		setWiring("http://localhost:4567", false)
		env := reloaded()
		AdoptEnvironment(env)
		for _, name := range []string{"HTTP_PROXY", "HTTPS_PROXY"} {
			if env[name] != "http://localhost:4567" {
				t.Errorf("%s = %q, want the local proxy", name, env[name])
			}
		}
		if env["NO_PROXY"] != "example.internal,localhost,127.0.0.1,::1" {
			t.Errorf("NO_PROXY = %q, want the loopback hosts added", env["NO_PROXY"])
		}
		if env["OTHER"] != "kept" {
			t.Errorf("OTHER = %q, want it untouched", env["OTHER"])
		}
	})

	t.Run("fallback resolves the token", func(t *testing.T) {
		setWiring("", true)
		env := reloaded()
		AdoptEnvironment(env)
		if want := "http://none:tok@proxy.internal:3128"; env["HTTP_PROXY"] != want {
			t.Errorf("HTTP_PROXY = %q, want %q", env["HTTP_PROXY"], want)
		}
		if env["NO_PROXY"] != "example.internal" {
			t.Errorf("NO_PROXY = %q, want it untouched", env["NO_PROXY"])
		}
	})

	t.Run("nothing wired at boot", func(t *testing.T) {
		setWiring("", false)
		env := reloaded()
		AdoptEnvironment(env)
		if env["HTTP_PROXY"] != template {
			t.Errorf("HTTP_PROXY = %q, want it applied as given", env["HTTP_PROXY"])
		}
	})

	t.Run("a plain proxy is applied as given", func(t *testing.T) {
		setWiring("http://localhost:4567", false)
		env := map[string]string{"HTTP_PROXY": "http://plain.internal:3128"}
		AdoptEnvironment(env)
		if env["HTTP_PROXY"] != "http://plain.internal:3128" {
			t.Errorf("HTTP_PROXY = %q, want it applied as given", env["HTTP_PROXY"])
		}
	})
}
