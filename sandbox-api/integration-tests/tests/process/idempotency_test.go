package tests

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/blaxel-ai/sandbox-api/integration_tests/common"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The customer case behind these tests: a gateway answered a POST /process
// with a 502 after it had reached sandbox-api, the client retried, and the
// command ran twice. Each command here appends one line to its own file, so
// the line count is the number of times it ran.

const (
	idempotencyKeyHeader     = "Idempotency-Key"
	idempotentReplayedHeader = "Idempotent-Replayed"
)

type startResult struct {
	status   int
	pid      string
	name     string
	replayed bool
	body     string
}

// startWithKey sends POST /process with key in the Idempotency-Key header
// ("" sends none).
func startWithKey(t *testing.T, key string, request map[string]interface{}) startResult {
	t.Helper()
	res, err := sendStart(key, request)
	require.NoError(t, err)
	return res
}

// sendStart is startWithKey for other goroutines, which must not call t.FailNow.
func sendStart(key string, request map[string]interface{}) (startResult, error) {
	headers := map[string]string{}
	if key != "" {
		headers[idempotencyKeyHeader] = key
	}
	resp, err := makeRequestWithHeaders(http.MethodPost, "/process", request, headers)
	if err != nil {
		return startResult{}, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return startResult{}, err
	}
	res := startResult{
		status:   resp.StatusCode,
		replayed: resp.Header.Get(idempotentReplayedHeader) == "true",
		body:     string(raw),
	}
	var parsed struct {
		PID  string `json:"pid"`
		Name string `json:"name"`
	}
	if json.Unmarshal(raw, &parsed) == nil {
		res.pid, res.name = parsed.PID, parsed.Name
	}
	return res, nil
}

// startConcurrently sends the same start from n goroutines at once.
func startConcurrently(t *testing.T, n int, key string, request map[string]interface{}) []startResult {
	t.Helper()
	results := make([]startResult, n)
	errs := make([]error, n)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range results {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			results[i], errs[i] = sendStart(key, request)
		}(i)
	}
	close(start)
	wg.Wait()
	for i, err := range errs {
		require.NoError(t, err, "caller %d", i)
	}
	return results
}

func uniqueMarkerFile(prefix string) string {
	return fmt.Sprintf("/tmp/idem-%s-%d", prefix, time.Now().UnixNano())
}

// runCount is how many times a command ran: the lines it appended to file.
func runCount(t *testing.T, file string) int {
	t.Helper()
	out := strings.TrimSpace(runToCompletion(t, fmt.Sprintf("cat %s 2>/dev/null | wc -l", file)))
	var n int
	_, err := fmt.Sscanf(out, "%d", &n)
	require.NoError(t, err, "wc output %q", out)
	return n
}

// waitUntilDone waits for the process to leave the running state.
func waitUntilDone(t *testing.T, id string) {
	t.Helper()
	require.Eventually(t, func() bool {
		var p map[string]interface{}
		resp, err := common.MakeRequestAndParse(http.MethodGet, "/process/"+id, nil, &p)
		if err != nil || resp.StatusCode != http.StatusOK {
			return false
		}
		return p["status"] != "running"
	}, 10*time.Second, 50*time.Millisecond, "process %s did not finish", id)
}

func killProcess(t *testing.T, name string) {
	t.Helper()
	t.Cleanup(func() {
		if resp, err := common.MakeRequest(http.MethodDelete, "/process/"+name+"/kill", nil); err == nil {
			resp.Body.Close()
		}
	})
}

// A retry with the same key and body gets the first process back and does not
// run the command again.
func TestIdempotencyKeyRetryRunsTheCommandOnce(t *testing.T) {
	file := uniqueMarkerFile("retry")
	key := uniqueProcessName("idem-retry-key")
	request := map[string]interface{}{
		"command": fmt.Sprintf("echo x >> %s", file),
		"name":    uniqueProcessName("idem-retry"),
	}

	first := startWithKey(t, key, request)
	require.Equal(t, http.StatusOK, first.status, first.body)
	require.False(t, first.replayed, "the first request is not a replay")
	waitUntilDone(t, first.pid)

	retry := startWithKey(t, key, request)
	require.Equal(t, http.StatusOK, retry.status, retry.body)
	// Not fatal: the run count below is what shows a second run.
	assert.Equal(t, first.pid, retry.pid, "the retry must return the first process")
	assert.Equal(t, first.name, retry.name)
	assert.True(t, retry.replayed, "the retry must be marked %s: true", idempotentReplayedHeader)
	waitUntilDone(t, retry.pid)

	require.Equal(t, 1, runCount(t, file), "the command must run once")
}

// The same key sent with another request is refused, and nothing runs.
func TestIdempotencyKeyReusedForAnotherRequestIs409(t *testing.T) {
	file := uniqueMarkerFile("mismatch")
	key := uniqueProcessName("idem-mismatch-key")

	first := startWithKey(t, key, map[string]interface{}{"command": fmt.Sprintf("echo x >> %s", file)})
	require.Equal(t, http.StatusOK, first.status, first.body)
	waitUntilDone(t, first.pid)

	other := startWithKey(t, key, map[string]interface{}{"command": fmt.Sprintf("echo y >> %s", file)})
	assert.Equal(t, http.StatusConflict, other.status, other.body)
	if other.status == http.StatusOK {
		waitUntilDone(t, other.pid)
	}

	require.Equal(t, 1, runCount(t, file), "the refused request must not run")
}

