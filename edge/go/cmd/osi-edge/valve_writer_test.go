package main

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/chirpstack/chirpstack/api/go/v4/api"
	"google.golang.org/grpc"
)

const writerTestA = "A840410000000001"
const writerTestB = "A840410000000003"

func writerTail(w *valveWriters, eui string) chan struct{} {
	w.mu.Lock()
	defer w.mu.Unlock()
	if q := w.queues[valveWriterKey(eui)]; q != nil {
		return q.Back().Value.(valveWriterWaiter).done
	}
	return nil
}

func waitWriterTail(t *testing.T, w *valveWriters, eui string, previous chan struct{}) chan struct{} {
	t.Helper()
	for deadline := time.Now().Add(time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		if tail := writerTail(w, eui); tail != nil && tail != previous {
			return tail
		}
	}
	t.Fatal("writer did not join the device queue")
	return nil
}

func awaitWriter[T any](t *testing.T, done <-chan T) T {
	t.Helper()
	select {
	case result := <-done:
		return result
	case <-time.After(time.Second):
		t.Fatal("writer did not finish")
		var zero T
		return zero
	}
}

func mustLockValve(t *testing.T, w *valveWriters, eui string) func() {
	t.Helper()
	unlock, err := w.lock(t.Context(), eui, "")
	if err != nil {
		t.Error(err)
		return func() {}
	}
	return unlock
}

func TestValveWriterUsesDeviceFIFO(t *testing.T) {
	var w valveWriters
	a := sync.OnceFunc(mustLockValve(t, &w, writerTestA))
	defer a()
	previous := writerTail(&w, writerTestA)
	entered := make(chan int, 2)
	for i := range 2 {
		go func() {
			defer mustLockValve(t, &w, " "+strings.ToLower(writerTestA)+" ")()
			entered <- i
		}()
		previous = waitWriterTail(t, &w, writerTestA, previous)
	}
	b := make(chan struct{})
	go func() {
		defer close(b)
		defer mustLockValve(t, &w, writerTestB)()
	}()
	awaitWriter(t, b)
	select {
	case <-entered:
		t.Fatal("a same-device waiter entered before A released")
	default:
	}
	a()
	for want := range 2 {
		if got := awaitWriter(t, entered); got != want {
			t.Fatalf("admission %d, want %d", got, want)
		}
	}
	awaitWriter(t, previous)
	if writerTail(&w, writerTestA) != nil || writerTail(&w, writerTestB) != nil {
		t.Fatal("idle device queues were retained")
	}
}

func TestValveWriterPolicyWaitDoesNotReserveAnotherDevice(t *testing.T) {
	var w valveWriters
	a := sync.OnceFunc(mustLockValve(t, &w, writerTestA))
	defer a()
	policy := make(chan func(), 1)
	keys := map[string]struct{}{writerTestA: {}, writerTestB: {}}
	go func() {
		unlock, err := w.lockPolicy(t.Context(), keys)
		if err == nil {
			policy <- unlock
		}
	}()
	b := make(chan struct{})
	go func() {
		defer close(b)
		defer mustLockValve(t, &w, writerTestB)()
	}()
	awaitWriter(t, b)
	select {
	case unlock := <-policy:
		unlock()
		t.Fatal("multi-device policy entered while A was held")
	default:
	}
	a()
	unlock := awaitWriter(t, policy)
	if writerTail(&w, writerTestA) == nil || writerTail(&w, writerTestB) == nil {
		t.Error("policy did not reserve both devices once available")
	}
	unlock()
}

