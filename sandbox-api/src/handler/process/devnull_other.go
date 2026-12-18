//go:build !linux

package process

import "os"

// Off Linux (local development) /dev/null is left alone.
func ensureDevNull(path string) error { return nil }

func isNullDevice(f *os.File) bool {
	st, err := f.Stat()
	return err == nil && st.Mode()&os.ModeCharDevice != 0
}
