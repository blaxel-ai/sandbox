package handler

import (
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/sirupsen/logrus"

	"github.com/blaxel-ai/sandbox-api/src/handler/process"
	"github.com/blaxel-ai/sandbox-api/src/lib"
	"github.com/blaxel-ai/sandbox-api/src/lib/audit"
	"github.com/blaxel-ai/sandbox-api/src/lib/blaxel"
)

// ErrKeepAliveDisabled is returned when a keepAlive process is requested on a
// sandbox where the keepAlive feature is disabled.
var ErrKeepAliveDisabled = fmt.Errorf("keepAlive is not available for this sandbox: it is not included in your current plan")

var (
	processHandlerInstance *ProcessHandler
	processHandlerOnce     sync.Once
)

// GetProcessHandler returns the singleton process handler instance
func GetProcessHandler() *ProcessHandler {
	processHandlerOnce.Do(func() {
		processHandlerInstance = NewProcessHandler()
	})
	return processHandlerInstance
}

// ProcessHandler handles process operations
type ProcessHandler struct {
	*BaseHandler
	processManager *process.ProcessManager
}

// NewProcessHandler creates a new process handler
func NewProcessHandler() *ProcessHandler {
	return &ProcessHandler{
		BaseHandler:    NewBaseHandler(),
		processManager: process.GetProcessManager(),
	}
}

// ProcessRequest is the request body for executing a command
type ProcessRequest struct {
	Command           string            `json:"command" example:"ls -la" binding:"required"`
	Name              string            `json:"name" example:"my-process"`
	WorkingDir        string            `json:"workingDir" example:"/home/user"` // Working directory of the command. Created with its missing parents when it does not exist, like `docker run -w`, as the user the command runs as. A path that exists but is not a directory, or that this user may not create, fails with 422.
	Env               map[string]string `json:"env" example:"{\"PORT\": \"3000\"}"`
	WaitForCompletion bool              `json:"waitForCompletion" example:"false"`
	Timeout           *int              `json:"timeout,omitempty" example:"30"` // Timeout in seconds. When keepAlive is true, defaults to 600s (10 minutes). Set to 0 for infinite (no auto-kill).
	WaitForPorts      []int             `json:"waitForPorts" example:"3000,8080"`
	RestartOnFailure  bool              `json:"restartOnFailure" example:"true"`
	MaxRestarts       int               `json:"maxRestarts" example:"3"`   // Maximum number of restarts on failure. Set to a negative value (e.g. -1) for unlimited restarts.
	KeepAlive         bool              `json:"keepAlive" example:"false"` // Disable scale-to-zero while process runs. Default timeout is 600s (10 minutes). Set timeout to 0 for infinite.
	Stdin             bool              `json:"stdin" example:"false"`     // Open a writable stdin pipe, fed via POST /process/{identifier}/stdin and closed via DELETE. The pipe does not survive a sandbox-api restart: the process then sees EOF.
	// URL that receives a signed process.exited webhook when the process ends for good (not on auto-restart). Requires callbackSecret. Delivered at least once: after a sandbox-api restart it can be sent again.
	CallbackURL string `json:"callbackUrl,omitempty" example:"https://example.com/hooks/process"`
	// Key the webhook is signed with (HMAC-SHA256, X-Blaxel-Signature header). At least 32 characters; required with callbackUrl. Never returned by the API.
	CallbackSecret string `json:"callbackSecret,omitempty" example:"a-random-secret-of-at-least-32-chars"`
	// Makes a retried request safe: a request with a key already used returns the process the first one started (200), waiting for it as the request asks, instead of running the command again. Same as the Idempotency-Key header, which wins when both are set and must then be equal. Up to 255 printable ASCII characters; kept as long as the process record, across sandbox-api restarts. Reusing a key with a different command, workingDir or name returns 409.
	IdempotencyKey string `json:"idempotencyKey,omitempty" example:"3f1c9a52-7d1e-4c55-9b0e-2d8c8f6a1e40"`
} // @name ProcessRequest

// ProcessResponse is the response body for a process
type ProcessResponse struct {
	PID              string `json:"pid" example:"1234" binding:"required"`
	Name             string `json:"name" example:"my-process" binding:"required"`
	Command          string `json:"command" example:"ls -la" binding:"required"`
	Status           string `json:"status" example:"running" enums:"failed,killed,stopped,running,completed" binding:"required"`
	StartedAt        string `json:"startedAt" example:"Wed, 01 Jan 2023 12:00:00 GMT" binding:"required"`                  // Start time as an HTTP date (RFC 1123, e.g. Wed, 01 Jan 2023 12:00:00 GMT)
	CompletedAt      string `json:"completedAt" example:"Wed, 01 Jan 2023 12:01:00 GMT" binding:"required"`                // Completion time, same format as startedAt. Empty string while the process runs
	ExitCode         int    `json:"exitCode" example:"0" binding:"required"`                                               // Exit status; 128+N when signal N ended the process (137 for SIGKILL), -1 when unknown
	Signal           string `json:"signal,omitempty" example:"SIGKILL"`                                                    // Signal that ended the process, when one did
	ExitReason       string `json:"exitReason,omitempty" example:"exited" enums:"exited,signal,timeout,disk_full,unknown"` // Why the process ended: exited on its own, ended by a signal, killed by its timeout, failed while the sandbox disk was full, or ended while its status could not be read. Empty while it runs
	WorkingDir       string `json:"workingDir" example:"/home/user" binding:"required"`
	Logs             string `json:"logs" example:"logs output" binding:"required"`
	Stdout           string `json:"stdout" example:"stdout output" binding:"required"`
	Stderr           string `json:"stderr" example:"stderr output" binding:"required"`
	RestartOnFailure bool   `json:"restartOnFailure" example:"true"`
	MaxRestarts      int    `json:"maxRestarts" example:"3"`
	RestartCount     int    `json:"restartCount" example:"2"`
	KeepAlive        bool   `json:"keepAlive" example:"false"` // Whether scale-to-zero is disabled for this process
	Stdin            bool   `json:"stdin" example:"false"`     // Whether the process was started with a writable stdin pipe
} // @name ProcessResponse

type ProcessResponseWithLogs struct {
	ProcessResponse
	Logs string `json:"logs" example:"logs output"`
}

// ProcessKillRequest is the request body for killing a process
type ProcessKillRequest struct {
	Signal string `json:"signal" example:"SIGTERM"`
} // @name ProcessKillRequest

