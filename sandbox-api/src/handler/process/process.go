package process

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/blaxel-ai/sandbox-api/src/handler/constants"
	"github.com/blaxel-ai/sandbox-api/src/lib/blaxel"
	"github.com/blaxel-ai/sandbox-api/src/lib/identity"
	"github.com/blaxel-ai/sandbox-api/src/lib/lifecycle"
	"github.com/blaxel-ai/sandbox-api/src/lib/oom"
	"github.com/google/uuid"
	"github.com/sirupsen/logrus"
)

// StreamEvent represents a streaming event sent to JSON log writers
type StreamEvent struct {
	Type string `json:"type"`
	Data string `json:"data,omitempty"`
}

// JSONStreamWriter is an interface for writers that want JSON-formatted events
type JSONStreamWriter interface {
	io.Writer
	WriteEvent(eventType string, data string) (int, error)
	IsJSONStreamWriter() bool
}

// writeToLogWriter sends data that begins a line, tagging it for text writers.
// Callers with a partial line must use writeChunkToLogWriter instead.
func writeToLogWriter(w io.Writer, eventType string, data []byte) {
	if jw, ok := w.(JSONStreamWriter); ok {
		// JSON writer - send structured event
		jw.WriteEvent(eventType, string(data))
	} else {
		// Regular writer - send prefixed text (stdout: or stderr:)
		prefixed := append([]byte(eventType+":"), data...)
		_, _ = w.Write(prefixed)
	}
	if f, ok := w.(interface{ Flush() }); ok {
		f.Flush()
	}
}

// writeChunkToLogWriter sends one read of process output. raw is the untagged
// bytes, which JSON writers carry with the stream in the event type; prefixed
// is the same bytes already tagged at their line starts, for text writers.
//
// A read is a fixed-size window, not a line, so the tag cannot be applied here:
// doing so put it in the middle of any line longer than the buffer.
func writeChunkToLogWriter(w io.Writer, eventType string, raw, prefixed []byte) {
	// IsJSONStreamWriter, not just the type assertion: a pendingWriter accepts
	// WriteEvent whatever its target is, and queueing raw bytes as an event
	// would have it re-tag them per chunk on release, undoing the work above.
	if jw, ok := w.(JSONStreamWriter); ok && jw.IsJSONStreamWriter() {
		jw.WriteEvent(eventType, string(raw))
	} else {
		_, _ = w.Write(prefixed)
	}
	if f, ok := w.(interface{ Flush() }); ok {
		f.Flush()
	}
}

// Define process status constants
const (
	StatusFailed    = constants.ProcessStatusFailed
	StatusKilled    = constants.ProcessStatusKilled
	StatusStopped   = constants.ProcessStatusStopped
	StatusRunning   = constants.ProcessStatusRunning
	StatusCompleted = constants.ProcessStatusCompleted
)

// ProcessManager manages the running processes
type ProcessManager struct {
	processes map[string]*ProcessInfo
	mu        sync.RWMutex

	// keys maps an idempotency key to the start it was first used for, and
	// startingNames counts the starts that reserved a name and are still
	// spawning. Both are protected by mu.
	keys          map[string]*keyEntry
	startingNames map[string]int

	// persist writes a record per process on every start and exit, so a
	// restarted sandbox-api gets its table back. Only the manager the API
	// serves sets it; tests opt in.
	persist  bool
	recordMu sync.Mutex

	// logShare is the per-file log cap the last sweep computed, plus one, so
	// zero means no sweep has run yet. Tailers read it instead of each stat-ing
	// every process' log files.
	logShare atomic.Int64
}

type ProcessLogs struct {
	Stdout string `json:"stdout" example:"stdout output" binding:"required"`
	Stderr string `json:"stderr" example:"stderr output" binding:"required"`
	// Concatenation of the returned stdout followed by the returned stderr. Output from the two streams is not interleaved.
	Logs string `json:"logs" example:"logs output" binding:"required"`
} // @name ProcessLogs

// ProcessInfo stores information about a running process
type ProcessInfo struct {
	PID         string                  `json:"pid"`
	Name        string                  `json:"name"`
	Command     string                  `json:"command"`
	ProcessPid  int                     `json:"-"` // Store the OS process PID for kill/stop operations
	StartedAt   time.Time               `json:"startedAt"`
	CompletedAt *time.Time              `json:"completedAt"`
	ExitCode    int                     `json:"exitCode"`
	Status      constants.ProcessStatus `json:"status"`
	Signal      string                  `json:"signal,omitempty"`     // Signal that ended the last run, e.g. SIGKILL
	ExitReason  ExitReason              `json:"exitReason,omitempty"` // Why the last run ended; empty while it runs

	timedOut          bool // Protected by ProcessManager.mu; the execution timeout signalled this run.
	timeoutHitRunning bool // Protected by ProcessManager.mu; it was running, not a zombie, when signalled.
	// The ended run's signal and reason, held back while a restart is pending
	// so the process does not look terminal. Protected by ProcessManager.mu.
	pendingSignal     string
	pendingExitReason ExitReason

	terminationRequested   constants.ProcessStatus // Protected by ProcessManager.mu.
	runExited              bool                    // Wait has returned; no live OS process may be signalled.
	skipExitWebhook        bool                    // Protected by ProcessManager.mu; an archive stops it to relaunch it elsewhere.
	idempotencyFingerprint string                  // Request the key was first used with; immutable
	recordID               string                  // Names its durable record; immutable
	createdAt              time.Time               // When the API first started it; StartedAt moves on restart. Immutable
	startTicks             uint64                  // Kernel start time of the current run; protected by ProcessManager.mu

	WorkingDir string `json:"workingDir"`

	EffectiveWorkingDir string `json:"-"` // Captured per run; WorkingDir remains the requested spawn configuration.

	Env              map[string]string `json:"-"` // Custom env vars provided at start, reused (re-merged with os.Environ()) on restart
	Logs             *string           `json:"logs"`
	Stdout           *string           `json:"stdout"`
	Stderr           *string           `json:"stderr"`
	RestartOnFailure bool              `json:"restartOnFailure"`
	MaxRestarts      int               `json:"maxRestarts"`
	RestartCount     int               `json:"restartCount"`
	KeepAlive        bool              `json:"keepAlive"`
	Stdin            bool              `json:"stdin"` // Whether the process was started with a writable stdin pipe
	IdempotencyKey   string            `json:"-"`     // Key the process was started with; immutable
	Timeout          int               `json:"-"`     // Internal: execution timeout in seconds; zero means unlimited
	Callback         ExitCallback      `json:"-"`     // Where and how this process's exit webhook is sent; zero means none
	LogFormat        string            `json:"-"`     // Combined log encoding; immutable
	LogFile          string            `json:"-"`     // Path to combined log file
	StdoutFile       string            `json:"-"`     // Path to stdout log file
	StderrFile       string            `json:"-"`     // Path to stderr log file
	Done             chan struct{}
	TailDone         chan struct{} // Closed when tailLogFiles finishes its final reads
	// Finished is closed once the process is over for good, with no restart to
	// come. Done is per-run: a restart closes it and installs a fresh one, so a
	// consumer waiting on Done sees "finished" every time the process merely
	// bounces. Anything user-facing that means "this process is over" waits on
	// Finished instead.
	Finished   chan struct{}
	finishOnce sync.Once
	stdout     *logBuffer
	stderr     *logBuffer
	logs       *logBuffer
	logWriters []io.Writer
	// Whether each stream is part-way through a line. A read is a fixed-size
	// window, not a line, so a long line spans several reads and must be tagged
	// only at its start. Phrased as "mid-line" so the zero value means "at a
	// line start", which is what a fresh process is.
	restoreFinalized chan struct{} // Closed after asynchronous restored-process final drain
	journalOwner     *os.File      // Exclusive journal ownership survives automatic restarts
	logReady         chan struct{}
	logReadyOnce     sync.Once
	logReadyErr      error
	logIncomplete    bool // Guarded by logLock; persisted failure to collect all output
	stdoutMidLine    bool
	stderrMidLine    bool
	// Reused across reads so tagging a chunk costs no allocation.
	prefixBuf       []byte
	logLock         sync.RWMutex
	stopTimeout     chan struct{} // Channel to signal timeout goroutine to stop
	stopTimeoutOnce sync.Once     // Protects stopTimeout channel from double-close
	stdin           stdinPipe     // Write end of stdin when Stdin is true; nil once closed or after a sandbox-api restart
}

