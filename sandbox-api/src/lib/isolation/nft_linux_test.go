//go:build linux

package isolation

import (
	"net"
	"os"
	"runtime"
	"testing"

	"github.com/google/nftables"
	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netns"
)

func TestIsDefaultRoute(t *testing.T) {
	_, v6Default, _ := net.ParseCIDR("::/0")
	_, v4Default, _ := net.ParseCIDR("0.0.0.0/0")
	_, subnet, _ := net.ParseCIDR("fd00::/64")
	for _, tc := range []struct {
		dst  *net.IPNet
		want bool
	}{{nil, true}, {v6Default, true}, {v4Default, true}, {subnet, false}} {
		if got := isDefaultRoute(netlink.Route{Dst: tc.dst}); got != tc.want {
			t.Fatalf("isDefaultRoute(%v) = %v, want %v", tc.dst, got, tc.want)
		}
	}
}

func TestIfname(t *testing.T) {
	b := ifname("eth0")
	if len(b) != 16 || string(b[:4]) != "eth0" || b[4] != 0 {
		t.Fatalf("ifname(eth0) = %q, want eth0 NUL-padded to 16 bytes", b)
	}
}

// inUplinkNamespace moves the test into a throwaway network namespace with a
// tunnel-free uplink carrying the default route, and returns that uplink and
// its default route.
func inUplinkNamespace(t *testing.T) (netlink.Link, *net.IPNet) {
	t.Helper()
	if os.Geteuid() != 0 {
		t.Skip("requires root")
	}

	runtime.LockOSThread()
	origin, err := netns.Get()
	if err != nil {
		t.Fatalf("netns.Get: %v", err)
	}
	ns, err := netns.New()
	if err != nil {
		t.Fatalf("netns.New: %v", err)
	}
	t.Cleanup(func() {
		_ = netns.Set(origin)
		ns.Close()
		origin.Close()
		runtime.UnlockOSThread()
	})

	uplink := &netlink.Dummy{LinkAttrs: netlink.LinkAttrs{Name: "uplink0"}}
	if err := netlink.LinkAdd(uplink); err != nil {
		t.Fatalf("LinkAdd: %v", err)
	}
	if err := netlink.LinkSetUp(uplink); err != nil {
		t.Fatalf("LinkSetUp: %v", err)
	}
	_, anywhere, _ := net.ParseCIDR("::/0")
	if err := netlink.RouteAdd(&netlink.Route{LinkIndex: uplink.Attrs().Index, Dst: anywhere}); err != nil {
		t.Fatalf("RouteAdd: %v", err)
	}
	return uplink, anywhere
}

// TestInstall drives Install and Remove in a throwaway network namespace.
// TestInstalledOutlivesEnabled covers a metadata reload that turns the option
// off: the rules installed at boot stay, so Installed still reports them.
func TestInstalledOutlivesEnabled(t *testing.T) {
	t.Setenv(EnvEnabled, "false")
	remember(8080, "uplink0")
	t.Cleanup(func() { remember(0, "") })
	if Enabled() {
		t.Fatal("Enabled() = true with the option off")
	}
	if !Installed() {
		t.Fatal("Installed() = false with rules remembered")
	}
	remember(0, "")
	if Installed() {
		t.Fatal("Installed() = true with no rules remembered")
	}
}

func TestInstall(t *testing.T) {
	uplink, anywhere := inUplinkNamespace(t)

	if got, err := uplinkInterface(); err != nil || got != "uplink0" {
		t.Fatalf("uplinkInterface() = %q, %v, want uplink0", got, err)
	}

	for i := 0; i < 2; i++ {
		if err := Install(8080); err != nil {
			t.Fatalf("Install #%d: %v", i+1, err)
		}
	}

	conn, err := nftables.New()
	if err != nil {
		t.Fatalf("nftables.New: %v", err)
	}
	requireOneRulePerChain(t, conn)
	if !Installed() {
		t.Fatal("Installed() = false after Install")
	}

	// A restart that finds no default route (crashed route-all tunnel) keeps
	// the rules already installed.
	if err := netlink.RouteDel(&netlink.Route{LinkIndex: uplink.Attrs().Index, Dst: anywhere}); err != nil {
		t.Fatalf("RouteDel: %v", err)
	}
	if err := Install(8080); err != nil {
		t.Fatalf("Install without a default route: %v", err)
	}
	requireOneRulePerChain(t, conn)

	for i := 0; i < 2; i++ {
		if err := Remove(); err != nil {
			t.Fatalf("Remove #%d: %v", i+1, err)
		}
	}
	if installed, err := tableExists(conn); err != nil || installed {
		t.Fatalf("tableExists after Remove = %v, %v, want false", installed, err)
	}
	if Installed() {
		t.Fatal("Installed() = true after Remove")
	}

	// Without the rules of a previous run, a missing uplink is an error.
	if err := Install(8080); err == nil {
		t.Fatal("Install without a default route nor previous rules succeeded")
	}
}

func requireOneRulePerChain(t *testing.T, conn *nftables.Conn) {
	t.Helper()
	requireRulesFor(t, conn, 8080)
}

