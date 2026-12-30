package process

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"math/rand"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/blaxel-ai/sandbox-api/src/handler/constants"
	"github.com/blaxel-ai/sandbox-api/src/lib/blaxel"
	"github.com/blaxel-ai/sandbox-api/src/lib/isolation"
	"github.com/blaxel-ai/sandbox-api/src/lib/lifecycle"
	"github.com/sirupsen/logrus"
)

var (
	// DefaultStateFilePath is the default path for the process state file. The
	// state names the log files the API opens, reads and chmods as root, so it
	// lives in this API's state directory, which only root can write. Never
	// /tmp, where a workload user could plant it.
	DefaultStateFilePath = "/var/lib/blaxel/process-state.json"
	// legacyStateFilePath is where earlier versions kept the state. It is still
	// read, with the same checks, so a hot upgrade from such a version keeps its
	// processes. It is left in place so a rollback can restore them too.
	legacyStateFilePath = "/tmp/sandbox-api-process-state.json"
)

// maxStateFileSize bounds what a state read loads. Finished processes keep no
// log tail, so even thousands of records stay far below it.
const maxStateFileSize = 256 << 20

// ProcessState represents the serializable state of a process
type ProcessState struct {
	PID              string                  `json:"pid"`
	Name             string                  `json:"name"`
	Command          string                  `json:"command"`
	ProcessPid       int                     `json:"processPid"`
	StartedAt        time.Time               `json:"startedAt"`
	CompletedAt      *time.Time              `json:"completedAt,omitempty"`
	ExitCode         int                     `json:"exitCode"`
	Status           constants.ProcessStatus `json:"status"`
	WorkingDir       string                  `json:"workingDir"`
	LogIncomplete    bool                    `json:"logIncomplete,omitempty"`
	LogFormat        string                  `json:"logFormat,omitempty"`
	LogFile          string                  `json:"logFile,omitempty"`
	StdoutFile       string                  `json:"stdoutFile,omitempty"`
	StderrFile       string                  `json:"stderrFile,omitempty"`
	Logs             string                  `json:"logs,omitempty"`
	Stdout           string                  `json:"stdout,omitempty"`
	Stderr           string                  `json:"stderr,omitempty"`
	StdoutBytes      int                     `json:"stdoutBytes,omitempty"` // Bytes ever written; the strings above only hold the tail, so these are the offsets the log files resume at
	StderrBytes      int                     `json:"stderrBytes,omitempty"`
	LogsBytes        int                     `json:"logsBytes,omitempty"`
	RestartOnFailure bool                    `json:"restartOnFailure"`
	Stdin            bool                    `json:"stdin,omitempty"` // Kept so a reattached process reports "stdin closed" rather than "not enabled"
	MaxRestarts      int                     `json:"maxRestarts"`
	RestartCount     int                     `json:"restartCount"`
	Env              map[string]string       `json:"env,omitempty"` // Custom env vars provided at start, reused on restart-on-failure
	KeepAlive        bool                    `json:"keepAlive,omitempty"`
	Timeout          int                     `json:"timeout,omitempty"`
	CallbackURL      string                  `json:"callbackUrl,omitempty"`
	CallbackSecret   string                  `json:"callbackSecret,omitempty"` // State file is 0600: the workload must not read it

	EffectiveWorkingDir string `json:"effectiveWorkingDir,omitempty"`

	TerminationRequested constants.ProcessStatus `json:"terminationRequested,omitempty"`
}

// ManagerState represents the full state of the process manager
type ManagerState struct {
	Version   int                     `json:"version"`
	SavedAt   time.Time               `json:"savedAt"`
	Processes map[string]ProcessState `json:"processes"`
}

// GetStateFilePath returns the path to the state file
func GetStateFilePath() string {
	if path := os.Getenv("SANDBOX_STATE_FILE"); path != "" {
		return path
	}
	return DefaultStateFilePath
}

// ReadStateFile reads the saved process state, refusing any file this process
// did not write. With the default path it also reads the legacy one and keeps
// the newer of the two: after a rollback and a new upgrade, the state the older
// release saved in /tmp is newer than what this release left behind.
func ReadStateFile() ([]byte, error) {
	path := GetStateFilePath()
	data, modTime, err := readTrustedStateFile(path)
	if path != DefaultStateFilePath {
		return data, err
	}
	legacyData, legacyModTime, legacyErr := readTrustedStateFile(legacyStateFilePath)
	if errors.Is(err, fs.ErrNotExist) || (err == nil && legacyErr == nil && legacyModTime.After(modTime)) {
		return legacyData, legacyErr
	}
	return data, err
}

// readTrustedStateFile reads the state only if this process wrote it: a
// regular file, not a symlink or a hard link, owned by our uid and writable by
// no one else. Anything else could have been planted by a workload user to
// make the API read or chmod arbitrary files as root.
func readTrustedStateFile(path string) ([]byte, time.Time, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, time.Time{}, err
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		return nil, time.Time{}, err
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	switch {
	case !info.Mode().IsRegular():
		return nil, time.Time{}, fmt.Errorf("%s is not a regular file", path)
	case !ok || int(st.Uid) != os.Geteuid():
		return nil, time.Time{}, fmt.Errorf("%s is not owned by uid %d", path, os.Geteuid())
	case info.Mode().Perm()&0022 != 0:
		return nil, time.Time{}, fmt.Errorf("%s is writable by group or others", path)
	case st.Nlink != 1:
		return nil, time.Time{}, fmt.Errorf("%s has %d links", path, st.Nlink)
	case info.Size() > maxStateFileSize:
		return nil, time.Time{}, fmt.Errorf("%s is larger than %d bytes", path, maxStateFileSize)
	}
	data, err := io.ReadAll(io.LimitReader(f, maxStateFileSize+1))
	if err != nil {
		return nil, time.Time{}, err
	}
	if len(data) > maxStateFileSize {
		return nil, time.Time{}, fmt.Errorf("%s is larger than %d bytes", path, maxStateFileSize)
	}
	return data, info.ModTime(), nil
}

// inLogDir reports whether a restored log path is one the API names itself: a
// file directly in ProcessLogDir. An empty path names no file.
func inLogDir(path string) bool {
	return path == "" || filepath.Dir(filepath.Clean(path)) == filepath.Clean(ProcessLogDir)
}