// ProcessLogDir is the directory where process logs are stored
// Can be configured via SANDBOX_LOG_DIR environment variable
var ProcessLogDir = "/var/log/sandbox-api"

// disableProcessLogging controls whether process output is exported to
// structured telemetry logs. Set SANDBOX_DISABLE_PROCESS_LOGGING=true to
// suppress logrus output while keeping file-based logs and streaming.
var disableProcessLogging = false

func init() {
	if dir := os.Getenv("SANDBOX_LOG_DIR"); dir != "" {
		ProcessLogDir = dir
	}
	if v := os.Getenv("SANDBOX_DISABLE_PROCESS_LOGGING"); v == "true" || v == "1" {
		disableProcessLogging = true
	}
}

// restartsSuspended stops failed processes from being brought back. An archive
// holds it: a process restarted while the filesystem is read writes into the
// archive, and a process that failed just before the archive stopped the
// workload would otherwise come back on its own, after the export had already
// listed the processes it had to stop.
var restartsSuspended atomic.Bool

// restartGate serializes the suspension against the restarts themselves. The
// flag alone leaves a window: a restart that read it just before it was set
// spawns its process afterwards, and the export, which lists the processes as
// soon as SuspendRestarts returns, never sees that one - it comes up while the
// filesystem is being read and writes into an archive that will not carry what
// it wrote.
//
// A restart holds it while it decides and spawns, and the suspension takes it
// exclusively: SuspendRestarts therefore returns only once no restart is in
// flight, and every restart that starts after it observes the flag.
var restartGate sync.RWMutex

// SuspendRestarts stops failed processes from being restarted, and returns the
// function that allows restarts again. It waits for the restarts already
// spawning, so its caller can then list every process that is running.
func SuspendRestarts() func() {
	restartGate.Lock()
	defer restartGate.Unlock()
	restartsSuspended.Store(true)
	return func() { restartsSuspended.Store(false) }
}

// beginRestart claims the right to spawn a restart. It reports false when
// restarts are suspended, and holds the gate until endRestart when it is true,
// so the process is spawned before any suspension can conclude.
func beginRestart() bool {
	restartGate.RLock()
	if restartsSuspended.Load() {
		restartGate.RUnlock()
		return false
	}
	return true
}

func endRestart() {
	restartGate.RUnlock()
}

// RestartsSuspended reports whether failed processes are currently left down.
func RestartsSuspended() bool {
	return restartsSuspended.Load()
}

// leaveStopped finishes a process that was about to be restarted and is not,
// because restarts are suspended: the keep-alive it held is released and the
// callback fires, as for a process that ended for good. Its Done channel is
// already closed by the restart path, so it is not touched here.
func (pm *ProcessManager) leaveStopped(proc *ProcessInfo, callback func(*ProcessInfo)) {
	pm.mu.Lock()
	restoreExitDetailsLocked(proc)
	if proc.terminationRequested != "" {
		proc.Status = proc.terminationRequested
	} else {
		proc.Status = StatusFailed
	}
	pm.mu.Unlock()
	pm.finishProcess(proc, callback)
}

// shouldRestart reports whether a failed process is eligible for another
// restart attempt. A negative MaxRestarts means unlimited restarts.
// markFinished closes Finished exactly once, so every terminal path can call it.
func (p *ProcessInfo) markFinished() {
	p.finishOnce.Do(func() {
		p.releaseJournalOwnership()
		p.releaseOutput()
		close(p.Finished)
	})
}

// releaseOutput frees the in-memory output of a process that is over for good.
// Its output is still served from the log files; records are never removed, so
// keeping it grew sandbox-api with every command a long-lived sandbox ran.
func (p *ProcessInfo) releaseOutput() {
	p.logLock.Lock()
	defer p.logLock.Unlock()
	for _, b := range []*logBuffer{p.stdout, p.stderr, p.logs} {
		if b != nil {
			b.release()
		}
	}
	p.Logs, p.Stdout, p.Stderr = nil, nil, nil
	p.prefixBuf = nil
}

// reopenOutput lets a finished process that is restarted buffer output again.
func (p *ProcessInfo) reopenOutput() {
	p.logLock.Lock()
	defer p.logLock.Unlock()
	for _, b := range []*logBuffer{p.stdout, p.stderr, p.logs} {
		if b != nil {
			b.reopen()
		}
	}
}

func shouldRestart(p *ProcessInfo) bool {
	if restartsSuspended.Load() {
		return false
	}
	return p.terminationRequested == "" && p.Status == StatusFailed && p.RestartOnFailure &&
		(p.MaxRestarts < 0 || p.RestartCount < p.MaxRestarts)
}

// restartLimitLabel renders the max-restarts part of a log message,
// showing "unlimited" when MaxRestarts is negative.
func restartLimitLabel(maxRestarts int) string {
	if maxRestarts < 0 {
		return "unlimited"
	}
	return strconv.Itoa(maxRestarts)
}

// buildProcessEnv merges the current system environment with the caller's
// custom environment variables, letting custom vars override system ones.
// The system environment is read fresh from os.Environ() so only the custom
// vars need to be stored/persisted for a later restart.
func buildProcessEnv(custom map[string]string) []string {
	systemEnv := os.Environ()

	// Track which keys the custom env overrides.
	overrides := make(map[string]bool, len(custom))
	for k := range custom {
		overrides[k] = true
	}

	finalEnv := make([]string, 0, len(systemEnv)+len(custom))

	// Keep system vars that are not being overridden.
	for _, envVar := range systemEnv {
		if idx := strings.IndexByte(envVar, '='); idx > 0 {
			if !overrides[envVar[:idx]] {
				finalEnv = append(finalEnv, envVar)
			}
		}
	}

	// Custom vars take priority.
	for k, v := range custom {
		finalEnv = append(finalEnv, k+"="+v)
	}

	return finalEnv
}

