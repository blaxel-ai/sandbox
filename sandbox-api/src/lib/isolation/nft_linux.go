//go:build linux

package isolation

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"syscall"

	"github.com/google/nftables"
	"github.com/google/nftables/binaryutil"
	"github.com/google/nftables/expr"
	"github.com/sirupsen/logrus"
	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
)

const loopback = "lo"

// installedPort is the port this process last isolated, and installedUplink
// the uplink it let through, so Restore can put its rules back after something
// else rewrote the table, even once the default route is gone.
var (
	installedMu     sync.Mutex
	installedPort   int
	installedUplink string
)

// Install (re)creates the isolation rules for the API listening on port. Only
// the rules of that port are replaced, in one atomic batch: the rules other
// instances installed for their own ports (the live API while an upgrade's
// validation instance starts on another port) are kept. It is idempotent, so a
// re-exec after an upgrade replaces the rules of the previous process rather
// than stacking a second copy. The rules of the drop ports are deleted in the
// same batch: those of an instance that is gone.
func Install(port int, drop ...int) error {
	for _, p := range append([]int{port}, drop...) {
		if p <= 0 || p > 0xffff {
			return fmt.Errorf("invalid port %d", p)
		}
	}
	conn, err := nftables.New()
	if err != nil {
		return fmt.Errorf("open nftables: %w", err)
	}

	installed, listErr := tableExists(conn)
	uplink, err := uplinkInterface()
	if err != nil {
		// A crashed route-all tunnel takes the IPv4 default route with it, so
		// a restart may find none. Reuse the uplink this process or the rules
		// still in the kernel found, or keep those rules rather than fail.
		_, uplink = remembered()
		if uplink == "" && listErr == nil && installed {
			uplink = uplinkOfRules(conn, port)
		}
		switch {
		case uplink != "":
			logrus.WithError(err).WithField("uplink", uplink).Warn("Uplink interface not found, reusing the one the sandbox API isolation rules were installed with")
		case listErr == nil && installed:
			logrus.WithError(err).Warn("Uplink interface not found, keeping the sandbox API isolation rules already installed")
			remember(port, "")
			return nil
		default:
			return fmt.Errorf("detect the uplink interface: %w", err)
		}
	}
	if listErr != nil {
		return listErr
	}

	table := conn.AddTable(&nftables.Table{Family: nftables.TableFamilyINet, Name: TableName})

	accept := nftables.ChainPolicyAccept
	output := conn.AddChain(&nftables.Chain{
		Name:     "output",
		Table:    table,
		Type:     nftables.ChainTypeFilter,
		Hooknum:  nftables.ChainHookOutput,
		Priority: nftables.ChainPriorityFilter,
		Policy:   &accept,
	})
	input := conn.AddChain(&nftables.Chain{
		Name:     "input",
		Table:    table,
		Type:     nftables.ChainTypeFilter,
		Hooknum:  nftables.ChainHookInput,
		Priority: nftables.ChainPriorityFilter,
		Policy:   &accept,
	})

	if installed {
		for _, chain := range []*nftables.Chain{output, input} {
			if err := delPortRules(conn, table, chain, append([]int{port}, drop...)); err != nil {
				return err
			}
		}
	}

	conn.AddRule(&nftables.Rule{Table: table, Chain: output, Exprs: localRule(port)})
	conn.AddRule(&nftables.Rule{Table: table, Chain: input, Exprs: foreignInterfaceRule(port, uplink)})

	if err := conn.Flush(); err != nil {
		return fmt.Errorf("install nftables rules: %w", err)
	}
	remember(port, uplink)
	logrus.WithFields(logrus.Fields{
		"port":    port,
		"dropped": drop,
		"uplink":  uplink,
		"table":   "inet " + TableName,
	}).Info("Sandbox API isolated: local non-root callers and foreign interfaces are rejected")
	return nil
}

