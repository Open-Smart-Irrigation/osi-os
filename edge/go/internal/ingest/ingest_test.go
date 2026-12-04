package ingest

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"

	"osi-edge/internal/jsvalue"
)

type msg struct{ mqtt.Message }

func (msg) Ack() {}

func (msg) Topic() string   { return "application/x/device/y/event/up" }
func (msg) Payload() []byte { return []byte("{}") }

// Uplinks keep arriving while settle waiters wake (review r1 finding 4);
// nothing may panic and every settle returns once the backlog is drained.
func TestSettleOverlapsNewUplinks(t *testing.T) {
	s := New()
	var handled sync.WaitGroup
	s.Handle("h", func(context.Context, Uplink) error { time.Sleep(time.Microsecond); handled.Done(); return nil })
	s.startDispatch(context.Background())
	t.Cleanup(s.Stop)
	var wg sync.WaitGroup
	for i := 0; i < 500; i++ {
		handled.Add(1)
		wg.Add(2)
		go func() { defer wg.Done(); s.receive(nil, msg{}) }()
		go func() { defer wg.Done(); s.Settle() }()
	}
	wg.Wait()
	handled.Wait()
	s.Settle()
	if s.pending != 0 {
		t.Fatalf("pending %d", s.pending)
	}
}

func TestHandlerPanicIsRecoveredAndLaterHandlersRun(t *testing.T) {
	s := New()
	ran := false
	s.Handle("boom", func(context.Context, Uplink) error { panic("boom") })
	s.Handle("after", func(context.Context, Uplink) error { ran = true; return nil })
	s.startDispatch(context.Background())
	t.Cleanup(s.Stop)
	s.receive(nil, msg{})
	s.Settle()
	if !ran {
		t.Fatal("handler after a panicking one did not run")
	}
}

func TestHandlerConversionIsReportedAsJSError(t *testing.T) {
	h := named{"conversion", func(context.Context, Uplink) error {
		jsvalue.Obj(jsvalue.Property("toString", jsvalue.Nil())).MustNumber()
		t.Error("uplink handler continued after conversion error")
		return nil
	}}
	var exception *jsvalue.JSError
	if err := run(t.Context(), h, Uplink{}); !errors.As(err, &exception) || exception.Name != "TypeError" {
		t.Fatalf("uplink conversion error = %v", err)
	}
}

type qos1Msg struct {
	msg
	body string
	ack  func()
}

func (m qos1Msg) QoS() byte       { return 1 }
func (m qos1Msg) Payload() []byte { return []byte(m.body) }
func (m qos1Msg) Ack()            { m.ack() }

func TestDeferredIngestPreservesOrderedHandlersAndPUBACK(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := New()
		var ordered, acks []string
		releaseA := make(chan struct{})
		completedB := false
		s.Handle("ordered", func(_ context.Context, u Uplink) error {
			ordered = append(ordered, string(u.Payload))
			return nil
		})
		s.HandleDeferred("valve", func(ctx context.Context, u Uplink) (func() error, error) {
			switch string(u.Payload) {
			case "A":
				return func() error {
					select {
					case <-releaseA:
					case <-ctx.Done():
					}
					return nil
				}, nil
			case "B":
				return func() error { completedB = true; return nil }, nil
			default:
				return nil, nil
			}
		})
		s.startDispatch(t.Context())
		defer s.Stop()
		for _, body := range []string{"A", "B", "sensor-1", "sensor-2"} {
			s.receive(nil, qos1Msg{body: body, ack: func() { acks = append(acks, body) }})
		}
		settled := false
		go func() { s.Settle(); settled = true }()
		synctest.Wait()
		want := []string{"A", "B", "sensor-1", "sensor-2"}
		if !completedB || !slices.Equal(ordered, want) || len(acks) != 0 || settled {
			t.Fatalf("while A waits: ordered=%v B completed=%v ACKs=%v settled=%v", ordered, completedB, acks, settled)
		}
		close(releaseA)
		synctest.Wait()
		if !settled || !slices.Equal(acks, want) {
			t.Fatalf("after A releases: ACKs=%v settled=%v", acks, settled)
		}
	})
}

func TestDeferredIngestBackpressureAndStopLeavePendingQoS1(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := New()
		defer func() {
			if !s.stopped {
				s.Stop()
			}
		}()
		ordered := 0
		acks := 0
		s.Handle("ordered", func(context.Context, Uplink) error { ordered++; return nil })
		s.HandleDeferred("held valve", func(ctx context.Context, u Uplink) (func() error, error) {
			if string(u.Payload) != "A" {
				return nil, nil
			}
			return func() error { <-ctx.Done(); return nil }, nil
		})
		s.startDispatch(t.Context())
		ack := func() { acks++ }
		s.receive(nil, qos1Msg{body: "A", ack: ack})
		for range maxAdmitted - 1 {
			s.receive(nil, qos1Msg{body: "sensor", ack: ack})
		}
		delivered := false
		go func() {
			s.receive(nil, qos1Msg{body: "over capacity", ack: ack})
			delivered = true
		}()
		synctest.Wait()
		if delivered || ordered != maxAdmitted || s.admitted != maxAdmitted || s.pending != maxAdmitted+1 || acks != 0 {
			t.Fatalf("saturated: extra returned=%v ordered=%d admitted=%d pending=%d ACKs=%d",
				delivered, ordered, s.admitted, s.pending, acks)
		}

		s.Stop()
		s.Settle()
		synctest.Wait()
		if !delivered || s.admitted != 0 || s.pending != 0 || acks != 0 {
			t.Fatalf("after stop: extra returned=%v admitted=%d pending=%d ACKs=%d", delivered, s.admitted, s.pending, acks)
		}
	})
}