// Concurrent requests with one key start one process, and every caller gets it.
func TestIdempotencyKeyConcurrentRetriesStartOneProcess(t *testing.T) {
	const callers = 10
	file := uniqueMarkerFile("concurrent")
	key := uniqueProcessName("idem-concurrent-key")
	request := map[string]interface{}{
		"command": fmt.Sprintf("echo x >> %s", file),
		"name":    uniqueProcessName("idem-concurrent"),
	}

	results := startConcurrently(t, callers, key, request)

	replays := 0
	for i, r := range results {
		assert.Equal(t, http.StatusOK, r.status, "caller %d: %s", i, r.body)
		assert.Equal(t, results[0].pid, r.pid, "caller %d got another process", i)
		if r.replayed {
			replays++
		}
		if r.status == http.StatusOK {
			waitUntilDone(t, r.pid)
		}
	}
	assert.Equal(t, callers-1, replays, "every caller but the first is a replay")

	require.Equal(t, 1, runCount(t, file), "the command must run once")
}

// Without a key, two concurrent starts with the same name: exactly one wins.
func TestSameNameConcurrentStartsOneWins(t *testing.T) {
	name := uniqueProcessName("idem-same-name")
	file := uniqueMarkerFile("same-name")
	killProcess(t, name)
	request := map[string]interface{}{
		"command": fmt.Sprintf("echo x >> %s; sleep 10", file),
		"name":    name,
	}

	results := startConcurrently(t, 2, "", request)

	won := 0
	for _, r := range results {
		switch r.status {
		case http.StatusOK:
			won++
		case http.StatusBadRequest:
			require.Contains(t, r.body, "already exists and is running")
		default:
			t.Fatalf("unexpected answer %d: %s", r.status, r.body)
		}
	}
	require.Equal(t, 1, won, "exactly one start must win: %+v", results)
	require.Eventually(t, func() bool { return runCount(t, file) == 1 }, 5*time.Second, 100*time.Millisecond)
}

// restartAPI kills sandbox-api the way a crash or the OOM killer would, starts
// it again with SANDBOX_API_RESTART_COMMAND, and waits until it answers.
// It skips the test when no restart command is set.
func requireRestartCommand(t *testing.T) string {
	t.Helper()
	command := os.Getenv("SANDBOX_API_RESTART_COMMAND")
	if command == "" {
		t.Skip("SANDBOX_API_RESTART_COMMAND is not set: this test needs to kill and restart sandbox-api, " +
			"so it runs alone, after the rest of the suite (see .github/workflows/test.yaml)")
	}
	return command
}

func restartAPI(t *testing.T) {
	t.Helper()
	command := requireRestartCommand(t)
	// Output goes to a file, not a pipe: the restarted sandbox-api inherits it,
	// and a pipe would keep the command from returning while it runs.
	logFile, err := os.CreateTemp("", "restart-*.log")
	require.NoError(t, err)
	defer os.Remove(logFile.Name())
	defer logFile.Close()
	cmd := exec.Command("sh", "-c", command)
	cmd.Stdout, cmd.Stderr = logFile, logFile
	err = cmd.Run()
	out, _ := os.ReadFile(logFile.Name())
	require.NoError(t, err, "restart command: %s", out)
	require.NoError(t, common.WaitForAPI(30, 500*time.Millisecond), "sandbox-api did not come back")
}

// The customer case end to end: a keyed command is running, sandbox-api dies
// and comes back, and the retry gets the same process instead of a second run.
func TestIdempotencyKeySurvivesAnAPIRestart(t *testing.T) {
	requireRestartCommand(t)
	file := uniqueMarkerFile("restart")
	key := uniqueProcessName("idem-restart-key")
	name := uniqueProcessName("idem-restart")
	killProcess(t, name)
	request := map[string]interface{}{
		"command": fmt.Sprintf("echo x >> %s; sleep 30", file),
		"name":    name,
	}

	first := startWithKey(t, key, request)
	require.Equal(t, http.StatusOK, first.status, first.body)
	require.Eventually(t, func() bool { return runCount(t, file) == 1 }, 5*time.Second, 100*time.Millisecond)

	restartAPI(t)

	var listed []map[string]interface{}
	resp, err := common.MakeRequestAndParse(http.MethodGet, "/process", nil, &listed)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	found := false
	for _, p := range listed {
		if p["name"] == name {
			found = true
			assert.Equal(t, first.pid, p["pid"])
			assert.Equal(t, "running", p["status"], "the process outlived sandbox-api and must still be running")
		}
	}
	assert.True(t, found, "GET /process must still list %s after the restart", name)

	retry := startWithKey(t, key, request)
	assert.Equal(t, http.StatusOK, retry.status, retry.body)
	assert.Equal(t, first.pid, retry.pid, "the retry after the restart must return the first process")
	assert.True(t, retry.replayed, "the retry must be marked %s: true", idempotentReplayedHeader)
	// Give a second run time to write its line before counting.
	time.Sleep(500 * time.Millisecond)

	require.Equal(t, 1, runCount(t, file), "the command must run once across the restart")
}
