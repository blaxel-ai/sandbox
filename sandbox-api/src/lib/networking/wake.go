package networking

import (
	"sync/atomic"
	"time"

	"github.com/sirupsen/logrus"
	"golang.zx2c4.com/wireguard/device"
	"golang.zx2c4.com/wireguard/tun"
)

// wakeJump is how far the wall clock must run ahead of the monotonic clock
// between two outbound packets for the sandbox to count as having slept.
const wakeJump = time.Second

// wakeRekeyTUN renews the WireGuard session before the first packet sent after
// a standby. The monotonic clock stops while the VM is paused, so WireGuard
// still trusts a session the gateway has stopped accepting (it rejects
// sessions older than device.RejectAfterTime) and the packet is lost until TCP
// retransmits a second later. The wall clock is stepped to the host's on
// resume, so a wall clock running ahead of the monotonic clock marks a wake.
// Expiring the keypairs there makes WireGuard hold the packet, handshake, and
// send it on the new session.
type wakeRekeyTUN struct {
	tun.Device
	peer   atomic.Pointer[device.Peer]
	offset func() time.Duration

	// Only touched by Read, which WireGuard calls from a single goroutine.
	lastOffset time.Duration
	lastRekey  time.Time
}

func newWakeRekeyTUN(dev tun.Device) *wakeRekeyTUN {
	return &wakeRekeyTUN{Device: dev, offset: wallOffset()}
}

// wallOffset returns how far the wall clock has moved relative to the
// monotonic clock since it was called.
func wallOffset() func() time.Duration {
	start := time.Now()
	return func() time.Duration {
		now := time.Now()
		return now.Round(0).Sub(start.Round(0)) - now.Sub(start)
	}
}

func (t *wakeRekeyTUN) Read(bufs [][]byte, sizes []int, offset int) (int, error) {
	n, err := t.Device.Read(bufs, sizes, offset)
	if n > 0 {
		t.rekeyAfterWake()
	}
	return n, err
}

func (t *wakeRekeyTUN) rekeyAfterWake() {
	off := t.offset()
	slept := off - t.lastOffset
	if slept < wakeJump {
		t.lastOffset = off
		return
	}
	// A workload running as root can step the clock; never rekey faster than
	// WireGuard retries a handshake. A wake held back here stays pending, so
	// the first packet after the window renews the session.
	if !t.lastRekey.IsZero() && time.Since(t.lastRekey) < device.RekeyTimeout {
		return
	}
	t.lastOffset = off
	peer := t.peer.Load()
	if peer == nil {
		return
	}
	t.lastRekey = time.Now()
	peer.ExpireCurrentKeypairs()
	logrus.Infof("[WireGuard] Renewing the session after a %s standby", slept.Round(time.Second))
}
