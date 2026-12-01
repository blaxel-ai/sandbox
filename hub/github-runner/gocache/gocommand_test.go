package main

import (
	"bufio"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestGoCommandUsesLocalCacheThenPushedRemote(t *testing.T) {
	bin := buildBinary(t)
	module := writeModule(t)
	first := t.TempDir()

	if out := runGoTest(t, module, bin, first, nil); strings.Contains(out, "(cached)") {
		t.Fatalf("first run was already cached:\n%s", out)
	}
	if out := runGoTest(t, module, bin, first, nil); !strings.Contains(out, "(cached)") {
		t.Fatalf("second run against the same local dir was not cached:\n%s", out)
	}
	checkJournal(t, first)

	remote := newFakeCache(t)
	if code := runPush(remote.getenv, pushStdin(), first); code != 0 {
		t.Fatalf("push exited %d", code)
	}
	if data, _ := os.ReadFile(filepath.Join(first, "journal")); len(data) > 0 {
		t.Fatalf("journal still has lines after a clean push:\n%s", data)
	}
	pushed := remote.requestCount()
	pushSigns := len(remote.signPushCodes())

	fresh := t.TempDir()
	out := runGoTest(t, module, bin, fresh, remote.env())
	if !strings.Contains(out, "(cached)") {
		t.Fatalf("fresh dir with a pushed remote was not cached:\n%s", out)
	}
	if remote.requestCount() == pushed {
		t.Fatal("fresh dir never read the remote")
	}
	for _, code := range remote.signPushCodes()[pushSigns:] {
		if code != "" {
			t.Fatal("a job's cache reads carried a push code")
		}
	}
	if data, err := os.ReadFile(filepath.Join(fresh, "journal")); err == nil && len(data) > 0 {
		t.Fatalf("remote hits were journaled:\n%s", data)
	}
}

func buildBinary(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "blaxel-gocache")
	cmd := exec.Command("go", "build", "-o", bin, ".")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	return bin
}

func writeModule(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	files := map[string]string{
		"go.mod":       "module example.com/tiny\n\ngo 1.24\n",
		"tiny.go":      "package tiny\n\nfunc Double(n int) int { return 2 * n }\n",
		"tiny_test.go": "package tiny\n\nimport \"testing\"\n\nfunc TestDouble(t *testing.T) {\n\tif Double(2) != 4 {\n\t\tt.Fatal(\"Double(2) != 4\")\n\t}\n}\n",
	}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func runGoTest(t *testing.T, module, bin, cacheDir string, extra map[string]string) string {
	t.Helper()
	env := []string{}
	for _, kv := range os.Environ() {
		name, _, _ := strings.Cut(kv, "=")
		if strings.HasPrefix(name, "BLAXEL_") || strings.HasPrefix(name, "GO") {
			continue
		}
		env = append(env, kv)
	}
	env = append(env,
		"GOCACHEPROG="+bin,
		"BLAXEL_GOCACHE_DIR="+cacheDir,
		"GOCACHE="+t.TempDir(),
		"GOFLAGS=",
		"GOTOOLCHAIN=local",
		"GOWORK=off",
		"GOPROXY=off",
		"GOPATH="+filepath.Join(t.TempDir(), "gopath"),
	)
	for name, value := range extra {
		env = append(env, name+"="+value)
	}
	cmd := exec.Command("go", "test", "./...")
	cmd.Dir = module
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("go test: %v\n%s", err, out)
	}
	return string(out)
}

func checkJournal(t *testing.T, dir string) {
	t.Helper()
	f, err := os.Open(filepath.Join(dir, "journal"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	lines := 0
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		record, err := parseJournalRecord(scanner.Text())
		if err != nil {
			t.Fatalf("journal line %q: %v", scanner.Text(), err)
		}
		if !exists(filepath.Join(dir, "a", record.actionID)) || !exists(filepath.Join(dir, "o", record.entry.outputID)) {
			t.Fatalf("journal line %q has no local files", scanner.Text())
		}
		lines++
	}
	if lines == 0 {
		t.Fatal("journal is empty")
	}
}
