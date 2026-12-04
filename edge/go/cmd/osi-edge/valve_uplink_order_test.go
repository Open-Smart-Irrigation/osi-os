package main

import (
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"osi-edge/internal/ingest"
)

func TestDeferredSTREGAPreservesDeviceArrivalOrder(t *testing.T) {
	ctx := t.Context()
	db, err := openDB(copySeed(t, t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.ExecContext(ctx, `INSERT INTO devices(deveui,name,type_id,current_state,created_at,updated_at)
		VALUES (?, 'Test valve A', 'STREGA_VALVE', 'CLOSED', '2026-01-01', '2026-01-01'),
		       (?, 'Test valve B', 'STREGA_VALVE', 'OPEN', '2026-01-01', '2026-01-01')`, writerTestA, writerTestB); err != nil {
		t.Fatal(err)
	}

	b := &backend{db: db, testHooks: true}
	held := sync.OnceFunc(mustLockValve(t, &b.valves, writerTestA))
	defer held()
	firstAt := time.Now().UTC().Add(-3 * time.Second).Truncate(time.Millisecond)
	secondAt := firstAt.Add(time.Second)
	prepare := func(eui string, frame, bit int, at time.Time) func() error {
		t.Helper()
		payload := fmt.Sprintf(`{"time":%q,"fCnt":%d,"fPort":4,"deviceInfo":{"deviceProfileName":"STREGA","devEui":%q},"object":{"Valve":%d}}`, valveISO(at), frame, eui, bit)
		work, err := b.ingestSTREGA(ctx, ingest.Uplink{Payload: []byte(payload), Received: at})
		if err != nil || work == nil {
			t.Fatalf("STREGA preparation for %q: work=%v err=%v", eui, work != nil, err)
		}
		return work
	}
	first := prepare(strings.ToLower(writerTestA), 301, 1, firstAt)
	second := prepare(writerTestA, 302, 0, secondAt)
	b.valves.mu.Lock()
	depth := b.valves.queues[writerTestA].Len()
	b.valves.mu.Unlock()
	if depth != 3 {
		t.Errorf("device writer depth %d, want holder and two registered reports", depth)
	}

	// The untagged handler also has to persist a different valve's report
	// while both same-device registrations still wait behind A's holder.
	other := prepare(writerTestB, 303, 0, secondAt)
	bDone := make(chan error, 1)
	go func() { bDone <- other() }()
	if err := awaitWriter(t, bDone); err != nil {
		t.Fatal(err)
	}
	var bReported string
	var bHistory int
	if err := db.QueryRowContext(ctx, `SELECT current_state,
		(SELECT count(*) FROM device_data WHERE deveui=devices.deveui)
		FROM devices WHERE deveui=?`, writerTestB).Scan(&bReported, &bHistory); err != nil ||
		bReported != "CLOSED" || bHistory != 1 {
		t.Fatalf("valve B while A is held: state=%q history=%d err=%v", bReported, bHistory, err)
	}

	secondStarted := make(chan struct{})
	secondDone := make(chan error, 1)
	go func() {
		close(secondStarted)
		secondDone <- second()
	}()
	awaitWriter(t, secondStarted)
	firstDone := make(chan error, 1)
	go func() { firstDone <- first() }()
	held()
	for _, done := range []chan error{firstDone, secondDone} {
		if err := awaitWriter(t, done); err != nil {
			t.Fatal(err)
		}
	}
	rows, err := db.QueryContext(ctx, "SELECT recorded_at FROM device_data WHERE deveui=? ORDER BY id", writerTestA)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for _, want := range []time.Time{firstAt, secondAt} {
		if !rows.Next() {
			t.Fatalf("missing report for %v: %v", want, rows.Err())
		}
		var got string
		if err := rows.Scan(&got); err != nil || got != valveISO(want) {
			t.Fatalf("history order: got %q err %v, want %q", got, err, valveISO(want))
		}
	}
	if rows.Next() || rows.Err() != nil {
		t.Fatalf("wanted exactly two history rows: %v", rows.Err())
	}
	var state string
	if err := db.QueryRowContext(ctx, "SELECT current_state FROM devices WHERE deveui=?", writerTestA).Scan(&state); err != nil || state != "CLOSED" {
		t.Fatalf("latest valve state %q: %v", state, err)
	}
}
