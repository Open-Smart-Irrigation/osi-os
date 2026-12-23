package main

// The unclaim of a valve holds the write gate and the valve writers from
// before its transaction until the last clear is sent, as lifecycle.js
// applyLifecycleMutation (de8abaa0 lifecycle.js:1126-1170) runs the
// transaction, cancelUnclaimedValveActuations and sendClears inside one
// dispatch.withValveWriters. Nothing else may take the valve between the
// commit, the in-flight cancel and the clears: a writer that does can make
// the post-commit work give up (final false), or have its own clears wiped
// by the cancel's whole-queue flush.
//
// The order is forced, not timed. A second connection holds the SQLite write
// lock, so the unclaim waits in BEGIN IMMEDIATE while it holds the gate. The
// test queues a gate writer behind it, then releases SQLite. The gate writer
// gets the gate the first moment the unclaim lets it go, and a contending
// valve writer takes the valve while the gate is still the test's.

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/chirpstack/chirpstack/api/go/v4/api"

	"osi-edge/internal/jsvalue"
)

type unclaimHoldRun struct {
	b     *backend
	radio *stockRadio
	now   func() time.Time
	run   func() (jsvalue.Value, error) // the unclaim; its valve cleanup
}

// unclaimHoldLocal is DELETE /api/devices/:deveui of a valve with an
// accepted open, on the synthetic ChirpStack device service.
func unclaimHoldLocal(t *testing.T) *unclaimHoldRun {
	t.Helper()
	b := membershipBackend(t, "", membershipSWTPolicy, membershipSchedule, membershipOccurrence, editPending, stockOpenAccepted)
	r := &unclaimHoldRun{b: b, radio: startStockRadio(t), now: time.Now}
	token := historySessionToken(t, 1, "farmer")
	r.run = func() (jsvalue.Value, error) {
		w := membershipCall(b, "DELETE", "/api/devices/"+membershipValve, token, "")
		if w.Code != 200 {
			return jsvalue.Value{}, fmt.Errorf("status %d %s", w.Code, w.Body.String())
		}
		got, err := jsvalue.Parse(w.Body.Bytes())
		return got.Get("valve_cleanup"), err
	}
	return r
}

// unclaimHoldCloud is the same valve's UNCLAIM_DEVICE with the production
// cleanup adapter (dispatchUnclaim).
func unclaimHoldCloud(t *testing.T) *unclaimHoldRun {
	t.Helper()
	h := newUnclaimRig(t, true)
	historyRun(t, h.b, strings.Replace(editPending, ",11,", ",1,", 1), stockOpenAccepted)
	r := &unclaimHoldRun{b: h.b, radio: startStockRadio(t), now: h.commandClock}
	cmd := flagsPoll(t, h.cycleRig, unclaimItem(91, unclaimValve))
	var acks []jsvalue.Value
	a := scheduleCommandAdapter{gateway: jwrTestGateway, now: h.commandClock, record: func(m jsvalue.Value) {
		acks = append(acks, m.Get("payload"))
	}}
	r.run = func() (jsvalue.Value, error) {
		if err := h.b.applyUnclaimCleanup(context.Background(), cmd, h.b.unclaimCleanup(a)); err != nil {
			return jsvalue.Value{}, err
		}
		if len(acks) != 1 {
			return jsvalue.Value{}, fmt.Errorf("%d acks", len(acks))
		}
		return acks[0].Get("valveCleanup"), nil
	}
	return r
}

func unclaimHoldRig(t *testing.T, path string) *unclaimHoldRun {
	t.Helper()
	var r *unclaimHoldRun
	if path == "local" {
		r = unclaimHoldLocal(t)
	} else {
		r = unclaimHoldCloud(t)
	}
	r.radio.queue = []*api.DeviceQueueItem{{Id: "00000000-0000-4000-8000-000000000099", DevEui: "a840410000000001", FPort: 1}}
	return r
}

func unclaimHoldWait(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(20 * time.Second):
		t.Fatal("deadlock or stall: " + what)
	}
}

