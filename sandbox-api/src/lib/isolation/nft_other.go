//go:build !linux

package isolation

import "errors"

// Install is only supported on Linux, where the rules are enforced by nftables.
func Install(port int, drop ...int) error {
	return errors.New("API isolation requires Linux nftables")
}

// Remove has nothing to undo where Install cannot run.
func Remove() error {
	return nil
}

// Restore has nothing to reinstall where Install cannot run.
func Restore(drop ...int) error {
	return nil
}

// Installed is always false where Install cannot run.
func Installed() bool {
	return false
}
