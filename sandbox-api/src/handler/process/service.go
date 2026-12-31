package process

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/blaxel-ai/sandbox-api/src/handler/network"
)

// exitedBeforePortsTailLines bounds how much of the process's output is quoted
// when it ends before opening its ports: enough to show why it failed.
const exitedBeforePortsTailLines = 20

// processByPID returns the process record for a PID without copying its logs.
func (pm *ProcessManager) processByPID(pid string) *ProcessInfo {
	pm.mu.RLock()
	defer pm.mu.RUnlock()
	return pm.processes[pid]
}

// currentOSPid is the OS PID of the process's current run, which differs from
// its API identifier once it has been restarted.
func (pm *ProcessManager) currentOSPid(pid string) int {
	pm.mu.RLock()
	defer pm.mu.RUnlock()
	if p := pm.processes[pid]; p != nil && p.ProcessPid > 0 {
		return p.ProcessPid
	}
	n, _ := strconv.Atoi(pid)
	return n
}

// FinishedChannel resolves a PID or name to its PID and the channel closed once
// that process is over for good. The PID pins the caller to this process even
// if the name is reused later. Read under the lock because a restart of a
// finished process swaps in a fresh channel.
func (pm *ProcessManager) FinishedChannel(identifier string) (string, <-chan struct{}, bool) {
	pm.mu.RLock()
	defer pm.mu.RUnlock()
	proc := pm.lookupProcessLocked(identifier)
	if proc == nil {
		return "", nil, false
	}
	return proc.PID, proc.Finished, true
}

// endedInFailure reports whether a finished process failed or was killed or
// stopped, as opposed to exiting cleanly with code 0.
func (pm *ProcessManager) endedInFailure(pid string) bool {
	proc := pm.processByPID(pid)
	if proc == nil {
		return false
	}
	pm.mu.RLock()
	defer pm.mu.RUnlock()
	return proc.Status != StatusCompleted || proc.ExitCode != 0
}

// exitedBeforePortsError explains that the process failed before the ports it
// was expected to open came up, with its exit code and the end of its output.
func (pm *ProcessManager) exitedBeforePortsError(pid string, ports []int) error {
	proc := pm.processByPID(pid)
	if proc == nil {
		return fmt.Errorf("process failed before ports %v opened", ports)
	}
	pm.mu.RLock()
	status, exitCode := proc.Status, proc.ExitCode
	pm.mu.RUnlock()

	msg := fmt.Sprintf("process exited with code %d before ports %v opened", exitCode, ports)
	if status == StatusKilled || status == StatusStopped {
		msg = fmt.Sprintf("process was %s before ports %v opened", status, ports)
	}
	if output, err := pm.GetProcessOutputTail(pid, 4096); err == nil {
		if tail := lastLines(output.Logs, exitedBeforePortsTailLines); tail != "" {
			msg += "; last output:\n" + tail
		}
	}
	return errors.New(msg)
}

// lastLines returns the last n lines of s, without surrounding whitespace.
func lastLines(s string, n int) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.TrimSpace(strings.Join(lines, "\n"))
}

// ExecuteProcess starts a process with its own execution timeout. An optional
// waitTimeout limits only how long this call waits; it never stops the process.
func (pm *ProcessManager) ExecuteProcess(command string, workingDir string, name string, env map[string]string, waitForCompletion bool, timeout int, waitForPorts []int, restartOnFailure bool, maxRestarts int, keepAlive bool, stdin bool, waitTimeout ...int) (*ProcessInfo, error) {
	return pm.ExecuteProcessWithCallback(ExitCallback{}, command, workingDir, name, env, waitForCompletion, timeout, waitForPorts, restartOnFailure, maxRestarts, keepAlive, stdin, waitTimeout...)
}

