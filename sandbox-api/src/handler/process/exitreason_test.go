package process

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// fakeDiskFull replaces the free-space probe for one test.
func fakeDiskFull(t *testing.T, full func() bool) {
	t.Helper()
	original := diskFull
	diskFull = func(string, uint64) bool { return full() }
	t.Cleanup(func() { diskFull = original })
}

func waitFinished(t *testing.T, pm *ProcessManager, pid string) ProcessSnapshot {
	t.Helper()
	pm.mu.RLock()
	finished := pm.processes[pid].Finished
	pm.mu.RUnlock()
	select {
	case <-finished:
	case <-time.After(10 * time.Second):
		t.Fatal("process did not finish")
	}
	state, ok := pm.GetProcessSnapshot(pid)
	if !ok {
		t.Fatal("process not found")
	}
	return state
}

func TestExitOutcome(t *testing.T) {
	for _, tc := range []struct {
		command    string
		wantCode   int
		wantSignal string
		wantReason ExitReason
	}{
		{"exit 0", 0, "", ExitReasonExited},
		{"exit 3", 3, "", ExitReasonExited},
		{"kill -KILL $$", 137, "SIGKILL", ExitReasonSignal},
		{"kill -TERM $$", 143, "SIGTERM", ExitReasonSignal},
	} {
		t.Run(tc.command, func(t *testing.T) {
			code, signal, reason := exitOutcome(exec.Command("sh", "-c", tc.command).Run())
			if code != tc.wantCode || signal != tc.wantSignal || reason != tc.wantReason {
				t.Fatalf("got (%d, %q, %q), want (%d, %q, %q)", code, signal, reason, tc.wantCode, tc.wantSignal, tc.wantReason)
			}
		})
	}
	if code, _, reason := exitOutcome(errors.New("wait failed")); code != 1 || reason != ExitReasonUnknown {
		t.Fatalf("non-exit error: got (%d, %q)", code, reason)
	}
}

func TestKilledProcessReportsSignal(t *testing.T) {
	fakeDiskFull(t, func() bool { return false })
	pm := newStdinTestManager(t)
	pid, err := pm.StartProcess("echo READY; exec sleep 30", "", nil, false, 0, false, 0, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "ready", stdoutContains(pm, pid, "READY"))
	if err := pm.KillProcess(pid); err != nil {
		t.Fatal(err)
	}
	state := waitFinished(t, pm, pid)
	if state.Status != StatusKilled || state.ExitCode != 137 || state.Signal != "SIGKILL" || state.ExitReason != ExitReasonSignal {
		t.Fatalf("wrong outcome: status=%s exit=%d signal=%q reason=%q", state.Status, state.ExitCode, state.Signal, state.ExitReason)
	}
}

