//go:build linux

package process

import (
	"errors"
	"fmt"
	"os"
	"sync"
	"sync/atomic"

	"golang.org/x/sys/unix"
)

// The null device is character device 1:3 on Linux.
var nullDevice = unix.Mkdev(1, 3)

var (
	repairDevNullMu sync.Mutex
	repairSeq       atomic.Uint64
)

func isNullDevice(f *os.File) bool {
	var st unix.Stat_t
	if err := unix.Fstat(int(f.Fd()), &st); err != nil {
		return false
	}
	return st.Mode&unix.S_IFMT == unix.S_IFCHR && st.Rdev == nullDevice
}

func pathIsNullDevice(path string) (bool, error) {
	var st unix.Stat_t
	if err := unix.Lstat(path, &st); err != nil {
		if errors.Is(err, unix.ENOENT) {
			return false, nil
		}
		return false, err
	}
	return st.Mode&unix.S_IFMT == unix.S_IFCHR && st.Rdev == nullDevice, nil
}

// ensureDevNull makes path the null device (char 1:3, mode 0666) when it is
// missing or something else, such as the regular file a shell creates on
// `> /dev/null` once the node is gone. It builds the node under a temporary
// name and renames it into place, so no reader ever sees a half-made node.
// Needs CAP_MKNOD; sandbox-api runs as root in the guest.
func ensureDevNull(path string) error {
	if ok, err := pathIsNullDevice(path); err != nil || ok {
		return err
	}
	repairDevNullMu.Lock()
	defer repairDevNullMu.Unlock()
	if ok, err := pathIsNullDevice(path); err != nil || ok {
		return err
	}

	tmp := fmt.Sprintf("%s.sandbox-api-%d-%d", path, os.Getpid(), repairSeq.Add(1))
	if err := unix.Mknod(tmp, unix.S_IFCHR|0o666, int(nullDevice)); err != nil {
		return fmt.Errorf("mknod %s: %w", tmp, err)
	}
	// mknod applies the umask.
	if err := unix.Chmod(tmp, 0o666); err != nil {
		_ = unix.Unlink(tmp)
		return fmt.Errorf("chmod %s: %w", tmp, err)
	}
	if err := unix.Rename(tmp, path); err != nil {
		_ = unix.Unlink(tmp)
		return fmt.Errorf("rename %s to %s: %w", tmp, path, err)
	}
	return nil
}