// SaveState persists the current process state to disk
func (pm *ProcessManager) SaveState() error {
	pm.mu.RLock()
	defer pm.mu.RUnlock()

	state := ManagerState{
		Version:   1,
		SavedAt:   time.Now(),
		Processes: make(map[string]ProcessState),
	}

	logrus.WithField("totalInMemory", len(pm.processes)).Info("SaveState: starting to save processes")

	for pid, proc := range pm.processes {
		// Safely read logs under lock
		proc.logLock.RLock()
		var logs, stdout, stderr string
		var logsBytes, stdoutBytes, stderrBytes int
		if proc.logs != nil {
			logs = proc.logs.tail()
			logsBytes = proc.logs.Len()
		}
		if proc.stdout != nil {
			stdout = proc.stdout.tail()
			stdoutBytes = proc.stdout.Len()
		}
		if proc.stderr != nil {
			stderr = proc.stderr.tail()
			stderrBytes = proc.stderr.Len()
		}
		incomplete := proc.logIncomplete
		proc.logLock.RUnlock()

		state.Processes[pid] = ProcessState{
			TerminationRequested: proc.terminationRequested,
			EffectiveWorkingDir:  proc.EffectiveWorkingDir,

			PID:              proc.PID,
			Name:             proc.Name,
			Command:          proc.Command,
			ProcessPid:       proc.ProcessPid,
			StartedAt:        proc.StartedAt,
			CompletedAt:      proc.CompletedAt,
			ExitCode:         proc.ExitCode,
			Status:           proc.Status,
			WorkingDir:       proc.WorkingDir,
			LogFile:          proc.LogFile,
			LogFormat:        proc.LogFormat,
			LogIncomplete:    incomplete,
			StdoutFile:       proc.StdoutFile,
			StderrFile:       proc.StderrFile,
			Logs:             logs,
			Stdout:           stdout,
			Stderr:           stderr,
			StdoutBytes:      stdoutBytes,
			StderrBytes:      stderrBytes,
			LogsBytes:        logsBytes,
			RestartOnFailure: proc.RestartOnFailure,
			Stdin:            proc.Stdin,
			MaxRestarts:      proc.MaxRestarts,
			RestartCount:     proc.RestartCount,
			Env:              proc.Env,
			KeepAlive:        proc.KeepAlive,
			Timeout:          proc.Timeout,
			CallbackURL:      proc.Callback.URL,
			CallbackSecret:   proc.Callback.Secret,
		}

		logrus.WithFields(logrus.Fields{
			"pid":         proc.PID,
			"name":        proc.Name,
			"command":     proc.Command,
			"process-pid": proc.ProcessPid,
			"status":      proc.Status,
		}).Info("SaveState: saving process")
	}

	data, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return fmt.Errorf("failed to marshal state: %w", err)
	}

	stateFile := GetStateFilePath()
	// Ensure directory exists
	if err := os.MkdirAll(filepath.Dir(stateFile), 0700); err != nil {
		return fmt.Errorf("failed to create state directory: %w", err)
	}

	// Write to temp file first, then rename for atomicity. The name is random
	// (and the file 0600): a fixed name could be a symlink or a file planted by
	// another user if the directory is shared.
	tmp, err := os.CreateTemp(filepath.Dir(stateFile), filepath.Base(stateFile)+".*.tmp")
	if err != nil {
		return fmt.Errorf("failed to write state file: %w", err)
	}
	tmpFile := tmp.Name()
	_, err = tmp.Write(data)
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		os.Remove(tmpFile)
		return fmt.Errorf("failed to write state file: %w", err)
	}

	if err := os.Rename(tmpFile, stateFile); err != nil {
		os.Remove(tmpFile)
		return fmt.Errorf("failed to rename state file: %w", err)
	}

	logrus.WithFields(logrus.Fields{
		"path":         stateFile,
		"processCount": len(state.Processes),
		"fileSize":     len(data),
	}).Info("SaveState: process state saved to disk")

	return nil
}

// LoadState loads process state from disk and recovers running processes
func (pm *ProcessManager) LoadState() error {
	stateFile := GetStateFilePath()

	logrus.WithField("path", stateFile).Info("LoadState: attempting to load state file")

	data, err := ReadStateFile()
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			logrus.WithField("path", stateFile).Warn("LoadState: No process state file found, starting fresh")
			return nil
		}
		return fmt.Errorf("ignoring untrusted or unreadable state file: %w", err)
	}

	logrus.WithFields(logrus.Fields{
		"path":     stateFile,
		"fileSize": len(data),
	}).Info("LoadState: state file read successfully")

	var state ManagerState
	if err := json.Unmarshal(data, &state); err != nil {
		return fmt.Errorf("failed to unmarshal state: %w", err)
	}

	logrus.WithFields(logrus.Fields{
		"version":      state.Version,
		"savedAt":      state.SavedAt,
		"processCount": len(state.Processes),
	}).Info("LoadState: state file parsed")

	// A process found dead is notified now; save its terminal state, or the
	// next API restart finds it "running" again and notifies a second time.
	// Deferred first so it runs after the unlock below.
	notified := false
	defer func() {
		if notified {
			if err := pm.SaveState(); err != nil {
				logrus.WithError(err).Warn("Failed to persist processes notified as exited")
			}
		}
	}()
	notifyDead := func(p *ProcessInfo) {
		if webhook := exitCallbackLocked(p); webhook != nil {
			webhook.hold()()
			notified = true
		}
	}

	pm.mu.Lock()
	defer pm.mu.Unlock()

	recoveredCount := 0
	deadCount := 0

	for pid, procState := range state.Processes {
		// Check if process is still running
		isRunning := isProcessRunning(procState.ProcessPid)

		logrus.WithFields(logrus.Fields{
			"pid":         procState.PID,
			"name":        procState.Name,
			"command":     procState.Command,
			"process-pid": procState.ProcessPid,
			"status":      procState.Status,
			"isRunning":   isRunning,
		}).Info("LoadState: processing saved process")

		// The API opens these as root, chmods them and copies one into another:
		// only ever the files it created in its own log directory.
		if !inLogDir(procState.LogFile) || !inLogDir(procState.StdoutFile) || !inLogDir(procState.StderrFile) {
			logrus.WithFields(logrus.Fields{
				"pid":    procState.PID,
				"name":   procState.Name,
				"logDir": ProcessLogDir,
			}).Warn("LoadState: skipping a saved process whose log files are outside the log directory")
			continue
		}

		// Create ProcessInfo from saved state
		proc := &ProcessInfo{
			terminationRequested: procState.TerminationRequested,
			EffectiveWorkingDir:  procState.EffectiveWorkingDir,

			PID:              procState.PID,
			Name:             procState.Name,
			Command:          procState.Command,
			ProcessPid:       procState.ProcessPid,
			StartedAt:        procState.StartedAt,
			CompletedAt:      procState.CompletedAt,
			ExitCode:         procState.ExitCode,
			Status:           procState.Status,
			WorkingDir:       procState.WorkingDir,
			LogFile:          procState.LogFile,
			LogFormat:        procState.LogFormat,
			logIncomplete:    procState.LogIncomplete,
			StdoutFile:       procState.StdoutFile,
			StderrFile:       procState.StderrFile,
			RestartOnFailure: procState.RestartOnFailure,
			Stdin:            procState.Stdin,
			MaxRestarts:      procState.MaxRestarts,
			RestartCount:     procState.RestartCount,
			Env:              procState.Env,
			KeepAlive:        procState.KeepAlive,
			Timeout:          procState.Timeout,
			Callback:         ExitCallback{URL: procState.CallbackURL, Secret: procState.CallbackSecret},
			Done:             make(chan struct{}),
			TailDone:         make(chan struct{}),
			Finished:         make(chan struct{}),
			stdout:           newLogBuffer(),
			stderr:           newLogBuffer(),
			logs:             newLogBuffer(),
			logWriters:       make([]io.Writer, 0),
		}

		// Restore accumulated logs from saved state
		proc.logs.restore(procState.Logs, procState.LogsBytes)
		proc.stdout.restore(procState.Stdout, procState.StdoutBytes)
		proc.stderr.restore(procState.Stderr, procState.StderrBytes)

		// Also read any new logs from the separate log files since state was saved
		// Use atomic read with bounds checking to avoid TOCTOU issues
		if !proc.SupportsStructuredLogs() && procState.StdoutFile != "" {
			newContent, end := readLogsSince(procState.StdoutFile, streamOffset(procState.StdoutBytes, procState.Stdout))
			if len(newContent) > 0 {
				proc.stdout.Write(newContent)
				proc.logs.Write(newContent)
				proc.stdout.resume(end)
			}
		}
		if !proc.SupportsStructuredLogs() && procState.StderrFile != "" {
			newContent, end := readLogsSince(procState.StderrFile, streamOffset(procState.StderrBytes, procState.Stderr))
			if len(newContent) > 0 {
				proc.stderr.Write(newContent)
				proc.logs.Write(newContent)
				proc.stderr.resume(end)
			}
		}

		if proc.SupportsStructuredLogs() {
			proc.logReady = make(chan struct{})
			restoreStructuredPosition(proc)
		}

		// Legacy: Also read from combined log file if separate files don't exist
		if !proc.SupportsStructuredLogs() && procState.StdoutFile == "" && procState.LogFile != "" {
			newContent, end := readLogsSince(procState.LogFile, streamOffset(procState.LogsBytes, procState.Logs))
			if len(newContent) > 0 {
				proc.logs.Write(newContent)
				proc.stdout.Write(newContent)
				proc.logs.resume(end)
			}
		}

		if isRunning && procState.Status == StatusRunning {
			// Verify the process command matches what we expect
			// This prevents adopting arbitrary processes that happen to have the same PID
			if !verifyProcessCommand(proc.ProcessPid, proc.Command) {
				logrus.WithFields(logrus.Fields{
					"pid":         proc.PID,
					"name":        proc.Name,
					"command":     proc.Command,
					"process-pid": proc.ProcessPid,
				}).Warn("Saved process command mismatch (PID may have been reused)")
				proc.Status = StatusFailed
				if proc.terminationRequested != "" {
					proc.Status = proc.terminationRequested
				}
				now := time.Now()
				proc.CompletedAt = &now
				proc.ExitCode = -1
				pm.finishRestoredProcess(proc)
				notifyDead(proc)
				deadCount++
				pm.processes[pid] = proc
				continue
			}

			// Process is still running - adopt it
			proc.Status = StatusRunning
			recoveredCount++

			// Verify the process is actually responsive (can receive signals)
			// and check if it's still listening on expected ports
			if !verifyProcessHealth(proc.ProcessPid) {
				logrus.WithFields(logrus.Fields{
					"pid":     proc.PID,
					"name":    proc.Name,
					"command": proc.Command,
				}).Warn("Process exists but may not be healthy")
			}

			// Note: Log file will be read on-demand when logs are requested
			// We don't need to keep a file handle open for tailing since
			// the child process writes directly to the log file

			// Re-take the scale-to-zero hold the previous run held for this
			// process: startup resets the counter to 0, so without this the
			// sandbox could hibernate under a still-running keepAlive workload.
			if proc.KeepAlive {
				if err := blaxel.ScaleDisable(); err != nil {
					logrus.WithError(err).WithFields(logrus.Fields{
						"pid":  proc.PID,
						"name": proc.Name,
					}).Warn("[KeepAlive] Failed to disable scale-to-zero for adopted process")
				}
			}
			proc.stopTimeout = make(chan struct{})
			pm.startExecutionTimeoutLocked(proc)

			// Start a goroutine to monitor the adopted process
			if proc.SupportsStructuredLogs() {
				go pm.tailLogFiles(proc)
			}
			lifecycle.AdoptChild(proc.ProcessPid)
			go pm.monitorAdoptedProcess(proc)

			logrus.WithFields(logrus.Fields{
				"pid":     proc.PID,
				"name":    proc.Name,
				"command": proc.Command,
				"logFile": proc.LogFile,
			}).Info("Adopted running process")
		} else if procState.Status == StatusRunning {
			// Process was running but is now dead
			proc.Status = StatusFailed
			if proc.terminationRequested != "" {
				proc.Status = proc.terminationRequested
			}
			now := time.Now()
			proc.CompletedAt = &now
			proc.ExitCode = -1 // Unknown exit code
			deadCount++

			// Close the Done and TailDone channels since process is no longer running
			pm.finishRestoredProcess(proc)
			// It died while no API was watching, so nobody has been told yet.
			notifyDead(proc)

			logrus.WithFields(logrus.Fields{
				"pid":     proc.PID,
				"name":    proc.Name,
				"command": proc.Command,
			}).Warn("Process died during restart")
		} else {
			// Process was already completed/failed/stopped - just restore state
			pm.finishRestoredProcess(proc)
		}

		pm.processes[pid] = proc
	}

	logrus.WithFields(logrus.Fields{
		"totalProcesses":    len(state.Processes),
		"recoveredRunning":  recoveredCount,
		"diedDuringRestart": deadCount,
		"alreadyCompleted":  len(state.Processes) - recoveredCount - deadCount,
	}).Info("Process state loaded from disk")

	return nil
}