// logFileName is the name a process's logs are written under. A process name is
// whoever named it - an API caller, or the process list an archive carried - so
// it is not a path component: one holding a separator, or "..", would open the
// log files as root outside the log directory, following any symlink standing
// where it lands.
func logFileName(name string) string {
	escaped := strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
			return r
		case r == '-', r == '_', r == '.':
			return r
		default:
			return '_'
		}
	}, name)
	// A name made only of dots names the log directory itself, or its parent.
	if strings.Trim(escaped, ".") == "" {
		return strings.Repeat("_", len(escaped))
	}
	return escaped
}

// getLogFilePaths returns the log file paths for a process (stdout, stderr, combined)
func getLogFilePaths(name string) (stdout, stderr, combined string) {
	name = logFileName(name)
	stdout = fmt.Sprintf("%s/%s.stdout.log", ProcessLogDir, name)
	stderr = fmt.Sprintf("%s/%s.stderr.log", ProcessLogDir, name)
	combined = fmt.Sprintf("%s/%s.log", ProcessLogDir, name)
	return
}

// ensureLogDir ensures the log directory exists
func ensureLogDir() error {
	return os.MkdirAll(ProcessLogDir, 0755)
}

// NewProcessManager creates a new process manager
func NewProcessManager() *ProcessManager {
	return &ProcessManager{
		processes:     make(map[string]*ProcessInfo),
		keys:          make(map[string]*keyEntry),
		startingNames: make(map[string]int),
	}
}

// Global process manager instance
var (
	processManager     *ProcessManager
	processManagerOnce sync.Once
)

// GetProcessManager returns the singleton process manager instance
func GetProcessManager() *ProcessManager {
	processManagerOnce.Do(func() {
		processManager = NewProcessManager()
		processManager.persist = true
		go processManager.sweepLogFiles()
	})
	return processManager
}

// logCapInterval is how often the log files of processes nobody is tailing are
// brought back inside the shared budget.
const logCapInterval = 5 * time.Second

func (pm *ProcessManager) sweepLogFiles() {
	ticker := time.NewTicker(logCapInterval)
	defer ticker.Stop()
	for range ticker.C {
		pm.CapLogFiles()
	}
}

func (pm *ProcessManager) StartProcess(command string, workingDir string, env map[string]string, restartOnFailure bool, maxRestarts int, keepAlive bool, timeout int, stdin bool, callback func(process *ProcessInfo)) (string, error) {
	name := GenerateRandomName(8)
	return pm.StartProcessWithName(command, workingDir, name, env, restartOnFailure, maxRestarts, keepAlive, timeout, stdin, callback)
}

func (pm *ProcessManager) StartProcessWithName(command string, workingDir string, name string, env map[string]string, restartOnFailure bool, maxRestarts int, keepAlive bool, timeout int, stdin bool, callback func(process *ProcessInfo)) (string, error) {
	return pm.StartProcessWithCallback(command, workingDir, name, env, restartOnFailure, maxRestarts, keepAlive, timeout, stdin, ExitCallback{}, callback)
}

// StartProcessWithCallback takes the callback before the process exists, so
// an exit cannot race the URL being set.
func (pm *ProcessManager) StartProcessWithCallback(command string, workingDir string, name string, env map[string]string, restartOnFailure bool, maxRestarts int, keepAlive bool, timeout int, stdin bool, cb ExitCallback, callback func(process *ProcessInfo)) (string, error) {
	return pm.StartProcessWithOptions(StartOptions{Callback: cb}, command, workingDir, name, env, restartOnFailure, maxRestarts, keepAlive, timeout, stdin, callback)
}

