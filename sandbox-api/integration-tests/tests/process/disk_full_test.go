package tests

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/blaxel-ai/sandbox-api/integration_tests/common"
	"github.com/stretchr/testify/require"
)

// These tests fill a real filesystem: the one that holds the API's process log
// directory, named by DISK_FULL_DIR. They need a small, disposable filesystem
// there (CI mounts a tmpfs) and an API instance of their own, because while the
// disk is full every other process start would fail too. Without DISK_FULL_DIR
// they are skipped.

const diskFullDirEnv = "DISK_FULL_DIR"

type diskFullProcess struct {
	Name       string `json:"name"`
	Status     string `json:"status"`
	ExitCode   int    `json:"exitCode"`
	ExitReason string `json:"exitReason"`
	Signal     string `json:"signal"`
	Logs       string `json:"logs"`
}

func diskFullDir(t *testing.T) string {
	t.Helper()
	dir := os.Getenv(diskFullDirEnv)
	if dir == "" {
		t.Skipf("%s is not set: these tests need a disposable filesystem to fill", diskFullDirEnv)
	}
	return dir
}

func freeBytes(t *testing.T, dir string) int64 {
	t.Helper()
	var st syscall.Statfs_t
	require.NoError(t, syscall.Statfs(dir, &st))
	return int64(uint64(st.Bavail) * uint64(st.Bsize))
}

// fillDisk grows path until about leave bytes are free on its filesystem.
func fillDisk(t *testing.T, path string, leave int64) {
	t.Helper()
	dir := filepath.Dir(path)
	grow := freeBytes(t, dir) - leave
	if grow <= 0 {
		return
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o666)
	require.NoError(t, err)
	defer f.Close()
	if out, err := exec.Command("fallocate", "-o", fmt.Sprint(fileSize(t, path)), "-l", fmt.Sprint(grow), path).CombinedOutput(); err != nil {
		// No fallocate: write the bytes out.
		t.Logf("fallocate failed (%v: %s), writing zeros instead", err, out)
		chunk := make([]byte, 64<<10)
		for grow > 0 {
			n := int64(len(chunk))
			if grow < n {
				n = grow
			}
			_, err := f.Write(chunk[:n])
			require.NoError(t, err)
			grow -= n
		}
	}
	require.NoError(t, f.Sync())
	t.Logf("filled %s: %d bytes free", dir, freeBytes(t, dir))
}

func fileSize(t *testing.T, path string) int64 {
	t.Helper()
	info, err := os.Stat(path)
	require.NoError(t, err)
	return info.Size()
}

// startDiskFullProcess starts command and returns the HTTP status and body.
func startDiskFullProcess(t *testing.T, name, command string, wait bool) (int, []byte) {
	t.Helper()
	response, err := common.MakeRequestWithTimeout(http.MethodPost, "/process", map[string]interface{}{
		"name": name, "command": command, "waitForCompletion": wait,
	}, 30*time.Second)
	require.NoError(t, err)
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	require.NoError(t, err)
	return response.StatusCode, body
}

func readDiskFullProcess(t *testing.T, name string) diskFullProcess {
	t.Helper()
	response, err := common.MakeRequest(http.MethodGet, "/process/"+name, nil)
	require.NoError(t, err)
	defer response.Body.Close()
	require.Equal(t, http.StatusOK, response.StatusCode)
	var p diskFullProcess
	require.NoError(t, json.NewDecoder(response.Body).Decode(&p))
	return p
}

func waitDiskFullProcessEnd(t *testing.T, name string) diskFullProcess {
	t.Helper()
	var p diskFullProcess
	require.Eventually(t, func() bool {
		p = readDiskFullProcess(t, name)
		return p.Status != "running"
	}, 20*time.Second, 50*time.Millisecond, "process %s did not end", name)
	return p
}

func uniqueName(prefix string) string {
	return fmt.Sprintf("%s-%d", prefix, time.Now().UnixNano())
}