// TestInstallKeepsOtherPorts covers an upgrade: the validation instance
// isolates its own port without dropping the rules of the live instance, and
// the live instance can put its rules back after a release that flushes the
// whole table.
func TestInstallKeepsOtherPorts(t *testing.T) {
	uplink, anywhere := inUplinkNamespace(t)
	conn, err := nftables.New()
	if err != nil {
		t.Fatalf("nftables.New: %v", err)
	}
	t.Cleanup(func() { _ = Remove() })

	const live, validation = 8080, 19999
	if err := Install(live); err != nil {
		t.Fatalf("Install(%d): %v", live, err)
	}
	if err := Install(validation); err != nil {
		t.Fatalf("Install(%d): %v", validation, err)
	}
	requireRulesFor(t, conn, live, validation)

	// Reinstalling one port replaces its rules only.
	if err := Install(live); err != nil {
		t.Fatalf("Install(%d) again: %v", live, err)
	}
	requireRulesFor(t, conn, live, validation)

	// A release that predates per-port rules flushes the table for its own
	// port; Restore puts back the port this process isolated last.
	if err := Install(live); err != nil {
		t.Fatalf("Install(%d): %v", live, err)
	}
	table := &nftables.Table{Family: nftables.TableFamilyINet, Name: TableName}
	conn.FlushTable(table)
	if err := conn.Flush(); err != nil {
		t.Fatalf("FlushTable: %v", err)
	}
	if err := Restore(); err != nil {
		t.Fatalf("Restore: %v", err)
	}
	requireRulesFor(t, conn, live)

	// Without a default route, the validation instance still isolates its
	// port, with the uplink of the rules already installed.
	if err := netlink.RouteDel(&netlink.Route{LinkIndex: uplink.Attrs().Index, Dst: anywhere}); err != nil {
		t.Fatalf("RouteDel: %v", err)
	}
	if err := Install(validation); err != nil {
		t.Fatalf("Install(%d) without a default route: %v", validation, err)
	}
	requireRulesFor(t, conn, live, validation)
	if got := uplinkOfRules(conn, validation); got != "uplink0" {
		t.Fatalf("uplinkOfRules(%d) = %q, want uplink0", validation, got)
	}

	// A rule left by an earlier validation with another uplink does not
	// change the uplink the live port is reinstalled with.
	input := &nftables.Chain{Name: "input", Table: table}
	conn.InsertRule(&nftables.Rule{Table: table, Chain: input, Exprs: foreignInterfaceRule(validation, "stale0")})
	if err := conn.Flush(); err != nil {
		t.Fatalf("InsertRule: %v", err)
	}
	if got := uplinkOfRules(conn, live); got != "uplink0" {
		t.Fatalf("uplinkOfRules(%d) = %q, want uplink0", live, got)
	}

	// Once the validation instance is gone, the live instance restores its
	// rules and drops the validation port's, so a workload can serve there.
	if err := Install(live); err != nil {
		t.Fatalf("Install(%d) without a default route: %v", live, err)
	}
	if err := Restore(validation); err != nil {
		t.Fatalf("Restore(%d): %v", validation, err)
	}
	requireRulesFor(t, conn, live)

	// Restore still works without a default route after a full-table flush:
	// the uplink is kept in memory.
	conn.FlushTable(table)
	if err := conn.Flush(); err != nil {
		t.Fatalf("FlushTable: %v", err)
	}
	if err := Restore(); err != nil {
		t.Fatalf("Restore without a default route: %v", err)
	}
	requireRulesFor(t, conn, live)
	if got := uplinkOfRules(conn, live); got != "uplink0" {
		t.Fatalf("uplinkOfRules(%d) after Restore = %q, want uplink0", live, got)
	}

	// A chain missing from the table is recreated rather than failing.
	conn.FlushChain(input)
	conn.DelChain(input)
	if err := conn.Flush(); err != nil {
		t.Fatalf("DelChain: %v", err)
	}
	if err := Install(live); err != nil {
		t.Fatalf("Install(%d) with a missing chain: %v", live, err)
	}
	requireRulesFor(t, conn, live)
}

// requireRulesFor checks that each chain holds exactly one rule per port, and
// none for any other port.
func requireRulesFor(t *testing.T, conn *nftables.Conn, ports ...int) {
	t.Helper()
	table := &nftables.Table{Family: nftables.TableFamilyINet, Name: TableName}
	for _, chain := range []string{"input", "output"} {
		rules, err := conn.GetRules(table, &nftables.Chain{Name: chain, Table: table})
		if err != nil {
			t.Fatalf("GetRules(%s): %v", chain, err)
		}
		got := map[int]int{}
		for _, rule := range rules {
			port, ok := rulePort(rule)
			if !ok {
				t.Fatalf("chain %s has a rule without a port", chain)
			}
			got[port]++
		}
		if len(got) != len(ports) || len(rules) != len(ports) {
			t.Fatalf("chain %s has rules for ports %v, want one each for %v", chain, got, ports)
		}
		for _, port := range ports {
			if got[port] != 1 {
				t.Fatalf("chain %s has rules for ports %v, want one each for %v", chain, got, ports)
			}
		}
	}
}