// Drain output written while the API was offline before publishing completion.
// LoadState owns pm.mu: the goroutine waits until all entries are installed.
func (pm *ProcessManager) finishRestoredProcess(p *ProcessInfo) {
	close(p.Done)
	if p.SupportsStructuredLogs() && p.StdoutFile != "" && p.StderrFile != "" {
		p.restoreFinalized = make(chan struct{})
		go func() {
			defer close(p.restoreFinalized)
			pm.mu.RLock()
			pm.mu.RUnlock()
			pm.tailLogFiles(p)
			p.markFinished()
		}()
	} else {
		p.finishLogReady(nil)
		close(p.TailDone)
		p.markFinished()
	}
}

// isProcessRunning checks if a process with the given PID is still running
// Returns false for zombie processes (which exist but are not actually running)
func isProcessRunning(pid int) bool {
	if pid <= 0 {
		return false
	}

	// Send signal 0 to check if process exists
	err := syscall.Kill(pid, 0)
	if err != nil {
		return false
	}

	// Check if the process is a zombie by reading /proc/[pid]/stat
	// The third field in stat is the state: R=running, S=sleeping, Z=zombie, etc.
	statPath := fmt.Sprintf("/proc/%d/stat", pid)
	data, err := os.ReadFile(statPath)
	if err != nil {
		// If we can't read the stat file, the process may have just exited
		return false
	}

	// Parse the stat file - format is: pid (comm) state ...
	// We need to find the state after the closing parenthesis
	statStr := string(data)
	closeParenIdx := strings.LastIndex(statStr, ")")
	if closeParenIdx == -1 || closeParenIdx+2 >= len(statStr) {
		return false
	}

	// State is the character after ") "
	state := statStr[closeParenIdx+2]

	// Z = zombie, X = dead - these are not running
	if state == 'Z' || state == 'X' {
		return false
	}

	return true
}

// reapZombieProcess attempts to reap a zombie process and get its exit code
// Returns the exit code if available, or 0 if we couldn't determine it
func reapZombieProcess(pid int) int {
	if pid <= 0 {
		return 0
	}

	// Try to wait on the process to reap it
	// We use WNOHANG to not block if the process isn't our child
	var wstatus syscall.WaitStatus
	wpid, err := syscall.Wait4(pid, &wstatus, syscall.WNOHANG, nil)
	if err != nil {
		// ECHILD means the process is not our child - we can't reap it
		// This is expected for adopted processes
		logrus.WithFields(logrus.Fields{
			"pid":   pid,
			"error": err,
		}).Debug("Could not reap process (not our child)")
		return 0
	}

	if wpid == pid {
		// Successfully reaped
		exitCode := 0
		if wstatus.Exited() {
			exitCode = wstatus.ExitStatus()
		} else if wstatus.Signaled() {
			// Process was killed by a signal
			exitCode = 128 + int(wstatus.Signal())
		}
		logrus.WithFields(logrus.Fields{
			"pid":      pid,
			"exitCode": exitCode,
		}).Debug("Successfully reaped zombie process")
		return exitCode
	}

	return 0
}