// StartProcessWithOptions starts a process. An empty name gets a random one.
// With an idempotency key already used for the same request, nothing is
// started: the earlier start's PID is returned and opts.Replayed set.
func (pm *ProcessManager) StartProcessWithOptions(opts StartOptions, command string, workingDir string, name string, env map[string]string, restartOnFailure bool, maxRestarts int, keepAlive bool, timeout int, stdin bool, callback func(process *ProcessInfo)) (pid string, err error) {
	if opts.Replayed != nil {
		*opts.Replayed = false
	}
	if err := ValidateIdempotencyKey(opts.IdempotencyKey); err != nil {
		return "", err
	}
	// The fingerprint takes the name as requested: a retry of a start that
	// left it to us must match, though the first one drew a random name.
	fingerprint := idempotencyFingerprint(command, workingDir, name)
	if name == "" {
		name = GenerateRandomName(8)
	}
	existing, reservation, err := pm.reserveStart(opts, name, fingerprint)
	if err != nil {
		return "", err
	}
	if existing != nil {
		if opts.Replayed != nil {
			*opts.Replayed = true
		}
		return existing.PID, nil
	}
	committed := false
	defer func() {
		if !committed {
			pm.abortStart(reservation)
		}
	}()

	cmd, releaseScript, err := shellCommand(command)
	if err != nil {
		return "", err
	}
	defer releaseScript()

	if workingDir != "" {
		// Created when missing, like `docker run -w`. A restart does not do
		// this: a directory gone by then was removed after the process started.
		if err := prepareWorkingDir(workingDir); err != nil {
			return "", noSpaceError(err)
		}
		cmd.Dir = workingDir
	}

	// Set up process group to ensure all child processes can be killed together
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Setpgid:    true,
		Credential: identity.Get().Credential(),
	}

	cmd.Env = identity.Get().DecorateEnv(buildProcessEnv(env))

	// Ensure log directory exists
	if err := ensureLogDir(); err != nil {
		if errors.Is(noSpaceError(err), ErrNoSpace) {
			return "", ErrNoSpace
		}
		return "", fmt.Errorf("failed to create log directory: %w", err)
	}
	if err := checkLogSpace(); err != nil {
		return "", err
	}

	// Set up in-memory buffers
	stdout := newLogBuffer()
	stderr := newLogBuffer()
	logs := newLogBuffer()

	// Create separate log files for stdout and stderr
	// Child processes write DIRECTLY to these files (no pipes)
	// This ensures processes survive sandbox-api restarts
	// Names can be reused while an earlier process is still alive. Allocate
	// paths per instance so spawning a namesake never truncates its output or
	// contends on its journal lock. Restarts and restore reuse these saved paths.
	instanceID, err := uuid.NewRandom()
	if err != nil {
		return "", fmt.Errorf("failed to allocate process log identity: %w", err)
	}
	stdoutPath, stderrPath, combinedPath := getLogFilePaths(name + "-" + instanceID.String())

	logFiles, err := openProcessLogFiles(stdoutPath, stderrPath, combinedPath)
	if err != nil {
		return "", noSpaceError(err)
	}
	started := false
	defer func() { cleanupProcessLogFiles(logFiles, !started) }()
	stdoutFile, stderrFile := logFiles[0], logFiles[1]
	_ = logFiles[2].Close()

	process := &ProcessInfo{
		Name:             name,
		Command:          command,
		StartedAt:        time.Now(),
		CompletedAt:      nil,
		Status:           StatusRunning,
		WorkingDir:       workingDir,
		Env:              env,
		RestartOnFailure: restartOnFailure,
		MaxRestarts:      maxRestarts,
		RestartCount:     0,
		KeepAlive:        keepAlive,
		Stdin:            stdin,
		Timeout:          timeout,
		Callback:         opts.Callback,
		IdempotencyKey:   opts.IdempotencyKey,
		LogFile:          combinedPath,
		LogFormat:        structuredLogFormat,
		StdoutFile:       stdoutPath,
		StderrFile:       stderrPath,
		Done:             make(chan struct{}),
		Finished:         make(chan struct{}),
		TailDone:         make(chan struct{}),
		stdout:           stdout,
		stderr:           stderr,
		logs:             logs,
		logWriters:       make([]io.Writer, 0),
		stopTimeout:      make(chan struct{}),
	}

	// Redirect stdout/stderr directly to files
	// This is crucial - child writes to files, not pipes
	// So child survives sandbox-api restart without blocking
	cmd.Stdout = stdoutFile
	cmd.Stderr = stderrFile

	cleanupStdin, err := attachStdin(cmd, process)
	if err != nil {
		return "", err
	}

	defer cleanupStdin()
	attachDevNull(cmd)

	// Capture inherited cwd once per run without setting cmd.Dir: an unprivileged
	// child may inherit a directory it cannot chdir into.
	process.EffectiveWorkingDir = effectiveWorkingDir(workingDir)
	process.recordID = instanceID.String()
	process.createdAt = process.StartedAt
	if opts.IdempotencyKey != "" {
		process.idempotencyFingerprint = fingerprint
		// Durable before the spawn: a sandbox-api that dies between the spawn
		// and the record below must not let a retry run the command again. A
		// key that cannot be saved promises nothing, so nothing is spawned.
		pendingFile, err := pm.writePending(instanceID.String(), pendingRecord{
			IdempotencyKey:         opts.IdempotencyKey,
			IdempotencyFingerprint: fingerprint,
			Name:                   name,
			ReservedAt:             time.Now(),
		})
		if err != nil {
			return "", fmt.Errorf("%w: %v", ErrIdempotencyNotDurable, err)
		}
		reservation.pendingFile = pendingFile
	}
	// Start the process
	if err := lifecycle.StartChild(cmd); err != nil {
		return "", err
	}

	started = true
	process.PID = fmt.Sprintf("%d", cmd.Process.Pid)
	process.ProcessPid = cmd.Process.Pid
	process.startTicks = processStartTicks(process.ProcessPid)

	oom.PreferAsVictim(process.ProcessPid)

	// Close the write handles in parent - child has its own FDs
	stdoutFile.Close()
	stderrFile.Close()

	// If keepAlive is enabled, disable scale-to-zero and log the event
	if keepAlive {
		keepAliveLog := logrus.WithFields(logrus.Fields{
			"process_pid":  process.PID,
			"process_name": name,
			"command":      command,
		})
		if err := blaxel.ScaleDisable(); err != nil {
			keepAliveLog.WithError(err).Warn("[KeepAlive] Failed to disable scale-to-zero")
		}
		if timeout > 0 {
			keepAliveLog.WithField("timeout", timeout).Info("[KeepAlive] Started process with timeout")
		} else {
			keepAliveLog.Info("[KeepAlive] Started process with infinite timeout")
		}
	}

	// Store process in memory. The key and name reservations are released in
	// the same section, so no lookup sees neither the reservation nor the process.
	pm.mu.Lock()
	if old := pm.processes[process.PID]; old != nil {
		if old.Status == StatusRunning {
			// A process restarted on failure keeps its first PID as its
			// identifier while running under another, so the OS may hand
			// that PID to this one. The running process keeps it.
			process.PID = pm.aliasIdentifierLocked(process.ProcessPid)
		} else {
			// The OS reused the PID of a finished process, which this one
			// replaces in the table: its key must not resolve to this one.
			pm.evictKeyLocked(old)
		}
	}
	pm.processes[process.PID] = process
	pm.commitStartLocked(reservation, process)
	pm.mu.Unlock()
	committed = true
	// The reservation stays until the record that replaces it is written:
	// without either, a restarted sandbox-api would run the key again.
	if err := pm.persistProcess(process); err == nil && reservation != nil {
		removePending(reservation.pendingFile)
	}

	// Start file tailer for real-time log streaming
	go pm.tailLogFiles(process)
	pm.startExecutionTimeout(process)

	go pm.waitForRun(process, cmd, callback)

	return process.PID, nil
}

// tailLogFiles tails the stdout and stderr log files for real-time streaming
func (pm *ProcessManager) tailLogFiles(proc *ProcessInfo) {
	defer close(proc.TailDone)
	defer proc.finishLogReady(errors.New("process log collector is unavailable"))
	// Open files for reading
	stdoutFile, err := openPrivateProcessLog(proc.StdoutFile, os.O_RDONLY)
	if err != nil {
		return
	}
	defer stdoutFile.Close()

	stderrFile, err := openPrivateProcessLog(proc.StderrFile, os.O_RDONLY)
	if err != nil {
		return
	}
	defer stderrFile.Close()

	var combinedFile *os.File
	if proc.SupportsStructuredLogs() {
		proc.logLock.RLock()
		combinedFile = proc.journalOwner
		proc.logLock.RUnlock()
		if combinedFile == nil {
			combinedFile, err = openPrivateProcessLog(proc.LogFile, os.O_CREATE|os.O_RDWR|os.O_APPEND)
			if err != nil {
				return
			}
			if !acquireLogOwnership(combinedFile, proc.Done) {
				combinedFile.Close()
				return
			}
			proc.logLock.Lock()
			proc.journalOwner = combinedFile
			proc.logLock.Unlock()
		}
		proc.logLock.Lock()
		if err := repairJournalTail(combinedFile); err != nil {
			proc.logIncomplete = true
			proc.logLock.Unlock()
			return
		}
		if !restoreStructuredPosition(proc) {
			proc.logLock.Unlock()
			return
		}
		_, _ = stdoutFile.Seek(int64(proc.stdout.Len()), io.SeekStart)
		_, _ = stderrFile.Seek(int64(proc.stderr.Len()), io.SeekStart)
		proc.logLock.Unlock()
	} else if proc.LogFile != "" {
		combinedFile, err = openPrivateProcessLog(proc.LogFile, os.O_CREATE|os.O_WRONLY|os.O_APPEND)
		if err == nil {
			defer combinedFile.Close()
		} else {
			combinedFile = nil
		}
	}
	proc.finishLogReady(nil)

	stdoutBuf := make([]byte, 4096)
	stderrBuf := make([]byte, 4096)

	// The workload writes to its log files itself, so the tailer is what keeps
	// them from filling the guest's tmpfs.
	capCheck := time.NewTicker(5 * time.Second)
	defer capCheck.Stop()
	poll := time.NewTimer(0)
	<-poll.C
	defer poll.Stop()
	capFiles := func() {
		// Every process' log files share one budget, so what this one may keep
		// depends on how much output the others are keeping.
		share := pm.currentLogShare()
		capLogFile(proc.StdoutFile, share)
		capLogFile(proc.StderrFile, share)
		capLogFile(proc.LogFile, share)
	}

	for {
		select {
		case <-capCheck.C:
			capFiles()
		case <-proc.Done:
			// Drain all remaining data from both files before returning.
			// Loop until both files return 0 bytes to handle data larger than the buffer.
			for {
				n1 := pm.drainStream(stdoutFile, stdoutBuf, proc, "stdout", combinedFile)
				n2 := pm.drainStream(stderrFile, stderrBuf, proc, "stderr", combinedFile)
				if n1 == 0 && n2 == 0 {
					break
				}
			}
			capFiles()
			return
		default:
			pm.drainStream(stdoutFile, stdoutBuf, proc, "stdout", combinedFile)
			pm.drainStream(stderrFile, stderrBuf, proc, "stderr", combinedFile)
			// Wake on exit: a fixed sleep held every waitForCompletion response
			// up to 50ms after a short command had already finished.
			poll.Reset(50 * time.Millisecond)
			select {
			case <-proc.Done:
			case <-poll.C:
			}
		}
	}
}

