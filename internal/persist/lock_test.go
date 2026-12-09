package persist

import (
	"errors"
	"testing"
)

// TestLock covers the state dir's single-holder lock: a second holder is
// refused until the first lets go, which the kernel does when a process exits.
func TestLock(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	first, err := Lock(dir)
	if err != nil {
		t.Fatalf("first Lock: %v", err)
	}
	if _, err := Lock(dir); !errors.Is(err, ErrStateDirInUse) {
		t.Fatalf("second Lock = %v, want ErrStateDirInUse", err)
	}
	if err := first.Unlock(); err != nil {
		t.Fatalf("Unlock: %v", err)
	}
	if _, err := Lock(dir); err != nil {
		t.Fatalf("Lock after the first holder let go: %v", err)
	}
}
