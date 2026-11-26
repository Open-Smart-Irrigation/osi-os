package procfence

import (
	"testing"
	"time"
)

// This package's test binary is its own process, so closing the fence here
// affects no other package's tests.
func TestAdmitBlocksOnceClosed(t *testing.T) {
	Admit() // open: returns
	Close()
	Close() // idempotent
	if !Closed() {
		t.Fatal("fence not closed")
	}
	done := make(chan struct{})
	go func() {
		Admit()
		close(done)
	}()
	select {
	case <-done:
		t.Fatal("Admit returned after Close")
	case <-time.After(100 * time.Millisecond):
	}
}