// ExecuteProcess executes a process
func (h *ProcessHandler) ExecuteProcess(command string, workingDir string, name string, env map[string]string, waitForCompletion bool, timeout int, waitForPorts []int, restartOnFailure bool, maxRestarts int, keepAlive bool, stdin bool, waitTimeout ...int) (ProcessResponse, error) {
	return h.ExecuteProcessWithCallback(process.ExitCallback{}, command, workingDir, name, env, waitForCompletion, timeout, waitForPorts, restartOnFailure, maxRestarts, keepAlive, stdin, waitTimeout...)
}

// ExecuteProcessWithCallback is ExecuteProcess with a per-process exit webhook URL.
func (h *ProcessHandler) ExecuteProcessWithCallback(cb process.ExitCallback, command string, workingDir string, name string, env map[string]string, waitForCompletion bool, timeout int, waitForPorts []int, restartOnFailure bool, maxRestarts int, keepAlive bool, stdin bool, waitTimeout ...int) (ProcessResponse, error) {
	return h.ExecuteProcessWithOptions(process.StartOptions{Callback: cb}, command, workingDir, name, env, waitForCompletion, timeout, waitForPorts, restartOnFailure, maxRestarts, keepAlive, stdin, waitTimeout...)
}

// ExecuteProcessWithOptions is ExecuteProcess with an exit webhook, an
// idempotency key and an atomic name check.
func (h *ProcessHandler) ExecuteProcessWithOptions(opts process.StartOptions, command string, workingDir string, name string, env map[string]string, waitForCompletion bool, timeout int, waitForPorts []int, restartOnFailure bool, maxRestarts int, keepAlive bool, stdin bool, waitTimeout ...int) (ProcessResponse, error) {
	if keepAlive && blaxel.KeepAliveDisabled() {
		return ProcessResponse{}, ErrKeepAliveDisabled
	}
	processInfo, err := h.processManager.ExecuteProcessWithOptions(opts, command, workingDir, name, env, waitForCompletion, timeout, waitForPorts, restartOnFailure, maxRestarts, keepAlive, stdin, waitTimeout...)

	// If processInfo is nil (process failed to start), return empty response with error
	if processInfo == nil {
		return ProcessResponse{}, err
	}

	// Take one detached snapshot before serializing the lifecycle fields.
	snapshot, exists := h.processManager.GetProcessSnapshot(processInfo.PID)
	if !exists {
		return ProcessResponse{}, fmt.Errorf("process not found")
	}
	// A process can finish before this snapshot, with its in-memory output
	// already released, so the response is always read from the log files.
	output, outErr := process.ProcessLogs{}, error(nil)
	if waitForCompletion && err == nil {
		output, outErr = h.processManager.GetProcessOutput(processInfo.PID)
	}
	if !waitForCompletion || err != nil || outErr != nil {
		output = snapshot.OutputTail(process.MaxInlinedLogBytes)
	}
	snapshot.Logs, snapshot.Stdout, snapshot.Stderr = &output.Logs, &output.Stdout, &output.Stderr
	return processResponse(snapshot), err
}

// processResponse serializes only detached data, never the live ProcessInfo.
func processResponse(p process.ProcessSnapshot) ProcessResponse {
	completedAt := ""
	if p.CompletedAt != nil {
		completedAt = p.CompletedAt.Format("Mon, 02 Jan 2006 15:04:05 GMT")
	}
	return ProcessResponse{
		PID: p.PID, Name: p.Name, Command: p.Command, Status: string(p.Status),
		StartedAt:   p.StartedAt.Format("Mon, 02 Jan 2006 15:04:05 GMT"),
		CompletedAt: completedAt, ExitCode: p.ExitCode, Signal: p.Signal, ExitReason: string(p.ExitReason), WorkingDir: p.WorkingDir,
		Logs: processOutputString(p.Logs), Stdout: processOutputString(p.Stdout), Stderr: processOutputString(p.Stderr),
		RestartOnFailure: p.RestartOnFailure, MaxRestarts: p.MaxRestarts,
		RestartCount: p.RestartCount, KeepAlive: p.KeepAlive, Stdin: p.Stdin,
	}
}

// processOutputString preserves captured output and represents unavailable output
// as an empty string, matching the required-string API contract.
func processOutputString(output *string) string {
	if output == nil {
		return ""
	}
	return *output
}

// ListProcesses lists process snapshots with bounded log tails.
func (h *ProcessHandler) ListProcesses() []ProcessResponse {
	processes := h.processManager.ListProcessSnapshots()
	result := make([]ProcessResponse, 0, len(processes))
	for _, p := range processes {
		output := p.OutputTail(process.MaxInlinedLogBytes)
		p.Logs, p.Stdout, p.Stderr = &output.Logs, &output.Stdout, &output.Stderr
		result = append(result, processResponse(p))
	}
	return result
}

// GetProcess gets a coherent process snapshot by identifier (PID or name).
func (h *ProcessHandler) GetProcess(identifier string) (ProcessResponse, error) {
	p, exists := h.processManager.GetProcessSnapshot(identifier)
	if !exists {
		return ProcessResponse{}, fmt.Errorf("process not found")
	}
	output := p.OutputTail(process.MaxInlinedLogBytes)
	p.Logs, p.Stdout, p.Stderr = &output.Logs, &output.Stdout, &output.Stderr
	return processResponse(p), nil
}

// GetProcessOutput gets the output of a process
func (h *ProcessHandler) GetProcessOutput(identifier string) (process.ProcessLogs, error) {
	return h.processManager.GetProcessOutput(identifier)
}

// StopProcess stops a process
func (h *ProcessHandler) StopProcess(identifier string) error {
	return h.processManager.StopProcess(identifier)
}

// KillProcess kills a process
func (h *ProcessHandler) KillProcess(identifier string) error {
	return h.processManager.KillProcess(identifier)
}

// StreamProcessOutput streams the output of a process
func (h *ProcessHandler) StreamProcessOutput(identifier string, writer io.Writer) error {
	return h.processManager.StreamProcessOutput(identifier, writer)
}

// RemoveLogWriter removes a log writer from a process
func (h *ProcessHandler) RemoveLogWriter(identifier string, writer io.Writer) {
	_ = h.processManager.RemoveLogWriter(identifier, writer)
}