func TestValveWriterOnceWaitReleasesSQLite(t *testing.T) {
	ctx := t.Context()
	db, err := openTestFarmDB("sqlite", copySeed(t, t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.ExecContext(ctx, `INSERT INTO devices(deveui,name,type_id,created_at,updated_at)
		VALUES (?,'Test A','STREGA_VALVE',datetime('now'),datetime('now'))`, writerTestA); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO valve_schedules(schedule_uuid,device_eui,kind,fire_at,duration_minutes,timezone,once_state)
		VALUES ('writer-once-schedule',?,'ONCE',?,2,'UTC','PENDING')`, writerTestA, valveISO(time.Now().Add(-time.Hour))); err != nil {
		t.Fatal(err)
	}
	b := &backend{db: db}
	release := sync.OnceFunc(mustLockValve(t, &b.valves, writerTestA))
	defer release()
	previous := writerTail(&b.valves, writerTestA)
	worker := make(chan error, 1)
	go func() { worker <- b.valveOnceTick(ctx) }()
	waitWriterTail(t, &b.valves, writerTestA, previous)
	other := make(chan error, 1)
	go func() {
		defer mustLockValve(t, &b.valves, writerTestB)()
		var n int
		other <- db.QueryRowContext(ctx, "SELECT count(*) FROM valve_once_dispatch_intents").Scan(&n)
	}()
	if err := awaitWriter(t, other); err != nil {
		t.Fatal(err)
	}
	release()
	if err := awaitWriter(t, worker); err != nil {
		t.Fatal(err)
	}
	var state string
	if err := db.QueryRowContext(ctx, "SELECT once_state FROM valve_schedules WHERE schedule_uuid='writer-once-schedule'").Scan(&state); err != nil || state != "SKIPPED" {
		t.Fatalf("missed schedule after A released: state %q, err %v", state, err)
	}
}

func TestValveWriterDropsCanceledWaitersBeforeClose(t *testing.T) {
	b := newHistoryWorkspacesBackend(t, "0", `INSERT INTO devices(deveui,name,type_id,user_id,created_at,updated_at)
		VALUES ('`+writerTestA+`','Test A','STREGA_VALVE',1,'2026-01-01','2026-01-01')`)
	w := &b.valves
	held := sync.OnceFunc(mustLockValve(t, w, writerTestA))
	defer held()
	const burst = 32
	var stop []context.CancelFunc
	results := make(chan struct{}, burst)
	admitted := make(chan string, 3)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("CHIRPSTACK_APP_ACTUATORS", "synthetic-actuators")
	t.Setenv("CHIRPSTACK_API_URL", "http://"+listener.Addr().String())
	t.Setenv("CHIRPSTACK_API_KEY", "synthetic")
	server := grpc.NewServer()
	api.RegisterDeviceServiceServer(server, &testValveRadio{enqueue: func(_ context.Context, request *api.EnqueueDeviceQueueItemRequest) (*api.EnqueueDeviceQueueItemResponse, error) {
		item := request.GetQueueItem()
		if item.GetDevEui() != writerTestA || item.GetFPort() != 1 || string(item.GetData()) != "0" {
			t.Errorf("unexpected CLOSE frame: %v", item)
		}
		admitted <- "CLOSE"
		return &api.EnqueueDeviceQueueItemResponse{Id: "d4e9ac79-94b1-4971-9495-96cf10c34122"}, nil
	}})
	go func() { _ = server.Serve(listener) }()
	defer server.Stop()
	authorization := historySessionToken(t, 1, "farmer")
	closeValve := func(ctx context.Context) *httptest.ResponseRecorder {
		req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/valve/"+writerTestA, strings.NewReader(`{"action":"CLOSE"}`))
		req.Header.Set("Authorization", authorization)
		req.Header.Set("Content-Type", "application/json")
		response := httptest.NewRecorder()
		b.ServeHTTP(response, req)
		return response
	}
	queueLive := func(name string) {
		previous := writerTail(w, writerTestA)
		go func() {
			defer mustLockValve(t, w, writerTestA)()
			admitted <- name
		}()
		waitWriterTail(t, w, writerTestA, previous)
	}
	queueLive("first")
	for i := range burst {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		stop = append(stop, cancel)
		previous := writerTail(w, writerTestA)
		go func() {
			closeValve(ctx)
			results <- struct{}{}
		}()
		waitWriterTail(t, w, writerTestA, previous)
		if i == burst/2 {
			queueLive("second")
		}
	}
	previous := writerTail(w, writerTestA)
	response := make(chan *httptest.ResponseRecorder, 1)
	go func() { response <- closeValve(t.Context()) }()
	waitWriterTail(t, w, writerTestA, previous)
	for _, cancel := range stop {
		cancel()
	}
	for range burst {
		awaitWriter(t, results)
	}
	w.mu.Lock()
	depth := w.queues[writerTestA].Len()
	w.mu.Unlock()
	if depth != 4 {
		t.Fatalf("held owner and three live waiters: queue depth %d", depth)
	}
	held()
	for _, want := range []string{"first", "second", "CLOSE"} {
		if got := awaitWriter(t, admitted); got != want {
			t.Fatalf("admitted %q, want %q", got, want)
		}
	}
	reply := awaitWriter(t, response)
	if reply.Code != http.StatusAccepted || !strings.Contains(reply.Body.String(), "d4e9ac79-94b1-4971-9495-96cf10c34122") {
		t.Fatalf("live CLOSE: HTTP %d %s", reply.Code, reply.Body)
	}
	select {
	case extra := <-admitted:
		t.Fatalf("unexpected extra admission: %s", extra)
	default:
	}
}

func TestValveWriterPolicyContentionExpires(t *testing.T) {
	var w valveWriters
	held := sync.OnceFunc(mustLockValve(t, &w, writerTestA))
	defer held()
	keys := map[string]struct{}{writerTestA: {}, writerTestB: {}}
	type result struct {
		unlock func()
		err    error
	}
	policy := make(chan result, 1)
	go func() {
		unlock, err := w.lockPolicy(t.Context(), keys)
		policy <- result{unlock, err}
	}()
	b := make(chan struct{})
	go func() {
		defer close(b)
		defer mustLockValve(t, &w, writerTestB)()
	}()
	awaitWriter(t, b)
	select {
	case got := <-policy:
		if got.unlock != nil {
			got.unlock()
		}
		if !errors.Is(got.err, errValvePolicyBusy) {
			t.Fatalf("held policy set: %v", got.err)
		}
	case <-time.After(valvePolicyWait + time.Second):
		t.Fatal("policy wait exceeded its deadline")
	}
	if writerTail(&w, writerTestB) != nil {
		t.Fatal("uncontended device left reserved")
	}
	held()
	unlock, err := w.lockPolicy(t.Context(), keys)
	if err != nil {
		t.Fatal(err)
	}
	unlock()
}

func TestValveWriterPolicyExhaustsThreeLiveOwners(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var w valveWriters
		first := mustLockValve(t, &w, writerTestA)
		keys := map[string]struct{}{writerTestA: {}, writerTestB: {}}
		result := make(chan error, 1)
		go func() {
			unlock, err := w.lockPolicy(t.Context(), keys)
			if err == nil {
				unlock()
			}
			result <- err
		}()
		synctest.Wait()
		start := time.Now()
		nextOwner := func() func() {
			release := make(chan struct{})
			go func() {
				defer mustLockValve(t, &w, writerTestA)()
				<-release
			}()
			synctest.Wait()
			return sync.OnceFunc(func() { close(release) })
		}
		second := nextOwner()
		defer second()
		first()
		synctest.Wait()
		third := nextOwner()
		defer third()
		second()
		synctest.Wait()

		select {
		case err := <-result:
			if !errors.Is(err, errValvePolicyBusy) || time.Since(start) != 0 {
				t.Fatalf("policy failed to exhaust retries before its deadline: %v (%v)", err, time.Since(start))
			}
		default:
			t.Fatal("policy waited through a third busy admission")
		}
		unlockB := mustLockValve(t, &w, writerTestB)
		unlockB()
	})
}
