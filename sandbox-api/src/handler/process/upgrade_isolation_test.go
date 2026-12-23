package process

import (
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"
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

// TestOverlappingValidationsKeepEachOthersRules verifies an upgrade attempt
// does not drop the validation port's rules while another attempt's validation
// is still running.
func TestOverlappingValidationsKeepEachOthersRules(t *testing.T) {
	var mu sync.Mutex
	active, overlapped := 0, false
	first, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	previous := restoreIsolation
	restoreIsolation = func(...int) error {
		mu.Lock()
		active++
		overlapped = overlapped || active > 1
		mu.Unlock()
		once.Do(func() {
			close(first)
			<-release
		})
		mu.Lock()
		active--
		mu.Unlock()
		return nil
	}
	t.Cleanup(func() { restoreIsolation = previous })

	missing := filepath.Join(t.TempDir(), "missing")
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); _ = validateAndRestoreIsolation(missing) }()
	<-first
	go func() { defer wg.Done(); _ = validateAndRestoreIsolation(missing) }()
	time.Sleep(200 * time.Millisecond)
	close(release)
	wg.Wait()

	if overlapped {
		t.Fatal("an upgrade attempt dropped the validation port's rules while another attempt's validation was running")
	}
}