// HandleListProcesses handles GET requests to /process/
// @Summary List all processes
// @Description Get a list of all running and completed processes
// @Tags process
// @Accept json
// @Produce json
// @Success 200 {array} ProcessResponse "Process list"
// @Router /process [get]
func (h *ProcessHandler) HandleListProcesses(c *gin.Context) {
	processes := h.ListProcesses()
	h.SendJSON(c, http.StatusOK, processes)
}

// HandleExecuteCommand handles POST requests to /process/
// @Summary Execute a command
// @Description Execute a command and return process information.
// @Description
// @Description Streaming: with `Accept: application/x-ndjson` (or `Accept: text/event-stream`, kept for compatibility) the response is NDJSON (`Content-Type: application/x-ndjson`), not SSE: one JSON object per line, `{"type": "...", "data": "..."}`.
// @Description `type` is `stdout` or `stderr` (`data` is a raw output chunk, sent as soon as the process writes it, newlines included; if the process finished before any chunk was streamed, its output is sent instead as one event per line, without the newline), `keepalive` (every 5 seconds, no data), `error` (`data` is the message, ends the stream) or `result` (last event, `data` is the ProcessResponse as a JSON string).
// @Description
// @Description Idempotency: send an `Idempotency-Key` header (or the `idempotencyKey` field) to make a retry safe, for example after a gateway error that does not say whether the request reached the sandbox. A request whose key was already used returns the process the first request started, with 200 and the header `Idempotent-Replayed: true` (JSON responses only), and runs nothing. Reusing a key with a different command, workingDir or name returns 409, as does a key whose first request was cut short by a sandbox-api restart while starting its process, or whose process has left the process table because the OS gave its PID to a newer one. If the key cannot be saved, nothing is started and the response is 503.
// @Description
// @Description A name is checked atomically with the start: of two requests with the same name, only one starts while the other gets 400. The process table is saved on every start and exit, so processes stay listed across a sandbox-api restart.
// @Tags process
// @Accept json
// @Produce json
// @Produce application/x-ndjson
// @Param request body ProcessRequest true "Process execution request"
// @Param Idempotency-Key header string false "Idempotency key, up to 255 printable ASCII characters. See the idempotencyKey field."
// @Success 200 {object} ProcessResponse "Process information"
// @Failure 400 {object} ErrorResponse "Invalid request"
// @Failure 409 {object} ErrorResponse "Idempotency key already used with a different request, or its first request was interrupted by a sandbox-api restart"
// @Failure 422 {object} ErrorResponse "Unprocessable entity"
// @Failure 500 {object} ErrorResponse "Internal server error"
// @Failure 503 {object} ErrorResponse "The idempotency key could not be saved; nothing was started"
// @Failure 507 {object} ErrorResponse "No space left on device"
// @Router /process [post]
func (h *ProcessHandler) HandleExecuteCommand(c *gin.Context) {
	if wantsProcessStream(c.GetHeader("Accept")) {
		h.handleExecuteCommandStream(c)
		return
	}

	var req ProcessRequest
	if err := h.BindJSON(c, &req); err != nil {
		h.SendError(c, http.StatusBadRequest, err)
		return
	}

	if req.KeepAlive && blaxel.KeepAliveDisabled() {
		h.SendError(c, http.StatusBadRequest, ErrKeepAliveDisabled)
		return
	}

	if err := (process.ExitCallback{URL: req.CallbackURL, Secret: req.CallbackSecret}).Validate(); err != nil {
		h.SendError(c, http.StatusBadRequest, err)
		return
	}

	if req.WorkingDir != "" {
		formattedWorkingDir, err := lib.FormatPath(req.WorkingDir)
		if err != nil {
			h.SendError(c, http.StatusBadRequest, err)
			return
		}
		req.WorkingDir = formattedWorkingDir
	}

	// The name check and the idempotency key are resolved atomically with
	// the spawn, so two requests racing for a name cannot both start.
	opts, err := startOptions(c, &req)
	if err != nil {
		h.SendError(c, http.StatusBadRequest, err)
		return
	}

	audit.LogEvent(c, "process_exec", logrus.Fields{
		"command":     req.Command,
		"working-dir": req.WorkingDir,
		"stdin":       req.Stdin,
	})

	// Timeout of 0 means infinite (no auto-kill)
	// When keepAlive is true and timeout is not specified (nil) or negative, default to 600s
	timeout := 0
	if req.Timeout != nil {
		timeout = *req.Timeout
	}
	if req.KeepAlive && (req.Timeout == nil || timeout < 0) {
		timeout = 600 // Default 10 minutes
	}

	// Execute the process
	replayed := false
	opts.Replayed = &replayed
	processInfo, err := h.ExecuteProcessWithOptions(opts, req.Command, req.WorkingDir, req.Name, req.Env, req.WaitForCompletion, timeout, req.WaitForPorts, req.RestartOnFailure, req.MaxRestarts, req.KeepAlive, req.Stdin)
	if err != nil {
		status, err := startError(err)
		h.SendError(c, status, err)
		return
	}
	if replayed {
		c.Header(IdempotentReplayedHeader, "true")
	}

	h.SendJSON(c, http.StatusOK, processInfo)
}

// IdempotencyKeyHeader carries a POST /process idempotency key.
const IdempotencyKeyHeader = "Idempotency-Key"

// IdempotentReplayedHeader is set on a response that returns the process an
// earlier request with the same idempotency key started.
const IdempotentReplayedHeader = "Idempotent-Replayed"

// startOptions builds the start options of a process request: its webhook,
// its idempotency key (header or body), and the atomic name check.
func startOptions(c *gin.Context, req *ProcessRequest) (process.StartOptions, error) {
	key := req.IdempotencyKey
	if header := c.GetHeader(IdempotencyKeyHeader); header != "" {
		if key != "" && key != header {
			return process.StartOptions{}, fmt.Errorf("the %s header and the idempotencyKey field differ", IdempotencyKeyHeader)
		}
		key = header
	}
	if err := process.ValidateIdempotencyKey(key); err != nil {
		return process.StartOptions{}, err
	}
	return process.StartOptions{
		Callback:       process.ExitCallback{URL: req.CallbackURL, Secret: req.CallbackSecret},
		IdempotencyKey: key,
		UniqueName:     req.Name != "",
	}, nil
}

