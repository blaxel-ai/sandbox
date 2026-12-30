package process

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestDefaultStateFileIsNotInTmp(t *testing.T) {
	if strings.HasPrefix(DefaultStateFilePath, "/tmp/") || strings.HasPrefix(DefaultStateFilePath, os.TempDir()+"/") {
		t.Fatalf("the process state defaults to %s, which any workload user can write", DefaultStateFilePath)
	}
}

// useDefaultStatePaths points the default and legacy state paths into a test
// directory, with SANDBOX_STATE_FILE unset as it is in a sandbox.
func useDefaultStatePaths(t *testing.T, dir string) (current, legacy string) {
	t.Helper()
	originalDefault, originalLegacy := DefaultStateFilePath, legacyStateFilePath
	t.Cleanup(func() { DefaultStateFilePath, legacyStateFilePath = originalDefault, originalLegacy })
	DefaultStateFilePath = filepath.Join(dir, "var-lib-blaxel", "process-state.json")
	legacyStateFilePath = filepath.Join(dir, "tmp", "sandbox-api-process-state.json")
	if err := os.MkdirAll(filepath.Dir(legacyStateFilePath), 0o777); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SANDBOX_STATE_FILE", "")
	return DefaultStateFilePath, legacyStateFilePath
}

// What an older API left in /tmp is still restored after a hot upgrade, and
// the next save goes to the root-only state directory.
func TestLoadStateMigratesATrustedLegacyStateFile(t *testing.T) {
	f := newTrustFixture(t)
	current, legacy := useDefaultStatePaths(t, f.dir)
	stdout, stderr, combined := getLogFilePaths("planted")
	for _, p := range []string{stdout, stderr, combined} {
		writeStateFile(t, p, nil, 0o600)
	}
	writeStateFile(t, legacy, f.state(t, combined, stdout, stderr), 0o600)

	pm := NewProcessManager()
	if err := pm.LoadState(); err != nil {
		t.Fatal(err)
	}
	if _, ok := pm.GetProcessByIdentifier("planted"); !ok {
		t.Fatal("the legacy state was not restored")
	}
	if err := pm.SaveState(); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(current)
	if err != nil {
		t.Fatalf("the state was not saved to the state directory: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Errorf("state file mode = %o, want 600", info.Mode().Perm())
	}
	dirInfo, err := os.Stat(filepath.Dir(current))
	if err != nil {
		t.Fatal(err)
	}
	if dirInfo.Mode().Perm() != 0o700 {
		t.Errorf("state directory mode = %o, want 700", dirInfo.Mode().Perm())
	}
	if _, err := os.Stat(legacy); err != nil {
		t.Errorf("the legacy state was removed, a rollback could not restore it: %v", err)
	}
}

func TestLoadStateIgnoresAnUntrustedLegacyStateFile(t *testing.T) {
	t.Run("symlink", func(t *testing.T) {
		f := newTrustFixture(t)
		_, legacy := useDefaultStatePaths(t, f.dir)
		target := filepath.Join(f.dir, "attacker", "state.json")
		writeStateFile(t, target, f.planted(t), 0o600)
		if err := os.Symlink(target, legacy); err != nil {
			t.Fatal(err)
		}
		pm := NewProcessManager()
		if err := pm.LoadState(); err == nil {
			t.Error("LoadState accepted a symlinked legacy state file")
		}
		f.assertNothingTouched(t, pm)
	})

	t.Run("other owner", func(t *testing.T) {
		if os.Geteuid() != 0 {
			t.Skip("needs root to give the file another owner")
		}
		f := newTrustFixture(t)
		_, legacy := useDefaultStatePaths(t, f.dir)
		writeStateFile(t, legacy, f.planted(t), 0o600)
		if err := os.Chown(legacy, 65534, 65534); err != nil {
			t.Fatal(err)
		}
		pm := NewProcessManager()
		if err := pm.LoadState(); err == nil {
			t.Error("LoadState accepted a legacy state file owned by another user")
		}
		f.assertNothingTouched(t, pm)
	})
}

// After a rollback, the older release saves to /tmp; on the next upgrade that
// newer legacy state wins over what this release left in the state directory.
func TestReadStateFilePrefersTheNewerTrustedState(t *testing.T) {
	f := newTrustFixture(t)
	current, legacy := useDefaultStatePaths(t, f.dir)
	if err := os.MkdirAll(filepath.Dir(current), 0o700); err != nil {
		t.Fatal(err)
	}
	stdout, stderr, combined := getLogFilePaths("planted")
	for _, p := range []string{stdout, stderr, combined} {
		writeStateFile(t, p, nil, 0o600)
	}
	withProcess := f.state(t, combined, stdout, stderr)
	empty := []byte(`{"version":1,"processes":{}}`)
	older, newer := time.Now().Add(-time.Hour), time.Now()

	for _, tc := range []struct {
		name                 string
		currentData, oldData []byte
		currentTime, oldTime time.Time
		wantRestored         bool
	}{
		{"legacy is newer", empty, withProcess, older, newer, true},
		{"current is newer", empty, withProcess, newer, older, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			writeStateFile(t, current, tc.currentData, 0o600)
			writeStateFile(t, legacy, tc.oldData, 0o600)
			if err := os.Chtimes(current, tc.currentTime, tc.currentTime); err != nil {
				t.Fatal(err)
			}
			if err := os.Chtimes(legacy, tc.oldTime, tc.oldTime); err != nil {
				t.Fatal(err)
			}
			pm := NewProcessManager()
			if err := pm.LoadState(); err != nil {
				t.Fatal(err)
			}
			if _, ok := pm.GetProcessByIdentifier("planted"); ok != tc.wantRestored {
				t.Fatalf("restored = %v, want %v", ok, tc.wantRestored)
			}
		})
	}
}
