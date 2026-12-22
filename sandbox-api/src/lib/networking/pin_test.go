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

const (
	inNetnsEnv   = "NETWORKING_TEST_IN_NETNS"
	testPeerIP   = "2001:db8:2::1"
	testEndpoint = "[" + testPeerIP + "]:51820"
)

// TestFirstHandshakeIgnoresGuestRouteToEndpoint starts the client in a guest
// whose own routes make the peer endpoint unreachable (the unreachable
// 2000::/3 route some workloads add to stay off public IPv6). The first
// handshake must still leave, through the pinned peer route: if it is sent
// before the pin, it fails and is only retried after RekeyTimeout.
func TestFirstHandshakeIgnoresGuestRouteToEndpoint(t *testing.T) {
	if !inNetns(t) {
		return
	}
	guestUplink(t)

	hook := logtest.NewGlobal()
	defer logrus.StandardLogger().ReplaceHooks(make(logrus.LevelHooks))

	client := pinTestClient(t, "wgtest0")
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

// TestFailedStartRemovesPeerRoute fails the start after the peer is pinned
// (the interface name is taken by a link that is not a TUN device). The client
// is then discarded, so its peer route must not outlive the failed start.
func TestFailedStartRemovesPeerRoute(t *testing.T) {
	if !inNetns(t) {
		return
	}
	uplink := guestUplink(t)

	client := pinTestClient(t, uplink.Name)
	if err := client.Start(); err == nil {
		client.Stop()
		t.Fatal("expected the start to fail on a non-TUN interface")
	}

	routes, err := netlink.RouteList(nil, netlink.FAMILY_V6)
	mustNoErr(t, err)
	for _, r := range routes {
		if r.Dst != nil && r.Dst.IP.Equal(net.ParseIP(testPeerIP)) {
			t.Fatalf("peer route left behind: %v", r)
		}
	}
}

func pinTestClient(t *testing.T, interfaceName string) *WireGuardClient {
	t.Helper()
	cfg := testConfig()
	cfg.PeerEndpoint = testEndpoint
	cfg.InterfaceName = interfaceName
	cfg.RouteAll = true
	cfg.ApplyDefaults()
	client, err := NewWireGuardClient(&cfg)
	mustNoErr(t, err)
	return client
}

// inNetns reports whether the test already runs in its own network namespace.
// When it does not, it runs the test again in a new one and reports false.
// The whole process has to live in the namespace: wireguard-go sends from
// goroutines on threads a per-thread setns would not reach.
func inNetns(t *testing.T) bool {
	t.Helper()
	if os.Getenv(inNetnsEnv) != "" {
		return true
	}
	var prefix []string
	if os.Geteuid() != 0 {
		// CI runs tests unprivileged but with passwordless sudo.
		prefix = []string{"sudo", "-n", "--preserve-env=" + inNetnsEnv}
	}
	probe := append(append([]string{}, prefix...), "unshare", "--net", "true")
	if exec.Command(probe[0], probe[1:]...).Run() != nil {
		t.Skip("needs a network namespace and a TUN device: root with CAP_SYS_ADMIN, or passwordless sudo")
	}
	args := append(prefix, "unshare", "--net", os.Args[0], "-test.run=^"+t.Name()+"$", "-test.v")
	cmd := exec.Command(args[0], args[1:]...)
	cmd.Env = append(os.Environ(), inNetnsEnv+"=1")
	out, err := cmd.CombinedOutput()
	t.Logf("%s", out)
	if err != nil {
		t.Fatalf("test in a network namespace failed: %v", err)
	}
	return false
}

// guestUplink gives the namespace a physical-looking uplink with an IPv6
// default route, and an unreachable route over public IPv6 that covers the
// test peer endpoint.
func guestUplink(t *testing.T) *netlink.Dummy {
	t.Helper()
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
	return uplink
}

func mustNoErr(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