// maxDrainReads caps how many buffers drainStream takes from one stream in a
// turn: 16 x 4 KiB. A line longer than that is not line-oriented output, and
// the other stream must not starve behind it.
const maxDrainReads = 16

// drainStream reads one stream until it sits at a line boundary, has no more
// data ready, or has used its turn. The two streams are read in turns, one
// buffer at a time, so without this a stderr line landed inside any stdout
// line longer than the buffer: the text stream carried
// "stdout:<4KB>stderr:...\n<rest>" and no line-oriented consumer could parse
// either half. A child that itself pauses mid-line to write stderr can still
// interleave; that is its own doing. Returns the number of bytes read.
func (pm *ProcessManager) drainStream(file *os.File, buf []byte, proc *ProcessInfo, streamType string, combinedFile *os.File) int {
	total := 0
	for reads := 0; reads < maxDrainReads; reads++ {
		n := pm.readAndBroadcast(file, buf, proc, streamType, combinedFile)
		total += n
		if n == 0 || !proc.midLine(streamType) {
			break
		}
	}
	return total
}

// midLine reports whether the stream's last read ended part-way through a line.
func (p *ProcessInfo) midLine(streamType string) bool {
	p.logLock.RLock()
	defer p.logLock.RUnlock()
	if streamType == "stderr" {
		return p.stderrMidLine
	}
	return p.stdoutMidLine
}

// readAndBroadcast reads from a file and broadcasts to log writers.
// Returns the number of bytes read.
func (pm *ProcessManager) readAndBroadcast(file *os.File, buf []byte, proc *ProcessInfo, streamType string, combinedFile *os.File) int {
	n, err := file.Read(buf)
	if n > 0 {
		data := buf[:n]
		proc.logLock.Lock()
		if streamType == "stdout" {
			proc.stdout.Write(data)
		} else {
			proc.stderr.Write(data)
		}
		proc.logs.Write(data)

		// Write the combined log file and the telemetry entries in a single pass
		// over the bytes just read. This runs on every chunk of every process'
		// output, so it stays on []byte: converting the chunk to a string and
		// splitting it into a slice of lines used to copy it twice per chunk, and
		// a workload that writes fast enough grew the heap doing so until the
		// kernel OOM-killed the API for it.
		var logEntry *logrus.Entry
		if !disableProcessLogging {
			logEntry = logrus.WithFields(logrus.Fields{
				"source":       "process",
				"process-name": proc.Name,
				"process-pid":  proc.PID,
				"stream":       streamType,
			})
		}
		// Tag only real line starts. Tagging the chunk instead put the tag in
		// the middle of any line longer than the read buffer, which corrupted
		// it for every consumer: a >4KB JSON line came out with "stdout:"
		// spliced in at byte 4096 and no longer parsed. atLineStart carries
		// that across reads so a continuation resumes untagged.
		atLineStart := !proc.stdoutMidLine
		if streamType == "stderr" {
			atLineStart = !proc.stderrMidLine
		}
		recordLineStart := atLineStart
		prefix := []byte(streamType + ":")
		proc.prefixBuf = proc.prefixBuf[:0]
		for rest := data; len(rest) > 0; {
			line := rest
			if end := bytes.IndexByte(rest, '\n'); end >= 0 {
				line, rest = rest[:end+1], rest[end+1:]
			} else {
				rest = nil
			}

			if atLineStart {
				proc.prefixBuf = append(proc.prefixBuf, prefix...)
			}
			proc.prefixBuf = append(proc.prefixBuf, line...)
			atLineStart = line[len(line)-1] == '\n'

			// Structured attributes let the telemetry collector tell process
			// logs from access logs.
			if logEntry != nil {
				logProcessLine(logEntry, streamType, line)
			}
		}
		if streamType == "stderr" {
			proc.stderrMidLine = !atLineStart
		} else {
			proc.stdoutMidLine = !atLineStart
		}

		// Preserves the interleaved order of the two streams.
		if proc.SupportsStructuredLogs() {
			proc.persistLogRecord(combinedFile, streamType, data, recordLineStart)
		} else if combinedFile != nil {
			_, _ = combinedFile.Write(proc.prefixBuf)
		}
		// Send to log writers for streaming
		for _, w := range proc.logWriters {
			writeChunkToLogWriter(w, streamType, data, proc.prefixBuf)
		}
		proc.logLock.Unlock()
	}
	if err != nil && err != io.EOF {
		// Real error, but we'll keep trying
	}
	return n
}

// maxLoggedLineBytes caps what one line of a process' output contributes to
// telemetry. Output with no newlines in it is one line however long it is, and
// logging it whole would mean holding the whole of it - as a string, then again
// JSON-encoded - in the API's heap.
const maxLoggedLineBytes = 8 * 1024

// logProcessLine exports one line of a process' output for telemetry.
func logProcessLine(entry *logrus.Entry, streamType string, line []byte) {
	line = bytes.TrimSuffix(line, []byte("\n"))
	if len(line) == 0 {
		return
	}
	if len(line) > maxLoggedLineBytes {
		line = line[:maxLoggedLineBytes]
	}
	level := logrus.InfoLevel
	if streamType == "stderr" {
		level = logrus.ErrorLevel
	}
	if msg, fields, lineLevel, ok := unwrapStructuredLine(line); ok {
		if lineLevel != nil {
			level = *lineLevel
		}
		entry.WithFields(fields).Log(level, msg)
		return
	}
	entry.Log(level, string(line))
}

