package process

import (
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/blaxel-ai/sandbox-api/src/handler/constants"
)

// OutputRange is a byte range of one output stream of a process, served
// straight from its log file. Offsets are absolute: offset N is the Nth byte
// the stream ever produced, whatever capLogFile has released since, so a client
// can read a long output in pieces, or follow a running process, by asking for
// the next range from where the previous one ended.
type OutputRange struct {
	// File is positioned at Offset. The caller reads Length bytes and closes it.
	File *os.File
	// Offset is where the range starts: the requested offset, or the first
	// retained byte when that was asked for or the requested one is gone.
	Offset int64
	// Length is how many bytes the range holds.
	Length int64
	// Size is how many bytes the stream had produced when the range was taken.
	Size int64
	// Retained is the first offset still held. Output before it was released
	// to keep the log file within its share of the guest's memory.
	Retained int64
	// Truncated is set when the requested offset was before Retained: the range
	// starts later than asked, and the output in between is lost.
	Truncated bool
	// Status is the process status taken before Size. Once it is terminal, Size
	// is final unless the command left background children writing to it.
	Status constants.ProcessStatus
}

var (
	// ErrUnknownOutputStream is returned for a stream other than stdout or stderr.
	ErrUnknownOutputStream = errors.New("stream must be stdout or stderr")
	// ErrOutputUnavailable is returned when the process has no readable log file.
	ErrOutputUnavailable = errors.New("process output file is unavailable")
	// ErrOffsetPastEnd is returned for an offset past what the stream produced.
	ErrOffsetPastEnd = errors.New("offset is past the end of the output")
)

// OpenOutputRange opens up to limit bytes of a process' stdout or stderr from
// offset on. A negative offset starts at the first retained byte; a limit of 0
// or less reads to the end of what has been written so far.
//
// The range is retained when it is opened. A process writing faster than the
// client reads can have capLogFile release part of it before it is sent, which
// then reads back as zero bytes; a client reading in pieces of a few megabytes
// stays well inside the retained tail.
//
// The returned error wraps ErrOffsetPastEnd together with the range's Size, so
// a caller can still say how much output there is.
func (pm *ProcessManager) OpenOutputRange(identifier, stream string, offset, limit int64) (*OutputRange, error) {
	snapshot, exists := pm.GetProcessSnapshot(identifier)
	if !exists {
		return nil, fmt.Errorf("process not found")
	}

	var path string
	switch stream {
	case "stdout":
		path = snapshot.stdoutFile
	case "stderr":
		path = snapshot.stderrFile
	default:
		return nil, ErrUnknownOutputStream
	}
	if path == "" {
		return nil, ErrOutputUnavailable
	}

	file, err := os.Open(path)
	if err != nil {
		return nil, ErrOutputUnavailable
	}
	r, err := outputRange(file, offset, limit)
	if err != nil {
		file.Close()
		return r, err
	}
	r.Status = snapshot.Status
	return r, nil
}

// outputRange works out the range of file to serve and seeks file to it. On
// ErrOffsetPastEnd it still returns the range, without a file, for its Size.
func outputRange(file *os.File, offset, limit int64) (*OutputRange, error) {
	info, err := file.Stat()
	if err != nil {
		return nil, ErrOutputUnavailable
	}
	r, err := planRange(info.Size(), retainedOffset(file, info), offset, limit)
	if err != nil {
		return r, err
	}
	if _, err := file.Seek(r.Offset, io.SeekStart); err != nil {
		return nil, ErrOutputUnavailable
	}
	r.File = file
	return r, nil
}

// planRange works out the range to serve from the stream's size and its first
// retained byte. The two are read with separate system calls while the process
// may still be writing and capLogFile releasing the head, so retained can come
// back past the size that was read before it: it is clamped, and the range is
// then empty at the end of the output, never of negative length.
func planRange(size, retained, offset, limit int64) (*OutputRange, error) {
	retained = min(retained, size)
	r := &OutputRange{Size: size, Retained: retained}
	if offset > size {
		return r, fmt.Errorf("%w: the output has %d bytes", ErrOffsetPastEnd, size)
	}

	start := offset
	if start < retained {
		r.Truncated = offset >= 0
		start = retained
	}
	length := size - start
	if limit > 0 && limit < length {
		length = limit
	}
	r.Offset, r.Length = start, length
	return r, nil
}

// retainedOffset is the first byte of a log file capLogFile has not released.
// The released head reads back as zero bytes, so it must never be served as
// output. SEEK_DATA finds the end of the hole exactly; where it is not
// available, the head is worked out from how much of the file is allocated,
// which is what capLogFile punched out, whole pages at a time.
func retainedOffset(file *os.File, info os.FileInfo) int64 {
	size := info.Size()
	if offset, ok := firstDataOffset(file, size); ok {
		return offset
	}
	return headFromResident(size, residentBytes(info), int64(pageSize))
}

// headFromResident is the released head of a file of size bytes of which only
// resident bytes are allocated: what capLogFile punched out, in whole pages.
func headFromResident(size, resident, page int64) int64 {
	if resident >= size {
		return 0
	}
	head := size - resident
	return min((head+page-1)/page*page, size)
}
