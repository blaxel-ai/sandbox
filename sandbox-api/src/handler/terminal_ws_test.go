package handler

import (
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
)

// TestTerminalWS_SlowClientGetsAllOutput floods the terminal while the client
// is not reading: output must be held back, not dropped.
func TestTerminalWS_SlowClientGetsAllOutput(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.GET("/terminal/ws", NewTerminalHandler().HandleTerminalWS)
	srv := httptest.NewServer(r)
	t.Cleanup(srv.Close)

	url := "ws" + strings.TrimPrefix(srv.URL, "http") + "/terminal/ws?shell=/bin/sh&sessionId=ws-slow-" + t.Name()
	conn, _, err := websocket.DefaultDialer.Dial(url, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	// 6.9 MB: more than the socket buffers and the subscriber channel hold.
	// Below 1000000, which BSD seq prints as 1e+06.
	const last = 999999
	cmd := fmt.Sprintf("stty -echo; seq 1 %d; exit\n", last)
	if err := conn.WriteJSON(TerminalMessage{Type: "input", Data: cmd}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(3 * time.Second)

	var out strings.Builder
	_ = conn.SetReadDeadline(time.Now().Add(60 * time.Second))
	for {
		var msg TerminalMessage
		if err := conn.ReadJSON(&msg); err != nil {
			if !websocket.IsCloseError(err, websocket.CloseNormalClosure) {
				t.Fatalf("read after %d bytes: %v", out.Len(), err)
			}
			break
		}
		if msg.Type != "output" {
			t.Fatalf("unexpected %q message: %s", msg.Type, msg.Data)
		}
		out.WriteString(msg.Data)
	}

	var want strings.Builder
	for i := 1; i <= last; i++ {
		fmt.Fprintf(&want, "%d\n", i)
	}
	// The PTY may add carriage returns of its own: compare lines only.
	if got := strings.ReplaceAll(out.String(), "\r", ""); !strings.Contains(got, want.String()) {
		t.Fatalf("output lost: got %d bytes, want the %d bytes of seq", out.Len(), want.Len())
	}
}

// TestTerminalWS_SplitUTF8Character writes a box-drawing character in two
// PTY writes: the client must get the character, not U+FFFD (AGI-86).
func TestTerminalWS_SplitUTF8Character(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.GET("/terminal/ws", NewTerminalHandler().HandleTerminalWS)
	srv := httptest.NewServer(r)
	t.Cleanup(srv.Close)

	url := "ws" + strings.TrimPrefix(srv.URL, "http") + "/terminal/ws?shell=/bin/sh&sessionId=ws-utf8-" + t.Name()
	conn, _, err := websocket.DefaultDialer.Dial(url, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	// "─" is E2 94 80. The sleep makes the PTY hand over the first two bytes
	// on their own.
	cmd := `stty -echo; printf 'A\342\224'; sleep 0.3; printf '\200B\n'; exit` + "\n"
	if err := conn.WriteJSON(TerminalMessage{Type: "input", Data: cmd}); err != nil {
		t.Fatal(err)
	}

	var out strings.Builder
	_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	for {
		var msg TerminalMessage
		if err := conn.ReadJSON(&msg); err != nil {
			if !websocket.IsCloseError(err, websocket.CloseNormalClosure) {
				t.Fatalf("read: %v", err)
			}
			break
		}
		if msg.Type == "output" {
			out.WriteString(msg.Data)
		}
	}
	if got := out.String(); !strings.Contains(got, "A─B") || strings.ContainsRune(got, utf8.RuneError) {
		t.Fatalf("want A─B without U+FFFD, got %q", got)
	}
}
