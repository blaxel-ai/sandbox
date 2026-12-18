package tests

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/blaxel-ai/sandbox-api/integration_tests/common"
	"github.com/stretchr/testify/require"
)

// GET /process/{id}/logs/raw serves a stream's whole retained output, where the
// process response and /wait inline only its last 64 KB and /logs its last 4 MB.
// These tests drive it through the real API and log files.

// seqOutput is what `seq 1 n` prints.
func seqOutput(n int) string {
	var b strings.Builder
	for i := 1; i <= n; i++ {
		b.WriteString(strconv.Itoa(i))
		b.WriteByte('\n')
	}
	return b.String()
}

type rawRead struct {
	status    int
	body      []byte
	offset    int64
	size      int64
	retained  int64
	truncated string
	procState string
}

func readRaw(t *testing.T, name, query string) rawRead {
	t.Helper()
	path := "/process/" + name + "/logs/raw"
	if query != "" {
		path += "?" + query
	}
	resp, err := common.MakeRequestWithTimeout(http.MethodGet, path, nil, 30*time.Second)
	require.NoError(t, err)
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)

	header := func(key string) int64 {
		v := resp.Header.Get(key)
		if v == "" {
			return -1
		}
		n, err := strconv.ParseInt(v, 10, 64)
		require.NoError(t, err, "%s = %q", key, v)
		return n
	}
	return rawRead{
		status:    resp.StatusCode,
		body:      body,
		offset:    header("X-Log-Offset"),
		size:      header("X-Log-Size"),
		retained:  header("X-Log-Retained-Offset"),
		truncated: resp.Header.Get("X-Log-Truncated"),
		procState: resp.Header.Get("X-Process-Status"),
	}
}

func startProcess(t *testing.T, name, command string, wait bool) map[string]interface{} {
	t.Helper()
	var result map[string]interface{}
	resp, err := common.MakeRequestAndParse(http.MethodPost, "/process", map[string]interface{}{
		"command":           command,
		"name":              name,
		"waitForCompletion": wait,
	}, &result)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode, "%v", result)
	t.Cleanup(func() {
		if resp, err := common.MakeRequest(http.MethodDelete, "/process/"+name+"/kill", nil); err == nil {
			resp.Body.Close()
		}
	})
	return result
}

