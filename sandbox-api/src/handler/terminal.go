package handler

import (
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/sirupsen/logrus"

	"github.com/blaxel-ai/sandbox-api/src/handler/terminal"
	"github.com/blaxel-ai/sandbox-api/src/lib/audit"
)

var (
	terminalHandlerInstance *TerminalHandler
	terminalHandlerOnce     sync.Once
)

// GetTerminalHandler returns the singleton terminal handler instance
func GetTerminalHandler() *TerminalHandler {
	terminalHandlerOnce.Do(func() {
		terminalHandlerInstance = NewTerminalHandler()
	})
	return terminalHandlerInstance
}

// TerminalHandler handles terminal WebSocket connections
type TerminalHandler struct {
	*BaseHandler
	upgrader websocket.Upgrader
}

// NewTerminalHandler creates a new terminal handler
func NewTerminalHandler() *TerminalHandler {
	return &TerminalHandler{
		BaseHandler: NewBaseHandler(),
		upgrader: websocket.Upgrader{
			ReadBufferSize:  1024,
			WriteBufferSize: 1024,
			CheckOrigin: func(r *http.Request) bool {
				return true // Allow all origins for sandbox use
			},
		},
	}
}

// terminalOutputDroppedReason is sent, as an "error" message and as the close
// reason, to a client that fell so far behind that output was dropped for it.
// Reconnecting with the same sessionId replays the buffered output, which
// holds only the last 100 KiB: enough to restore the screen, not to recover
// everything that was missed.
const terminalOutputDroppedReason = "output dropped: client too slow, reconnect to resync"

// TerminalMessage represents a message to/from the terminal
type TerminalMessage struct {
	Type string `json:"type"` // "input", "output", "resize"
	Data string `json:"data,omitempty"`
	Cols uint16 `json:"cols,omitempty"`
	Rows uint16 `json:"rows,omitempty"`
}

// terminalEscapeState tracks which ANSI/VT escape sequence the parser is inside.
type terminalEscapeState int

const (
	termEscNone  terminalEscapeState = iota // normal input
	termEscStart                            // saw ESC, type not yet known
	termEscCSI                              // inside CSI sequence (ESC [)
	termEscOSC                              // inside OSC sequence (ESC ])
	termEscOSCST                            // saw ESC inside OSC (possible ST = ESC \)
)

// terminalCommandBuffer reconstructs typed commands from raw PTY input bytes.
// It uses a state machine to correctly skip CSI (ESC [), OSC (ESC ]), and
// two-character escape sequences so that no payload bytes leak into the
// reconstructed command string.
type terminalCommandBuffer struct {
	buf   strings.Builder
	state terminalEscapeState
}

// feed processes raw PTY input and returns any completed commands (submitted via Enter).
func (cb *terminalCommandBuffer) feed(data []byte) []string {
	var commands []string
	for _, b := range data {
		switch cb.state {
		case termEscNone:
			switch b {
			case 0x1b: // ESC — start of escape sequence
				cb.state = termEscStart
			case 0x7f, 0x08: // DEL / Backspace
				s := cb.buf.String()
				if len(s) > 0 {
					cb.buf.Reset()
					cb.buf.WriteString(s[:len(s)-1])
				}
			case '\r', '\n': // Enter — flush current command
				if cmd := strings.TrimSpace(cb.buf.String()); cmd != "" {
					commands = append(commands, cmd)
				}
				cb.buf.Reset()
			default:
				if b >= 0x20 { // printable ASCII / UTF-8 continuation bytes
					cb.buf.WriteByte(b)
				}
			}
		case termEscStart:
			switch b {
			case '[':
				cb.state = termEscCSI // CSI sequence
			case ']':
				cb.state = termEscOSC // OSC sequence
			default:
				cb.state = termEscNone // two-char escape sequence — done
			}
		case termEscCSI:
			// CSI final byte is in range 0x40–0x7E (@–~)
			if b >= 0x40 && b <= 0x7e {
				cb.state = termEscNone
			}
			// intermediate/parameter bytes: keep consuming
		case termEscOSC:
			switch b {
			case 0x07: // BEL terminates OSC
				cb.state = termEscNone
			case 0x1b: // possible ST (ESC \)
				cb.state = termEscOSCST
			}
			// other bytes are OSC payload — consume without buffering
		case termEscOSCST:
			// ESC \ = String Terminator, ends the OSC sequence
			// Any other byte is a new escape sequence intro
			switch b {
			case '\\':
				cb.state = termEscNone
			case '[':
				cb.state = termEscCSI
			case ']':
				cb.state = termEscOSC
			default:
				cb.state = termEscNone
			}
		}
	}
	return commands
}