// Restore reinstalls the rules of the port this process isolated, if it did,
// and deletes those of the drop ports in the same batch. The upgrade calls it
// while its validation instance runs and once it is gone, whatever the outcome:
// a release that predates per-port rules flushes the whole table when it
// starts.
func Restore(drop ...int) error {
	port, _ := remembered()
	if port == 0 {
		return nil
	}
	return Install(port, drop...)
}

// Installed reports whether this process installed the isolation rules and has
// not removed them. They stay in the kernel when a metadata reload turns the
// option off, so callers protecting them must check this, not only Enabled.
func Installed() bool {
	port, _ := remembered()
	return port != 0
}

func remember(port int, uplink string) {
	installedMu.Lock()
	defer installedMu.Unlock()
	installedPort = port
	if uplink != "" {
		installedUplink = uplink
	}
}

func remembered() (int, string) {
	installedMu.Lock()
	defer installedMu.Unlock()
	return installedPort, installedUplink
}

// delPortRules queues the deletion of the rules of chain that match one of
// ports, so Install replaces them in the same batch it adds their successors. A
// chain missing from the kernel has none: Install creates it in that batch.
func delPortRules(conn *nftables.Conn, table *nftables.Table, chain *nftables.Chain, ports []int) error {
	rules, err := conn.GetRules(table, chain)
	if errors.Is(err, unix.ENOENT) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("list nftables rules of chain %s: %w", chain.Name, err)
	}
	for _, rule := range rules {
		if p, ok := rulePort(rule); !ok || !slices.Contains(ports, p) {
			continue
		}
		rule.Table, rule.Chain = table, chain
		if err := conn.DelRule(rule); err != nil {
			return fmt.Errorf("delete nftables rule of chain %s: %w", chain.Name, err)
		}
	}
	return nil
}

// uplinkOfRules returns the uplink the input rules already installed let
// through, preferring port's own rule, or "" when there is none to read.
func uplinkOfRules(conn *nftables.Conn, port int) string {
	table := &nftables.Table{Family: nftables.TableFamilyINet, Name: TableName}
	rules, err := conn.GetRules(table, &nftables.Chain{Name: "input", Table: table})
	if err != nil {
		return ""
	}
	lo := string(ifname(loopback))
	found := ""
	for _, rule := range rules {
		for _, e := range rule.Exprs {
			cmp, ok := e.(*expr.Cmp)
			if !ok || cmp.Op != expr.CmpOpNeq || len(cmp.Data) != unix.IFNAMSIZ || string(cmp.Data) == lo {
				continue
			}
			name := strings.TrimRight(string(cmp.Data), "\x00")
			if name == "" {
				continue
			}
			if p, ok := rulePort(rule); ok && p == port {
				return name
			}
			if found == "" {
				found = name
			}
		}
	}
	return found
}

// rulePort returns the TCP destination port a rule built by tcpDport matches.
func rulePort(rule *nftables.Rule) (int, bool) {
	for i := 0; i+1 < len(rule.Exprs); i++ {
		payload, ok := rule.Exprs[i].(*expr.Payload)
		if !ok || payload.Base != expr.PayloadBaseTransportHeader || payload.Offset != 2 || payload.Len != 2 {
			continue
		}
		cmp, ok := rule.Exprs[i+1].(*expr.Cmp)
		if !ok || cmp.Op != expr.CmpOpEq || len(cmp.Data) != 2 {
			continue
		}
		return int(binaryutil.BigEndian.Uint16(cmp.Data)), true
	}
	return 0, false
}

// Remove deletes the isolation rules, if a previous run installed them, so
// turning the option off takes effect on the next start.
func Remove() error {
	conn, err := nftables.New()
	if err != nil {
		return fmt.Errorf("open nftables: %w", err)
	}
	installedMu.Lock()
	installedPort, installedUplink = 0, ""
	installedMu.Unlock()
	installed, err := tableExists(conn)
	if err != nil || !installed {
		return err
	}
	conn.DelTable(&nftables.Table{Family: nftables.TableFamilyINet, Name: TableName})
	if err := conn.Flush(); err != nil {
		return fmt.Errorf("delete nftables table: %w", err)
	}
	logrus.WithField("table", "inet "+TableName).Info("Sandbox API isolation disabled: removed the rules of a previous run")
	return nil
}

