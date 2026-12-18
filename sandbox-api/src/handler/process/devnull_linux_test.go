//go:build linux

package process

import (
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

func TestEnsureDevNullRepairs(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("mknod needs root")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "null")

	check := func(t *testing.T) {
		t.Helper()
		if ok, err := pathIsNullDevice(path); err != nil || !ok {
			t.Fatalf("not the null device: ok=%v err=%v", ok, err)
		}
		st, err := os.Stat(path)
		if err != nil || st.Mode().Perm() != 0o666 {
			t.Fatalf("mode %v, err %v", st.Mode(), err)
		}
		entries, _ := os.ReadDir(dir)
		if len(entries) != 1 {
			t.Fatalf("leftover files: %v", entries)
		}
	}

	t.Run("missing", func(t *testing.T) {
		if err := ensureDevNull(path); err != nil {
			t.Fatal(err)
		}
		check(t)
	})

	t.Run("already right is left alone", func(t *testing.T) {
		var before, after unix.Stat_t
		_ = unix.Stat(path, &before)
		if err := ensureDevNull(path); err != nil {
			t.Fatal(err)
		}
		_ = unix.Stat(path, &after)
		if before.Ino != after.Ino {
			t.Fatal("a correct node was replaced")
		}
	})

	t.Run("regular file", func(t *testing.T) {
		_ = os.Remove(path)
		if err := os.WriteFile(path, []byte("junk"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := ensureDevNull(path); err != nil {
			t.Fatal(err)
		}
		check(t)
	})
}

func TestEnsureDevNullFailureLeavesNoTempNode(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can mknod")
	}
	dir := t.TempDir()
	if err := ensureDevNull(filepath.Join(dir, "null")); err == nil {
		t.Fatal("mknod succeeded without root")
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Fatalf("leftover files: %v", entries)
	}
}

// The real thing: break /dev/null, then start a process through the manager.
// It changes the machine, so it runs only as root with
// SANDBOX_API_DEVNULL_TEST=1, in a throwaway container.
func TestStartProcessAfterDevNullIsDeleted(t *testing.T) {
	if os.Getenv("SANDBOX_API_DEVNULL_TEST") != "1" {
		t.Skip("deletes /dev/null; set SANDBOX_API_DEVNULL_TEST=1 in a throwaway Linux container")
	}
	if os.Geteuid() != 0 {
		t.Skip("needs root to recreate /dev/null")
	}
	pm := newStdinTestManager(t)

	for _, tc := range []struct {
		name    string
		breakIt func() error
	}{
		{"deleted", func() error { return os.Remove(os.DevNull) }},
		{"replaced by a regular file", func() error {
			if err := os.Remove(os.DevNull); err != nil {
				return err
			}
			return os.WriteFile(os.DevNull, []byte("junk\n"), 0o644)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.breakIt(); err != nil {
				t.Fatalf("breaking /dev/null: %v", err)
			}
			// The child reads stdin and writes to /dev/null itself.
			pid, err := pm.StartProcess("cat; echo discarded > /dev/null; echo ok", "", nil, false, 0, false, 0, false, noop)
			if err != nil {
				t.Fatalf("start after /dev/null was %s: %v", tc.name, err)
			}
			waitFor(t, "process to finish", func() bool {
				p, _ := pm.GetProcessByIdentifier(pid)
				return p.Status == StatusCompleted || p.Status == StatusFailed
			})
			p, _ := pm.GetProcessByIdentifier(pid)
			logs, _ := pm.GetProcessOutput(pid)
			if p.Status != StatusCompleted || logs.Stdout != "ok\n" {
				t.Fatalf("status %s, stdout %q, stderr %q", p.Status, logs.Stdout, logs.Stderr)
			}
			if ok, err := pathIsNullDevice(os.DevNull); err != nil || !ok {
				t.Fatalf("/dev/null not repaired: ok=%v err=%v", ok, err)
			}
			if st, err := os.Stat(os.DevNull); err != nil || st.Mode().Perm() != 0o666 {
				t.Fatalf("/dev/null mode: %v, %v", st.Mode(), err)
			}
		})
	}
}
