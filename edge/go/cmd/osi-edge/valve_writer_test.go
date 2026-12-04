package main

import (
	"strings"
	"sync"
	"testing"
	"time"
)

const writerTestA = "A840410000000001"
const writerTestB = "A840410000000003"

func writerTail(w *valveWriters, eui string) chan struct{} {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.tails[valveWriterKey(eui)]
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

func TestValveWriterUsesDeviceFIFO(t *testing.T) {
	var w valveWriters
	a := sync.OnceFunc(w.lock(writerTestA, ""))
	defer a()
	previous := writerTail(&w, writerTestA)
	entered := make(chan int, 2)
	for i := range 2 {
		go func() {
			defer w.lock(" "+strings.ToLower(writerTestA)+" ", "")()
			entered <- i
		}()
		previous = waitWriterTail(t, &w, writerTestA, previous)
	}
	b := make(chan struct{})
	go func() {
		defer close(b)
		defer w.lock(writerTestB, "")()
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
	a := sync.OnceFunc(w.lock(writerTestA, ""))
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
		defer w.lock(writerTestB, "")()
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
	release := sync.OnceFunc(b.valves.lock(writerTestA, ""))
	defer release()
	previous := writerTail(&b.valves, writerTestA)
	worker := make(chan error, 1)
	go func() { worker <- b.valveOnceTick(ctx) }()
	waitWriterTail(t, &b.valves, writerTestA, previous)
	other := make(chan error, 1)
	go func() {
		defer b.valves.lock(writerTestB, "")()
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
