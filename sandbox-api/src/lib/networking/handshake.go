package networking

import (
	"strings"
	"time"

	"github.com/sirupsen/logrus"
	"golang.zx2c4.com/wireguard/device"
)

const (
	// firstHandshakeRetry is how long to wait before resending the first
	// handshake. WireGuard on its own waits device.RekeyTimeout (5 s).
	firstHandshakeRetry = time.Second
	// firstHandshakeRetries caps the fast resends. Each resend replaces the
	// pending initiation, so a reply slower than firstHandshakeRetry is lost;
	// after the cap WireGuard's own timer gives the last initiation a full
	// RekeyTimeout, so a slow gateway costs at most this many seconds more.
	firstHandshakeRetries = 3
)

// retryFirstHandshake resends the handshake every interval, at most retries
// times, until the first one completes. When many sandboxes start at once,
// the gateway can receive a sandbox's first initiation before it has been
// told about that peer and drops it; WireGuard would only retry after
// RekeyTimeout.
func retryFirstHandshake(dev *device.Device, peer *device.Peer, interval time.Duration, retries int, stop <-chan struct{}) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for attempt := 0; attempt < retries; attempt++ {
		select {
		case <-stop:
			return
		case <-ticker.C:
		}
		if hasHandshake(dev) {
			if attempt > 0 {
				logrus.Infof("[WireGuard] First handshake completed after %d fast retries", attempt)
			}
			return
		}
		// SendHandshakeInitiation sends at most once per RekeyTimeout;
		// expiring the (still empty) session lifts that limit. A handshake
		// completing between the check and here costs one more round trip.
		peer.ExpireCurrentKeypairs()
		if err := peer.SendHandshakeInitiation(false); err != nil {
			logrus.WithError(err).Debug("[WireGuard] Failed to resend the first handshake")
		}
	}
}

// hasHandshake reports whether the device's peer has completed a handshake.
func hasHandshake(dev *device.Device) bool {
	cfg, err := dev.IpcGet()
	if err != nil {
		return false
	}
	for line := range strings.SplitSeq(cfg, "\n") {
		if v, ok := strings.CutPrefix(line, "last_handshake_time_sec="); ok && v != "0" {
			return true
		}
	}
	return false
}
