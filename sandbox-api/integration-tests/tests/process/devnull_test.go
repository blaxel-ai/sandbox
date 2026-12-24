package tests

import (
	"net/http"
	"os"
	"testing"

	"github.com/blaxel-ai/sandbox-api/integration_tests/common"
	"github.com/stretchr/testify/require"
)

// startAndWait starts command, waits for it, and returns the HTTP status
// and the decoded body.
func startAndWait(t *testing.T, command string) (int, map[string]any) {
	t.Helper()
	resp, err := common.MakeRequest(http.MethodPost, "/process", map[string]any{
		"command":           command,
		"waitForCompletion": true,
		"timeout":           10,
	})
	require.NoError(t, err, "POST /process %q", command)
	defer resp.Body.Close()
	var body map[string]any
	_ = common.ParseJSONResponse(resp, &body)
	return resp.StatusCode, body
}

// A workload that deletes /dev/null must not stop the API from starting
// processes: each start used to fail with 422 "open /dev/null: no such file
// or directory" until the sandbox restarted.
//
// The test deletes the /dev/null of the machine the API runs on, so it runs
// only when DEVNULL_CONTAINER_TEST=1 says that machine is a throwaway
// container. CI's integration jobs run the API on the runner itself, so they
// leave it unset; a separate step runs it against a container.
func TestProcessStartsAfterDevNullIsDeleted(t *testing.T) {
	if os.Getenv("DEVNULL_CONTAINER_TEST") != "1" {
		t.Skip("deletes /dev/null where the API runs; set DEVNULL_CONTAINER_TEST=1 against an API in a throwaway container")
	}
	if os.Getenv("WORKLOAD_USER") != "" {
		t.Skip("an unprivileged workload user cannot delete /dev/null")
	}

	for _, tc := range []struct{ name, breakIt string }{
		{"deleted", "rm -f /dev/null"},
		// What a shell leaves behind once the node is gone.
		{"replaced by a regular file", "rm -f /dev/null && echo junk > /dev/null"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			status, body := startAndWait(t, tc.breakIt)
			require.Equal(t, http.StatusOK, status, "breaking /dev/null: %v", body)
			require.Equal(t, float64(0), body["exitCode"], "breaking /dev/null: %v", body)

			status, body = startAndWait(t, "echo ok")
			require.Equal(t, http.StatusOK, status, "start after /dev/null was %s: %v", tc.name, body)
			require.Equal(t, "ok\n", body["logs"])

			// A child reading stdin gets EOF at once instead of hanging.
			status, body = startAndWait(t, "cat")
			require.Equal(t, http.StatusOK, status, "cat: %v", body)
			require.Equal(t, float64(0), body["exitCode"], "cat: %v", body)
			require.Equal(t, "", body["logs"])

			// /dev/null is the null device again: mode 666, char 1:3.
			status, body = startAndWait(t, "test -c /dev/null && stat -c %a:%t:%T /dev/null")
			require.Equal(t, http.StatusOK, status, "stat: %v", body)
			require.Equal(t, "666:1:3\n", body["logs"], "/dev/null after the start: %v", body)
		})
	}
}
