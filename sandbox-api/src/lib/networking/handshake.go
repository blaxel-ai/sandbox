package networking

import (
	"strings"
	"time"

	"github.com/sirupsen/logrus"
	"golang.zx2c4.com/wireguard/device"
)

const (
	// firstHandshakeRetry is how often the first handshake is resent until one
	// completes. WireGuard on its own waits device.RekeyTimeout (5 s).
	firstHandshakeRetry = time.Second
	// firstHandshakeWindow bounds the fast retries; after it WireGuard's own
	// timers carry on.
	firstHandshakeWindow = 20 * time.Second
)

// retryFirstHandshake resends the handshake every firstHandshakeRetry until
// the first one completes. When many sandboxes start at once, the gateway can
// receive a sandbox's first initiation before it has been told about that
// peer and drops it; WireGuard would only retry after RekeyTimeout.
func retryFirstHandshake(dev *device.Device, peer *device.Peer, interval, window time.Duration, stop <-chan struct{}) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	deadline := time.After(window)
	for attempt := 1; ; attempt++ {
		select {
		case <-stop:
			return
		case <-deadline:
			logrus.Warn("[WireGuard] No handshake with the gateway yet, leaving retries to WireGuard")
			return
		case <-ticker.C:
		}
		if hasHandshake(dev) {
			if attempt > 1 {
				logrus.Infof("[WireGuard] First handshake completed after %d fast retries", attempt-1)
			}
			return
		}
		// SendHandshakeInitiation sends at most once per RekeyTimeout;
		// expiring the (still empty) session lifts that limit.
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
