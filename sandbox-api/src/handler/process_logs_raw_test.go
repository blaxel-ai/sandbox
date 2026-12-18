package handler

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
)

func rawLogsRequest(t *testing.T, h *ProcessHandler, path string) *httptest.ResponseRecorder {
	t.Helper()
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.GET("/process/:identifier/logs/raw", h.HandleGetProcessLogsRaw)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
	return w
}

func headerInt(t *testing.T, w *httptest.ResponseRecorder, name string) int64 {
	t.Helper()
	n, err := strconv.ParseInt(w.Header().Get(name), 10, 64)
	if err != nil {
		t.Fatalf("header %s = %q: %v", name, w.Header().Get(name), err)
	}
	return n
}

// The inlined output stops at the last 64 KB of each stream; the raw endpoint
// must return all of it, and in pieces at absolute offsets.
func TestHandleGetProcessLogsRaw(t *testing.T) {
	useTempLogDir(t)
	h := NewProcessHandler()

	// 300 KB on stdout, well past the 64 KB the process response inlines, and
	// a short stderr.
	const lines = 3000
	p, err := h.ExecuteProcess(`i=0; while [ $i -lt 3000 ]; do printf '%099d\n' $i; i=$((i+1)); done; echo oops >&2`,
		"", "raw-logs", nil, true, 30, nil, false, 0, false, false)
	if err != nil {
		t.Fatal(err)
	}
	var want bytes.Buffer
	for i := 0; i < lines; i++ {
		want.WriteString(padded(i))
	}

	if got, _ := h.GetProcess(p.PID); int64(len(got.Stdout)) >= int64(want.Len()) {
		t.Fatalf("expected the inlined stdout to be cut, got %d bytes", len(got.Stdout))
	}

	t.Run("whole stdout by default", func(t *testing.T) {
		w := rawLogsRequest(t, h, "/process/"+p.PID+"/logs/raw")
		if w.Code != http.StatusOK {
			t.Fatalf("status %d: %s", w.Code, w.Body.String())
		}
		if !bytes.Equal(w.Body.Bytes(), want.Bytes()) {
			t.Fatalf("got %d bytes, want %d", w.Body.Len(), want.Len())
		}
		if headerInt(t, w, "X-Log-Offset") != 0 || headerInt(t, w, "X-Log-Size") != int64(want.Len()) {
			t.Fatalf("headers %v", w.Header())
		}
		if w.Header().Get("X-Log-Truncated") != "false" || w.Header().Get("X-Process-Status") != "completed" {
			t.Fatalf("headers %v", w.Header())
		}
	})

	t.Run("pages reassemble the whole output", func(t *testing.T) {
		var got bytes.Buffer
		offset := int64(0)
		for pages := 0; ; pages++ {
			if pages > 10 {
				t.Fatal("too many pages")
			}
			w := rawLogsRequest(t, h, "/process/raw-logs/logs/raw?offset="+strconv.FormatInt(offset, 10)+"&limit=65536")
			if w.Code != http.StatusOK {
				t.Fatalf("status %d: %s", w.Code, w.Body.String())
			}
			if headerInt(t, w, "X-Log-Offset") != offset {
				t.Fatalf("page starts at %s, asked %d", w.Header().Get("X-Log-Offset"), offset)
			}
			if w.Body.Len() > 65536 {
				t.Fatalf("page of %d bytes is over the limit", w.Body.Len())
			}
			got.Write(w.Body.Bytes())
			offset += int64(w.Body.Len())
			if offset == headerInt(t, w, "X-Log-Size") {
				break
			}
		}
		if !bytes.Equal(got.Bytes(), want.Bytes()) {
			t.Fatalf("reassembled %d bytes, want %d", got.Len(), want.Len())
		}
	})

	t.Run("stderr", func(t *testing.T) {
		w := rawLogsRequest(t, h, "/process/"+p.PID+"/logs/raw?stream=stderr")
		if w.Code != http.StatusOK || w.Body.String() != "oops\n" {
			t.Fatalf("status %d: %q", w.Code, w.Body.String())
		}
	})

	t.Run("offset at the end is empty", func(t *testing.T) {
		w := rawLogsRequest(t, h, "/process/"+p.PID+"/logs/raw?offset="+strconv.Itoa(want.Len()))
		if w.Code != http.StatusOK || w.Body.Len() != 0 {
			t.Fatalf("status %d, %d bytes", w.Code, w.Body.Len())
		}
	})

	t.Run("offset past the end", func(t *testing.T) {
		w := rawLogsRequest(t, h, "/process/"+p.PID+"/logs/raw?offset="+strconv.Itoa(want.Len()+1))
		if w.Code != http.StatusRequestedRangeNotSatisfiable {
			t.Fatalf("status %d: %s", w.Code, w.Body.String())
		}
		if headerInt(t, w, "X-Log-Size") != int64(want.Len()) {
			t.Fatalf("headers %v", w.Header())
		}
	})

	t.Run("invalid parameters", func(t *testing.T) {
		for _, query := range []string{"stream=all", "offset=-1", "limit=x"} {
			if w := rawLogsRequest(t, h, "/process/"+p.PID+"/logs/raw?"+query); w.Code != http.StatusBadRequest {
				t.Errorf("%s: status %d", query, w.Code)
			}
		}
	})

	t.Run("unknown process", func(t *testing.T) {
		if w := rawLogsRequest(t, h, "/process/no-such-process/logs/raw"); w.Code != http.StatusNotFound {
			t.Fatalf("status %d", w.Code)
		}
	})
}

