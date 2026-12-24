package process

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestRequireUpgradeSourceMarker verifies upgrades only run binaries built with
// pinned upgrade sources, including when the marker straddles two reads.
func TestRequireUpgradeSourceMarker(t *testing.T) {
	dir := t.TempDir()
	write := func(name string, content []byte) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, content, 0755); err != nil {
			t.Fatal(err)
		}
		return path
	}
	padding := make([]byte, 1<<20-10)

	withMarker := write("with-marker", append([]byte("\x7fELF"), upgradeSourceMarker...))
	if err := requireUpgradeSourceMarker(withMarker); err != nil {
		t.Errorf("binary with marker rejected: %v", err)
	}

	// The first read fills len(marker)-1 + 1MiB bytes; start the marker 10 bytes before that ends
	beforeBoundary := make([]byte, len(upgradeSourceMarker)-1+1<<20-10)
	split := write("split-marker", append(append(beforeBoundary, upgradeSourceMarker...), padding...))
	if err := requireUpgradeSourceMarker(split); err != nil {
		t.Errorf("marker across a read boundary rejected: %v", err)
	}

	without := write("without-marker", append(padding, "\x7fELF blaxel-sandbox-api"...))
	err := requireUpgradeSourceMarker(without)
	if err == nil || !strings.Contains(err.Error(), "predates pinned upgrade sources") {
		t.Errorf("binary without marker: got %v, want refusal", err)
	}

	if err := requireUpgradeSourceMarker(filepath.Join(dir, "missing")); err == nil {
		t.Error("missing binary accepted")
	}
}

// TestBuildCarriesUpgradeSourceMarker verifies this build would accept itself
// as an upgrade target.
func TestBuildCarriesUpgradeSourceMarker(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if err := requireUpgradeSourceMarker(self); err != nil {
		t.Errorf("test binary lacks the upgrade source marker: %v", err)
	}
}

// TestRequirePerPortIsolationMarker verifies that with isolation on, upgrades
// refuse releases that predate per-port isolation (v0.2.100 and older) and
// accept both the explicit marker and the log line that v0.2.101 carries.
func TestRequirePerPortIsolationMarker(t *testing.T) {
	dir := t.TempDir()
	write := func(name string, parts ...string) string {
		path := filepath.Join(dir, name)
		content := append([]byte("\x7fELF"), make([]byte, 1<<20)...)
		for _, p := range parts {
			content = append(append(content, p...), make([]byte, 1<<19)...)
		}
		if err := os.WriteFile(path, content, 0755); err != nil {
			t.Fatal(err)
		}
		return path
	}
	oldRelease := write("v0.2.100", upgradeSourceMarker)
	v0_2_101 := write("v0.2.101", upgradeSourceMarker, legacyPerPortIsolationMarker)
	current := write("current", perPortIsolationMarker, upgradeSourceMarker)
	isolationOnly := write("isolation-only", perPortIsolationMarker)

	if err := requireUpgradeMarkers(oldRelease, false); err != nil {
		t.Errorf("isolation off: old release rejected: %v", err)
	}
	err := requireUpgradeMarkers(oldRelease, true)
	if err == nil || !strings.Contains(err.Error(), "predates per-port API isolation") {
		t.Errorf("isolation on: old release got %v, want refusal", err)
	}
	for name, path := range map[string]string{"v0.2.101": v0_2_101, "current": current} {
		if err := requireUpgradeMarkers(path, true); err != nil {
			t.Errorf("isolation on: %s rejected: %v", name, err)
		}
	}
	err = requireUpgradeMarkers(isolationOnly, true)
	if err == nil || !strings.Contains(err.Error(), "predates pinned upgrade sources") {
		t.Errorf("binary without the upgrade source marker: got %v, want refusal", err)
	}
}

// TestBuildCarriesPerPortIsolationMarker verifies this build would accept
// itself as an upgrade target with isolation on.
func TestBuildCarriesPerPortIsolationMarker(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if err := requireUpgradeMarkers(self, true); err != nil {
		t.Errorf("test binary lacks the per-port isolation marker: %v", err)
	}
}