// readLogsSince safely reads log content from a file starting at a given offset.
// It handles TOCTOU issues by reading the file atomically and validating bounds.
// The read is bounded: the content only feeds the in-memory tail buffers, so a
// process that wrote gigabytes while the API was down must not be loaded whole.
// It returns the content and the file offset it read up to, which is where the
// stream resumes even when the read skipped ahead.
// Returns nil if the file cannot be read or if offset is invalid.
func readLogsSince(filePath string, offset int) ([]byte, int) {
	if filePath == "" || offset < 0 {
		return nil, offset
	}

	// Open file for reading
	file, err := os.Open(filePath)
	if err != nil {
		return nil, offset
	}
	defer file.Close()

	// Get file size atomically with the file handle
	stat, err := file.Stat()
	if err != nil {
		return nil, offset
	}

	fileSize := stat.Size()

	// Bounds checking: if offset is beyond file size, the file was likely truncated/rotated
	// In this case, read from the beginning to avoid missing logs
	if int64(offset) > fileSize {
		logrus.WithFields(logrus.Fields{
			"file":     filePath,
			"offset":   offset,
			"fileSize": fileSize,
		}).Warn("Log file appears truncated, reading from beginning")
		offset = 0
	}

	// Nothing new to read
	if int64(offset) >= fileSize {
		return nil, offset
	}

	// Only the tail is kept in memory anyway, and anything older may sit in a
	// head that capLogFile has already released.
	if tail := fileSize - int64(maxInMemoryLogBytes); tail > int64(offset) {
		offset = int(tail)
	}

	// Seek to offset
	if _, err := file.Seek(int64(offset), 0); err != nil {
		return nil, offset
	}

	// Read remaining content
	content, err := io.ReadAll(file)
	if err != nil {
		return nil, offset
	}

	return content, offset + len(content)
}

// verifyProcessCommand checks if the running process matches the expected command.
// This provides basic ownership verification when adopting processes.
func verifyProcessCommand(pid int, expectedCommand string) bool {
	if pid <= 0 || expectedCommand == "" {
		return false
	}

	if len(expectedCommand) >= maxArgStrlen {
		// shellCommand never put this command on the command line.
		expectedCommand = largeScriptArg
	}

	// Read the process command line from /proc
	cmdlinePath := fmt.Sprintf("/proc/%d/cmdline", pid)
	data, err := os.ReadFile(cmdlinePath)
	if err != nil {
		// If we can't read /proc, assume it matches (non-Linux or permission issues)
		return true
	}

	// cmdline is null-separated, convert to space-separated and compare
	actualCmd := strings.ReplaceAll(string(data), "\x00", " ")
	actualCmd = strings.TrimSpace(actualCmd)

	// Check if the expected command is contained in the actual command
	// This allows for argument variations while ensuring the base command matches
	return strings.Contains(actualCmd, expectedCommand) || strings.Contains(expectedCommand, strings.Split(actualCmd, " ")[0])
}

// verifyProcessHealth does additional checks beyond just process existence
func verifyProcessHealth(pid int) bool {
	if pid <= 0 {
		return false
	}

	// Check if process exists
	if !isProcessRunning(pid) {
		return false
	}

	// Check /proc/<pid>/status for process state (Linux only)
	statusPath := fmt.Sprintf("/proc/%d/status", pid)
	data, err := os.ReadFile(statusPath)
	if err != nil {
		// If we can't read /proc, assume healthy if process exists
		return true
	}

	// Look for process state
	statusStr := string(data)
	for _, line := range strings.Split(statusStr, "\n") {
		if strings.HasPrefix(line, "State:") {
			// States: R (running), S (sleeping), D (disk sleep), Z (zombie), T (stopped)
			// Z (zombie) and T (stopped) are problematic
			if strings.Contains(line, "Z") || strings.Contains(line, "(zombie)") {
				logrus.WithField("pid", pid).Warn("Process is a zombie")
				return false
			}
			if strings.Contains(line, "T") && strings.Contains(line, "(stopped)") {
				logrus.WithField("pid", pid).Warn("Process is stopped")
				return false
			}
			break
		}
	}

	return true
}

// monitorAdoptedProcess monitors an adopted process for completion
func (pm *ProcessManager) monitorAdoptedProcess(proc *ProcessInfo) {
	logrus.WithFields(logrus.Fields{
		"pid":         proc.PID,
		"name":        proc.Name,
		"command":     proc.Command,
		"process-pid": proc.ProcessPid,
	}).Info("Starting monitoring for adopted process")

	ticker := time.NewTicker(1 * time.Second)
	defer ticker.Stop()

	checkCount := 0
	for {
		select {
		case <-ticker.C:
			checkCount++
			isRunning := isProcessRunning(proc.ProcessPid)

			if checkCount <= 3 || checkCount%10 == 0 {
				logrus.WithFields(logrus.Fields{
					"pid":         proc.PID,
					"name":        proc.Name,
					"process-pid": proc.ProcessPid,
					"isRunning":   isRunning,
					"checkCount":  checkCount,
				}).Debug("Monitoring adopted process")
			}

			if !isRunning {
				// Reap before publishing the terminal tuple, just as for a new child.
				exitCode := reapZombieProcess(proc.ProcessPid)
				lifecycle.ForgetChild(proc.ProcessPid)
				now := time.Now()
				pm.mu.Lock()
				proc.runExited = true
				proc.CompletedAt = &now
				proc.ExitCode = exitCode
				proc.Status = StatusCompleted
				if exitCode != 0 {
					proc.Status = StatusFailed
				}
				if proc.terminationRequested != "" {
					proc.Status = proc.terminationRequested
				}
				pm.mu.Unlock()
				close(proc.Done)
				if proc.SupportsStructuredLogs() {
					<-proc.TailDone
				} else {
					close(proc.TailDone)
				}
				pm.finishProcess(proc, nil)

				logrus.WithFields(logrus.Fields{
					"pid":         proc.PID,
					"name":        proc.Name,
					"command":     proc.Command,
					"process-pid": proc.ProcessPid,
					"checkCount":  checkCount,
				}).Info("Adopted process completed")

				return
			}
		case <-proc.Done:
			// Process was killed/stopped through our API
			if proc.SupportsStructuredLogs() {
				<-proc.TailDone
			} else {
				close(proc.TailDone)
			}
			logrus.WithFields(logrus.Fields{
				"pid":  proc.PID,
				"name": proc.Name,
			}).Info("Adopted process monitoring stopped (Done channel closed)")
			return
		}
	}
}

// ClearState removes the state file from disk
func ClearState() error {
	stateFile := GetStateFilePath()
	err := os.Remove(stateFile)
	if err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("failed to remove state file: %w", err)
	}
	return nil
}

// Upgrade configuration
const (
	DefaultReleaseURL = "https://github.com/blaxel-ai/sandbox/releases"
	ValidationPort    = 19999 // Port used for validating the new binary

	// Download retry/timeout settings
	downloadMaxRetries     = 3
	downloadInitialBackoff = 2 * time.Second
	downloadMaxBackoff     = 30 * time.Second
	downloadConnTimeout    = 10 * time.Second
	downloadTotalTimeout   = 5 * time.Minute
	downloadUserAgent      = "blaxel-sandbox-api/1.0"
)

// UpgradeState represents the current state of an upgrade
type UpgradeState string

const (
	UpgradeStateIdle      UpgradeState = "idle"      // No upgrade in progress
	UpgradeStateRunning   UpgradeState = "running"   // Upgrade is currently running
	UpgradeStateCompleted UpgradeState = "completed" // Upgrade completed successfully
	UpgradeStateFailed    UpgradeState = "failed"    // Upgrade failed
)

// UpgradeStatus represents the status of the last upgrade attempt
type UpgradeStatus struct {
	Status          UpgradeState `json:"status" binding:"required" example:"running"`            // Current state (idle, running, completed, failed)
	Step            string       `json:"step" binding:"required" example:"download"`             // Current/last step (none, starting, download, validate, replace, completed, skipped)
	Version         string       `json:"version" binding:"required" example:"latest"`            // Version being upgraded to
	LastAttempt     *time.Time   `json:"lastAttempt,omitempty"`                                  // When the upgrade was attempted
	Error           string       `json:"error,omitempty" example:"Failed to download binary"`    // Error message if failed
	DownloadURL     string       `json:"downloadUrl,omitempty" example:"https://github.com/..."` // URL used for download
	BinaryPath      string       `json:"binaryPath,omitempty" example:"/tmp/sandbox-api-new"`    // Path to downloaded binary
	BytesDownloaded int64        `json:"bytesDownloaded,omitempty" example:"25034936"`           // Bytes downloaded
} // @name UpgradeStatus