func TestExternallySignalledProcessFails(t *testing.T) {
	fakeDiskFull(t, func() bool { return false })
	pm := newStdinTestManager(t)
	pid, err := pm.StartProcess("kill -TERM $$", "", nil, false, 0, false, 0, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	state := waitFinished(t, pm, pid)
	if state.Status != StatusFailed || state.ExitCode != 143 || state.Signal != "SIGTERM" || state.ExitReason != ExitReasonSignal {
		t.Fatalf("wrong outcome: status=%s exit=%d signal=%q reason=%q", state.Status, state.ExitCode, state.Signal, state.ExitReason)
	}
}

func TestExecutionTimeoutReportsTimeout(t *testing.T) {
	fakeDiskFull(t, func() bool { return false })
	pm := newStdinTestManager(t)
	pid, err := pm.StartProcess("exec sleep 30", "", nil, false, 0, false, 1, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	state := waitFinished(t, pm, pid)
	if state.Status != StatusKilled || state.ExitCode != 137 || state.Signal != "SIGKILL" || state.ExitReason != ExitReasonTimeout {
		t.Fatalf("wrong outcome: status=%s exit=%d signal=%q reason=%q", state.Status, state.ExitCode, state.Signal, state.ExitReason)
	}
}

func TestStartRefusedOnFullDisk(t *testing.T) {
	fakeDiskFull(t, func() bool { return true })
	pm := newStdinTestManager(t)
	_, err := pm.StartProcess("echo hi", "", nil, false, 0, false, 0, false, nil)
	if !errors.Is(err, ErrNoSpace) {
		t.Fatalf("got %v, want ErrNoSpace", err)
	}
	entries, _ := os.ReadDir(ProcessLogDir)
	for _, e := range entries {
		if !e.IsDir() {
			t.Fatalf("refused start left a log file behind: %s", e.Name())
		}
	}
	if len(pm.ListProcessSnapshots()) != 0 {
		t.Fatal("refused start registered a process")
	}
}

func TestNoSpaceErrorMapsENOSPC(t *testing.T) {
	wrapped := fmt.Errorf("failed to create process log file: %w", &os.PathError{Op: "open", Path: "x", Err: syscall.ENOSPC})
	if !errors.Is(noSpaceError(wrapped), ErrNoSpace) {
		t.Fatal("ENOSPC not mapped to ErrNoSpace")
	}
	other := errors.New("other")
	if noSpaceError(other) != other {
		t.Fatal("unrelated error changed")
	}
}

func TestFailureOnFullDiskReportsDiskFull(t *testing.T) {
	// Room at spawn, full by the time the process exits.
	var full atomic.Bool
	fakeDiskFull(t, full.Load)
	pm := newStdinTestManager(t)
	pid, err := pm.StartProcess("read _; exit 1", "", nil, false, 0, false, 0, true, nil)
	if err != nil {
		t.Fatal(err)
	}
	full.Store(true)
	if err := pm.CloseStdin(pid); err != nil {
		t.Fatal(err)
	}
	state := waitFinished(t, pm, pid)
	if state.Status != StatusFailed || state.ExitCode != 1 || state.ExitReason != ExitReasonDiskFull {
		t.Fatalf("wrong outcome: status=%s exit=%d reason=%q", state.Status, state.ExitCode, state.ExitReason)
	}
}

func TestSuccessOnFullDiskStaysExited(t *testing.T) {
	var full atomic.Bool
	fakeDiskFull(t, full.Load)
	pm := newStdinTestManager(t)
	pid, err := pm.StartProcess("read _; exit 0", "", nil, false, 0, false, 0, true, nil)
	if err != nil {
		t.Fatal(err)
	}
	full.Store(true)
	if err := pm.CloseStdin(pid); err != nil {
		t.Fatal(err)
	}
	state := waitFinished(t, pm, pid)
	if state.Status != StatusCompleted || state.ExitReason != ExitReasonExited {
		t.Fatalf("wrong outcome: status=%s reason=%q", state.Status, state.ExitReason)
	}
}

func TestExitReasonSurvivesStateRoundTrip(t *testing.T) {
	fakeDiskFull(t, func() bool { return false })
	pm := newStdinTestManager(t)
	pid, err := pm.StartProcess("kill -KILL $$", "", nil, false, 0, false, 0, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	waitFinished(t, pm, pid)
	pm.mu.RLock()
	p := pm.processes[pid]
	data, err := json.Marshal(ProcessState{ExitCode: p.ExitCode, Signal: p.Signal, ExitReason: p.ExitReason})
	pm.mu.RUnlock()
	if err != nil {
		t.Fatal(err)
	}
	var back ProcessState
	if err := json.Unmarshal(data, &back); err != nil {
		t.Fatal(err)
	}
	if back.ExitCode != 137 || back.Signal != "SIGKILL" || back.ExitReason != ExitReasonSignal {
		t.Fatalf("state lost exit details: %s", data)
	}
}

func TestLowButNotExhaustedDiskStaysExited(t *testing.T) {
	// 32 KiB left: under the start reserve, but writes still succeed, so a
	// non-zero exit is the process's own failure, not the disk's.
	free := uint64(32 << 10)
	original := diskFull
	diskFull = func(_ string, minFree uint64) bool { return free < minFree }
	t.Cleanup(func() { diskFull = original })
	if checkLogSpace() == nil {
		t.Fatal("start check should keep its reserve")
	}
	// 512 KiB left: the command that frees space (rm) must still start.
	free = 512 << 10
	if err := checkLogSpace(); err != nil {
		t.Fatalf("start refused with 512 KiB free: %v", err)
	}
	free = 32 << 10
	if failedOnFullDisk(7, ExitReasonExited) {
		t.Fatal("exit with free space left reported as disk_full")
	}
	diskFull = func(string, uint64) bool { return true }
	if !failedOnFullDisk(7, ExitReasonExited) {
		t.Fatal("exit on an exhausted disk not reported as disk_full")
	}
}

func TestWorkingDirENOSPCMapsToNoSpace(t *testing.T) {
	err := workingDirError("/home/user/new-job", &os.PathError{Op: "mkdir", Path: "/home/user/new-job", Err: syscall.ENOSPC})
	if !errors.Is(noSpaceError(err), ErrNoSpace) {
		t.Fatalf("working dir ENOSPC not mapped: %v", err)
	}
}

func TestTimerKillOfExitedRunIsNotTimeout(t *testing.T) {
	// The timer signalled a run that had already exited 0 and was waiting to
	// be reaped: the observed exit wins.
	p := &ProcessInfo{timedOut: true, ExitCode: 0, ExitReason: ExitReasonExited}
	refineExitReasonLocked(p, false)
	if p.ExitReason != ExitReasonExited {
		t.Fatalf("natural exit reported as %q", p.ExitReason)
	}
	p = &ProcessInfo{timedOut: true, ExitCode: 137, Signal: "SIGKILL", ExitReason: ExitReasonSignal}
	refineExitReasonLocked(p, false)
	if p.ExitReason != ExitReasonTimeout {
		t.Fatalf("timeout kill reported as %q", p.ExitReason)
	}
}

func TestRestartBackoffHidesThePreviousExitReason(t *testing.T) {
	fakeDiskFull(t, func() bool { return false })
	pm := newStdinTestManager(t)
	pid, err := pm.StartProcess("exit 7", "", nil, true, 3, false, 0, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "restart delay", func() bool {
		pm.mu.RLock()
		defer pm.mu.RUnlock()
		p := pm.processes[pid]
		return p.runExited && p.CompletedAt != nil
	})
	state, _ := pm.GetProcessSnapshot(pid)
	if state.Status != StatusRunning || state.ExitReason != "" || state.Signal != "" {
		t.Fatalf("backoff looks terminal: status=%s reason=%q signal=%q", state.Status, state.ExitReason, state.Signal)
	}
	// Stopping in the backoff publishes the run that ended.
	if err := pm.StopProcess(pid); err != nil {
		t.Fatal(err)
	}
	state = waitFinished(t, pm, pid)
	if state.Status != StatusStopped || state.ExitCode != 7 || state.ExitReason != ExitReasonExited {
		t.Fatalf("wrong outcome: status=%s exit=%d reason=%q", state.Status, state.ExitCode, state.ExitReason)
	}
}

func TestUnreapableAdoptedTimeoutReportsSIGKILL(t *testing.T) {
	p := &ProcessInfo{timedOut: true, timeoutHitRunning: true, ExitCode: 0, ExitReason: ExitReasonUnknown}
	refineExitReasonLocked(p, false)
	if p.ExitCode != 137 || p.Signal != "SIGKILL" || p.ExitReason != ExitReasonTimeout {
		t.Fatalf("got exit=%d signal=%q reason=%q", p.ExitCode, p.Signal, p.ExitReason)
	}
	// Already a zombie, or gone, when the timer fired: the timer did not end it.
	p = &ProcessInfo{timedOut: true, ExitCode: 0, ExitReason: ExitReasonUnknown}
	refineExitReasonLocked(p, false)
	if p.ExitCode != 0 || p.Signal != "" || p.ExitReason != ExitReasonUnknown {
		t.Fatalf("dead process credited to the timer: exit=%d signal=%q reason=%q", p.ExitCode, p.Signal, p.ExitReason)
	}
}
