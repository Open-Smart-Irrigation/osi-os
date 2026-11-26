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

func TestAdmitWaitsForThePass(t *testing.T) {
	// Tests run in source order: the fence is already closed here. Admit must
	// not return while the pass is held, nor after it with the fence closed.
	PassBegin(1)
	done := make(chan struct{})
	go func() {
		Admit()
		close(done)
	}()
	select {
	case <-done:
		t.Fatal("Admit returned during a timers pass")
	case <-time.After(100 * time.Millisecond):
	}
	// The fence is closed (previous test): after the pass the caller still
	// never returns.
	PassEnd()
	select {
	case <-done:
		t.Fatal("Admit returned with the fence closed")
	case <-time.After(100 * time.Millisecond):
	}
}

func TestReentryIsDetected(t *testing.T) {
	ReentryCheck = func() uint64 { return 7 }
	defer func() { ReentryCheck = nil }()
	PassBegin(7)
	defer PassEnd()
	defer func() {
		if recover() == nil {
			t.Fatal("a fenced operation inside the pass was not detected")
		}
	}()
	Admit()
}

func BenchmarkPass(b *testing.B) {
	for b.Loop() {
		PassBegin(1)
		PassEnd()
	}
}