// startError is the status and error of a refused or failed start. A refusal
// is reported without the "failed to start process" wrapping: nothing was
// attempted, and the name conflict keeps the message it always had.
func startError(err error) (int, error) {
	var nameInUse *process.NameInUseError
	switch {
	case errors.As(err, &nameInUse):
		return http.StatusBadRequest, nameInUse
	case errors.Is(err, process.ErrIdempotencyKeyMismatch):
		return http.StatusConflict, process.ErrIdempotencyKeyMismatch
	case errors.Is(err, process.ErrIdempotencyKeyInterrupted):
		return http.StatusConflict, process.ErrIdempotencyKeyInterrupted
	case errors.Is(err, process.ErrIdempotencyKeyEvicted):
		return http.StatusConflict, process.ErrIdempotencyKeyEvicted
	case errors.Is(err, process.ErrNoSpace):
		// The disk had no room for the process: tell it apart from a bad request.
		return http.StatusInsufficientStorage, process.ErrNoSpace
	case errors.Is(err, process.ErrIdempotencyNotDurable):
		// Nothing started: the same request can be retried.
		return http.StatusServiceUnavailable, err
	default:
		return http.StatusUnprocessableEntity, err
	}
}

// wantsProcessStream reports whether the client asked for the NDJSON event
// stream. text/event-stream is accepted too: older clients send it.
func wantsProcessStream(accept string) bool {
	streamQuality, jsonQuality := 0.0, 0.0
	for _, mediaRange := range strings.Split(accept, ",") {
		mediaType, params, err := mime.ParseMediaType(strings.TrimSpace(mediaRange))
		if err != nil {
			continue
		}
		quality := 1.0
		if raw, ok := params["q"]; ok {
			quality, err = strconv.ParseFloat(raw, 64)
			if err != nil || !(quality >= 0 && quality <= 1) {
				continue
			}
		}
		switch mediaType {
		case "application/x-ndjson", "text/event-stream":
			streamQuality = max(streamQuality, quality)
		case "application/json":
			jsonQuality = max(jsonQuality, quality)
		}
	}
	// Wildcards alone retain the default JSON response; ties preserve the
	// explicit streaming preference used by existing clients.
	return streamQuality > 0 && streamQuality >= jsonQuality
}

// handleExecuteCommandStream handles streaming execution with JSON events
// Events are streamed as newline-delimited JSON: {"type": "stdout|stderr|result|error|keepalive", "data": "..."}
func (h *ProcessHandler) handleExecuteCommandStream(c *gin.Context) {
	var req ProcessRequest
	if err := h.BindJSON(c, &req); err != nil {
		h.SendError(c, http.StatusBadRequest, err)
		return
	}

	if req.KeepAlive && blaxel.KeepAliveDisabled() {
		h.SendError(c, http.StatusBadRequest, ErrKeepAliveDisabled)
		return
	}

	if err := (process.ExitCallback{URL: req.CallbackURL, Secret: req.CallbackSecret}).Validate(); err != nil {
		h.SendError(c, http.StatusBadRequest, err)
		return
	}

	if req.WorkingDir != "" {
		formattedWorkingDir, err := lib.FormatPath(req.WorkingDir)
		if err != nil {
			h.SendError(c, http.StatusBadRequest, err)
			return
		}
		req.WorkingDir = formattedWorkingDir
	}

	opts, err := startOptions(c, &req)
	if err != nil {
		h.SendError(c, http.StatusBadRequest, err)
		return
	}
	// The response is committed as a 200 before the start, so a refusal is
	// checked first to get its status code. The start checks again atomically;
	// a request losing that race gets an error event instead.
	if err := h.processManager.CheckStart(opts, req.Command, req.WorkingDir, req.Name); err != nil {
		status, err := startError(err)
		h.SendError(c, status, err)
		return
	}

	audit.LogEvent(c, "process_exec_stream", logrus.Fields{
		"command":     req.Command,
		"working-dir": req.WorkingDir,
		"stdin":       req.Stdin,
	})

	// Timeout of 0 means infinite (no auto-kill)
	// When keepAlive is true and timeout is not specified (nil) or negative, default to 600s
	timeout := 0
	if req.Timeout != nil {
		timeout = *req.Timeout
	}
	if req.KeepAlive && (req.Timeout == nil || timeout < 0) {
		timeout = 600 // Default 10 minutes
	}

	// Set headers for streaming JSON events
	c.Writer.Header().Set("Content-Type", "application/x-ndjson")
	c.Writer.Header().Set("Cache-Control", "no-cache")
	c.Writer.Header().Set("Connection", "keep-alive")
	c.Writer.Header().Set("X-Accel-Buffering", "no")
	c.Writer.Flush()

	// Create JSON stream writer
	jw := &JSONStreamWriter{gin: c}

	// Execute the process without waiting for completion (we'll handle waiting ourselves)
	processInfo, err := h.ExecuteProcessWithOptions(opts, req.Command, req.WorkingDir, req.Name, req.Env, false, timeout, req.WaitForPorts, req.RestartOnFailure, req.MaxRestarts, req.KeepAlive, req.Stdin)
	if err != nil {
		jw.WriteEvent("error", err.Error())
		return
	}

	// Stream process output using JSON writer
	err = h.StreamProcessOutput(processInfo.PID, jw)
	if err != nil {
		jw.WriteEvent("error", err.Error())
		return
	}

	// Wait until the process is done or the client disconnects
	proc, exists := h.processManager.GetProcessByIdentifier(processInfo.PID)
	if !exists {
		return
	}

	// Start keepalive ticker to prevent connection timeout
	keepaliveTicker := time.NewTicker(5 * time.Second)
	defer keepaliveTicker.Stop()

	for {
		select {
		case <-c.Request.Context().Done():
			h.RemoveLogWriter(processInfo.PID, jw)
			return
		case <-proc.Finished:
			// The final run exited and its terminal state has been published.
			goto done
		case <-keepaliveTicker.C:
			// Send keepalive message to prevent connection timeout
			jw.WriteEvent("keepalive", "")
		}
	}
done:

	// Detach the writer before reading final content
	h.RemoveLogWriter(processInfo.PID, jw)

	// Get final process info (now includes stdout, stderr, logs)
	finalProcessInfo, err := h.GetProcess(processInfo.PID)
	if err != nil {
		jw.WriteEvent("error", err.Error())
		return
	}

	// For very fast commands, streaming might not have sent anything
	// Check if we need to send the final output (compare with what jw received)
	if !jw.HasSentData() {
		// No streaming data was sent, send the final output now
		if finalProcessInfo.Stdout != "" {
			lines := strings.Split(finalProcessInfo.Stdout, "\n")
			for _, line := range lines {
				if line != "" {
					jw.WriteEvent("stdout", line)
				}
			}
		}
		if finalProcessInfo.Stderr != "" {
			lines := strings.Split(finalProcessInfo.Stderr, "\n")
			for _, line := range lines {
				if line != "" {
					jw.WriteEvent("stderr", line)
				}
			}
		}
	}

	// Send final result as JSON event
	resultJSON, err := json.Marshal(finalProcessInfo)
	if err != nil {
		jw.WriteEvent("error", err.Error())
		return
	}
	jw.WriteEvent("result", string(resultJSON))
}