// TestDiskFull runs its steps in order on one filesystem: full, nearly full,
// filled by the process itself, then freed.
func TestDiskFull(t *testing.T) {
	dir := diskFullDir(t)
	filler := filepath.Join(dir, "disk-full-test-filler")
	big := filepath.Join(dir, "disk-full-test-big")
	// The filler must go even when a step fails, or every later start on this
	// API instance gets a 507.
	cleanup := func() {
		_ = os.Remove(filler)
		_ = os.Remove(big)
	}
	cleanup()
	t.Cleanup(cleanup)

	t.Run("StartIsRefusedWith507WhenTheDiskIsFull", func(t *testing.T) {
		t.Cleanup(cleanup)
		fillDisk(t, filler, 16<<10)
		name := uniqueName("disk-full-refused")
		status, body := startDiskFullProcess(t, name, "echo should-not-run", false)
		require.Equal(t, http.StatusInsufficientStorage, status, "a start on a full disk must not succeed silently: %s", body)
		require.Contains(t, string(body), "no space left on device")
		require.Contains(t, string(body), "free up disk space")

		// Nothing was started under that name.
		response, err := common.MakeRequest(http.MethodGet, "/process/"+name, nil)
		require.NoError(t, err)
		response.Body.Close()
		require.Equal(t, http.StatusNotFound, response.StatusCode)
	})

	t.Run("CommandThatFreesSpaceStartsWhenLessThan1MiBIsFree", func(t *testing.T) {
		t.Cleanup(cleanup)
		fillDisk(t, filler, 512<<10)
		require.Less(t, freeBytes(t, dir), int64(1<<20))
		name := uniqueName("disk-full-rm")
		status, body := startDiskFullProcess(t, name, "rm -f "+filler, true)
		require.Equal(t, http.StatusOK, status, "the command that frees space must still start: %s", body)
		p := waitDiskFullProcessEnd(t, name)
		require.Equal(t, 0, p.ExitCode, "%+v", p)
		require.Equal(t, "exited", p.ExitReason)
		require.NoFileExists(t, filler)
	})

	t.Run("WriterThatHitsENOSPCReportsDiskFull", func(t *testing.T) {
		t.Cleanup(cleanup)
		fillDisk(t, filler, 4<<20)
		name := uniqueName("disk-full-writer")
		status, body := startDiskFullProcess(t, name, "dd if=/dev/zero of="+big+" bs=64k", true)
		require.Equal(t, http.StatusOK, status, "%s", body)
		p := waitDiskFullProcessEnd(t, name)
		require.Equal(t, "failed", p.Status, "%+v", p)
		require.NotEqual(t, 0, p.ExitCode, "%+v", p)
		require.Equal(t, "disk_full", p.ExitReason, "%+v", p)
		require.Empty(t, p.Signal)
	})

	t.Run("StartWorksAgainOnceSpaceIsFreed", func(t *testing.T) {
		// The previous steps cleaned up: the 507 must not stick.
		cleanup()
		name := uniqueName("disk-full-recovered")
		status, body := startDiskFullProcess(t, name, "echo recovered", true)
		require.Equal(t, http.StatusOK, status, "%s", body)
		p := waitDiskFullProcessEnd(t, name)
		require.Equal(t, "completed", p.Status, "%+v", p)
		require.Equal(t, 0, p.ExitCode)
		require.Equal(t, "exited", p.ExitReason)
		require.True(t, strings.Contains(p.Logs, "recovered"), "logs: %q", p.Logs)
	})

	for _, test := range []struct {
		name, suffix, status, signal string
		exitCode                     int
	}{
		{"SIGKILL", "/kill", "killed", "SIGKILL", 137},
		{"SIGTERM", "", "stopped", "SIGTERM", 143},
	} {
		t.Run("KilledProcessReports"+test.name, func(t *testing.T) {
			name := uniqueName("disk-full-signal")
			// exec: sleep itself must be the process the signal ends. A shell left
			// as the parent may trap SIGTERM and exit 143 on its own.
			status, body := startDiskFullProcess(t, name, "exec sleep 300", false)
			require.Equal(t, http.StatusOK, status, "%s", body)
			t.Cleanup(func() {
				if r, err := common.MakeRequest(http.MethodDelete, "/process/"+name+"/kill", nil); err == nil {
					r.Body.Close()
				}
			})
			require.Eventually(t, func() bool { return readDiskFullProcess(t, name).Status == "running" }, 5*time.Second, 20*time.Millisecond)
			response, err := common.MakeRequest(http.MethodDelete, "/process/"+name+test.suffix, nil)
			require.NoError(t, err)
			response.Body.Close()
			require.Equal(t, http.StatusOK, response.StatusCode)
			p := waitDiskFullProcessEnd(t, name)
			require.Equal(t, test.status, p.Status, "%+v", p)
			require.Equal(t, test.exitCode, p.ExitCode, "%+v", p)
			require.Equal(t, test.signal, p.Signal, "%+v", p)
			require.Equal(t, "signal", p.ExitReason, "%+v", p)
		})
	}
}