// unclaimContended runs the unclaim with hold contending for the valve writer
// at the first moment the unclaim lets the write gate go.
func unclaimContended(t *testing.T, r *unclaimHoldRun, hold func(key string, answered <-chan struct{})) jsvalue.Value {
	t.Helper()
	ctx := context.Background()
	other, err := openDB(r.b.db.path)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	conn, err := other.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		t.Fatal(err)
	}
	answered := make(chan struct{})
	var cleanup jsvalue.Value
	var runErr error
	go func() {
		cleanup, runErr = r.run()
		close(answered)
	}()
	// 1. The unclaim holds the gate and waits for SQLite.
	for start := time.Now(); r.b.writes.TryLock(); time.Sleep(time.Millisecond) {
		r.b.writes.Unlock()
		if time.Since(start) > 10*time.Second {
			t.Fatal("the unclaim never took the write gate")
		}
	}
	// 2. A gate writer queues behind the unclaim's read lock.
	gate := make(chan struct{})
	go func() {
		r.b.writes.Lock()
		close(gate)
	}()
	for r.b.writes.TryRLock() {
		r.b.writes.RUnlock()
		time.Sleep(time.Millisecond)
	}
	// 3. The unclaim commits.
	if _, err := conn.ExecContext(ctx, "ROLLBACK"); err != nil {
		t.Fatal(err)
	}
	conn.Close()
	unclaimHoldWait(t, gate, "write gate")
	var owner storedValue
	if err := r.b.db.QueryRowContext(ctx, "SELECT COALESCE(user_id,'-') FROM devices WHERE deveui=?", membershipValve).Scan(&owner); err != nil {
		t.Fatal(err)
	}
	if owner.jsString() != "-" {
		t.Fatalf("unclaim not committed when the gate came free: user_id=%s", owner.jsString())
	}
	// 4. The contender takes the valve writer, then the gate goes.
	held, holdDone := make(chan struct{}), make(chan struct{})
	go func() {
		hold(valveWriterKey(membershipValve), answered)
		close(holdDone)
	}()
	go func() {
		for writerTail(&r.b.valves, membershipValve) == nil {
			select {
			case <-holdDone:
				close(held)
				return
			default:
				time.Sleep(100 * time.Microsecond)
			}
		}
		close(held)
	}()
	unclaimHoldWait(t, held, "contender")
	t0 := time.Now()
	r.b.writes.Unlock()
	unclaimHoldWait(t, answered, "answer")
	t.Logf("answered %s after the gate went", time.Since(t0).Round(time.Millisecond))
	unclaimHoldWait(t, holdDone, "contender finish")
	if runErr != nil {
		t.Fatal(runErr)
	}
	return cleanup
}

// unclaimHoldWant: the cleanup is final, the cancel came first and flushed
// once, and the removal (#877: the scheduler deactivate, then the seven
// clears) was sent after it and stayed sent.
func unclaimHoldWant(t *testing.T, r *unclaimHoldRun, cleanup jsvalue.Value, calls []string) {
	t.Helper()
	t.Logf("valve_cleanup %s", jwrJSON(t, cleanup))
	t.Logf("radio calls %q", calls)
	pushes := jwrDB(t, r.b, "SELECT IFNULL(group_concat(state||':'||n),'none') FROM (SELECT state, count(*) n FROM valve_schedule_pushes WHERE device_eui=? GROUP BY state ORDER BY state)", membershipValve)
	t.Logf("pushes %s; readiness %s", pushes, jwrDB(t, r.b, stockReadiness))
	if !cleanup.Get("final").Truthy() || cleanup.Get("clearing_downlinks_sent").Num != 8 || !cleanup.Get("whole_queue_flushed").Truthy() {
		t.Errorf("cleanup not final with eight removal frames after a flush")
	}
	if got, want := strings.Join(calls, ","), strings.Join(stockRemovalList(true), ","); got != want {
		t.Errorf("radio calls differ from the uncontended order")
	}
	if strings.Contains(pushes, "FAILED") {
		t.Errorf("a clear was wiped: %s", pushes)
	}
	if !r.b.writes.TryLock() {
		t.Fatal("write gate still held")
	}
	r.b.writes.Unlock()
	if writerTail(&r.b.valves, membershipValve) != nil {
		t.Fatal("valve writer still held")
	}
}