// HandleGetProcessLogs handles GET requests to /process/{identifier}/logs
// @Summary Get process logs
// @Description Get the stdout and stderr output of a process
// @Tags process
// @Accept json
// @Produce json
// @Param identifier path string true "Process identifier (PID or name)"
// @Success 200 {object} process.ProcessLogs "Process logs"
// @Failure 404 {object} ErrorResponse "Process not found"
// @Failure 422 {object} ErrorResponse "Unprocessable entity"
// @Failure 500 {object} ErrorResponse "Internal server error"
// @Router /process/{identifier}/logs [get]
func (h *ProcessHandler) HandleGetProcessLogs(c *gin.Context) {
	identifier, err := h.GetPathParam(c, "identifier")
	if err != nil {
		h.SendError(c, http.StatusBadRequest, err)
		return
	}

	audit.LogEvent(c, "process_logs_access", logrus.Fields{})

	logs, err := h.GetProcessOutput(identifier)
	if err != nil {
		h.SendError(c, http.StatusNotFound, err)
		return
	}

	h.SendJSON(c, http.StatusOK, logs)
}

// Response headers of GET /process/{identifier}/logs/raw.
const (
	headerLogOffset    = "X-Log-Offset"
	headerLogSize      = "X-Log-Size"
	headerLogRetained  = "X-Log-Retained-Offset"
	headerLogTruncated = "X-Log-Truncated"
	headerProcStatus   = "X-Process-Status"
)

// HandleGetProcessLogsRaw handles GET requests to /process/{identifier}/logs/raw
// @Summary Read a range of process output
// @Description Returns the raw bytes of one output stream of a process, read from its log file, with no size cap other than what the sandbox retains. GET /process/{identifier} and /wait inline only the last 64 KB of each stream and GET /process/{identifier}/logs the last 4 MB; this endpoint returns everything retained, or the range asked for.
// @Description Offsets are absolute: offset N is the Nth byte the stream ever produced. Read a long output in pieces, or follow a running process, by asking for the next range at X-Log-Offset plus the length of the body. Once X-Process-Status is no longer `running` and the offset reaches X-Log-Size, the output is complete.
// @Description The sandbox keeps the last 32 MB of each stream at most, and less when many processes share the guest's memory: output before X-Log-Retained-Offset is gone. A request for an offset before it starts at X-Log-Retained-Offset instead and sets X-Log-Truncated.
// @Description A process started with restartOnFailure has a supervisor notice line written to stdout before each automatic restart, as in GET /process/{identifier}/logs, and the raw stdout carries it at the same offsets. The NDJSON stream reports the same notice as a `restart` record, apart from the output.
// @Tags process
// @Produce octet-stream,json
// @Param identifier path string true "Process identifier (PID or name)"
// @Param stream query string false "Output stream: stdout (default) or stderr" Enums(stdout, stderr)
// @Param offset query integer false "Absolute offset of the first byte to return. Defaults to the first retained byte."
// @Param limit query integer false "Most bytes to return. Absent or 0: everything up to the current end of the output."
// @Success 200 {string} string "Raw output bytes. Headers: X-Log-Offset (offset of the first byte returned), X-Log-Size (bytes the stream has produced), X-Log-Retained-Offset (first byte still held), X-Log-Truncated (true when the requested offset was no longer held), X-Process-Status (status when the range was read)"
// @Failure 400 {object} ErrorResponse "Invalid stream, offset or limit"
// @Failure 404 {object} ErrorResponse "Process or its output not found"
// @Failure 416 {object} ErrorResponse "Offset past the end of the output; X-Log-Size holds its size"
// @Router /process/{identifier}/logs/raw [get]
func (h *ProcessHandler) HandleGetProcessLogsRaw(c *gin.Context) {
	identifier, err := h.GetPathParam(c, "identifier")
	if err != nil {
		h.SendError(c, http.StatusBadRequest, err)
		return
	}

	stream := c.DefaultQuery("stream", "stdout")
	offset, err := nonNegativeQuery(c, "offset", -1)
	if err != nil {
		h.SendError(c, http.StatusBadRequest, err)
		return
	}
	limit, err := nonNegativeQuery(c, "limit", 0)
	if err != nil {
		h.SendError(c, http.StatusBadRequest, err)
		return
	}

	audit.LogEvent(c, "process_logs_access", logrus.Fields{})

	// Browser clients only see the range headers if they are exposed.
	c.Header("Access-Control-Expose-Headers", strings.Join([]string{
		headerLogOffset, headerLogSize, headerLogRetained, headerLogTruncated, headerProcStatus,
	}, ", "))

	r, err := h.processManager.OpenOutputRange(identifier, stream, offset, limit)
	switch {
	case errors.Is(err, process.ErrUnknownOutputStream):
		h.SendError(c, http.StatusBadRequest, err)
		return
	case errors.Is(err, process.ErrOffsetPastEnd):
		c.Header(headerLogSize, strconv.FormatInt(r.Size, 10))
		c.Header(headerLogRetained, strconv.FormatInt(r.Retained, 10))
		h.SendError(c, http.StatusRequestedRangeNotSatisfiable, err)
		return
	case err != nil:
		h.SendError(c, http.StatusNotFound, err)
		return
	}
	defer r.File.Close()

	c.Header(headerLogOffset, strconv.FormatInt(r.Offset, 10))
	c.Header(headerLogSize, strconv.FormatInt(r.Size, 10))
	c.Header(headerLogRetained, strconv.FormatInt(r.Retained, 10))
	c.Header(headerLogTruncated, strconv.FormatBool(r.Truncated))
	c.Header(headerProcStatus, string(r.Status))
	c.Header("Cache-Control", "no-store")
	c.Header("Content-Type", "application/octet-stream")
	c.Header("Content-Length", strconv.FormatInt(r.Length, 10))
	c.Status(http.StatusOK)

	// Straight from the file to the socket: the range is never held in memory.
	if _, err := io.CopyN(c.Writer, r.File, r.Length); err != nil && c.Request.Context().Err() == nil {
		logrus.WithError(err).Debug("Failed to send a process output range")
	}
}