// processEntryKeys are set by the capture itself and must not be overridden by
// whatever the process printed.
var processEntryKeys = map[string]bool{
	"source": true, "process-name": true, "process-pid": true, "stream": true,
}

// unwrapStructuredLine recognizes a line that is itself a structured log
// record (a JSON object with a string "message" or "msg") and lifts its
// fields onto the telemetry entry instead of nesting the whole record as text.
// The level is nil unless "severity" or "level" names a known level;
// trace_id, span_id, labels and any other keys are kept as fields so the
// entry stays correlated to the trace the process was running under.
func unwrapStructuredLine(line []byte) (string, logrus.Fields, *logrus.Level, bool) {
	if len(line) == 0 || line[0] != '{' {
		return "", nil, nil, false
	}
	var record map[string]any
	if err := json.Unmarshal(line, &record); err != nil {
		return "", nil, nil, false
	}
	msg, ok := structuredString(record, "message", "msg")
	if !ok {
		return "", nil, nil, false
	}
	var level *logrus.Level
	if sev, ok := structuredString(record, "severity", "level"); ok {
		level = severityLevel(sev)
	}
	fields := make(logrus.Fields, len(record))
	for key, value := range record {
		switch key {
		case "message", "msg", "severity", "level":
			continue
		}
		if processEntryKeys[key] {
			continue
		}
		fields[key] = value
	}
	return msg, fields, level, true
}

func structuredString(record map[string]any, keys ...string) (string, bool) {
	for _, key := range keys {
		if s, ok := record[key].(string); ok {
			return s, true
		}
	}
	return "", false
}

// severityLevel maps the severity vocabularies seen in process output (OTLP,
// GCP, logrus, slog) onto logrus levels. Fatal and panic collapse to error:
// the entry is Log()ged, and those levels would exit or panic sandbox-api.
// Nil means unknown, keeping the stream's default.
func severityLevel(severity string) *logrus.Level {
	s := strings.ToLower(strings.TrimSpace(severity))
	var level logrus.Level
	switch {
	case strings.HasPrefix(s, "err"), strings.HasPrefix(s, "fatal"),
		strings.HasPrefix(s, "crit"), strings.HasPrefix(s, "panic"),
		strings.HasPrefix(s, "alert"), strings.HasPrefix(s, "emerg"):
		level = logrus.ErrorLevel
	case strings.HasPrefix(s, "warn"):
		level = logrus.WarnLevel
	case strings.HasPrefix(s, "debug"), strings.HasPrefix(s, "trace"):
		level = logrus.DebugLevel
	case strings.HasPrefix(s, "info"), strings.HasPrefix(s, "notice"):
		level = logrus.InfoLevel
	default:
		return nil
	}
	return &level
}

// restartProcess restarts a failed process with the same configuration
func (pm *ProcessManager) restartProcess(oldProcess *ProcessInfo, callback func(process *ProcessInfo)) (string, error) {
	// Restoration may still be draining the previous run. Its finalizer owns
	// that run's channels and journal until it publishes completion.
	if oldProcess.restoreFinalized != nil {
		<-oldProcess.restoreFinalized
	}

	command := oldProcess.Command
	workingDir := oldProcess.WorkingDir

	// Swap in the new run's channels before anything that can fail. The caller
	// closed the previous Done before calling us, and closes Done again if we
	// return an error; leaving the old channel in place until after the
	// working-dir and log-file checks made that second close panic on an
	// already-closed channel.
	pm.mu.Lock()
	select {
	case <-oldProcess.Finished:
		oldProcess.Finished = make(chan struct{})
		oldProcess.finishOnce = sync.Once{}
		oldProcess.reopenOutput()
	default:
	}
	oldProcess.Done = make(chan struct{})
	oldProcess.TailDone = make(chan struct{})
	pm.mu.Unlock()
	started := false
	defer func() {
		if !started {
			close(oldProcess.TailDone)
		}
	}()

	cmd, releaseScript, err := shellCommand(command)
	if err != nil {
		return "", err
	}
	defer releaseScript()

	if workingDir != "" {
		// Check if the working directory exists
		if _, err := os.Stat(workingDir); os.IsNotExist(err) {
			return "", fmt.Errorf("could not execute command '%s' because folder '%s' does not exist", command, workingDir)
		} else if err != nil {
			return "", fmt.Errorf("could not access working directory '%s': %w", workingDir, err)
		}
		cmd.Dir = workingDir
	}

	// Set up process group to ensure all child processes can be killed together
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Setpgid:    true,
		Credential: identity.Get().Credential(),
	}

	// Re-merge the custom env vars provided at the original start with the
	// current system environment. Using os.Environ() alone here would drop any
	// custom env vars the caller passed when first starting the process.
	cmd.Env = identity.Get().DecorateEnv(buildProcessEnv(oldProcess.Env))

	// Open log files for appending - child writes directly to files
	stdoutFile, err := openPrivateProcessLog(oldProcess.StdoutFile, os.O_APPEND|os.O_CREATE|os.O_WRONLY)
	if err != nil {
		return "", fmt.Errorf("failed to open stdout log file: %w", err)
	}

	stderrFile, err := openPrivateProcessLog(oldProcess.StderrFile, os.O_APPEND|os.O_CREATE|os.O_WRONLY)
	if err != nil {
		stdoutFile.Close()
		return "", fmt.Errorf("failed to open stderr log file: %w", err)
	}

	// Redirect stdout/stderr directly to files (no pipes)
	cmd.Stdout = stdoutFile
	cmd.Stderr = stderrFile

	// Fresh run, fresh line state: a run that died mid-line must not leave the
	// next one's first line untagged. The Done/TailDone swap happens earlier,
	// before anything that can fail.
	oldProcess.logLock.Lock()
	oldProcess.stdoutMidLine = false
	oldProcess.stderrMidLine = false
	oldProcess.logLock.Unlock()

	cleanupStdin, err := attachStdin(cmd, oldProcess)
	if err != nil {
		stdoutFile.Close()
		stderrFile.Close()
		return "", err
	}

	defer cleanupStdin()
	attachDevNull(cmd)

	effectiveDir := effectiveWorkingDir(workingDir)

	// Serialize the actual spawn with explicit stop/kill requests. Setup above
	// does not hold the manager lock or allow a stop to miss the new OS PID.
	pm.mu.Lock()
	if oldProcess.terminationRequested != "" {
		pm.mu.Unlock()
		stdoutFile.Close()
		stderrFile.Close()
		return "", fmt.Errorf("restart canceled by explicit termination")
	}
	if err := lifecycle.StartChild(cmd); err != nil {
		pm.mu.Unlock()
		stdoutFile.Close()
		stderrFile.Close()
		return "", err
	}
	started = true
	oldProcess.ProcessPid = cmd.Process.Pid
	oldProcess.startTicks = processStartTicks(cmd.Process.Pid)

	oldProcess.EffectiveWorkingDir = effectiveDir
	oldProcess.runExited = false
	oldProcess.RestartCount++
	oldProcess.Status = StatusRunning
	oldProcess.StartedAt = time.Now()
	oldProcess.CompletedAt = nil
	oldProcess.ExitCode = 0
	oldProcess.Signal = ""
	oldProcess.ExitReason = ""
	oldProcess.timedOut = false
	oldProcess.timeoutHitRunning = false
	oldProcess.pendingSignal = ""
	oldProcess.pendingExitReason = ""
	oldProcess.stopTimeout = make(chan struct{})
	oldProcess.stopTimeoutOnce = sync.Once{}
	pm.mu.Unlock()
	oom.PreferAsVictim(cmd.Process.Pid)
	stdoutFile.Close()
	stderrFile.Close()

	// Start file tailer for real-time log streaming
	go pm.tailLogFiles(oldProcess)
	pm.startExecutionTimeout(oldProcess)

	go pm.waitForRun(oldProcess, cmd, callback)
	// The new OS PID: a sandbox-api restart adopts the process by it.
	pm.persistProcess(oldProcess)

	return oldProcess.PID, nil
}