var (
	lastUpgradeStatus = UpgradeStatus{
		Status:  UpgradeStateIdle,
		Step:    "none",
		Version: "",
	}
	upgradeStatusMu sync.RWMutex
)

// GetLastUpgradeStatus returns the status of the last upgrade attempt
func GetLastUpgradeStatus() UpgradeStatus {
	upgradeStatusMu.RLock()
	defer upgradeStatusMu.RUnlock()
	return lastUpgradeStatus
}

// setUpgradeStatus updates the last upgrade status
func setUpgradeStatus(status UpgradeStatus) {
	upgradeStatusMu.Lock()
	defer upgradeStatusMu.Unlock()
	now := time.Now()
	status.LastAttempt = &now
	lastUpgradeStatus = status
}

// setUpgradeError records an upgrade error and marks status as failed
func setUpgradeError(step, errorMsg string, status *UpgradeStatus) {
	status.Status = UpgradeStateFailed
	status.Step = step
	status.Error = errorMsg
	setUpgradeStatus(*status)
}

// isDevMode checks if running in development mode (e.g., with air)
func isDevMode() bool {
	// Check for explicit dev mode env var
	if os.Getenv("SANDBOX_DEV_MODE") == "true" || os.Getenv("SANDBOX_DEV_MODE") == "1" {
		return true
	}

	// Check if running under air (air sets this)
	if os.Getenv("AIR_TMP_DIR") != "" {
		return true
	}

	// Check if the binary path contains "tmp" (air builds to tmp directory)
	if exe, err := os.Executable(); err == nil {
		if strings.Contains(exe, "/tmp/") || strings.Contains(exe, "\\tmp\\") {
			return true
		}
	}

	return false
}

// TriggerUpgrade initiates an upgrade of the sandbox-api process
// It downloads the specified binary from GitHub releases, validates it, and restarts
// Pre-built binaries are available at https://github.com/blaxel-ai/sandbox/releases
// Available versions: "develop", "main", "latest", or specific tag like "v1.0.0"
// baseURL is the build's release source (handler.UpgradeReleaseURL), never chosen by the API caller
func TriggerUpgrade(version, baseURL string) {
	logger := logrus.WithField("component", "upgrade")

	// Initialize upgrade status
	status := UpgradeStatus{
		Status:  UpgradeStateRunning,
		Step:    "starting",
		Version: version,
	}
	setUpgradeStatus(status)

	// In dev mode, don't do the full upgrade - let air handle it
	if isDevMode() {
		logger.Info("Dev mode detected - skipping full upgrade (air will handle rebuilds)")
		logger.Info("To trigger a rebuild, modify a .go file or run 'air' manually")
		status.Status = UpgradeStateFailed
		status.Step = "skipped"
		status.Error = "dev mode detected - use air for rebuilds"
		setUpgradeStatus(status)
		return
	}

	logger.Info("Initiating sandbox-api hot upgrade...")

	// Step 1: Download the latest binary from GitHub releases
	status.Step = "download"
	setUpgradeStatus(status)

	newBinaryPath, downloadURL, bytesDownloaded, err := downloadReleaseWithDetails(version, baseURL)
	status.DownloadURL = downloadURL
	status.BytesDownloaded = bytesDownloaded

	if err != nil {
		errMsg := fmt.Sprintf("Failed to download release from %s: %v", downloadURL, err)
		logger.WithError(err).WithField("url", downloadURL).Error("Failed to download release")
		setUpgradeError("download", errMsg, &status)
		return
	}

	status.BinaryPath = newBinaryPath
	logger.WithFields(logrus.Fields{
		"path":  newBinaryPath,
		"bytes": bytesDownloaded,
		"url":   downloadURL,
	}).Info("Download completed successfully")

	// Step 2: Validate the new binary by running it on a different port
	status.Step = "validate"
	setUpgradeStatus(status)

	if err := validateAndRestoreIsolation(newBinaryPath); err != nil {
		errMsg := fmt.Sprintf("Binary validation failed: %v", err)
		logger.WithError(err).WithFields(logrus.Fields{
			"binaryPath":     newBinaryPath,
			"validationPort": ValidationPort,
		}).Error("New binary validation failed, aborting upgrade")
		setUpgradeError("validate", errMsg, &status)
		os.Remove(newBinaryPath)
		return
	}

	logger.Info("Validation completed successfully")

	// Step 3: Replace current binary and upgrade
	status.Step = "replace"
	setUpgradeStatus(status)

	// Note: upgradeWithNewBinary will exec into the new process, so we won't return here on success
	// If it fails, it will call os.Exit, so we also won't return
	// Mark as successful before attempting (the new process won't have this state)
	status.Status = UpgradeStateCompleted
	status.Step = "completed"
	setUpgradeStatus(status)

	upgradeWithNewBinary(newBinaryPath)
}

// newDownloadHTTPClient creates an HTTP client configured for downloading
// release assets from GitHub with appropriate timeouts. It goes through the
// HTTP(S)_PROXY of the environment like every other consumer in the sandbox:
// a sandbox whose egress is locked down to its proxy cannot reach GitHub any
// other way.
func newDownloadHTTPClient() *http.Client {
	return &http.Client{
		Timeout: downloadTotalTimeout,
		Transport: &http.Transport{
			Proxy: http.ProxyFromEnvironment,
			DialContext: (&net.Dialer{
				Timeout: downloadConnTimeout,
			}).DialContext,
			TLSHandshakeTimeout:   10 * time.Second,
			ResponseHeaderTimeout: 30 * time.Second,
			IdleConnTimeout:       90 * time.Second,
		},
	}
}

// retryableDownload performs an HTTP GET with exponential backoff and jitter.
// It retries on transient failures (5xx, 429, network errors) up to downloadMaxRetries times.
func retryableDownload(client *http.Client, url string) (*http.Response, error) {
	logger := logrus.WithField("component", "upgrade")

	var lastErr error
	var retryAfterUsed bool
	for attempt := 0; attempt <= downloadMaxRetries; attempt++ {
		if attempt > 0 && !retryAfterUsed {
			backoff := time.Duration(float64(downloadInitialBackoff) * math.Pow(2, float64(attempt-1)))
			if backoff > downloadMaxBackoff {
				backoff = downloadMaxBackoff
			}
			// Add jitter: 50-100% of the computed backoff
			jitter := time.Duration(float64(backoff) * (0.5 + rand.Float64()*0.5))
			logger.WithFields(logrus.Fields{
				"attempt": attempt + 1,
				"backoff": jitter.String(),
				"error":   lastErr.Error(),
			}).Warn("Retrying download after transient failure")
			time.Sleep(jitter)
		}
		retryAfterUsed = false

		req, err := http.NewRequest("GET", url, nil)
		if err != nil {
			return nil, fmt.Errorf("failed to create request: %w", err)
		}
		req.Header.Set("User-Agent", downloadUserAgent)
		req.Header.Set("Accept", "application/octet-stream")

		resp, err := client.Do(req)
		if err != nil {
			lastErr = fmt.Errorf("HTTP request failed: %w", err)
			continue
		}

		// Success
		if resp.StatusCode == http.StatusOK {
			return resp, nil
		}

		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		resp.Body.Close()

		// Retryable status codes: 429 (rate limited), 5xx (server errors), 403 (anti-scraping / CDN issues)
		if resp.StatusCode == http.StatusTooManyRequests ||
			resp.StatusCode == http.StatusForbidden ||
			resp.StatusCode >= 500 {

			lastErr = fmt.Errorf("HTTP %d: %s", resp.StatusCode, string(body))

			// Honor Retry-After header if present (GitHub sends this on 429).
			// When used, skip the exponential backoff on the next iteration
			// to avoid double-sleeping.
			if retryAfter := resp.Header.Get("Retry-After"); retryAfter != "" {
				if seconds, parseErr := strconv.Atoi(retryAfter); parseErr == nil && seconds > 0 {
					logger.WithFields(logrus.Fields{
						"attempt":    attempt + 1,
						"retryAfter": seconds,
						"error":      lastErr.Error(),
					}).Warn("Retrying download after Retry-After")
					time.Sleep(time.Duration(seconds) * time.Second)
					retryAfterUsed = true
				}
			}
			continue
		}

		// Non-retryable error (404, 401, etc.)
		return nil, fmt.Errorf("HTTP %d: %s", resp.StatusCode, string(body))
	}

	return nil, fmt.Errorf("download failed after %d attempts, last error: %w", downloadMaxRetries+1, lastErr)
}