// nonNegativeQuery parses an optional non-negative integer query parameter.
func nonNegativeQuery(c *gin.Context, name string, fallback int64) (int64, error) {
	raw := c.Query(name)
	if raw == "" {
		return fallback, nil
	}
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || n < 0 {
		return 0, fmt.Errorf("%s must be a non-negative integer", name)
	}
	return n, nil
}

// HandleGetProcessLogsStream handles GET requests to /process/{identifier}/logs/stream
// @Summary Stream process logs in real time
// @Description Streams the stdout and stderr output of a process in real time: the output so far, then live output as the process writes it. Closes when the process exits or the client disconnects.
// @Description By default, output is plain text with `stdout:` or `stderr:` prefixes at the start of each source stream's lines. Partial lines (e.g. prompts) are sent without waiting for a newline; their continuations have no new prefix. The other stream is not held back while a line is incomplete, and chronological order across stdout and stderr is not guaranteed.
// @Description This format does not provide unambiguous framing: output from the other stream, or a `[keepalive]` marker sent every 30 seconds, can appear inside an unfinished line. A later continuation can therefore lack a prefix identifying its source. Do not rely on this text stream to reconstruct stdout and stderr separately; request NDJSON for source-preserving streaming, or use GET /process/{identifier}/logs for separate output snapshots.
// @Tags process
// @Description With `Accept: application/x-ndjson`, each line is a JSON object with `type` (`stdout`, `stderr`, `keepalive`, `restart`, `truncated`, or `error`) and optional `data`. Output records retain source identity and original bytes, including partial lines and newlines, for both retained history and live output. For `encoding: "base64"`, decode `data` before concatenating bytes per source; this occurs for binary data or a UTF-8 character split across chunks. Chunk boundaries are arbitrary and ordering is collection order, not a strict chronology across streams.
// @Description `keepalive` has no output data. A quiet active stream sends an initial keepalive after attachment so clients can receive the response before sending stdin; subsequent keepalives are sent every 30 seconds. `restart` carries a supervisor restart notice, not process output. `truncated` reports a retention or slow-reader gap and must not be appended to stdout/stderr. `error` reports a streaming failure. The connection ends after the final process exit, including automatic restarts; there is no `result` record. Older processes without structured history return HTTP 409 for NDJSON; their text stream remains available.
// @Produce plain,application/x-ndjson
// @Param identifier path string true "Process identifier (PID or name)"
// @Param Accept header string false "Explicit application/x-ndjson opts into structured records; absent or wildcard Accept retains text/plain. Supported explicit media types honor q weights, preferring NDJSON on a tie."
// @Success 200 {string} string "Process output as prefixed text or NDJSON records"
// @Failure 404 {object} ErrorResponse "Process not found"
// @Failure 409 {object} ErrorResponse "Structured history unavailable for this older process"
// @Failure 400 {object} ErrorResponse "Invalid process identifier"
// @Failure 500 {object} ErrorResponse "Internal server error"
// @Router /process/{identifier}/logs/stream [get]
func (h *ProcessHandler) HandleGetProcessLogsStream(c *gin.Context) {
	identifier, err := h.GetPathParam(c, "identifier")
	if err != nil {
		h.SendError(c, http.StatusBadRequest, err)
		return
	}

	// Capture the process once: a reused name must not attach or detach a
	// different process while the response is being streamed.
	proc, exists := h.processManager.GetProcessByIdentifier(identifier)
	if !exists {
		h.SendError(c, http.StatusNotFound, fmt.Errorf("process not found"))
		return
	}
	ndjson := wantsLogNDJSON(c.GetHeader("Accept"))
	c.Writer.Header().Add("Vary", "Accept")
	if ndjson && !proc.SupportsStructuredLogs() {
		h.SendError(c, http.StatusConflict, process.ErrLegacyLogFormat)
		return
	}

	if err := proc.WaitForLogCollector(c.Request.Context()); err != nil {
		if c.Request.Context().Err() == nil {
			h.SendError(c, http.StatusInternalServerError, err)
		}
		return
	}

	audit.LogEvent(c, "process_logs_stream", logrus.Fields{})
	contentType := "text/plain; charset=utf-8"
	if ndjson {
		contentType = "application/x-ndjson"
	}
	c.Header("Content-Type", contentType)
	c.Header("Cache-Control", "no-cache")
	c.Header("Connection", "keep-alive")
	c.Header("X-Accel-Buffering", "no")
	c.Writer.Flush()

	rw := &ResponseWriter{gin: c}
	var writer io.Writer = rw
	var jw *logJSONStreamWriter
	if ndjson {
		jw = &logJSONStreamWriter{ResponseWriter: rw}
		writer = jw
	}
	defer func() {
		// Close first so any in-flight writer observes cancellation before
		// detaching, and no keepalive can access a returned Gin context.
		rw.Close()
		h.processManager.RemoveLogWriterForProcess(proc, writer)
	}()

	if err := h.processManager.StreamProcessOutputForProcess(proc, writer); err != nil {
		if jw != nil {
			_, _ = jw.WriteEvent("error", err.Error())
		} else {
			_, _ = rw.Write([]byte("[error: " + err.Error() + "]\n"))
		}
		return
	}

	// Some HTTP/2 intermediaries hold body-free response headers. Open a quiet
	// NDJSON stream with a control record so clients can then send stdin.
	if jw != nil && !rw.HasSentData() {
		select {
		case <-proc.Finished:
		default:
			if _, err := jw.WriteEvent("keepalive", ""); err != nil {
				return
			}
		}
	}

	streamStart := time.Now()
	select {
	case <-proc.Finished:
		logStreamEnd(identifier, "process_finished", streamStart, rw)
	case <-c.Request.Context().Done():
		logStreamEnd(identifier, "client_disconnected", streamStart, rw)
	}
}

// logStreamEnd records why a log stream ended. Without it a stream that ends
// because the client hung up is indistinguishable from one that ends because
// the process finished: both return 200 (the status was fixed when the headers
// went out, at the first log line) and neither leaves a trace. Three separate
// customer investigations came down to guessing which of the two happened.
func logStreamEnd(identifier, reason string, start time.Time, rw *ResponseWriter) {
	logrus.WithFields(logrus.Fields{
		"process":    identifier,
		"reason":     reason,
		"duration":   time.Since(start).Round(time.Millisecond).String(),
		"bytes_sent": rw.BytesSent(),
		"source":     "process_logs_stream",
	}).Info("Log stream ended")
}

