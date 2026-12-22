package networking

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/curve25519"
	"golang.zx2c4.com/wireguard/conn/bindtest"
	"golang.zx2c4.com/wireguard/device"
	"golang.zx2c4.com/wireguard/tun/tuntest"
)

// wakePair is a guest device (behind wakeRekeyTUN) and a gateway device
// connected over in-memory binds.
type wakePair struct {
	guestTUN, gwTUN *tuntest.ChannelTUN
	guest, gw       *device.Device
	wake            *wakeRekeyTUN
	clockJump       atomic.Int64
	guestIP, gwIP   netip.Addr
}

func newWakePair(t *testing.T) *wakePair {
	t.Helper()
	keys := [2][32]byte{}
	pubs := [2][32]byte{}
	for i := range keys {
		if _, err := rand.Read(keys[i][:]); err != nil {
			t.Fatal(err)
		}
		pub, err := curve25519.X25519(keys[i][:], curve25519.Basepoint)
		if err != nil {
			t.Fatal(err)
		}
		copy(pubs[i][:], pub)
	}
	p := &wakePair{
		guestTUN: tuntest.NewChannelTUN(),
		gwTUN:    tuntest.NewChannelTUN(),
		guestIP:  netip.MustParseAddr("192.0.2.1"),
		gwIP:     netip.MustParseAddr("192.0.2.2"),
	}
	p.wake = &wakeRekeyTUN{
		Device: p.guestTUN.TUN(),
		offset: func() time.Duration { return time.Duration(p.clockJump.Load()) },
	}
	binds := bindtest.NewChannelBinds()
	logger := device.NewLogger(device.LogLevelError, "")
	p.guest = device.NewDevice(p.wake, binds[0], logger)
	p.gw = device.NewDevice(p.gwTUN.TUN(), binds[1], logger)
	t.Cleanup(p.guest.Close)
	t.Cleanup(p.gw.Close)

	cfg := func(priv, peer [32]byte, allowed string, port int) string {
		return fmt.Sprintf("private_key=%s\npublic_key=%s\nallowed_ip=%s\nendpoint=127.0.0.1:%d\n",
			hex.EncodeToString(priv[:]), hex.EncodeToString(peer[:]), allowed, port)
	}
	if err := p.guest.IpcSet(cfg(keys[0], pubs[1], "192.0.2.2/32", 1)); err != nil {
		t.Fatal(err)
	}
	if err := p.gw.IpcSet(cfg(keys[1], pubs[0], "192.0.2.1/32", 2)); err != nil {
		t.Fatal(err)
	}
	for _, d := range []*device.Device{p.guest, p.gw} {
		if err := d.Up(); err != nil {
			t.Fatal(err)
		}
	}
	p.wake.peer.Store(p.guest.LookupPeer(device.NoisePublicKey(pubs[1])))
	return p
}

// send pushes one packet from the guest and waits for the gateway to get it.
func (p *wakePair) send(t *testing.T) {
	t.Helper()
	msg := tuntest.Ping(p.gwIP, p.guestIP)
	p.guestTUN.Outbound <- msg
	select {
	case got := <-p.gwTUN.Inbound:
		if string(got) != string(msg) {
			t.Fatal("gateway received a different packet")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("packet never reached the gateway")
	}
}

// sleep stands in for the standby: the gateway ignores a handshake that
// follows the previous one by less than device.HandshakeInitationRate.
func sleep() { time.Sleep(3 * device.HandshakeInitationRate) }

func (p *wakePair) handshakeNano(t *testing.T) string {
	t.Helper()
	cfg, err := p.guest.IpcGet()
	if err != nil {
		t.Fatal(err)
	}
	for line := range strings.SplitSeq(cfg, "\n") {
		if v, ok := strings.CutPrefix(line, "last_handshake_time_nsec="); ok {
			return v
		}
	}
	t.Fatal("no handshake in device state")
	return ""
}

func TestWakeRenewsSessionAndDeliversFirstPacket(t *testing.T) {
	p := newWakePair(t)
	p.send(t)
	before := p.handshakeNano(t)

	sleep()
	p.clockJump.Store(int64(7 * time.Minute))
	p.send(t)

	if p.handshakeNano(t) == before {
		t.Fatal("first packet after a wake went out on the old session")
	}
}

func TestNoRekeyWithoutWake(t *testing.T) {
	p := newWakePair(t)
	p.send(t)
	before := p.handshakeNano(t)

	p.clockJump.Store(int64(wakeJump / 2))
	for range 3 {
		p.send(t)
	}

	if p.handshakeNano(t) != before {
		t.Fatal("session renewed without a wake")
	}
}

func TestBackwardClockStepIsNotAWake(t *testing.T) {
	p := newWakePair(t)
	p.send(t)
	before := p.handshakeNano(t)

	p.clockJump.Store(int64(-time.Hour))
	p.send(t)

	if p.handshakeNano(t) != before {
		t.Fatal("session renewed after the clock stepped back")
	}
}

func TestRepeatedClockStepsRekeyAtMostOncePerRekeyTimeout(t *testing.T) {
	p := newWakePair(t)
	p.send(t)

	sleep()
	p.clockJump.Store(int64(time.Minute))
	p.send(t)
	after := p.handshakeNano(t)

	sleep()
	p.clockJump.Store(int64(2 * time.Minute))
	p.send(t)

	if p.handshakeNano(t) != after {
		t.Fatal("renewed twice within RekeyTimeout")
	}
}

func TestWakeHeldByThrottleRenewsAfterWindow(t *testing.T) {
	p := newWakePair(t)
	p.send(t)

	sleep()
	p.clockJump.Store(int64(time.Minute))
	p.send(t)
	first := p.handshakeNano(t)

	sleep()
	p.clockJump.Store(int64(5 * time.Minute))
	p.send(t)
	if p.handshakeNano(t) != first {
		t.Fatal("renewed within RekeyTimeout")
	}

	p.wake.lastRekey = time.Now().Add(-device.RekeyTimeout)
	sleep()
	p.send(t)
	if p.handshakeNano(t) == first {
		t.Fatal("second wake was dropped instead of renewing once the window passed")
	}
}

func TestWakeBeforePeerIsKnownIsIgnored(t *testing.T) {
	p := newWakePair(t)
	p.wake.peer.Store(nil)
	p.send(t)
	before := p.handshakeNano(t)

	sleep()
	p.clockJump.Store(int64(7 * time.Minute))
	p.send(t)

	if p.handshakeNano(t) != before {
		t.Fatal("rekeyed with no peer to rekey")
	}
}