// downloadReleaseWithDetails downloads the sandbox-api binary from GitHub releases
// version can be: "develop", "main", "latest", or a specific tag like "v1.0.0"
// baseURL is the releases URL (e.g., https://github.com/blaxel-ai/sandbox/releases)
// Returns: binaryPath, downloadURL, bytesDownloaded, error
func downloadReleaseWithDetails(version, baseURL string) (string, string, int64, error) {
	logger := logrus.WithField("component", "upgrade")

	// Detect OS and architecture
	goos := runtime.GOOS
	goarch := runtime.GOARCH

	// Build the asset name based on OS and architecture
	assetName := fmt.Sprintf("sandbox-api-%s-%s", goos, goarch)
	logger.WithFields(logrus.Fields{
		"os":        goos,
		"arch":      goarch,
		"assetName": assetName,
		"baseURL":   baseURL,
	}).Info("Detecting platform for binary download")

	// Build the download URL
	var downloadURL string
	if version == "latest" {
		// "latest" is a special GitHub alias that points to the most recent non-prerelease
		downloadURL = fmt.Sprintf("%s/latest/download/%s", baseURL, assetName)
	} else {
		// For branch releases (develop, main) or specific tags (v1.0.0)
		downloadURL = fmt.Sprintf("%s/download/%s/%s", baseURL, version, assetName)
	}

	logger.WithFields(logrus.Fields{
		"version": version,
		"url":     downloadURL,
	}).Info("Downloading binary from GitHub releases")

	// Create temp file for download
	tmpFile := filepath.Join("/tmp", fmt.Sprintf("sandbox-api-new-%d", time.Now().UnixNano()))

	// Download the binary with retries and timeouts
	client := newDownloadHTTPClient()
	resp, err := retryableDownload(client, downloadURL)
	if err != nil {
		return "", downloadURL, 0, err
	}
	defer resp.Body.Close()

	// Create the output file
	out, err := os.Create(tmpFile)
	if err != nil {
		return "", downloadURL, 0, fmt.Errorf("failed to create temp file %s: %w", tmpFile, err)
	}
	defer out.Close()

	// Copy the response body to the file
	written, err := io.Copy(out, resp.Body)
	if err != nil {
		os.Remove(tmpFile)
		return "", downloadURL, written, fmt.Errorf("failed to write binary after %d bytes: %w", written, err)
	}

	// Verify download completeness if Content-Length was provided
	if resp.ContentLength > 0 && written != resp.ContentLength {
		os.Remove(tmpFile)
		return "", downloadURL, written, fmt.Errorf("incomplete download: got %d bytes, expected %d", written, resp.ContentLength)
	}

	// Make executable
	if err := os.Chmod(tmpFile, 0755); err != nil {
		os.Remove(tmpFile)
		return "", downloadURL, written, fmt.Errorf("failed to chmod binary: %w", err)
	}

	logger.WithFields(logrus.Fields{
		"path":  tmpFile,
		"bytes": written,
	}).Info("Binary downloaded successfully")

	return tmpFile, downloadURL, written, nil
}

// restoreIsolation reinstalls the isolation rules of the live instance and
// deletes those of the drop ports.
var restoreIsolation = isolation.Restore

// validationMu serializes upgrade validations: they share ValidationPort.
var validationMu sync.Mutex

// validateAndRestoreIsolation validates the new binary, then puts back the
// live instance's isolation rules whatever the outcome: the validation instance
// may be a release that rewrites the whole table for its own port. The
// validation instance is gone by then, so its port's rules go too, or they
// would block a workload serving on that port. Validations run one at a time,
// so one attempt never drops the rules of another attempt's running instance.
// A successful validation keeps the lock: the upgrade then execs or exits, and
// a queued attempt must not start a validation instance the exec would orphan.
func validateAndRestoreIsolation(binaryPath string) error {
	validationMu.Lock()
	err := validateNewBinary(binaryPath)
	if rerr := restoreIsolation(ValidationPort); rerr != nil {
		logrus.WithError(rerr).WithField("component", "upgrade").Error("Failed to restore the sandbox API isolation rules after validation")
	}
	if err != nil {
		validationMu.Unlock()
	}
	return err
}

// validateNewBinary starts the new binary on a different port and validates it works correctly
func validateNewBinary(binaryPath string) error {
	logger := logrus.WithField("component", "upgrade")
	logger.Info("Validating new binary before replacement...")

	// Never start a build that predates pinned upgrade sources: it would accept a
	// caller-chosen baseUrl again, first while validating and then after the exec.
	// With isolation on or its rules still installed, never start a build that
	// predates per-port rules either: it would flush the live API's rules and
	// open it to the workload.
	if err := requireUpgradeMarkers(binaryPath, isolationEnabled()); err != nil {
		return err
	}

	// Re-save process state right before starting validation binary.
	// The original SaveState was called in HandleUpgrade before download started,
	// so the state file may be stale if processes completed during download.
	// This ensures the validation binary loads a fresh snapshot.
	pm := GetProcessManager()
	if err := pm.SaveState(); err != nil {
		logger.WithError(err).Warn("Failed to re-save state before validation, continuing with existing state file")
	}

	logger.WithField("port", ValidationPort).Info("Starting new binary for validation")

	// Start the new binary on the validation port
	cmd := exec.Command(binaryPath, "-p", strconv.Itoa(ValidationPort))
	cmd.Env = os.Environ()
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr

	if err := cmd.Start(); err != nil {
		logger.WithError(err).Error("Failed to start new binary")
		return fmt.Errorf("failed to start new binary: %w", err)
	}
	logger.WithField("pid", cmd.Process.Pid).Info("Validation binary started")

	// Ensure we kill the validation process when done
	defer func() {
		if cmd.Process != nil {
			logger.WithField("pid", cmd.Process.Pid).Info("Stopping validation instance")
			cmd.Process.Kill()
			cmd.Wait()
			logger.Info("Validation instance stopped")
		}
	}()

	// Wait for the new binary to be ready (health check)
	// Use 127.0.0.1 instead of localhost - localhost may not resolve on all base images
	validationURL := fmt.Sprintf("http://127.0.0.1:%d", ValidationPort)
	logger.WithField("url", validationURL).Info("Waiting for validation instance to be healthy...")
	if err := waitForHealthy(validationURL, 30*time.Second); err != nil {
		logger.WithError(err).Error("Validation instance failed health check")
		return fmt.Errorf("new binary failed health check: %w", err)
	}

	// The instance has installed its isolation rules by now; a release that
	// predates per-port rules flushed the live port's, so put them back
	// rather than leave the live API open for the rest of the validation.
	if err := restoreIsolation(); err != nil {
		logger.WithError(err).Error(legacyPerPortIsolationMarker)
	}

	logger.Info("Validation instance is healthy, checking process recovery...")

	// Capture process counts NOW, right before verification.
	// We intentionally capture here rather than earlier (e.g. next to SaveState)
	// because the validation binary takes up to ~30s to start and pass health
	// checks. If a process completes during that window, the validation binary's
	// monitorAdoptedProcess will update its status to Completed. By capturing
	// the current instance's counts at the same moment we query the validation
	// binary, both sides reflect the same reality and the strict equality check
	// in verifyProcessRecovery won't spuriously fail.
	currentProcesses := pm.ListProcesses()
	runningCount := 0
	for _, p := range currentProcesses {
		if p.Status == StatusRunning {
			runningCount++
		}
	}

	logger.WithFields(logrus.Fields{
		"currentRunning": runningCount,
		"totalProcesses": len(currentProcesses),
	}).Info("Current process state for verification")

	// Verify process state was recovered correctly
	if err := verifyProcessRecovery(validationURL, len(currentProcesses), runningCount); err != nil {
		logger.WithError(err).Error("Process recovery verification failed")
		return fmt.Errorf("process recovery verification failed: %w", err)
	}

	logger.Info("New binary validation successful, proceeding with upgrade...")
	return nil
}

