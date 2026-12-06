package main

import (
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"osi-edge/internal/ingest"
	"osi-edge/internal/jsvalue"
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

func TestSTREGACommitFailureAndDurableReplay(t *testing.T) {
	ctx := t.Context()
	db, err := openDB(copySeed(t, t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO devices(deveui,name,type_id,current_state,created_at,updated_at)
		VALUES (?, 'Test valve A', 'STREGA_VALVE', 'OPEN', '2026-01-01', '2026-01-01'),
		       (?, 'Test valve B', 'STREGA_VALVE', 'OPEN', '2026-01-01', '2026-01-01')`, writerTestA, writerTestB)
	exec(`CREATE TABLE test_report_parent (id INTEGER PRIMARY KEY);
		CREATE TABLE test_report_fault (id INTEGER REFERENCES test_report_parent(id) DEFERRABLE INITIALLY DEFERRED);
		CREATE TRIGGER test_failed_report AFTER INSERT ON device_data
		WHEN NEW.deveui = '` + writerTestA + `' BEGIN INSERT INTO test_report_fault VALUES (1); END;`)

	b := &backend{db: db, testHooks: true}
	at := time.Now().UTC().Add(-5 * time.Second).Truncate(time.Millisecond)
	report := func(device, id string, bit int, stamp string) ingest.Uplink {
		return ingest.Uplink{Received: at, Payload: fmt.Appendf(nil, `{"deduplicationId":%q,"time":%q,"fPort":4,
			"deviceInfo":{"deviceProfileName":"STREGA","devEui":%q},"object":{"Valve":%d}}`, id, stamp, device, bit)}
	}
	submit := func(b *backend, u ingest.Uplink) error {
		t.Helper()
		write, err := b.ingestSTREGA(ctx, u)
		if err != nil || write == nil {
			t.Fatalf("prepare STREGA report: work=%v err=%v", write != nil, err)
		}
		return write()
	}
	check := func(device, wantState string, history, keyed int) {
		t.Helper()
		var state string
		var rows, keys int
		err := db.withReadSnapshot(ctx, func(r farmReadQueries) error {
			return r.QueryRowContext(ctx, `SELECT current_state,
				(SELECT count(*) FROM device_data WHERE deveui=devices.deveui),
				(SELECT count(uplink_key) FROM device_data WHERE deveui=devices.deveui)
				FROM devices WHERE deveui=?`, device).Scan(&state, &rows, &keys)
		})
		if err != nil || state != wantState || rows != history || keys != keyed {
			t.Fatalf("%s: state=%s rows=%d keyed=%d err=%v", device, state, rows, keys, err)
		}
	}
	closedA := report(writerTestA, "report-1", 0, valveISO(at))
	if err := submit(b, closedA); err == nil || !strings.Contains(err.Error(), "FOREIGN KEY constraint failed") {
		t.Fatalf("wanted the SQLite COMMIT error, got %v", err)
	}
	check(writerTestA, "OPEN", 0, 0)
	if err := submit(b, report(writerTestB, "report-1", 0, valveISO(at))); err != nil {
		t.Fatalf("independent device on the same SQLite writer after rollback: %v", err)
	}
	check(writerTestB, "CLOSED", 1, 1)
	exec("DROP TRIGGER test_failed_report")
	if err := submit(b, closedA); err != nil {
		t.Fatal(err)
	}
	check(writerTestA, "CLOSED", 1, 1)
	var faultRows int
	if err := db.QueryRowContext(ctx, "SELECT count(*) FROM test_report_fault").Scan(&faultRows); err != nil || faultRows != 0 {
		t.Fatalf("failed transaction left %d fault rows: %v", faultRows, err)
	}
	newer := report(writerTestA, "report-2", 1, valveISO(at.Add(time.Second)))
	if err := submit(b, newer); err != nil {
		t.Fatal(err)
	}
	fresh := &backend{db: db, testHooks: true}
	if err := submit(fresh, closedA); err != nil {
		t.Fatal(err)
	}
	check(writerTestA, "OPEN", 2, 2)
	var durableKey string
	envelope, err := jsvalue.Parse(closedA.Payload)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRowContext(ctx, "SELECT uplink_key FROM device_data WHERE deveui=? AND recorded_at=?",
		writerTestA, valveISO(at)).Scan(&durableKey); err != nil || durableKey != ingest.EventKey("strega", envelope) {
		t.Fatalf("durable keyed receipt = %q, err=%v", durableKey, err)
	}

	// With neither a deduplication ID nor a frame identity, independent
	// observations are intentionally stored even if their bytes match.
	keyless := report(writerTestB, "", 0, "")
	for _, target := range []*backend{b, fresh} {
		if err := submit(target, keyless); err != nil {
			t.Fatal(err)
		}
	}
	check(writerTestB, "CLOSED", 3, 1)
}