func TestUnclaimHoldControl(t *testing.T) {
	for _, path := range []string{"local", "cloud"} {
		t.Run(path, func(t *testing.T) {
			r := unclaimHoldRig(t, path)
			// No premature release: the gate and the valve writer are held
			// at the cancel's flush and at every clear.
			var free []string
			check := func(at string) {
				if r.b.writes.TryLock() {
					r.b.writes.Unlock()
					free = append(free, at+": gate")
				}
				if writerTail(&r.b.valves, membershipValve) == nil {
					free = append(free, at+": valve writer")
				}
			}
			r.radio.onFlush = func() { check("flush") }
			r.radio.onEnqueue = func(n int) { check(fmt.Sprint("enqueue ", n)) }
			cleanup, err := r.run()
			if err != nil {
				t.Fatal(err)
			}
			if len(free) != 0 {
				t.Errorf("released early: %q", free)
			}
			unclaimHoldWant(t, r, cleanup, r.radio.take())
		})
	}
}

// The contenders of the item 10 P1 review, on both paths.
func TestUnclaimHoldContended(t *testing.T) {
	for _, path := range []string{"local", "cloud"} {
		for _, tc := range []struct {
			name string
			hold func(r *unclaimHoldRun) func(string, <-chan struct{})
		}{
			// One holder keeps the valve past valvePolicyWait (3 s).
			{"writer_cap", func(r *unclaimHoldRun) func(string, <-chan struct{}) {
				return func(key string, answered <-chan struct{}) {
					unlock, err := r.b.valves.lockPolicy(context.Background(), map[string]struct{}{key: {}})
					if err != nil {
						panic(err)
					}
					defer unlock()
					select {
					case <-answered:
					case <-time.After(4 * time.Second):
					}
				}
			}},
			// Short holders hand the valve on, one after another: lockPolicy
			// spends its three looks without waiting out the 3 s.
			{"attempt_budget", func(r *unclaimHoldRun) func(string, <-chan struct{}) {
				return func(key string, answered <-chan struct{}) {
					w := &r.b.valves
					w.mu.Lock()
					entry := w.append(key)
					w.mu.Unlock()
					for i := 0; ; i++ {
						stop := i == 19
						select {
						case <-answered:
							stop = true
						case <-time.After(50 * time.Millisecond):
						}
						// Hand the valve to the next short holder in one step.
						w.mu.Lock()
						w.remove(key, entry)
						if !stop {
							entry = w.append(key)
						}
						w.mu.Unlock()
						if stop {
							return
						}
					}
				}
			}},
			// The pending clear tick on a slow ChirpStack (600 ms an enqueue).
			{"slow_clear_tick", func(r *unclaimHoldRun) func(string, <-chan struct{}) {
				r.radio.onEnqueue = func(int) { time.Sleep(600 * time.Millisecond) }
				return func(string, <-chan struct{}) {
					if err := r.b.emitPendingValveClear(context.Background(), membershipValve, r.now()); err != nil {
						panic(err)
					}
				}
			}},
			// The pending clear tick on a fast ChirpStack.
			{"fast_clear_tick", func(r *unclaimHoldRun) func(string, <-chan struct{}) {
				return func(string, <-chan struct{}) {
					if err := r.b.emitPendingValveClear(context.Background(), membershipValve, r.now()); err != nil {
						panic(err)
					}
				}
			}},
		} {
			t.Run(path+"/"+tc.name, func(t *testing.T) {
				r := unclaimHoldRig(t, path)
				cleanup := unclaimContended(t, r, tc.hold(r))
				r.radio.onEnqueue = nil
				unclaimHoldWant(t, r, cleanup, r.radio.take())
			})
		}
	}
}
