//go:build linux

package networking

import (
	"net"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"
	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
)

const inNetnsEnv = "NETWORKING_TEST_IN_NETNS"

// TestFirstHandshakeIgnoresGuestRouteToEndpoint starts the client in a guest
// whose own routes make the peer endpoint unreachable (the unreachable
// 2000::/3 route some workloads add to stay off public IPv6). The first
// handshake must still leave, through the pinned peer route: if it is sent
// before the pin, it fails and is only retried after RekeyTimeout.
func TestFirstHandshakeIgnoresGuestRouteToEndpoint(t *testing.T) {
	if os.Getenv(inNetnsEnv) == "" {
		// The whole process has to live in the namespace: wireguard-go sends
		// from goroutines on threads a per-thread setns would not reach.
		args := []string{"unshare", "--net", os.Args[0], "-test.run=^" + t.Name() + "$", "-test.v"}
		if os.Geteuid() != 0 {
			// CI runs tests unprivileged but with passwordless sudo.
			if exec.Command("sudo", "-n", "true").Run() != nil {
				t.Skip("needs root, or passwordless sudo, for a network namespace and a TUN device")
			}
			args = append([]string{"sudo", "-n", "--preserve-env=" + inNetnsEnv}, args...)
		}
		cmd := exec.Command(args[0], args[1:]...)
		cmd.Env = append(os.Environ(), inNetnsEnv+"=1")
		out, err := cmd.CombinedOutput()
		t.Logf("%s", out)
		if err != nil {
			t.Fatalf("test in a network namespace failed: %v", err)
		}
		return
	}

	uplink := &netlink.Dummy{LinkAttrs: netlink.LinkAttrs{Name: "uplink0"}}
	mustNoErr(t, netlink.LinkAdd(uplink))
	mustNoErr(t, netlink.LinkSetUp(uplink))
	addr, err := netlink.ParseAddr("2001:db8:1::2/64")
	mustNoErr(t, err)
	mustNoErr(t, netlink.AddrAdd(uplink, addr))
	mustNoErr(t, netlink.RouteAdd(&netlink.Route{
		LinkIndex: uplink.Attrs().Index,
		Gw:        net.ParseIP("2001:db8:1::1"),
		Flags:     int(netlink.FLAG_ONLINK),
	}))
	_, public, _ := net.ParseCIDR("2000::/3")
	mustNoErr(t, netlink.RouteAdd(&netlink.Route{Dst: public, Type: unix.RTN_UNREACHABLE}))

	hook := logtest.NewGlobal()
	defer logrus.StandardLogger().ReplaceHooks(make(logrus.LevelHooks))

	cfg := testConfig()
	cfg.LocalIP = "10.0.0.1/32"
	cfg.PeerEndpoint = "[2001:db8:2::1]:51820"
	cfg.InterfaceName = "wgtest0"
	cfg.RouteAll = true
	cfg.ApplyDefaults()
	client, err := NewWireGuardClient(&cfg)
	mustNoErr(t, err)
	mustNoErr(t, client.Start())
	defer client.Stop()

	// The first handshake goes out as the device comes up; give its send time
	// to fail before looking.
	time.Sleep(200 * time.Millisecond)
	for _, e := range hook.AllEntries() {
		if strings.Contains(e.Message, "Failed to send handshake initiation") {
			t.Fatalf("first handshake was not sent: %s", e.Message)
		}
	}
}

func mustNoErr(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
