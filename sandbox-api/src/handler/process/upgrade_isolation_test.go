package process

import (
	"path/filepath"
	"slices"
	"testing"
)

// TestValidationRestoresIsolation verifies the live instance's isolation rules
// are put back when validation fails, since the validation instance may have
// rewritten them for its own port.
func TestValidationRestoresIsolation(t *testing.T) {
	restored := 0
	previous := restoreIsolation
	restoreIsolation = func(drop ...int) error {
		restored++
		if !slices.Equal(drop, []int{ValidationPort}) {
			t.Errorf("isolation restored dropping ports %v, want [%d]", drop, ValidationPort)
		}
		return nil
	}
	t.Cleanup(func() { restoreIsolation = previous })

	if err := validateAndRestoreIsolation(filepath.Join(t.TempDir(), "missing")); err == nil {
		t.Fatal("validation of a missing binary succeeded")
	}
	if restored != 1 {
		t.Fatalf("isolation restored %d times after a failed validation, want 1", restored)
	}
}
