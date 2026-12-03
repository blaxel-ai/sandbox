package process

import (
	"os"
	"os/exec"
	"sync"

	"github.com/sirupsen/logrus"
)

// A workload can delete /dev/null (an agent running `rm -rf /dev/*`, say).
// exec.Cmd opens os.DevNull in Start for every stream left nil, so without
// this every process start would fail with ENOENT until the sandbox restarts.
// Worse, the next `cmd > /dev/null` a shell runs creates a regular file there,
// which then fills up with everyone's discarded output.
//
// So each start does two things: it repairs /dev/null for the children that
// use it themselves, and it gives the child a /dev/null opened when
// sandbox-api started as stdin, so the start never depends on the path.

// devNullPath is a variable so tests can point the repair at a temp dir.
var devNullPath = os.DevNull

var (
	heldDevNullMu sync.Mutex
	heldDevNull   *os.File
)

func init() {
	// Open it now, while it is most likely still there.
	_ = devNullStdin()
}

// devNullStdin returns a held read-only handle on the null device, opening it
// on first use. It returns nil when no real null device could be opened.
func devNullStdin() *os.File {
	heldDevNullMu.Lock()
	defer heldDevNullMu.Unlock()
	if heldDevNull != nil {
		return heldDevNull
	}
	if err := ensureDevNull(os.DevNull); err != nil {
		logrus.WithError(err).Warn("Could not repair /dev/null")
	}
	f, err := os.Open(os.DevNull)
	if err != nil {
		return nil
	}
	if !isNullDevice(f) {
		// A regular file someone left at /dev/null: reading it would hand
		// the child its content instead of EOF.
		_ = f.Close()
		return nil
	}
	heldDevNull = f
	return f
}

// attachDevNull repairs /dev/null when it is missing or replaced, and gives cmd
// the held null device as stdin unless it already has one. Call it after
// attachStdin, right before cmd.Start.
func attachDevNull(cmd *exec.Cmd) {
	if err := ensureDevNull(devNullPath); err != nil {
		logrus.WithError(err).WithField("path", devNullPath).Warn("Could not repair /dev/null; starting the process with a held handle")
	}
	if cmd.Stdin != nil {
		return
	}
	if f := devNullStdin(); f != nil {
		cmd.Stdin = f
	}
}