func (h *TerminalHandler) HandleTerminalPage(c *gin.Context) {
	c.Header("Content-Type", "text/html; charset=utf-8")
	c.String(http.StatusOK, terminal.GetTerminalHTML())
}

func (h *TerminalHandler) HandleTerminalWS(c *gin.Context) {
	// Parse query parameters
	cols := uint16(80)
	rows := uint16(24)
	if colsStr := c.Query("cols"); colsStr != "" {
		if v, err := strconv.ParseUint(colsStr, 10, 16); err == nil {
			cols = uint16(v)
		}
	}
	if rowsStr := c.Query("rows"); rowsStr != "" {
		if v, err := strconv.ParseUint(rowsStr, 10, 16); err == nil {
			rows = uint16(v)
		}
	}
	shell := c.Query("shell")
	workingDir := c.Query("workingDir")
	sessionId := c.DefaultQuery("sessionId", "default")

	// Capture identity before WebSocket upgrade (headers available only on HTTP request)
	id := audit.GetIdentity(c)

	audit.LogEvent(c, "terminal_connect", logrus.Fields{
		"session-id":  sessionId,
		"shell":       shell,
		"working-dir": workingDir,
	})

	// Upgrade HTTP connection to WebSocket
	conn, err := h.upgrader.Upgrade(c.Writer, c.Request, nil)
	if err != nil {
		logrus.Errorf("Failed to upgrade WebSocket: %v", err)
		return
	}

	// Get or reconnect to a persistent terminal session
	manager := terminal.GetSessionManager()
	ms, isNew, err := manager.GetOrCreate(sessionId, shell, workingDir, nil, cols, rows)
	if err != nil {
		logrus.Errorf("Failed to create terminal session: %v", err)
		_ = conn.WriteJSON(TerminalMessage{
			Type: "error",
			Data: err.Error(),
		})
		conn.Close()
		return
	}

	// Subscribe to terminal output, with the history up to that point.
	sub, buffered := ms.SubscribeWithReplay()

	// Bound replay as well as subsequent output for unresponsive clients.
	_ = conn.SetWriteDeadline(time.Now().Add(5 * time.Second))

	// The replay and the output goroutine below share one carry, in that
	// order: the goroutine starts after the replay is written.
	var carry utf8Carry

	// Replay buffered output so the client sees the full terminal history.
	// For a new session this is typically empty or just the initial prompt.
	// For a reconnection this restores the terminal state.
	if replay := carry.next(buffered); len(replay) > 0 {
		_ = conn.WriteJSON(TerminalMessage{
			Type: "output",
			Data: string(replay),
		})
	}

	// On reconnection, resize to match the new client's dimensions
	if !isNew && cols > 0 && rows > 0 {
		_ = ms.Resize(cols, rows)
	}

	// Channel to signal when to stop, with sync.Once to prevent double-close panic
	done := make(chan struct{})
	var closeOnce sync.Once
	closeDone := func() {
		closeOnce.Do(func() {
			close(done)
		})
	}

	// Only the output goroutine writes after replay. Closing the underlying
	// connection also releases the input goroutine blocked in ReadMessage.
	var wg sync.WaitGroup
	wg.Add(1)

	// Read from subscriber channel and send to WebSocket
	go func() {
		defer wg.Done()
		defer conn.Close()
		defer func() {
			if r := recover(); r != nil {
				logrus.Errorf("Terminal WS output goroutine panic: %v", r)
			}
			closeDone()
		}()

		// Every write gets its own deadline: a client that keeps reading is
		// never cut off, however far behind it is; one that stops is.
		writeMessage := func(msg TerminalMessage) error {
			if err := conn.SetWriteDeadline(time.Now().Add(5 * time.Second)); err != nil {
				return err
			}
			return conn.WriteJSON(msg)
		}
		writeOutput := func(data []byte) error {
			data = carry.next(data)
			if len(data) == 0 {
				return nil
			}
			return writeMessage(TerminalMessage{Type: "output", Data: string(data)})
		}
		// drainAndClose writes the queued output, then closes the connection
		// with code and reason, preceded by an "error" message unless the
		// shell exited normally.
		drainAndClose := func(code int, reason string) {
			for {
				select {
				case data := <-sub.Ch:
					if err := writeOutput(data); err != nil {
						return
					}
				default:
					if rest := carry.flush(); len(rest) > 0 {
						if err := writeMessage(TerminalMessage{Type: "output", Data: string(rest)}); err != nil {
							return
						}
					}
					if code != websocket.CloseNormalClosure {
						if err := writeMessage(TerminalMessage{Type: "error", Data: reason}); err != nil {
							return
						}
					}
					_ = conn.WriteControl(websocket.CloseMessage,
						websocket.FormatCloseMessage(code, reason), time.Now().Add(5*time.Second))
					return
				}
			}
		}
		for {
			select {
			case data, ok := <-sub.Ch:
				if !ok {
					return
				}
				if err := writeOutput(data); err != nil {
					return
				}
			case <-done:
				return
			case <-ms.Done():
				// A subscriber is dropped before Done, never after: if both
				// are ready, the client must still learn that output is missing.
				select {
				case <-sub.Dropped():
					drainAndClose(websocket.CloseTryAgainLater, terminalOutputDroppedReason)
					return
				default:
				}
				// No more output is published after Done. Drain queued output
				// before signalling normal session completion.
				drainAndClose(websocket.CloseNormalClosure, "Shell exited")
				return
			case <-sub.Dropped():
				// Output after what is queued will not reach this client: say
				// so, so that it reconnects and resyncs from the replay.
				drainAndClose(websocket.CloseTryAgainLater, terminalOutputDroppedReason)
				return
			}
		}
	}()

	// Cleanup in correct order: stop goroutine -> wait for last write ->
	// close connection -> unsubscribe.  Using a single defer guarantees
	// this ordering regardless of which return path is taken.
	defer func() {
		audit.LogEventDirect(id, "terminal_disconnect", logrus.Fields{
			"session-id": sessionId,
		})
		closeDone()
		wg.Wait()
		conn.Close()
		ms.Unsubscribe(sub)
	}()

	// cmdBuf tracks the line currently being typed to reconstruct commands for audit logs.
	var cmdBuf terminalCommandBuffer

	// Read from WebSocket and write to PTY
	for {
		select {
		case <-done:
			return
		default:
		}

		_, message, err := conn.ReadMessage()
		if err != nil {
			return
		}

		var msg TerminalMessage
		if err := json.Unmarshal(message, &msg); err != nil {
			logrus.Warnf("Invalid terminal message: %v", err)
			continue
		}

		switch msg.Type {
		case "input":
			data := []byte(msg.Data)
			for _, cmd := range cmdBuf.feed(data) {
				audit.LogEventDirect(id, "terminal_command", logrus.Fields{
					"session-id": sessionId,
					"command":    cmd,
				})
			}
			if _, err := ms.Write(data); err != nil {
				logrus.Warnf("Failed to write to PTY: %v", err)
			}
		case "resize":
			if msg.Cols > 0 && msg.Rows > 0 {
				if err := ms.Resize(msg.Cols, msg.Rows); err != nil {
					logrus.Warnf("Failed to resize PTY: %v", err)
				}
			}
		}
	}
}
