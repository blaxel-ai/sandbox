//go:build linux

package process

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

// punchHole releases the first length bytes of file without moving any offset
// after them: the range reads back as zero bytes and the file keeps its size.
func punchHole(file *os.File, length int64) error {
	return unix.Fallocate(int(file.Fd()),
		unix.FALLOC_FL_PUNCH_HOLE|unix.FALLOC_FL_KEEP_SIZE, 0, length)
}

// firstDataOffset is the offset of the first byte of file that is not a hole,
// or size when the whole file is one. ok is false when the filesystem cannot
// tell (no SEEK_DATA support).
func firstDataOffset(file *os.File, size int64) (int64, bool) {
	offset, err := unix.Seek(int(file.Fd()), 0, unix.SEEK_DATA)
	if err == nil {
		return offset, true
	}
	if errors.Is(err, unix.ENXIO) {
		return size, true
	}
	return 0, false
}
