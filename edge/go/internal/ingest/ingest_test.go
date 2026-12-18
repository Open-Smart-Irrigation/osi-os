package ingest

import (
	"context"
	"errors"
	"net"
	"slices"
	"strings"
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
	id   uint16
	dup  bool
}

func (m qos1Msg) Qos() byte         { return 1 }
func (m qos1Msg) Payload() []byte   { return []byte(m.body) }
func (m qos1Msg) Ack()              { m.ack() }
func (m qos1Msg) MessageID() uint16 { return m.id }
func (m qos1Msg) Duplicate() bool   { return m.dup }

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

type replayTestSocket struct {
	net.Conn
	closed chan struct{}
}

func (c replayTestSocket) Close() error { close(c.closed); return nil }

func TestDeferredReplayPreservesPrefixAndIndependentWriter(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := New()
		var acks, ordered []string
		var writesA, writesB int
		fail := true
		s.Handle("ordered", func(_ context.Context, u Uplink) error {
			ordered = append(ordered, string(u.Payload))
			return nil
		})
		s.HandleDeferred("valve", func(_ context.Context, u Uplink) (func() error, error) {
			switch string(u.Payload) {
			case "A1", "A2":
				return func() error {
					return u.WithDeviceReplay("A", func() error {
						writesA++
						if fail {
							return ReplayOnError(errors.New("commit failed"), "")
						}
						return nil
					})
				}, nil
			case "B":
				return func() error {
					return u.WithDeviceReplay("B", func() error { writesB++; return nil })
				}, nil
			default:
				return nil, nil
			}
		})
		s.startDispatch(t.Context())
		defer s.Stop()
		installSocket := func() chan struct{} {
			socket := replayTestSocket{closed: make(chan struct{})}
			ctx, cancel := context.WithCancelCause(s.ctx)
			s.mu.Lock()
			s.conn = &localConnection{Conn: socket, ctx: ctx, cancel: cancel}
			s.mu.Unlock()
			return socket.closed
		}
		ids := []string{"prefix", "A1", "A2", "B", "sensor"}
		send := func(body string, dup bool) {
			s.receive(nil, qos1Msg{body: body, id: uint16(slices.Index(ids, body) + 1), dup: dup, ack: func() { acks = append(acks, body) }})
			synctest.Wait()
		}
		oldClosed := installSocket()
		for _, body := range ids {
			send(body, false)
		}
		if writesA != 1 || writesB != 1 || !slices.Equal(acks, []string{"prefix"}) ||
			!slices.Equal(ordered, []string{"prefix", "A1", "A2", "B", "sensor"}) {
			t.Fatalf("before reconnect: writes A=%d B=%d ACKs=%v ordered=%v", writesA, writesB, acks, ordered)
		}
		select {
		case <-oldClosed:
			t.Fatal("socket closed without backoff")
		default:
		}
		s.Settle()
		<-oldClosed
		fail = false
		newClosed := installSocket()
		for _, body := range []string{"A1", "A2", "B", "sensor"} {
			send(body, true)
		}
		s.Settle()
		if writesA != 3 || writesB != 2 || !slices.Equal(acks, []string{"prefix", "A1", "A2", "B", "sensor"}) {
			t.Fatalf("after reconnect: writes A=%d B=%d ACKs=%v", writesA, writesB, acks)
		}
		select {
		case <-newClosed:
			t.Fatal("completed work closed the replacement socket")
		default:
		}
	})
}

func TestStopCancelsReplayBackoffWithoutAcknowledging(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := New()
		s.HandleDeferred("valve", func(_ context.Context, u Uplink) (func() error, error) {
			return func() error {
				return u.WithDeviceReplay("A", func() error { return ReplayOnError(errors.New("commit failed"), "") })
			}, nil
		})
		s.startDispatch(t.Context())
		ctx, cancel := context.WithCancelCause(s.ctx)
		closed := make(chan struct{})
		s.mu.Lock()
		s.conn = &localConnection{Conn: replayTestSocket{closed: closed}, ctx: ctx, cancel: cancel}
		s.mu.Unlock()
		s.receive(nil, qos1Msg{ack: func() { t.Error("failed delivery received PUBACK") }})
		synctest.Wait()
		before := time.Now()
		s.Stop()
		if time.Since(before) != 0 || s.pending != 0 || s.admitted != 0 {
			t.Fatal("stop did not cancel backoff and drain delivery accounting")
		}
	})
}

func TestDeferredReplayExhaustsKeylessDeliveryAndAllowsPacketIDReuse(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := New()
		attempts, acks := 0, 0
		s.HandleDeferred("valve", func(_ context.Context, u Uplink) (func() error, error) {
			return func() error {
				return u.WithDeviceReplay("A", func() error {
					attempts++
					return ReplayOnError(errors.New("commit failed"), "")
				})
			}, nil
		})
		s.startDispatch(t.Context())
		defer s.Stop()
		for index, dup := range []bool{false, true, true, true, false} {
			ctx, cancel := context.WithCancelCause(s.ctx)
			closed := make(chan struct{})
			s.mu.Lock()
			s.conn = &localConnection{Conn: replayTestSocket{closed: closed}, ctx: ctx, cancel: cancel}
			s.mu.Unlock()
			start := time.Now()
			s.receive(nil, qos1Msg{id: 42, dup: dup, ack: func() { acks++ }})
			s.Settle()
			synctest.Wait()
			wantAttempts := []int{1, 2, 3, 3, 4}[index]
			wantACKs := []int{0, 0, 1, 2, 2}[index]
			wantCounter := []uint64{0, 0, 1, 1, 1}[index]
			if attempts != wantAttempts || acks != wantACKs || s.DeadLetters() != wantCounter {
				t.Fatalf("delivery %d: attempts %d, PUBACKs %d, dead letters %d", index+1, attempts, acks, s.DeadLetters())
			}
			var wantBackoff time.Duration
			if index < 2 || index == 4 {
				wantBackoff = replayBackoff
			}
			if time.Since(start) != wantBackoff {
				t.Fatalf("delivery %d: backoff %s, want %s", index+1, time.Since(start), wantBackoff)
			}
			cancel(nil)
		}
	})
}

// OnError sees each handler error the worker logs, with the handler name,
// including a thrown JS error; a replay marker on a replayed uplink is not
// an error.
func TestOnErrorSeesHandlerErrors(t *testing.T) {
	s := New()
	s.ctx = context.Background()
	var seen []string
	s.OnError = func(name string, err error) { seen = append(seen, name+": "+err.Error()) }
	s.handle(named{"synthetic", func(context.Context, Uplink) error { return errors.New("synthetic failure") }}, Uplink{})
	s.handle(named{"thrown", func(context.Context, Uplink) error {
		panic(&jsvalue.JSError{Name: "TypeError", Message: "synthetic thrown"})
	}}, Uplink{})
	s.handle(named{"quiet", func(context.Context, Uplink) error { return nil }}, Uplink{})
	if strings.Join(seen, "|") != "synthetic: synthetic failure|thrown: synthetic thrown" {
		t.Fatal(seen)
	}
}