// waitForHealthy waits for the health endpoint to return OK
func waitForHealthy(baseURL string, timeout time.Duration) error {
	logger := logrus.WithField("component", "upgrade")
	healthURL := baseURL + "/health"
	deadline := time.Now().Add(timeout)
	attempts := 0
	var lastErr error

	for time.Now().Before(deadline) {
		attempts++
		resp, err := http.Get(healthURL)
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				logger.WithFields(logrus.Fields{
					"attempts": attempts,
					"url":      healthURL,
				}).Info("Health check passed")
				return nil
			}
			logger.WithFields(logrus.Fields{
				"attempt": attempts,
				"status":  resp.StatusCode,
				"url":     healthURL,
			}).Warn("Health check returned non-OK status")
		} else {
			lastErr = err
			if attempts == 1 || attempts%10 == 0 {
				logger.Warnf("Health check attempt %d failed for %s: %v", attempts, healthURL, err)
			}
		}
		time.Sleep(500 * time.Millisecond)
	}

	if lastErr != nil {
		return fmt.Errorf("health check timed out after %d attempts, last error: %w", attempts, lastErr)
	}

	return fmt.Errorf("health check timed out after %v", timeout)
}

// verifyProcessRecovery checks that the new instance recovered processes correctly.
// The running count check tolerates processes that transitioned from running to
// completed between the moment we captured the current instance's counts and the
// moment the validation binary's monitorAdoptedProcess detected the exit.
// A process completing naturally is fine; what we want to catch is processes that
// were silently lost (not recovered at all).
func verifyProcessRecovery(baseURL string, expectedTotal, expectedRunning int) error {
	logger := logrus.WithField("component", "upgrade")

	processURL := baseURL + "/process"
	resp, err := http.Get(processURL)
	if err != nil {
		return fmt.Errorf("failed to get process list: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("process list returned status %d", resp.StatusCode)
	}

	var processes []map[string]interface{}
	if err := json.NewDecoder(resp.Body).Decode(&processes); err != nil {
		return fmt.Errorf("failed to decode process list: %w", err)
	}

	recoveredTotal := len(processes)
	recoveredRunning := 0
	recoveredCompleted := 0
	for _, p := range processes {
		if status, ok := p["status"].(string); ok {
			switch status {
			case string(StatusRunning):
				recoveredRunning++
			case string(StatusCompleted), string(StatusFailed):
				recoveredCompleted++
			}
		}
	}

	logger.WithFields(logrus.Fields{
		"expectedTotal":      expectedTotal,
		"recoveredTotal":     recoveredTotal,
		"expectedRunning":    expectedRunning,
		"recoveredRunning":   recoveredRunning,
		"recoveredCompleted": recoveredCompleted,
	}).Info("Process recovery comparison")

	// Process recovery is mandatory - if we can't recover processes, fail the upgrade
	if recoveredTotal != expectedTotal {
		return fmt.Errorf("process count mismatch: expected %d, got %d - upgrade aborted to preserve running processes", expectedTotal, recoveredTotal)
	}

	// Verify running processes were recovered. A process may have completed
	// between the moment we counted (current instance) and when the validation
	// binary's monitorAdoptedProcess detected the exit. That is acceptable:
	// recovered running + those that naturally completed must account for all
	// the processes we expected to be running.
	if recoveredRunning < expectedRunning {
		missingRunning := expectedRunning - recoveredRunning
		// recoveredCompleted includes pre-existing completed processes.
		// Only the excess beyond expectedCompleted can account for processes
		// that transitioned during the validation window.
		expectedCompleted := expectedTotal - expectedRunning
		newlyCompleted := recoveredCompleted - expectedCompleted
		if newlyCompleted < 0 {
			newlyCompleted = 0
		}
		if missingRunning > newlyCompleted {
			return fmt.Errorf("running process count mismatch: expected %d running, got %d (with %d newly completed) - upgrade aborted",
				expectedRunning, recoveredRunning, newlyCompleted)
		}
		logger.WithFields(logrus.Fields{
			"expectedRunning":          expectedRunning,
			"recoveredRunning":         recoveredRunning,
			"naturallyCompletedDuring": missingRunning,
		}).Info("Some processes completed during validation window, counts are consistent")
	}

	logger.Info("All processes recovered successfully")
	return nil
}

func getEnvOrDefault(key, defaultValue string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return defaultValue
}

// validateBinaryFormat performs basic validation on a binary file to ensure it's a valid executable.
// It checks for ELF (Linux) or Mach-O (macOS) magic bytes and verifies the file is executable.
func validateBinaryFormat(binaryPath string) error {
	// Check file exists and is readable
	stat, err := os.Stat(binaryPath)
	if err != nil {
		return fmt.Errorf("cannot stat binary: %w", err)
	}

	// Verify it's a regular file
	if !stat.Mode().IsRegular() {
		return fmt.Errorf("not a regular file")
	}

	// Check file size is reasonable (at least 1KB, at most 500MB)
	if stat.Size() < 1024 {
		return fmt.Errorf("binary too small (%d bytes)", stat.Size())
	}
	if stat.Size() > 500*1024*1024 {
		return fmt.Errorf("binary too large (%d bytes)", stat.Size())
	}

	// Read the first few bytes to check magic number
	file, err := os.Open(binaryPath)
	if err != nil {
		return fmt.Errorf("cannot open binary: %w", err)
	}
	defer file.Close()

	magic := make([]byte, 4)
	if _, err := file.Read(magic); err != nil {
		return fmt.Errorf("cannot read binary header: %w", err)
	}

	// Check for valid executable formats
	isELF := magic[0] == 0x7f && magic[1] == 'E' && magic[2] == 'L' && magic[3] == 'F'
	isMachO := (magic[0] == 0xfe && magic[1] == 0xed && magic[2] == 0xfa && magic[3] == 0xce) || // 32-bit
		(magic[0] == 0xfe && magic[1] == 0xed && magic[2] == 0xfa && magic[3] == 0xcf) || // 64-bit
		(magic[0] == 0xce && magic[1] == 0xfa && magic[2] == 0xed && magic[3] == 0xfe) || // 32-bit reverse
		(magic[0] == 0xcf && magic[1] == 0xfa && magic[2] == 0xed && magic[3] == 0xfe) // 64-bit reverse

	if !isELF && !isMachO {
		return fmt.Errorf("invalid executable format (magic: %x)", magic)
	}

	return nil
}

// upgradeSourceMarker is compiled into every build whose upgrades only download
// from the build's release source. Upgrades refuse binaries without it, so a
// sandbox cannot be rolled back to a release that accepted a custom baseUrl.
const upgradeSourceMarker = "blaxel-sandbox-api:pinned-upgrade-source:v1"

// perPortIsolationMarker is compiled into every build whose isolation only
// replaces its own port's rules, so validating it never opens the live port.
const perPortIsolationMarker = "blaxel-sandbox-api:per-port-isolation:v1"

// legacyPerPortIsolationMarker is a log message that ships in every build with
// per-port isolation (v0.2.101 on) and in none before. It identifies the
// releases that predate perPortIsolationMarker; keep its text unchanged.
const legacyPerPortIsolationMarker = "Failed to restore the sandbox API isolation rules once the validation instance was up"

// isolationEnabled reports whether this instance runs with API isolation: the
// option is on, or its rules are still in the kernel after a metadata reload
// turned it off. Either way an old release would flush rules that protect the
// live API.
var isolationEnabled = func() bool { return isolation.Enabled() || isolation.Installed() }

// requireUpgradeSourceMarker checks that the binary contains upgradeSourceMarker.
func requireUpgradeSourceMarker(binaryPath string) error {
	return requireUpgradeMarkers(binaryPath, false)
}

// requireUpgradeMarkers checks, in one read of the binary, that it contains
// upgradeSourceMarker and, when perPortIsolation is set, one of the per-port
// isolation markers.
func requireUpgradeMarkers(binaryPath string, perPortIsolation bool) error {
	markers := [][]byte{[]byte(upgradeSourceMarker)}
	if perPortIsolation {
		markers = append(markers, []byte(perPortIsolationMarker), []byte(legacyPerPortIsolationMarker))
	}
	found, err := findMarkers(binaryPath, markers, func(found []bool) bool {
		return found[0] && (!perPortIsolation || found[1] || found[2])
	})
	if err != nil {
		return err
	}
	if !found[0] {
		return fmt.Errorf("binary predates pinned upgrade sources; refusing to run it")
	}
	if perPortIsolation && !found[1] && !found[2] {
		return fmt.Errorf("binary predates per-port API isolation and would open the sandbox API to the workload while it validates; refusing to run it with %s on", isolation.EnvEnabled)
	}
	return nil
}

// findMarkers reports which markers the file contains. It streams the file so
// the check doesn't hold the whole binary in memory, and stops as soon as done
// says the markers found so far are enough.
func findMarkers(path string, markers [][]byte, done func(found []bool) bool) ([]bool, error) {
	found := make([]bool, len(markers))
	file, err := os.Open(path)
	if err != nil {
		return found, fmt.Errorf("cannot open binary: %w", err)
	}
	defer file.Close()

	longest := 0
	for _, m := range markers {
		longest = max(longest, len(m))
	}
	overlap := longest - 1
	buf := make([]byte, overlap+1<<20)
	kept := 0
	for {
		n, err := io.ReadFull(file, buf[kept:])
		end := kept + n
		for i, m := range markers {
			found[i] = found[i] || bytes.Contains(buf[:end], m)
		}
		if done(found) || err == io.EOF || err == io.ErrUnexpectedEOF {
			return found, nil
		}
		if err != nil {
			return found, fmt.Errorf("cannot read binary: %w", err)
		}
		// Keep the tail so a marker split across reads is still found
		kept = copy(buf, buf[end-overlap:end])
	}
}

// UpgradedBinaryName is the file a hot upgrade installs next to the running
// binary and execs into. It is exported because the paths this API may be
// exec'd from have to be named where they are protected from being replaced.
const UpgradedBinaryName = "sandbox-api-upgraded"

// upgradeWithNewBinary moves the new binary to a permanent location and execs into it
// We can't overwrite the running binary ("text file busy"), so we exec into a new file
func upgradeWithNewBinary(newBinaryPath string) {
	logger := logrus.WithField("component", "upgrade")

	// Validate the new binary before replacing
	if err := validateBinaryFormat(newBinaryPath); err != nil {
		logger.WithError(err).Error("New binary validation failed")
		os.Remove(newBinaryPath)
		return
	}

	// Get current executable path
	currentExe, err := os.Executable()
	if err != nil {
		logger.WithError(err).Error("Failed to get current executable path")
		os.Exit(1)
	}

	// Resolve symlinks to get the real path
	currentExe, err = filepath.EvalSymlinks(currentExe)
	if err != nil {
		logger.WithError(err).Warn("Failed to resolve symlinks, using original path")
	}

	// Determine the permanent path for the new binary
	// We place it in the same directory as the current binary
	currentDir := filepath.Dir(currentExe)
	permanentPath := filepath.Join(currentDir, UpgradedBinaryName)

	logger.WithFields(logrus.Fields{
		"current":       currentExe,
		"new":           newBinaryPath,
		"permanentPath": permanentPath,
	}).Info("Moving new binary to permanent location")

	// Remove old upgraded binary if it exists
	os.Remove(permanentPath)

	// Move (or copy) new binary to permanent location
	if err := os.Rename(newBinaryPath, permanentPath); err != nil {
		// If rename fails (e.g., cross-device), try copy
		if err := copyFile(newBinaryPath, permanentPath); err != nil {
			logger.WithError(err).Error("Failed to move new binary to permanent location")
			os.Remove(newBinaryPath)
			os.Exit(1)
		}
		os.Remove(newBinaryPath)
	}

	// Make executable
	if err := os.Chmod(permanentPath, 0755); err != nil {
		logger.WithError(err).Warn("Failed to chmod new binary")
	}

	// Processes that ended during validation already sent their exit webhook;
	// a stale "running" entry would make the new binary send it again.
	if err := GetProcessManager().SaveState(); err != nil {
		logger.WithError(err).Warn("Failed to re-save state before exec")
	}
	// Exec kills in-flight exit webhooks. Exits after the save are recorded as
	// running, and the new binary notifies them when it finds them dead.
	WaitExitWebhooks()

	logger.Info("Executing new binary...")

	// Exec into the new binary (this replaces the current process)
	execIntoNewBinary(permanentPath)
}

// copyFile copies a file from src to dst
func copyFile(src, dst string) error {
	sourceFile, err := os.Open(src)
	if err != nil {
		return err
	}
	defer sourceFile.Close()

	destFile, err := os.Create(dst)
	if err != nil {
		return err
	}
	defer destFile.Close()

	_, err = io.Copy(destFile, sourceFile)
	if err != nil {
		return err
	}

	// Copy permissions
	sourceInfo, err := os.Stat(src)
	if err != nil {
		return err
	}
	return os.Chmod(dst, sourceInfo.Mode())
}

// execIntoNewBinary execs into the new binary at the given path
func execIntoNewBinary(newBinaryPath string) {
	logger := logrus.WithField("component", "upgrade")

	// Get current arguments (use the new binary path as args[0])
	args := os.Args
	args[0] = newBinaryPath

	// Increment upgrade count and pass to new process
	currentCount := 0
	if countStr := os.Getenv("SANDBOX_UPGRADE_COUNT"); countStr != "" {
		if count, err := strconv.Atoi(countStr); err == nil {
			currentCount = count
		}
	}
	newCount := currentCount + 1

	// Build environment with updated upgrade count
	env := os.Environ()
	upgradeEnvSet := false
	for i, e := range env {
		if strings.HasPrefix(e, "SANDBOX_UPGRADE_COUNT=") {
			env[i] = fmt.Sprintf("SANDBOX_UPGRADE_COUNT=%d", newCount)
			upgradeEnvSet = true
			break
		}
	}
	if !upgradeEnvSet {
		env = append(env, fmt.Sprintf("SANDBOX_UPGRADE_COUNT=%d", newCount))
	}

	logger.WithFields(logrus.Fields{
		"executable":   newBinaryPath,
		"args":         args,
		"upgradeCount": newCount,
	}).Info("Executing new binary")

	// Use syscall.Exec to replace the current process
	// This is the cleanest way to upgrade - it replaces the current process
	// with the new binary without creating a child process
	err := syscall.Exec(newBinaryPath, args, env)
	if err != nil {
		logger.WithError(err).Error("Failed to exec new binary")
		os.Exit(1)
	}
}