// A finished process' output past the inline limit comes back whole, in one
// read or in pieces, for both streams, while the process response stays capped.
func TestProcessLogsRawReturnsTheWholeOutput(t *testing.T) {
	stdout := seqOutput(50000) // 288,894 bytes
	stderr := seqOutput(20000) // 108,894 bytes
	name := uniqueProcessName("logs-raw-whole")
	startProcess(t, name, "seq 1 50000; seq 1 20000 >&2", true)

	// GET /process/{id}, which the SDKs poll to wait for a process, inlines
	// only the last 64 KB: what this endpoint exists to get past.
	var process map[string]interface{}
	resp, err := common.MakeRequestAndParse(http.MethodGet, "/process/"+name, nil, &process)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	inline, _ := process["stdout"].(string)
	require.Less(t, len(inline), 70*1024, "GET /process is expected to inline only the tail")
	require.True(t, strings.HasSuffix(stdout, inline[len(inline)-1000:]), "the inlined tail is not the end of the output")

	t.Run("whole stdout", func(t *testing.T) {
		r := readRaw(t, name, "")
		require.Equal(t, http.StatusOK, r.status, "%s", r.body)
		require.Equal(t, stdout, string(r.body))
		require.EqualValues(t, 0, r.offset)
		require.EqualValues(t, len(stdout), r.size)
		require.EqualValues(t, 0, r.retained)
		require.Equal(t, "false", r.truncated)
		require.Equal(t, "completed", r.procState)
	})

	t.Run("whole stderr", func(t *testing.T) {
		r := readRaw(t, name, "stream=stderr")
		require.Equal(t, http.StatusOK, r.status, "%s", r.body)
		require.Equal(t, stderr, string(r.body))
		require.EqualValues(t, len(stderr), r.size)
	})

	t.Run("in 64 KB pieces", func(t *testing.T) {
		var got bytes.Buffer
		offset := int64(0)
		for pieces := 0; ; pieces++ {
			require.Less(t, pieces, 10, "paging never reached the end")
			r := readRaw(t, name, fmt.Sprintf("offset=%d&limit=65536", offset))
			require.Equal(t, http.StatusOK, r.status, "%s", r.body)
			require.Equal(t, offset, r.offset)
			require.LessOrEqual(t, len(r.body), 65536)
			got.Write(r.body)
			offset += int64(len(r.body))
			if offset == r.size {
				break
			}
		}
		require.Equal(t, stdout, got.String())
	})

	t.Run("a range in the middle", func(t *testing.T) {
		r := readRaw(t, name, "offset=100000&limit=1234")
		require.Equal(t, http.StatusOK, r.status, "%s", r.body)
		require.Equal(t, stdout[100000:101234], string(r.body))
		require.EqualValues(t, 100000, r.offset)
	})

	t.Run("at the end", func(t *testing.T) {
		r := readRaw(t, name, fmt.Sprintf("offset=%d", len(stdout)))
		require.Equal(t, http.StatusOK, r.status, "%s", r.body)
		require.Empty(t, r.body)
	})

	t.Run("past the end", func(t *testing.T) {
		r := readRaw(t, name, fmt.Sprintf("offset=%d", len(stdout)+1))
		require.Equal(t, http.StatusRequestedRangeNotSatisfiable, r.status, "%s", r.body)
		require.EqualValues(t, len(stdout), r.size)
	})
}

// A running process is followed by asking for the next range at the offset
// already read, until its status is no longer running and the offset reaches
// the size: the bytes read that way are exactly what it printed.
func TestProcessLogsRawFollowsARunningProcess(t *testing.T) {
	name := uniqueProcessName("logs-raw-follow")
	startProcess(t, name, "for i in 1 2 3 4 5; do seq $((i*10000)) $((i*10000+9999)); sleep 1; done", false)

	var want strings.Builder
	for i := 1; i <= 5; i++ {
		for n := i * 10000; n <= i*10000+9999; n++ {
			want.WriteString(strconv.Itoa(n))
			want.WriteByte('\n')
		}
	}

	var got bytes.Buffer
	offset := int64(0)
	sawRunning := false
	deadline := time.Now().Add(30 * time.Second)
	for {
		require.True(t, time.Now().Before(deadline), "never read the whole output; got %d bytes", got.Len())
		r := readRaw(t, name, fmt.Sprintf("offset=%d", offset))
		require.Equal(t, http.StatusOK, r.status, "%s", r.body)
		require.Equal(t, offset, r.offset)
		got.Write(r.body)
		offset += int64(len(r.body))
		if r.procState == "running" {
			sawRunning = true
		} else if offset == r.size {
			require.Equal(t, "completed", r.procState)
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	require.True(t, sawRunning, "the process finished before the first read; nothing was followed")
	require.Equal(t, want.String(), got.String())
}

func TestProcessLogsRawRejectsBadRequests(t *testing.T) {
	name := uniqueProcessName("logs-raw-errors")
	startProcess(t, name, "echo hello", true)

	for _, query := range []string{"stream=stdin", "offset=-1", "offset=abc", "limit=-5"} {
		r := readRaw(t, name, query)
		require.Equal(t, http.StatusBadRequest, r.status, "%s: %s", query, r.body)
	}

	r := readRaw(t, uniqueProcessName("logs-raw-missing"), "")
	require.Equal(t, http.StatusNotFound, r.status, "%s", r.body)
	var body map[string]interface{}
	require.NoError(t, json.Unmarshal(r.body, &body), "a missing process answers JSON, unlike a sandbox without the route: %s", r.body)
}
