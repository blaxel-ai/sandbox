package process

import (
	"errors"
	"os/exec"
	"syscall"

	"golang.org/x/sys/unix"
)

// ExitReason says why a process ended, so a failed process is never left
// with only a bare exit code.
type ExitReason string

const (
	// ExitReasonExited: the process exited on its own; exitCode is its status.
	ExitReasonExited ExitReason = "exited"
	// ExitReasonSignal: a signal ended the process; exitCode is 128+signal.
	ExitReasonSignal ExitReason = "signal"
	// ExitReasonTimeout: the execution timeout killed the process.
	ExitReasonTimeout ExitReason = "timeout"
	// ExitReasonDiskFull: the process failed while the sandbox disk was full,
	// so it most likely could not write, not even its own error message.
	ExitReasonDiskFull ExitReason = "disk_full"
	// ExitReasonUnknown: the process ended while the API was not watching and
	// its exit status could not be read; exitCode is -1.
	ExitReasonUnknown ExitReason = "unknown"
)

// ErrNoSpace refuses to start a process the disk has no room for: its output,
// including any error it prints, would be lost and it would fail silently.
var ErrNoSpace = errors.New("no space left on device: free up disk space in the sandbox and retry")

// minFreeLogBytes is the free space below which a process is not started. It
// is kept small on purpose: on a nearly full disk the command a client runs is
// often the one that frees space (rm, a cache clean), and it must still start.
// Below this there is no room left even for an error message.
const minFreeLogBytes = 64 << 10

// diskFull reports whether the filesystem holding dir has less than minFree
// bytes available, or no free inodes. It is a var so tests can simulate a
// full disk.
var diskFull = func(dir string, minFree uint64) bool {
	var st unix.Statfs_t
	if err := unix.Statfs(dir, &st); err != nil {
		return false
	}
	if uint64(st.Bavail)*uint64(st.Bsize) < minFree {
		return true
	}
	// tmpfs without an inode limit reports zero files: no limit to hit.
	return st.Files > 0 && st.Ffree == 0
}

// checkLogSpace refuses a spawn when the process's output has nowhere to go.
func checkLogSpace() error {
	if diskFull(ProcessLogDir, minFreeLogBytes) {
		return ErrNoSpace
	}
	return nil
}

// noSpaceError maps ENOSPC to ErrNoSpace, keeping every other error intact.
func noSpaceError(err error) error {
	if errors.Is(err, syscall.ENOSPC) {
		return ErrNoSpace
	}
	return err
}

// signalName is the conventional name of sig, such as "SIGKILL".
func signalName(sig syscall.Signal) string {
	if name := unix.SignalName(sig); name != "" {
		return name
	}
	return sig.String()
}

// exitOutcome turns cmd.Wait's error into the exit code, signal and reason a
// client sees. A signal gives 128+signal, as a shell reports it: Go's own
// ExitCode() returns -1 there and loses which signal it was.
func exitOutcome(err error) (code int, signal string, reason ExitReason) {
	if err == nil {
		return 0, "", ExitReasonExited
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		if ws, ok := exitErr.Sys().(syscall.WaitStatus); ok {
			return waitStatusOutcome(ws)
		}
		return exitErr.ExitCode(), "", ExitReasonExited
	}
	return 1, "", ExitReasonUnknown
}

// waitStatusOutcome is exitOutcome for a raw wait status.
func waitStatusOutcome(ws syscall.WaitStatus) (code int, signal string, reason ExitReason) {
	if ws.Signaled() {
		return 128 + int(ws.Signal()), signalName(ws.Signal()), ExitReasonSignal
	}
	return ws.ExitStatus(), "", ExitReasonExited
}

// failedOnFullDisk probes the disk for a run that exited non-zero. Unlike the
// start check, which keeps a reserve, it only counts a disk with no block or
// inode left: a process that merely ran it low did not fail for that. Call it
// without pm.mu held: it is a filesystem call.
func failedOnFullDisk(code int, reason ExitReason) bool {
	return reason == ExitReasonExited && code != 0 && diskFull(ProcessLogDir, 1)
}

// refineExitReasonLocked adds what the exit status alone cannot tell: that the
// execution timeout did the kill, or that the process failed on a full disk
// (diskWasFull, from failedOnFullDisk). Requires pm.mu.
func refineExitReasonLocked(p *ProcessInfo, diskWasFull bool) {
	if p.timedOut {
		switch {
		case p.Signal == signalName(syscall.SIGKILL):
			// The timer's SIGKILL can land on a run that had already exited
			// but was not reaped yet: only a death by SIGKILL is its doing.
			p.ExitReason = ExitReasonTimeout
			return
		case p.ExitReason == ExitReasonUnknown && p.timeoutHitRunning:
			// An adopted process that is no longer our child cannot be
			// reaped, but the timer killed it while it was still running.
			p.ExitCode, p.Signal, p.ExitReason = 128+int(syscall.SIGKILL), signalName(syscall.SIGKILL), ExitReasonTimeout
			return
		}
	}
	if diskWasFull && p.ExitReason == ExitReasonExited && p.ExitCode != 0 {
		p.ExitReason = ExitReasonDiskFull
	}
}

// holdExitDetailsLocked hides the ended run's signal and reason while a
// restart is pending, so a poll in the backoff does not look terminal.
// Requires pm.mu.
func holdExitDetailsLocked(p *ProcessInfo) {
	p.pendingSignal, p.pendingExitReason = p.Signal, p.ExitReason
	p.Signal, p.ExitReason = "", ""
}

// restoreExitDetailsLocked publishes what holdExitDetailsLocked hid, once the
// restart is abandoned. Requires pm.mu.
func restoreExitDetailsLocked(p *ProcessInfo) {
	if p.ExitReason == "" && p.pendingExitReason != "" {
		p.Signal, p.ExitReason = p.pendingSignal, p.pendingExitReason
	}
	p.pendingSignal, p.pendingExitReason = "", ""
}
