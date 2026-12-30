package process

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// trustFixture is a sandbox where a workload user planted a process state: a
// finished process with structured logs whose stdout is a root-only file and
// whose log file is one the workload would own.
type trustFixture struct {
	dir, secret, attackerLog string
}

func newTrustFixture(t *testing.T) trustFixture {
	t.Helper()
	dir := t.TempDir()
	originalLogDir := ProcessLogDir
	ProcessLogDir = filepath.Join(dir, "logs")
	t.Cleanup(func() { ProcessLogDir = originalLogDir })
	for _, sub := range []string{"logs", "root-only", "attacker"} {
		if err := os.MkdirAll(filepath.Join(dir, sub), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	f := trustFixture{
		dir:         dir,
		secret:      filepath.Join(dir, "root-only", "secret"),
		attackerLog: filepath.Join(dir, "attacker", "stolen.log"),
	}
	if err := os.WriteFile(f.secret, []byte("TOPSECRET\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(f.secret, 0o640); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f trustFixture) state(t *testing.T, logFile, stdout, stderr string) []byte {
	t.Helper()
	completed := time.Now().Add(-time.Minute)
	encoded, err := json.Marshal(ManagerState{Version: 1, SavedAt: time.Now(), Processes: map[string]ProcessState{
		"1234": {
			PID: "1234", Name: "planted", Command: "true", ProcessPid: 999999,
			StartedAt: completed.Add(-time.Minute), CompletedAt: &completed,
			Status: StatusCompleted, LogFormat: structuredLogFormat,
			LogFile: logFile, StdoutFile: stdout, StderrFile: stderr,
		},
	}})
	if err != nil {
		t.Fatal(err)
	}
	return encoded
}

func (f trustFixture) planted(t *testing.T) []byte {
	return f.state(t, f.attackerLog, f.secret, f.secret)
}

// restoredProcess returns a restored process once its log collector is done, so
// the test does not end while it still writes into the test's log directory.
func restoredProcess(t *testing.T, pm *ProcessManager, name string) bool {
	t.Helper()
	proc, ok := pm.GetProcessByIdentifier(name)
	if !ok {
		return false
	}
	select {
	case <-proc.TailDone:
	case <-time.After(10 * time.Second):
		t.Fatal("the restored process's log collector did not finish")
	}
	return true
}

func writeStateFile(t *testing.T, path string, data []byte, perm os.FileMode) {
	t.Helper()
	if err := os.WriteFile(path, data, perm); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, perm); err != nil {
		t.Fatal(err)
	}
}

// assertNothingTouched checks LoadState restored nothing from the planted state
// and that no file it names was read into, created or chmodded.
func (f trustFixture) assertNothingTouched(t *testing.T, pm *ProcessManager) {
	t.Helper()
	if procs := pm.ListProcesses(); len(procs) != 0 {
		t.Errorf("restored %d processes from an untrusted state", len(procs))
	}
	// The log collector runs in a goroutine: give it the time it would need.
	time.Sleep(200 * time.Millisecond)
	if _, err := os.Lstat(f.attackerLog); !os.IsNotExist(err) {
		t.Errorf("the log file named by the planted state was created (err=%v)", err)
	}
	info, err := os.Stat(f.secret)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o640 {
		t.Errorf("the root-only file was chmodded to %o", info.Mode().Perm())
	}
}

func TestLoadStateIgnoresAnUntrustedStateFile(t *testing.T) {
	t.Run("symlink", func(t *testing.T) {
		f := newTrustFixture(t)
		target := filepath.Join(f.dir, "attacker", "state.json")
		writeStateFile(t, target, f.planted(t), 0o600)
		stateFile := filepath.Join(f.dir, "state.json")
		if err := os.Symlink(target, stateFile); err != nil {
			t.Fatal(err)
		}
		t.Setenv("SANDBOX_STATE_FILE", stateFile)
		pm := NewProcessManager()
		if err := pm.LoadState(); err == nil {
			t.Error("LoadState accepted a symlinked state file")
		}
		f.assertNothingTouched(t, pm)
	})

	for _, perm := range []os.FileMode{0o666, 0o620, 0o602} {
		t.Run("writable "+perm.String(), func(t *testing.T) {
			f := newTrustFixture(t)
			stateFile := filepath.Join(f.dir, "state.json")
			writeStateFile(t, stateFile, f.planted(t), perm)
			t.Setenv("SANDBOX_STATE_FILE", stateFile)
			pm := NewProcessManager()
			if err := pm.LoadState(); err == nil {
				t.Error("LoadState accepted a state file others can write")
			}
			f.assertNothingTouched(t, pm)
		})
	}

	t.Run("hard link", func(t *testing.T) {
		f := newTrustFixture(t)
		original := filepath.Join(f.dir, "attacker", "state.json")
		writeStateFile(t, original, f.planted(t), 0o600)
		stateFile := filepath.Join(f.dir, "state.json")
		if err := os.Link(original, stateFile); err != nil {
			t.Fatal(err)
		}
		t.Setenv("SANDBOX_STATE_FILE", stateFile)
		pm := NewProcessManager()
		if err := pm.LoadState(); err == nil {
			t.Error("LoadState accepted a hard-linked state file")
		}
		f.assertNothingTouched(t, pm)
	})

	t.Run("other owner", func(t *testing.T) {
		if os.Geteuid() != 0 {
			t.Skip("needs root to give the file another owner")
		}
		f := newTrustFixture(t)
		stateFile := filepath.Join(f.dir, "state.json")
		writeStateFile(t, stateFile, f.planted(t), 0o600)
		if err := os.Chown(stateFile, 65534, 65534); err != nil {
			t.Fatal(err)
		}
		t.Setenv("SANDBOX_STATE_FILE", stateFile)
		pm := NewProcessManager()
		if err := pm.LoadState(); err == nil {
			t.Error("LoadState accepted a state file owned by another user")
		}
		f.assertNothingTouched(t, pm)
	})
}

// Even a state file the API wrote must not make it open files outside its own
// log directory: those paths are only ever ones it named there.
func TestLoadStateRefusesLogPathsOutsideTheLogDir(t *testing.T) {
	f := newTrustFixture(t)
	stateFile := filepath.Join(f.dir, "state.json")
	writeStateFile(t, stateFile, f.planted(t), 0o600)
	t.Setenv("SANDBOX_STATE_FILE", stateFile)
	pm := NewProcessManager()
	if err := pm.LoadState(); err != nil {
		t.Fatal(err)
	}
	f.assertNothingTouched(t, pm)

	// A path that only starts in the log directory is outside it too.
	escape := filepath.Join(ProcessLogDir, "..", "root-only", "secret")
	writeStateFile(t, stateFile, f.state(t, filepath.Join(ProcessLogDir, "p.log"), escape, escape), 0o600)
	pm = NewProcessManager()
	if err := pm.LoadState(); err != nil {
		t.Fatal(err)
	}
	f.assertNothingTouched(t, pm)
}

// The paths the API names itself are still restored.
func TestLoadStateRestoresLogPathsInTheLogDir(t *testing.T) {
	f := newTrustFixture(t)
	stdout, stderr, combined := getLogFilePaths("planted")
	for _, p := range []string{stdout, stderr, combined} {
		writeStateFile(t, p, nil, 0o600)
	}
	stateFile := filepath.Join(f.dir, "state.json")
	writeStateFile(t, stateFile, f.state(t, combined, stdout, stderr), 0o600)
	t.Setenv("SANDBOX_STATE_FILE", stateFile)
	pm := NewProcessManager()
	if err := pm.LoadState(); err != nil {
		t.Fatal(err)
	}
	if !restoredProcess(t, pm, "planted") {
		t.Fatal("a process whose logs are in the log directory was not restored")
	}
}
