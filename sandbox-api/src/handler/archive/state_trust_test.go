package archive

import (
	"os"
	"path/filepath"
	"testing"
)

// An export carries the process state into an archive another sandbox restores
// from, so it reads only the state file the process manager wrote.
func TestExportRefusesAnUntrustedProcessState(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "planted.json")
	if err := os.WriteFile(target, []byte(`{"processes":{}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	stateFile := filepath.Join(dir, "process-state.json")
	if err := os.Symlink(target, stateFile); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SANDBOX_STATE_FILE", stateFile)
	if _, err := processState(); err == nil {
		t.Fatal("the export read a symlinked process state")
	}

	if err := os.Remove(stateFile); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(stateFile, []byte(`{"processes":{}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(stateFile, 0o666); err != nil {
		t.Fatal(err)
	}
	if _, err := processState(); err == nil {
		t.Fatal("the export read a process state others can write")
	}
}
