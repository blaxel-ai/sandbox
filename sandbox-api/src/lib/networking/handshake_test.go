package networking

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net/netip"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/curve25519"
	"golang.zx2c4.com/wireguard/conn"
	"golang.zx2c4.com/wireguard/conn/bindtest"
	"golang.zx2c4.com/wireguard/device"
	"golang.zx2c4.com/wireguard/tun/tuntest"
)

// slowBind delays everything its side sends, as a loaded gateway would.
type slowBind struct {
	conn.Bind
	delay time.Duration
}

func (b slowBind) Send(bufs [][]byte, ep conn.Endpoint) error {
	cp := make([][]byte, len(bufs))
	for i, buf := range bufs {
		cp[i] = append([]byte(nil), buf...)
	}
	time.AfterFunc(b.delay, func() { _ = b.Bind.Send(cp, ep) })
	return nil
}

// lateGatewayFirstPacket starts a guest whose gateway only learns about it
// after gwLearns and answers gwDelay late, sends one packet at once, and
// returns how long it took to reach the gateway. retry enables the fast
// first-handshake retries.
func lateGatewayFirstPacket(t *testing.T, gwLearns, gwDelay time.Duration, retry bool) (time.Duration, *device.Device) {
	t.Helper()
	var keys, pubs [2][32]byte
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
	guestIP, gwIP := netip.MustParseAddr("192.0.2.1"), netip.MustParseAddr("192.0.2.2")
	guestTUN, gwTUN := tuntest.NewChannelTUN(), tuntest.NewChannelTUN()
	binds := bindtest.NewChannelBinds()
	logger := device.NewLogger(device.LogLevelError, "")
	guest := device.NewDevice(guestTUN.TUN(), binds[0], logger)
	gwBind := binds[1]
	if gwDelay > 0 {
		gwBind = slowBind{Bind: gwBind, delay: gwDelay}
	}
	gw := device.NewDevice(gwTUN.TUN(), gwBind, logger)
	t.Cleanup(guest.Close)
	t.Cleanup(gw.Close)

	if err := guest.IpcSet(fmt.Sprintf("private_key=%s\npublic_key=%s\nallowed_ip=192.0.2.2/32\nendpoint=127.0.0.1:1\n",
		hex.EncodeToString(keys[0][:]), hex.EncodeToString(pubs[1][:]))); err != nil {
		t.Fatal(err)
	}
	if err := gw.IpcSet(fmt.Sprintf("private_key=%s\nlisten_port=2\n", hex.EncodeToString(keys[1][:]))); err != nil {
		t.Fatal(err)
	}
	for _, d := range []*device.Device{guest, gw} {
		if err := d.Up(); err != nil {
			t.Fatal(err)
		}
	}

	stop := make(chan struct{})
	t.Cleanup(func() { close(stop) })
	if retry {
		peer := guest.LookupPeer(device.NoisePublicKey(pubs[1]))
		go retryFirstHandshake(guest, peer, 200*time.Millisecond, firstHandshakeRetries, stop)
	}

	start := time.Now()
	msg := tuntest.Ping(gwIP, guestIP)
	guestTUN.Outbound <- msg

	time.Sleep(gwLearns)
	if err := gw.IpcSet(fmt.Sprintf("public_key=%s\nallowed_ip=192.0.2.1/32\n", hex.EncodeToString(pubs[0][:]))); err != nil {
		t.Fatal(err)
	}

	select {
	case got := <-gwTUN.Inbound:
		if string(got) != string(msg) {
			t.Fatal("gateway received a different packet")
		}
		return time.Since(start), guest
	case <-time.After(3 * device.RekeyTimeout):
		t.Fatal("first packet never reached the gateway")
		return 0, nil
	}
}

func TestFirstHandshakeRetriedSoonAfterGatewayLearnsPeer(t *testing.T) {
	gwLearns := 500 * time.Millisecond
	if took, _ := lateGatewayFirstPacket(t, gwLearns, 0, true); took > gwLearns+time.Second {
		t.Fatalf("first packet took %s after the gateway learned the peer at %s", took, gwLearns)
	}
}

// Without the retries the first packet waits for WireGuard's own retry; this
// keeps the test above honest about what it measures.
func TestWithoutRetryFirstPacketWaitsForRekeyTimeout(t *testing.T) {
	if took, _ := lateGatewayFirstPacket(t, 500*time.Millisecond, 0, false); took < device.RekeyTimeout-time.Second {
		t.Fatalf("first packet took %s without retries; the late-gateway setup is not reproducing the drop", took)
	}
}

// A gateway slower than the retry interval loses every reply to the next
// resend; the cap must hand the last initiation back to WireGuard's full
// RekeyTimeout instead of resending until the tunnel gives up.
func TestSlowGatewayStillConnectsAfterRetriesRunOut(t *testing.T) {
	gwDelay := 300 * time.Millisecond // longer than the 200 ms test interval
	limit := time.Duration(firstHandshakeRetries)*200*time.Millisecond + gwDelay + time.Second
	if took, _ := lateGatewayFirstPacket(t, 0, gwDelay, true); took > limit {
		t.Fatalf("first packet took %s with a gateway answering %s late; want under %s", took, gwDelay, limit)
	}
}

func TestRetryStopsOnceHandshakeCompletes(t *testing.T) {
	_, guest := lateGatewayFirstPacket(t, 0, 0, true)
	first := handshakeTime(t, guest)
	time.Sleep(time.Second) // five retry intervals
	if handshakeTime(t, guest) != first {
		t.Fatal("session renewed after the first handshake completed")
	}
}

func handshakeTime(t *testing.T, dev *device.Device) string {
	t.Helper()
	cfg, err := dev.IpcGet()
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
