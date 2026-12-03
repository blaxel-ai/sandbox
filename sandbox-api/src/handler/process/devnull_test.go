package process

import (
	"os/exec"
	"path/filepath"
	"testing"
)

// pointRepairAt makes attachDevNull repair path instead of the real /dev/null.
func pointRepairAt(t *testing.T, path string) {
	t.Helper()
	original := devNullPath
	devNullPath = path
	t.Cleanup(func() { devNullPath = original })
}

// A start gives the child the null device held since sandbox-api started, so
// it no longer opens /dev/null by path, even when repairing it fails.
func TestAttachDevNullUsesHeldHandleWhenRepairFails(t *testing.T) {
	// A parent directory that does not exist: mknod fails even as root.
	pointRepairAt(t, filepath.Join(t.TempDir(), "missing", "null"))

	cmd := exec.Command("cat")
	attachDevNull(cmd)
	held := devNullStdin()
	if held == nil {
		t.Fatal("no held null device")
	}
	if cmd.Stdin != held {
		t.Fatalf("cmd.Stdin = %#v, want the held null device", cmd.Stdin)
	}
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("cat: %v", err)
	}
	if len(out) != 0 {
		t.Fatalf("cat read %q from stdin, want EOF", out)
	}
}

// A stdin pipe asked for by the request is kept.
func TestAttachDevNullKeepsRequestedStdin(t *testing.T) {
	pointRepairAt(t, filepath.Join(t.TempDir(), "missing", "null"))
	cmd := exec.Command("cat")
	w, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	stdin := cmd.Stdin
	attachDevNull(cmd)
	if cmd.Stdin != stdin {
		t.Fatal("attachDevNull replaced the requested stdin pipe")
	}
}
