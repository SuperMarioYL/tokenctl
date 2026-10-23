package store

import (
	"errors"
	"testing"
	"time"
)

// TestOpenWhileHeldReportsLocked is the regression for
// fix-export-cannot-read-live-store: a second Open of a store another process
// already holds must be classified as ErrLocked so the caller can explain the
// real cause. Before the fix the failure surfaced as a bare
// `store: open <path>: timeout`, which reads like a missing or corrupt store
// rather than a lock held by the running proxy.
//
// bbolt locks the file exclusively for a read-write open, so this is a genuine
// contention case rather than a mock: the first Open below stands in for
// `tokenctl up` holding the store for the life of the process.
func TestOpenWhileHeldReportsLocked(t *testing.T) {
	path := t.TempDir() + "/tokenctl.db"
	held, err := Open(path)
	if err != nil {
		t.Fatalf("first Open: %v", err)
	}
	defer held.Close()

	start := time.Now()
	_, err = Open(path)
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("second Open succeeded while the store was held, want a lock error")
	}
	if !errors.Is(err, ErrLocked) {
		t.Fatalf("second Open err = %v, want it to wrap ErrLocked (elapsed %v)", err, elapsed)
	}
	t.Logf("second Open failed as expected after %v: %v", elapsed, err)
}

// TestOpenUncontendedStillSucceeds guards the classification from over-reaching:
// an uncontended open must still work, and reopening after the holder closed
// must succeed.
func TestOpenUncontendedStillSucceeds(t *testing.T) {
	path := t.TempDir() + "/tokenctl.db"
	first, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if err := first.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	second, err := Open(path)
	if err != nil {
		t.Fatalf("reopen after Close: %v", err)
	}
	if err := second.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
}
