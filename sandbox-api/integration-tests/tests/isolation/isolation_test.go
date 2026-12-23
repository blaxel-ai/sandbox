// Package tests covers BL_SANDBOX_API_ISOLATION: user workloads must not reach
// the API from inside the sandbox, while root (initrd, image entrypoints) still
// can.
//
// It needs an API started with the isolation on and BL_SANDBOX_USER set to
// WORKLOAD_USER, without BL_SANDBOX_USER_ENABLED: the isolation has to turn the
// identity on by itself. The suite runs as root, since a non-root test runner
// is exactly what the isolation refuses. It is skipped unless ISOLATION=true.
package tests

import (
	"fmt"
	"net"
	"net/http"
	"net/url"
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

func requireIsolation(t *testing.T) string {
	t.Helper()
	if os.Getenv("ISOLATION") != "true" {
		t.Skip("ISOLATION is not set: the API under test is not isolated")
	}
	if os.Geteuid() != 0 {
		t.Fatal("the isolation suite must run as root")
	}
	user := strings.TrimSpace(os.Getenv("WORKLOAD_USER"))
	require.NotEmpty(t, user, "WORKLOAD_USER must name the image USER the API was started with")
	return user
}

func apiPort(t *testing.T) string {
	t.Helper()
	u, err := url.Parse(common.GetEnv("API_BASE_URL", "http://localhost:8080"))
	require.NoError(t, err)
	return u.Port()
}

// noResponse is what probe prints when the connection was refused or reset.
const noResponse = "000"

// probe is a shell command printing the HTTP status of /health on addr.
func probe(addr string) string {
	return fmt.Sprintf("curl -s -o /dev/null -w '%%{http_code}' --max-time 5 'http://%s/health'; true", addr)
}

func runProcess(t *testing.T, command string) string {
	t.Helper()
	var process struct {
		Logs     string `json:"logs"`
		ExitCode int    `json:"exitCode"`
	}
	resp, err := common.MakeRequestAndParse(http.MethodPost, "/process", map[string]interface{}{
		"command":           command,
		"waitForCompletion": true,
		"cwd":               "/tmp",
	}, &process)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	return strings.TrimSpace(process.Logs)
}

func TestRootReachesTheAPI(t *testing.T) {
	requireIsolation(t)
	resp, err := common.MakeRequest(http.MethodGet, "/health", nil)
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
}

// The image USER applies without BL_SANDBOX_USER_ENABLED.
func TestIsolationEnablesTheImageUser(t *testing.T) {
	user := requireIsolation(t)
	require.Equal(t, user, runProcess(t, "id -un"))
}

func TestWorkloadCannotCallTheAPI(t *testing.T) {
	requireIsolation(t)
	port := apiPort(t)
	for _, addr := range []string{"127.0.0.1:" + port, "[::1]:" + port, "localhost:" + port} {
		require.Equal(t, noResponse, runProcess(t, probe(addr)), "a workload process reached the API on %s", addr)
	}
}

// Any non-root process is refused, not only the ones the API spawned.
func TestNonRootProcessCannotCallTheAPI(t *testing.T) {
	requireIsolation(t)
	cmd := exec.Command("sh", "-c", probe("127.0.0.1:"+apiPort(t)))
	cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: 65534, Gid: 65534}}
	out, err := cmd.Output()
	require.NoError(t, err)
	require.Equal(t, noResponse, strings.TrimSpace(string(out)), "a non-root process reached the API")
}

// uplink returns the default-route interface and its global addresses.
func uplink(t *testing.T) (string, []string) {
	t.Helper()
	for _, family := range []string{"-6", "-4"} {
		out, err := exec.Command("ip", family, "-o", "route", "show", "default").Output()
		require.NoError(t, err)
		fields := strings.Fields(string(out))
		for i := 0; i+1 < len(fields); i++ {
			if fields[i] != "dev" {
				continue
			}
			iface, err := net.InterfaceByName(fields[i+1])
			require.NoError(t, err)
			addrs, err := iface.Addrs()
			require.NoError(t, err)
			var global []string
			for _, a := range addrs {
				if ipnet, ok := a.(*net.IPNet); ok && ipnet.IP.IsGlobalUnicast() {
					global = append(global, ipnet.IP.String())
				}
			}
			return iface.Name, global
		}
	}
	t.Skip("no default route")
	return "", nil
}

// A socket bound to the uplink still reaches the VM's own addresses through
// loopback, where the uid is matched.
func TestWorkloadBoundToTheUplinkCannotCallTheAPI(t *testing.T) {
	requireIsolation(t)
	port := apiPort(t)
	dev, addrs := uplink(t)
	require.NotEmpty(t, addrs, "uplink %s has no global address", dev)
	for _, addr := range addrs {
		target := net.JoinHostPort(addr, port)
		// curl exits 7 when the connection is refused, 45 when it cannot bind.
		command := fmt.Sprintf("curl -s -o /dev/null -w '%%{http_code}' --max-time 5 --interface %s 'http://%s/health'; echo \" $?\"", dev, target)
		require.Equal(t, noResponse+" 7", runProcess(t, command), "a workload process bound to %s reached the API on %s", dev, target)
	}
}

// validationPort is the port an upgrade starts the new binary on to validate
// it (process.ValidationPort).
const validationPort = "19999"

// An upgrade starts the new binary next to the live API, with the same
// environment, on the validation port. That instance isolates its own port and
// must keep the live API isolated while it runs and after it is gone.
func TestUpgradeValidationInstanceKeepsTheAPIIsolated(t *testing.T) {
	user := requireIsolation(t)
	binary := common.GetEnv("SANDBOX_API_BINARY", "/tmp/sandbox-api")
	_, err := os.Stat(binary)
	require.NoError(t, err, "SANDBOX_API_BINARY must point at the sandbox-api binary under test")

	dir := t.TempDir()
	cmd := exec.Command(binary, "-p", validationPort)
	cmd.Env = append(os.Environ(),
		"BL_SANDBOX_API_ISOLATION=true",
		"BL_SANDBOX_USER="+user,
		"SANDBOX_LOG_DIR="+filepath.Join(dir, "logs"),
		"SANDBOX_STATE_FILE="+filepath.Join(dir, "state.json"),
	)
	output, err := os.Create(filepath.Join(dir, "validation.log"))
	require.NoError(t, err)
	defer output.Close()
	cmd.Stdout, cmd.Stderr = output, output
	require.NoError(t, cmd.Start())
	stopped := false
	stop := func() {
		if !stopped {
			stopped = true
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	}
	defer stop()

	healthy := false
	for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(500 * time.Millisecond) {
		resp, err := http.Get("http://127.0.0.1:" + validationPort + "/health")
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				healthy = true
				break
			}
		}
	}
	if !healthy {
		logs, _ := os.ReadFile(output.Name())
		t.Fatalf("validation instance did not become healthy:\n%s", logs)
	}

	port := apiPort(t)
	for _, addr := range []string{"127.0.0.1:" + port, "127.0.0.1:" + validationPort} {
		require.Equal(t, noResponse, runProcess(t, probe(addr)), "a workload process reached %s while the validation instance ran", addr)
	}

	stop()
	require.Equal(t, noResponse, runProcess(t, probe("127.0.0.1:"+port)), "a workload process reached the API after the validation instance stopped")
}