// HandleStopProcess handles DELETE requests to /process/{identifier}
// @Summary Stop a process
// @Description Request graceful termination. Poll GET /process/{identifier} until terminal status confirms the managed process has exited.
// @Tags process
// @Accept json
// @Produce json
// @Param identifier path string true "Process identifier (PID or name)"
// @Success 200 {object} SuccessResponse "Process stop requested"
// @Failure 404 {object} ErrorResponse "Process not found"
// @Failure 422 {object} ErrorResponse "Unprocessable entity"
// @Failure 500 {object} ErrorResponse "Internal server error"
// @Router /process/{identifier} [delete]
func (h *ProcessHandler) HandleStopProcess(c *gin.Context) {
	identifier, err := h.GetPathParam(c, "identifier")
	if err != nil {
		h.SendError(c, http.StatusBadRequest, err)
		return
	}

	audit.LogEvent(c, "process_stop", logrus.Fields{})

	err = h.StopProcess(identifier)
	if err != nil {
		h.SendError(c, http.StatusNotFound, err)
		return
	}

	h.SendJSON(c, http.StatusOK, gin.H{"message": "Process stop requested"})
}

// HandleKillProcess handles DELETE requests to /process/{identifier}/kill
// @Summary Kill a process
// @Description Request forceful termination. Poll GET /process/{identifier} until terminal status confirms the managed process has exited.
// @Tags process
// @Accept json
// @Produce json
// @Param identifier path string true "Process identifier (PID or name)"
// @Success 200 {object} SuccessResponse "Process kill requested"
// @Failure 404 {object} ErrorResponse "Process not found"
// @Failure 422 {object} ErrorResponse "Unprocessable entity"
// @Failure 500 {object} ErrorResponse "Internal server error"
// @Router /process/{identifier}/kill [delete]
func (h *ProcessHandler) HandleKillProcess(c *gin.Context) {
	identifier, err := h.GetPathParam(c, "identifier")
	if err != nil {
		h.SendError(c, http.StatusBadRequest, err)
		return
	}

	audit.LogEvent(c, "process_kill", logrus.Fields{})

	err = h.KillProcess(identifier)
	if err != nil {
		h.SendError(c, http.StatusNotFound, err)
		return
	}

	h.SendJSON(c, http.StatusOK, gin.H{"message": "Process kill requested"})
}

// maxStdinBody caps one stdin write. Callers stream stdio protocols one message
// at a time, so a single body this large is a bug, not a use case.
const maxStdinBody = 8 << 20

// stdinErrorStatus maps a stdin error to an HTTP status: 404 for an unknown
// process, 409 when the pipe is absent or gone, 503 when the child is not
// reading, 500 for a failed write.
func stdinErrorStatus(err error) int {
	switch {
	case errors.Is(err, process.ErrStdinNotEnabled), errors.Is(err, process.ErrStdinClosed):
		return http.StatusConflict
	case errors.Is(err, process.ErrStdinStalled):
		return http.StatusServiceUnavailable
	case strings.Contains(err.Error(), "not found"):
		return http.StatusNotFound
	default:
		return http.StatusInternalServerError
	}
}

// HandleWriteStdin handles POST requests to /process/:identifier/stdin
// @Summary Write to a process's stdin
// @Description Write the raw request body to the stdin of a process started with "stdin": true. Bytes are forwarded verbatim, so include the trailing newline your protocol expects. Sequential requests keep their order; each body is written atomically with respect to other writers. The pipe does not survive a sandbox-api restart: once it is gone this returns 409 and the process must be restarted.
// @Tags process
// @Accept octet-stream
// @Produce json
// @Param identifier path string true "Process identifier (PID or name)"
// @Param body body string true "Raw bytes to write"
// @Success 200 {object} SuccessResponse "Bytes written"
// @Failure 404 {object} ErrorResponse "Process not found"
// @Failure 409 {object} ErrorResponse "Process has no stdin, or stdin is closed"
// @Failure 413 {object} ErrorResponse "Body over 8 MiB"
// @Failure 500 {object} ErrorResponse "Write failed"
// @Failure 503 {object} ErrorResponse "Process stopped reading its stdin"
// @Router /process/{identifier}/stdin [post]
func (h *ProcessHandler) HandleWriteStdin(c *gin.Context) {
	identifier, err := h.GetPathParam(c, "identifier")
	if err != nil {
		h.SendError(c, http.StatusBadRequest, err)
		return
	}
	data, err := io.ReadAll(http.MaxBytesReader(c.Writer, c.Request.Body, maxStdinBody))
	if err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			h.SendError(c, http.StatusRequestEntityTooLarge, err)
		} else {
			h.SendError(c, http.StatusBadRequest, err)
		}
		return
	}
	// The body itself may carry secrets, so only its size is audited.
	audit.LogEvent(c, "process_stdin_write", logrus.Fields{"identifier": identifier, "bytes": len(data)})
	if err := h.processManager.WriteStdin(identifier, data); err != nil {
		h.SendError(c, stdinErrorStatus(err), err)
		return
	}
	h.SendJSON(c, http.StatusOK, gin.H{"message": "Bytes written to stdin"})
}

// HandleCloseStdin handles DELETE requests to /process/:identifier/stdin
// @Summary Close a process's stdin
// @Description Send EOF to the process by closing its stdin pipe. Idempotent. For stdio protocols such as MCP this is the clean shutdown path.
// @Tags process
// @Produce json
// @Param identifier path string true "Process identifier (PID or name)"
// @Success 200 {object} SuccessResponse "Stdin closed"
// @Failure 404 {object} ErrorResponse "Process not found"
// @Failure 409 {object} ErrorResponse "Process has no stdin"
// @Router /process/{identifier}/stdin [delete]
func (h *ProcessHandler) HandleCloseStdin(c *gin.Context) {
	identifier, err := h.GetPathParam(c, "identifier")
	if err != nil {
		h.SendError(c, http.StatusBadRequest, err)
		return
	}
	audit.LogEvent(c, "process_stdin_close", logrus.Fields{"identifier": identifier})
	if err := h.processManager.CloseStdin(identifier); err != nil {
		h.SendError(c, stdinErrorStatus(err), err)
		return
	}
	h.SendJSON(c, http.StatusOK, gin.H{"message": "Stdin closed"})
}

