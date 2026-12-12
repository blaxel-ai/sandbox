package handler

import (
	stdjson "encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
)

func postProcess(t *testing.T, h *ProcessHandler, body, key, accept string) *httptest.ResponseRecorder {
	t.Helper()
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.POST("/process", h.HandleExecuteCommand)
	req := httptest.NewRequest(http.MethodPost, "/process", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if key != "" {
		req.Header.Set(IdempotencyKeyHeader, key)
	}
	if accept != "" {
		req.Header.Set("Accept", accept)
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

func TestExecuteCommandIdempotencyKey(t *testing.T) {
	useTempLogDir(t)
	t.Setenv("SANDBOX_STATE_FILE", filepath.Join(t.TempDir(), "state.json"))
	h := NewProcessHandler()

	first := postProcess(t, h, `{"command":"sleep 30","name":"idem-http"}`, "http-key-1", "")
	if first.Code != http.StatusOK {
		t.Fatalf("first: %d %s", first.Code, first.Body.String())
	}
	var started ProcessResponse
	if err := stdjson.Unmarshal(first.Body.Bytes(), &started); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = h.KillProcess(started.PID) })
	if first.Header().Get(IdempotentReplayedHeader) != "" {
		t.Fatal("first request marked as replayed")
	}

	t.Run("a retry returns the same process", func(t *testing.T) {
		// The body field is the same key as the header.
		w := postProcess(t, h, `{"command":"sleep 30","name":"idem-http","idempotencyKey":"http-key-1"}`, "", "")
		if w.Code != http.StatusOK {
			t.Fatalf("retry: %d %s", w.Code, w.Body.String())
		}
		var again ProcessResponse
		if err := stdjson.Unmarshal(w.Body.Bytes(), &again); err != nil {
			t.Fatal(err)
		}
		if again.PID != started.PID {
			t.Fatalf("retry started pid %s, first was %s", again.PID, started.PID)
		}
		if w.Header().Get(IdempotentReplayedHeader) != "true" {
			t.Fatal("retry not marked as replayed")
		}
	})

	t.Run("a retry is not refused for its own running name", func(t *testing.T) {
		body := `{"command":"sleep 1","name":"idem-stream"}`
		if w := postProcess(t, h, body, "http-key-stream", ""); w.Code != http.StatusOK {
			t.Fatalf("first: %d %s", w.Code, w.Body.String())
		}
		// Streamed, the retry attaches to the running process until it ends.
		w := postProcess(t, h, body, "http-key-stream", "application/x-ndjson")
		if w.Code != http.StatusOK || strings.Contains(w.Body.String(), `"type":"error"`) || !strings.Contains(w.Body.String(), `"type":"result"`) {
			t.Fatalf("stream retry: %d %s", w.Code, w.Body.String())
		}
	})

	t.Run("the key reused for another command is a conflict", func(t *testing.T) {
		for _, accept := range []string{"", "application/x-ndjson"} {
			w := postProcess(t, h, `{"command":"sleep 31","name":"idem-http"}`, "http-key-1", accept)
			if w.Code != http.StatusConflict {
				t.Fatalf("accept %q: %d %s", accept, w.Code, w.Body.String())
			}
		}
	})

	t.Run("the name of a running process is still refused with 400", func(t *testing.T) {
		for _, accept := range []string{"", "application/x-ndjson"} {
			w := postProcess(t, h, `{"command":"sleep 30","name":"idem-http"}`, "", accept)
			if w.Code != http.StatusBadRequest {
				t.Fatalf("accept %q: %d %s", accept, w.Code, w.Body.String())
			}
			want := `process with name 'idem-http' already exists and is running`
			if !strings.Contains(w.Body.String(), want) {
				t.Fatalf("accept %q: body %s, want %q", accept, w.Body.String(), want)
			}
		}
	})

	t.Run("header and body keys must agree", func(t *testing.T) {
		w := postProcess(t, h, `{"command":"true","idempotencyKey":"a"}`, "b", "")
		if w.Code != http.StatusBadRequest {
			t.Fatalf("%d %s", w.Code, w.Body.String())
		}
	})

	t.Run("an invalid key is a bad request", func(t *testing.T) {
		w := postProcess(t, h, `{"command":"true","idempotencyKey":"has space"}`, "", "")
		if w.Code != http.StatusBadRequest {
			t.Fatalf("%d %s", w.Code, w.Body.String())
		}
	})

	t.Run("a retry with waitForCompletion waits for the first run", func(t *testing.T) {
		body := `{"command":"sleep 1; echo done","waitForCompletion":true}`
		w := postProcess(t, h, body, "http-key-wait", "")
		if w.Code != http.StatusOK {
			t.Fatalf("first: %d %s", w.Code, w.Body.String())
		}
		retry := postProcess(t, h, body, "http-key-wait", "")
		var p ProcessResponse
		if err := stdjson.Unmarshal(retry.Body.Bytes(), &p); err != nil {
			t.Fatal(err)
		}
		if retry.Code != http.StatusOK || p.Status != "completed" || !strings.Contains(p.Logs, "done") {
			t.Fatalf("retry: %d status %s logs %q", retry.Code, p.Status, p.Logs)
		}
	})
}

// A streamed response is committed as a 200 before the start, so a key that
// cannot be saved must be reported before that, with the documented 503.
func TestStreamedKeyedStartWithoutStorageIs503(t *testing.T) {
	useTempLogDir(t)
	blocker := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(blocker, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SANDBOX_STATE_FILE", filepath.Join(blocker, "state.json"))
	h := NewProcessHandler()
	for _, accept := range []string{"", "application/x-ndjson"} {
		w := postProcess(t, h, `{"command":"true"}`, "no-storage", accept)
		if w.Code != http.StatusServiceUnavailable {
			t.Fatalf("accept %q: %d %s", accept, w.Code, w.Body.String())
		}
	}
}