// GetProcessByIdentifier returns a process by either PID or name
func (pm *ProcessManager) GetProcessByIdentifier(identifier string) (*ProcessInfo, bool) {
	pm.mu.RLock()
	defer pm.mu.RUnlock()

	// Try to convert identifier to int (PID)
	if _, err := strconv.Atoi(identifier); err == nil {
		// If conversion successful, try to get process by PID
		process, exists := pm.processes[identifier]
		if !exists {
			return nil, false
		}

		// Acquire logLock to safely read logs (they're written under this lock)
		process.logLock.Lock()
		if process.logs != nil && process.logs.Len() > 0 {
			logs := process.logs.String()
			process.Logs = &logs
		}
		if process.stdout != nil {
			stdout := process.stdout.String()
			process.Stdout = &stdout
		}
		if process.stderr != nil {
			stderr := process.stderr.String()
			process.Stderr = &stderr
		}
		process.logLock.Unlock()
		return process, true
	}
	// Search by name - find the most recent process with this name
	var latestProcess *ProcessInfo
	for _, process := range pm.processes {
		if process.Name == identifier {
			if latestProcess == nil || process.StartedAt.After(latestProcess.StartedAt) {
				latestProcess = process
			}
		}
	}

	if latestProcess != nil {
		// Acquire logLock to safely read logs (they're written under this lock)
		latestProcess.logLock.Lock()
		if latestProcess.logs != nil {
			logs := latestProcess.logs.String()
			latestProcess.Logs = &logs
		}
		if latestProcess.stdout != nil {
			stdout := latestProcess.stdout.String()
			latestProcess.Stdout = &stdout
		}
		if latestProcess.stderr != nil {
			stderr := latestProcess.stderr.String()
			latestProcess.Stderr = &stderr
		}
		latestProcess.logLock.Unlock()
		return latestProcess, true
	}

	return nil, false
}

// ListProcesses returns information about all processes
func (pm *ProcessManager) ListProcesses() []*ProcessInfo {
	pm.mu.RLock()
	defer pm.mu.RUnlock()

	processes := make([]*ProcessInfo, 0, len(pm.processes))
	for _, process := range pm.processes {
		processes = append(processes, process)
	}
	return processes
}

// CapLogFiles keeps every process' log files inside the shared budget and
// returns the per-file share it applied. A process' own tailer stops capping
// when the process exits, but its output stays on the tmpfs and still costs the
// guest memory, so something has to keep looking at the ones nobody is tailing
// any more.
func (pm *ProcessManager) CapLogFiles() int64 {
	processes := pm.ListProcesses()
	paths := make([]string, 0, len(processes)*3)
	sizes := make([]int64, 0, len(processes)*3)
	for _, proc := range processes {
		for _, path := range []string{proc.StdoutFile, proc.StderrFile, proc.LogFile} {
			if path == "" {
				continue
			}
			info, err := os.Stat(path)
			if err != nil {
				continue
			}
			paths = append(paths, path)
			sizes = append(sizes, residentBytes(info))
		}
	}

	share := fileShare(sizes)
	pm.logShare.Store(share + 1)
	if share == 0 {
		return 0
	}
	for i, path := range paths {
		if sizes[i] > share {
			capLogFile(path, share)
		}
	}
	return share
}

// currentLogShare is the per-file share the last sweep computed, or a fresh one
// when no sweep has run yet.
func (pm *ProcessManager) currentLogShare() int64 {
	if share := pm.logShare.Load(); share > 0 {
		return share - 1
	}
	return pm.CapLogFiles()
}

// StopProcess requests graceful termination. Status stays running until exit is observed.
func (pm *ProcessManager) StopProcess(identifier string) error {
	return pm.signalProcess(identifier, syscall.SIGTERM, StatusStopped)
}

// KillProcess requests forceful termination. Status stays running until exit is observed.
func (pm *ProcessManager) KillProcess(identifier string) error {
	return pm.signalProcess(identifier, syscall.SIGKILL, StatusKilled)
}

// GetProcessOutput returns the stdout and stderr output of a process, read from
// its log files, up to what one response inlines. Use StreamProcessOutput for
// the whole of a log file that is larger than that.
func (pm *ProcessManager) GetProcessOutput(identifier string) (ProcessLogs, error) {
	return pm.getProcessOutput(identifier, maxLogsResponse())
}

// GetProcessOutputTail is GetProcessOutput limited to the last max bytes of each
// stream. Listing every process inlines all of their output in one response, so
// that path reads a tail rather than whole log files.
func (pm *ProcessManager) GetProcessOutputTail(identifier string, max int64) (ProcessLogs, error) {
	return pm.getProcessOutput(identifier, max)
}

func (pm *ProcessManager) getProcessOutput(identifier string, max int64) (ProcessLogs, error) {
	process, exists := pm.GetProcessByIdentifier(identifier)
	if !exists {
		return ProcessLogs{}, fmt.Errorf("process with PID %s not found", identifier)
	}

	// The log files hold the whole output; the in-memory buffers are the
	// fallback for when a file is gone or unreadable.
	stdout, ok := readLogTail(process.StdoutFile, max)
	if !ok {
		process.logLock.RLock()
		stdout = process.stdout.String()
		process.logLock.RUnlock()
	}

	stderr, ok := readLogTail(process.StderrFile, max)
	if !ok {
		process.logLock.RLock()
		stderr = process.stderr.String()
		process.logLock.RUnlock()
	}

	return ProcessLogs{
		Stdout: stdout,
		Stderr: stderr,
		Logs:   stdout + stderr,
	}, nil
}

// endsWithNewline reports whether the first size bytes of path end a line.
// A backlog cut mid-line must not be given a terminator of its own.
func endsWithNewline(path string, size int64) bool {
	if size <= 0 {
		return true
	}
	file, err := os.Open(path)
	if err != nil {
		return true
	}
	defer file.Close()
	var last [1]byte
	if _, err := file.ReadAt(last[:], size-1); err != nil {
		return true
	}
	return last[0] == '\n'
}