// HandleGetProcess handles GET requests to /process/:identifier
// @Summary Get process by identifier
// @Description Get information about a process by its PID or name
// @Tags process
// @Accept json
// @Produce json
// @Param identifier path string true "Process identifier (PID or name)"
// @Success 200 {object} ProcessResponse "Process information"
// @Failure 404 {object} ErrorResponse "Process not found"
// @Router /process/{identifier} [get]
func (h *ProcessHandler) HandleGetProcess(c *gin.Context) {
	identifier, err := h.GetPathParam(c, "identifier")
	if err != nil {
		h.SendError(c, http.StatusBadRequest, err)
		return
	}

	processInfo, err := h.GetProcess(identifier)
	if err != nil {
		h.SendError(c, http.StatusNotFound, err)
		return
	}

	h.SendJSON(c, http.StatusOK, processInfo)
}

const (
	// Both sit just under the gateway's 120s cut on held requests (ENG-5387).
	// Measured on dev: a 119s wait answers, a 120s wait never gets a response.
	defaultProcessWaitSeconds = 119
	maxProcessWaitSeconds     = 119
)

// HandleWaitProcess handles GET requests to /process/:identifier/wait
// @Summary Wait for a process to finish
// @Description Hold the request until the process is over for good (no restart to come) or the timeout expires, then return the process like GET /process/{identifier}. A process still running after the timeout comes back with status running: call again. Replaces polling GET /process/{identifier}.
// @Tags process
// @Accept json
// @Produce json
// @Param identifier path string true "Process identifier (PID or name)"
// @Param timeout query integer false "Seconds to wait (default and max 119; larger values are capped)"
// @Success 200 {object} ProcessResponse "Process information"
// @Failure 400 {object} ErrorResponse "Invalid timeout"
// @Failure 404 {object} ErrorResponse "Process not found"
// @Router /process/{identifier}/wait [get]
func (h *ProcessHandler) HandleWaitProcess(c *gin.Context) {
	identifier, err := h.GetPathParam(c, "identifier")
	if err != nil {
		h.SendError(c, http.StatusBadRequest, err)
		return
	}
	timeout, err := strconv.Atoi(h.GetQueryParam(c, "timeout", strconv.Itoa(defaultProcessWaitSeconds)))
	if err != nil || timeout < 0 {
		h.SendError(c, http.StatusBadRequest, fmt.Errorf("timeout must be a non-negative integer of seconds"))
		return
	}
	timeout = min(timeout, maxProcessWaitSeconds)

	pid, finished, ok := h.processManager.FinishedChannel(identifier)
	if !ok {
		h.SendError(c, http.StatusNotFound, fmt.Errorf("process not found"))
		return
	}
	timer := time.NewTimer(time.Duration(timeout) * time.Second)
	defer timer.Stop()
	select {
	case <-finished:
	case <-timer.C:
	case <-c.Request.Context().Done():
		return // client gone, nobody to answer
	}

	processInfo, err := h.GetProcess(pid)
	if err != nil {
		h.SendError(c, http.StatusNotFound, err)
		return
	}
	h.SendJSON(c, http.StatusOK, processInfo)
}

// ResponseWriter is a custom writer for SSE responses that also flushes after each write
type ResponseWriter struct {
	gin       *gin.Context
	closed    bool
	sentData  bool // Track if any data was sent
	bytesSent int  // Total bytes written to the client, for the stream-end log
	mu        sync.Mutex
}

// Write writes data to the buffer and flushes to the client in a safe manner
func (w *ResponseWriter) Write(data []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.closed {
		return 0, fmt.Errorf("writer closed")
	}

	select {
	case <-w.gin.Request.Context().Done():
		w.closed = true
		return 0, fmt.Errorf("client connection closed")
	default:
	}

	// Track that we've sent data
	if len(data) > 0 {
		w.sentData = true
	}

	// Write data as-is (no SSE wrapping)
	n, err := w.gin.Writer.Write(data)
	if err != nil {
		w.closed = true
		return 0, err
	}
	w.bytesSent += n
	w.gin.Writer.Flush()
	return n, nil
}

// BytesSent reports how much was written to the client so far.
func (w *ResponseWriter) BytesSent() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.bytesSent
}

// HasSentData returns true if any data was sent
func (w *ResponseWriter) HasSentData() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.sentData
}

// Close marks the writer as closed to prevent further writes
func (w *ResponseWriter) Close() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.closed = true
}

// LogStreamContext lets collector handoff and replay honor client cancellation.
func (w *ResponseWriter) LogStreamContext() context.Context {
	return w.gin.Request.Context()
}

// JSONStreamWriter wraps a writer and formats output as JSON events
// Used by handleExecuteCommandStream for structured streaming output
type JSONStreamWriter struct {
	gin      *gin.Context
	closed   bool
	sentData bool // Track if any stdout/stderr data was sent
	mu       sync.Mutex
}

// StreamEvent represents a JSON streaming event
type StreamEvent struct {
	Type string `json:"type"`
	Data string `json:"data,omitempty"`
}

func (w *JSONStreamWriter) LogStreamContext() context.Context {
	return w.gin.Request.Context()
}

// IsJSONStreamWriter is a marker method to identify JSON stream writers
func (w *JSONStreamWriter) IsJSONStreamWriter() bool {
	return true
}

// WriteEvent writes a JSON event to the stream
func (w *JSONStreamWriter) WriteEvent(eventType string, data string) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.closed {
		return 0, fmt.Errorf("writer closed")
	}

	select {
	case <-w.gin.Request.Context().Done():
		w.closed = true
		return 0, fmt.Errorf("client connection closed")
	default:
	}

	// Track if we've sent any stdout/stderr data
	if eventType == "stdout" || eventType == "stderr" {
		w.sentData = true
	}

	event := StreamEvent{Type: eventType, Data: data}
	eventJSON, err := json.Marshal(event)
	if err != nil {
		return 0, err
	}
	eventJSON = append(eventJSON, '\n')

	n, err := w.gin.Writer.Write(eventJSON)
	if err != nil {
		w.closed = true
		return 0, err
	}
	w.gin.Writer.Flush()
	return n, nil
}

// HasSentData returns true if any stdout/stderr data was sent
func (w *JSONStreamWriter) HasSentData() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.sentData
}

// Write implements io.Writer - writes raw data as stdout event
func (w *JSONStreamWriter) Write(data []byte) (int, error) {
	return w.WriteEvent("stdout", string(data))
}

// Close marks the writer as closed
func (w *JSONStreamWriter) Close() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.closed = true
}