func tableExists(conn *nftables.Conn) (bool, error) {
	tables, err := conn.ListTablesOfFamily(nftables.TableFamilyINet)
	if err != nil {
		return false, fmt.Errorf("list nftables tables: %w", err)
	}
	for _, t := range tables {
		if t.Name == TableName {
			return true, nil
		}
	}
	return false, nil
}

// localRule: oifname "lo" tcp dport <port> meta skuid != 0 reject with tcp reset
//
// Every connection to an address of the VM itself, including its own uplink
// address, leaves through loopback, so this is where local callers are told
// apart: by the uid owning the socket.
func localRule(port int) []expr.Any {
	rule := []expr.Any{
		&expr.Meta{Key: expr.MetaKeyOIFNAME, Register: 1},
		&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: ifname(loopback)},
	}
	rule = append(rule, tcpDport(port)...)
	return append(rule,
		&expr.Meta{Key: expr.MetaKeySKUID, Register: 1},
		&expr.Cmp{Op: expr.CmpOpNeq, Register: 1, Data: binaryutil.NativeEndian.PutUint32(0)},
		&expr.Reject{Type: unix.NFT_REJECT_TCP_RST},
	)
}

// foreignInterfaceRule: iifname != "lo" iifname != <uplink> tcp dport <port> reject with tcp reset
//
// Containers and tunnels inside the sandbox reach the API through their own
// interfaces, where there is no socket owner to check.
func foreignInterfaceRule(port int, uplink string) []expr.Any {
	rule := []expr.Any{
		&expr.Meta{Key: expr.MetaKeyIIFNAME, Register: 1},
		&expr.Cmp{Op: expr.CmpOpNeq, Register: 1, Data: ifname(loopback)},
		&expr.Cmp{Op: expr.CmpOpNeq, Register: 1, Data: ifname(uplink)},
	}
	rule = append(rule, tcpDport(port)...)
	return append(rule, &expr.Reject{Type: unix.NFT_REJECT_TCP_RST})
}

func tcpDport(port int) []expr.Any {
	return []expr.Any{
		&expr.Meta{Key: expr.MetaKeyL4PROTO, Register: 1},
		&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: []byte{unix.IPPROTO_TCP}},
		&expr.Payload{DestRegister: 1, Base: expr.PayloadBaseTransportHeader, Offset: 2, Len: 2},
		&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: binaryutil.BigEndian.PutUint16(uint16(port))},
	}
}

// ifname encodes an interface name the way the kernel compares it: a
// NUL-padded IFNAMSIZ buffer.
func ifname(name string) []byte {
	b := make([]byte, unix.IFNAMSIZ)
	copy(b, name)
	return b
}

// uplinkInterface returns the interface the gateway reaches the sandbox
// through: the one carrying the default route, IPv6 first since that is the
// family the gateway dials. Tunnel devices are skipped, because the egress
// tunnel replaces the IPv4 default route once it is up, and an upgrade re-runs
// Install after that.
func uplinkInterface() (string, error) {
	for _, family := range []int{syscall.AF_INET6, syscall.AF_INET} {
		routes, err := netlink.RouteList(nil, family)
		if err != nil {
			return "", fmt.Errorf("list routes: %w", err)
		}
		for _, route := range routes {
			if !isDefaultRoute(route) || route.LinkIndex == 0 {
				continue
			}
			link, err := netlink.LinkByIndex(route.LinkIndex)
			if err != nil {
				continue
			}
			if isTunnel(link) {
				continue
			}
			return link.Attrs().Name, nil
		}
	}
	return "", fmt.Errorf("no default route")
}

func isDefaultRoute(route netlink.Route) bool {
	if route.Dst == nil {
		return true
	}
	ones, _ := route.Dst.Mask.Size()
	return ones == 0
}

func isTunnel(link netlink.Link) bool {
	switch link.Type() {
	case "tuntap", "wireguard":
		return true
	}
	return false
}