func (pm *ProcessManager) StreamProcessOutput(identifier string, w io.Writer) error {
	process, exists := pm.GetProcessByIdentifier(identifier)
	if !exists {
		return fmt.Errorf("process with Identifier %s not found", identifier)
	}

	return pm.StreamProcessOutputForProcess(process, w)
}

// StreamProcessOutputForProcess attaches to the captured process even if its name is reused.
func (pm *ProcessManager) StreamProcessOutputForProcess(process *ProcessInfo, w io.Writer) error {
	if requiresStructuredLogs(w) && !process.SupportsStructuredLogs() {
		return ErrLegacyLogFormat
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if cw, ok := w.(interface{ LogStreamContext() context.Context }); ok {
		ctx = cw.LogStreamContext()
	}
	if err := process.WaitForLogCollector(ctx); err != nil {
		return err
	}

	// Attach the writer before the backlog is replayed: it queues what the
	// process writes meanwhile, so that output is neither lost nor sent out of
	// order. The combined log file is written under the same lock, so its size
	// here is exactly where the queue starts - the backlog is replayed up to it
	// and no line is sent twice.
	pending := newPendingWriter(w)
	process.logLock.Lock()
	incomplete := process.logIncomplete
	backlogEnd := int64(-1)
	if info, err := os.Stat(process.LogFile); err == nil {
		backlogEnd = info.Size()
	} else if process.SupportsStructuredLogs() {
		process.logLock.Unlock()
		return errors.New("process log journal is unavailable")
	}
	process.logWriters = append(process.logWriters, pending)
	process.logLock.Unlock()

	if incomplete {
		writeStreamGap(w)
	}

	// Write current content first - read from combined log file which has prefixed, ordered content
	// The combined log file is written by tailLogFiles with "stdout:" and "stderr:" prefixes
	if process.SupportsStructuredLogs() && backlogEnd > 0 {
		if err := replayStructuredLogs(process, w, backlogEnd); err != nil {
			_ = pm.RemoveLogWriterForProcess(process, w)
			return err
		}
	} else if process.LogFile != "" && backlogEnd > 0 {
		// Parse prefixed lines and send as proper events, a line at a time so a
		// long-running process' backlog is not held in memory all at once.
		// This ensures JSONStreamWriter receives structured stdout/stderr events
		if file, truncated, err := openLogTail(process.LogFile, maxLogFile()); err == nil {
			if truncated {
				writeToLogWriter(w, "stdout", []byte(truncationMarker))
			}
			// backlogEnd is wherever the file happened to be when this writer
			// attached, which can be mid-line. Ending that fragment with a
			// newline would split one line in two, and the queued live output
			// carrying its remainder would look like a second line.
			backlogEndsMidLine := !endsWithNewline(process.LogFile, backlogEnd)
			scanner := bufio.NewScanner(backlogReader(file, backlogEnd))
			scanner.Buffer(make([]byte, 0, 64*1024), maxLogLineBytes)
			pendingLine := ""
			havePending := false
			emit := func(line string, last bool) {
				terminator := "\n"
				if last && backlogEndsMidLine {
					terminator = ""
				}
				if strings.HasPrefix(line, "stdout:") {
					writeToLogWriter(w, "stdout", []byte(strings.TrimPrefix(line, "stdout:")+terminator))
				} else if strings.HasPrefix(line, "stderr:") {
					writeToLogWriter(w, "stderr", []byte(strings.TrimPrefix(line, "stderr:")+terminator))
				} else if line != "" {
					// Fallback for unprefixed lines (shouldn't happen, but handle gracefully)
					writeToLogWriter(w, "stdout", []byte(line+terminator))
				}
			}
			for scanner.Scan() {
				if havePending {
					emit(pendingLine, false)
				}
				pendingLine = strings.TrimLeft(scanner.Text(), "\x00")
				havePending = true
			}
			if havePending {
				emit(pendingLine, true)
			}
			file.Close()
		}
	}

	pending.release()

	// Keep the connection warm for as long as this writer is attached.
	//
	// Tied to Finished rather than to a "status is running" check: during a
	// restart the status is briefly Failed, and stopping on that left the
	// stream with no traffic for the rest of its life. Idle connections are
	// reaped upstream after five minutes, so a quiet process would then lose
	// its stream for no reason. A failing write means the client is gone.
	go func() {
		ticker := time.NewTicker(30 * time.Second)
		defer ticker.Stop()

		for {
			select {
			case <-process.Finished:
				return
			case <-ticker.C:
				if !pm.hasLogWriter(process, w) {
					return
				}
				err := writeLogKeepalive(w)
				if err != nil {
					return
				}
				if f, ok := w.(interface{ Flush() }); ok {
					f.Flush()
				}
			}
		}
	}()

	return nil
}

// RemoveLogWriter removes a writer from a process's log writers list
func (pm *ProcessManager) RemoveLogWriter(identifier string, w io.Writer) error {
	process, exists := pm.GetProcessByIdentifier(identifier)
	if !exists {
		return fmt.Errorf("process with Identifier %s not found", identifier)
	}

	return pm.RemoveLogWriterForProcess(process, w)
}

func (pm *ProcessManager) RemoveLogWriterForProcess(process *ProcessInfo, w io.Writer) error {
	process.logLock.Lock()
	defer process.logLock.Unlock()

	for i, writer := range process.logWriters {
		if unwrapWriter(writer) == w {
			// Remove this writer
			process.logWriters = append(process.logWriters[:i], process.logWriters[i+1:]...)
			return nil
		}
	}
	// Writer not found is not an error, just a no-op
	return nil
}

func GenerateRandomName(length int) string {
	const charset = "abcdefghijklmnopqrstuvwxyz0123456789"
	randomName := strings.Builder{}
	randomName.WriteString("proc-")

	// Generate random string
	for i := 0; i < length; i++ {
		randomIndex := rand.Intn(len(charset))
		randomName.WriteByte(charset[randomIndex])
	}

	return randomName.String()
}

// effectiveWorkingDir resolves response metadata without changing spawn configuration.
func effectiveWorkingDir(requested string) string {
	if requested != "" {
		return requested
	}
	dir, _ := os.Getwd()
	return dir
}

func (pm *ProcessManager) hasLogWriter(p *ProcessInfo, w io.Writer) bool {
	p.logLock.RLock()
	defer p.logLock.RUnlock()
	for _, candidate := range p.logWriters {
		if unwrapWriter(candidate) == w {
			return true
		}
	}
	return false
}

func writeLogKeepalive(w io.Writer) error {
	if jw, ok := w.(JSONStreamWriter); ok && jw.IsJSONStreamWriter() {
		_, err := jw.WriteEvent("keepalive", "")
		return err
	}
	_, err := w.Write([]byte("[keepalive]\n"))
	return err
}