// A running process is followed by asking again from where the last read ended.
func TestHandleGetProcessLogsRawFollowsARunningProcess(t *testing.T) {
	useTempLogDir(t)
	h := NewProcessHandler()

	p, err := h.ExecuteProcess("echo first; sleep 2; echo second", "", "raw-follow", nil, false, 0, nil, false, 0, false, false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = h.KillProcess(p.PID) })

	var got bytes.Buffer
	offset := int64(0)
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		w := rawLogsRequest(t, h, "/process/"+p.PID+"/logs/raw?offset="+strconv.FormatInt(offset, 10))
		if w.Code != http.StatusOK {
			t.Fatalf("status %d: %s", w.Code, w.Body.String())
		}
		got.Write(w.Body.Bytes())
		offset += int64(w.Body.Len())
		if w.Header().Get("X-Process-Status") != "running" && offset == headerInt(t, w, "X-Log-Size") {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if got.String() != "first\nsecond\n" {
		t.Fatalf("followed output %q", got.String())
	}
}

func padded(i int) string {
	s := strconv.Itoa(i)
	for len(s) < 99 {
		s = "0" + s
	}
	return s + "\n"
}

// A process started with restartOnFailure gets a supervisor notice in stdout
// before each automatic restart, as GET /process/{identifier}/logs always had.
// The raw stream reads the same file: it carries the same notice at the same
// offsets, so a client switching from /logs to ranged reads sees the same text.
func TestHandleGetProcessLogsRawKeepsRestartNotices(t *testing.T) {
	useTempLogDir(t)
	h := NewProcessHandler()

	marker := t.TempDir() + "/ran"
	command := `if [ -e ` + marker + ` ]; then printf def; exit 0; fi; touch ` + marker + `; printf abc; exit 1`
	p, err := h.ExecuteProcess(command, "", "raw-restart", nil, true, 30, nil, true, 1, false, false)
	if err != nil {
		t.Fatal(err)
	}
	if p.RestartCount != 1 || p.Status != "completed" {
		t.Fatalf("restarts %d, status %s", p.RestartCount, p.Status)
	}

	const notice = "\n[Process failed with exit code 1. Attempting restart 1/1...]\n"
	want := "abc" + notice + "def"
	logs, err := h.GetProcessOutput(p.PID)
	if err != nil {
		t.Fatal(err)
	}
	if logs.Stdout != want {
		t.Fatalf("/logs stdout %q, want %q", logs.Stdout, want)
	}

	w := rawLogsRequest(t, h, "/process/"+p.PID+"/logs/raw")
	if w.Code != http.StatusOK || w.Body.String() != want {
		t.Fatalf("status %d: %q, want %q", w.Code, w.Body.String(), want)
	}
	if headerInt(t, w, "X-Log-Size") != int64(len(want)) {
		t.Fatalf("headers %v", w.Header())
	}

	// The second run's output starts right after the notice.
	after := strconv.Itoa(len("abc" + notice))
	w = rawLogsRequest(t, h, "/process/"+p.PID+"/logs/raw?offset="+after)
	if w.Code != http.StatusOK || w.Body.String() != "def" {
		t.Fatalf("status %d: %q", w.Code, w.Body.String())
	}
}