// ExecuteProcessWithCallback is ExecuteProcess with a per-process exit
// webhook; the zero ExitCallback sends none.
func (pm *ProcessManager) ExecuteProcessWithCallback(
	cb ExitCallback,
	command string,
	workingDir string,
	name string,
	env map[string]string,
	waitForCompletion bool,
	timeout int,
	waitForPorts []int,
	restartOnFailure bool,
	maxRestarts int,
	keepAlive bool,
	stdin bool,
	waitTimeout ...int,
) (*ProcessInfo, error) {
	return pm.ExecuteProcessWithOptions(StartOptions{Callback: cb}, command, workingDir, name, env, waitForCompletion, timeout, waitForPorts, restartOnFailure, maxRestarts, keepAlive, stdin, waitTimeout...)
}

// ExecuteProcessWithOptions is ExecuteProcess with StartOptions. A start
// replayed from its idempotency key waits as the original would have: for the
// ports, and for completion when asked.
func (pm *ProcessManager) ExecuteProcessWithOptions(
	opts StartOptions,
	command string,
	workingDir string,
	name string,
	env map[string]string,
	waitForCompletion bool,
	timeout int,
	waitForPorts []int,
	restartOnFailure bool,
	maxRestarts int,
	keepAlive bool,
	stdin bool,
	waitTimeout ...int,
) (*ProcessInfo, error) {
	portCh := make(chan int)
	completionCh := make(chan string, 1)

	// Track port readiness independently of process completion.
	portChClosed := false

	// Protect the port channel from concurrent readiness notifications.
	var mu sync.Mutex

	// Stop port polling when this call returns.
	defer func() {
		mu.Lock()
		defer mu.Unlock()

		if !portChClosed {
			close(portCh)
		}
	}()

	// Bound waiting independently of the process execution deadline.
	waitSeconds := timeout
	if len(waitTimeout) > 0 {
		waitSeconds = waitTimeout[0]
	}

	// This context never controls the child process.
	var ctx context.Context
	var cancel context.CancelFunc
	if waitSeconds > 0 {
		ctx, cancel = context.WithTimeout(context.Background(), time.Duration(waitSeconds)*time.Second)
		defer cancel()
	} else {
		ctx = context.Background()
	}

	// Completion can arrive after the caller's wait expired. A buffered channel
	// lets the single final callback finish without racing a channel close.
	callback := func(p *ProcessInfo) {
		if waitForCompletion {
			completionCh <- p.PID
		}
	}

	// Start the process. The name is drawn there when empty, after the
	// idempotency fingerprint has taken the name as requested.
	callerReplayed, replayed := opts.Replayed, false
	opts.Replayed = &replayed
	pid, err := pm.StartProcessWithOptions(opts, command, workingDir, name, env, restartOnFailure, maxRestarts, keepAlive, timeout, stdin, callback)
	if err != nil {
		return nil, fmt.Errorf("failed to start process: %w", err)
	}
	if replayed {
		if callerReplayed != nil {
			*callerReplayed = true
		}
		if waitForCompletion {
			// The callback above belongs to this call and the earlier start
			// has its own, so completion is read from the process itself.
			if _, finished, ok := pm.FinishedChannel(pid); ok {
				go func() {
					select {
					case <-finished:
						completionCh <- pid
					case <-ctx.Done():
					}
				}()
			}
		}
	}

	// Set up port monitoring if requested
	if len(waitForPorts) > 0 {
		n := network.GetNetwork()
		ports := make([]int, 0, len(waitForPorts))
		// The OS PID of the current run, not the API identifier: a process
		// restarted on failure keeps its identifier but runs under a new PID,
		// and a replayed start may find it already restarted.
		pidInt := pm.currentOSPid(pid)
		n.RegisterPortOpenCallback(pidInt, func(pid int, port *network.PortInfo) {
			// Only count a port as ready once it is a listening socket bound to a
			// routable interface. A loopback-only bind is reachable via a local
			// connect but not through the edge gateway, so it must not satisfy
			// waitForPorts.
			if slices.Contains(waitForPorts, port.LocalPort) &&
				network.IsRoutableListener(port) &&
				!slices.Contains(ports, port.LocalPort) {
				ports = append(ports, port.LocalPort)
			}
			if len(ports) == len(waitForPorts) {
				// Safely close the channel with defer-recover to prevent panics
				func() {
					defer func() {
						_ = recover()
					}()

					mu.Lock()
					if !portChClosed {
						close(portCh)
						portChClosed = true
					}
					mu.Unlock()

					// Unregister callbacks for this PID to stop monitoring
					n.UnregisterPortOpenCallback(pidInt)
				}()
			}
		})

		// Also start a direct port polling goroutine as a fallback (especially for macOS)
		go func() {
			ticker := time.NewTicker(200 * time.Millisecond)
			defer ticker.Stop()

			for {
				select {
				case <-ticker.C:
					allPortsOpen := true
					current := pm.currentOSPid(pid)
					for _, port := range waitForPorts {
						if !network.IsPortReady(current, port) {
							allPortsOpen = false
							break
						}
					}
					if allPortsOpen {
						func() {
							defer func() {
								_ = recover()
							}()

							mu.Lock()
							if !portChClosed {
								close(portCh)
								portChClosed = true
							}
							mu.Unlock()

							n.UnregisterPortOpenCallback(pidInt)
						}()
						return
					}
				case <-ctx.Done():
					return
				case <-portCh:
					// Already closed by PID-based monitoring
					return
				}
			}
		}()
	}

	// Wait for ports if requested
	if len(waitForPorts) > 0 {
		// A process that fails for good can never open its ports, so stop
		// waiting as soon as it does instead of running out the timeout (or
		// waiting forever when there is none). Finished stays open across
		// restarts, so restartOnFailure still gets its retries.
		//
		// A clean exit is not treated as a failure: a command can exit 0 after
		// starting a server in the background (`npm run dev &`), and where the
		// port owner can't be enumerated the connect-probe fallback still sees
		// that server open the port. So on exit code 0 we keep waiting as before.
		var finished <-chan struct{}
		if proc := pm.processByPID(pid); proc != nil {
			finished = proc.Finished
		}
	waitPorts:
		for {
			select {
			case <-portCh:
				break waitPorts // Ports are ready
			case <-finished:
				finished = nil // fires once; a nil channel never selects again
				select {
				case <-portCh:
					// The ports opened just before the process ended; that
					// still counts as ready, as it did before.
					break waitPorts
				default:
				}
				if pm.endedInFailure(pid) {
					return nil, pm.exitedBeforePortsError(pid, waitForPorts)
				}
			case <-ctx.Done():
				err := fmt.Errorf("process timed out waiting for ports after %d seconds", waitSeconds)
				if len(waitTimeout) > 0 && waitSeconds > 0 && (timeout <= 0 || waitSeconds < timeout) {
					// A capped caller wait leaves execution running. Return its
					// identity so the caller can continue monitoring the process.
					return pm.processByPID(pid), err
				}
				return nil, err
			}
		}
	}

	// Wait for completion if requested
	if waitForCompletion {
		select {
		case receivedPID := <-completionCh:
			_, exists := pm.GetProcessByIdentifier(receivedPID)
			if !exists {
				return nil, fmt.Errorf("process creation failed because process does not exist")
			}
			pid = receivedPID // Update pid to the received PID
			break
		case <-ctx.Done():
			// The wait deadline may precede the execution deadline (e.g. MCP).
			// Return process info so the caller can inspect the eventual outcome.
			processInfo, exists := pm.GetProcessByIdentifier(pid)
			if exists {
				return processInfo, fmt.Errorf("process timed out after %d seconds", waitSeconds)
			}
			return nil, fmt.Errorf("process timed out after %d seconds", waitSeconds)
		}
	}

	// Get the process info
	processInfo, exists := pm.GetProcessByIdentifier(pid)
	if !exists {
		return nil, fmt.Errorf("process creation failed because process does not exist")
	}
	// Callers read output from the log files: this record lives as long as the
	// sandbox, so anything attached to it would too.
	return processInfo, nil
}
