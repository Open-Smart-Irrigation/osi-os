package main

// The outbox retention tick on a disposable copy of the seed, with a synthetic
// calendar clock: no test here opens a connection.

import (
	"bytes"
	"context"
	"log"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// At 02:00 on 2026-07-11 the default delivered cutoff is 2026-06-11T02:00 and
// the rejected and command ACK cutoff 2026-06-27T02:00.
const outboxTestNow = "2026-07-11T02:00:00Z"

var outboxProtectedTypes = []string{
	"DEVICE_INSTALLATION_LOCATION", "DEVICE_RADIO_CONFIGURATION", "IRRIGATION_EVENT", "SCHEDULE", "ZONE", "DEVICE",
	"GATEWAY_LOCATION", "VALVE_SCHEDULE", "VALVE_SETTINGS", "USER", "USER_ZONE_ASSIGNMENT", "USER_PLOT_ASSIGNMENT",
	"IRRIGATION_CALIBRATION", "WEATHER_STATION_ZONES", "WATERMARK_CALIBRATION", "IRRIGATION_POLICY",
}

var outboxTelemetryTypes = []string{
	"DEVICE_DATA", "CHAMELEON_READING", "DENDRO_READING", "DENDRO_DAILY",
	"ZONE_ENVIRONMENT", "ZONE_RECOMMENDATION", "ZONE_AGRONOMY",
}

type outboxRig struct {
	t *testing.T
	b *backend
}

func newOutboxRig(t *testing.T) *outboxRig {
	t.Helper()
	t.Setenv("OSI_OUTBOX_RETENTION_DAYS", "")
	t.Setenv("OSI_OUTBOX_MAX_ROWS", "")
	db, err := openDB(copySeed(t, t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	clock := newVirtualLoopClock(nil)
	clock.step(time.Duration(dailyInstant(outboxTestNow).UnixNano()))
	rig := &outboxRig{t: t, b: &backend{db: db, calendarClock: clock}}
	rig.exec("DELETE FROM sync_outbox")
	rig.exec("DELETE FROM command_ack_outbox")
	return rig
}

func (rig *outboxRig) exec(query string, args ...any) {
	rig.t.Helper()
	if _, err := rig.b.db.ExecContext(context.Background(), query, args...); err != nil {
		rig.t.Fatal(err)
	}
}

// event adds one event. An empty delivered or rejected time is NULL.
func (rig *outboxRig) event(id, aggregate, delivered, rejected string) {
	rig.t.Helper()
	rig.exec(`INSERT INTO sync_outbox(event_uuid, aggregate_type, aggregate_key, op, payload_json, occurred_at, delivered_at, rejected_at)
		VALUES (?, ?, 'k', 'SYNTHETIC_OP', '{}', '2025-01-01T00:00:00.000Z', NULLIF(?, ''), NULLIF(?, ''))`,
		id, aggregate, delivered, rejected)
}

// events adds prefix-000001 to prefix-<n>, one second apart from day on.
func (rig *outboxRig) events(prefix, aggregate string, n int, day, delivered string) {
	rig.t.Helper()
	if n == 0 {
		return
	}
	rig.exec(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < ?)
		INSERT INTO sync_outbox(event_uuid, aggregate_type, aggregate_key, op, payload_json, occurred_at, delivered_at)
		SELECT printf('%s-%06d', ?, i), ?, 'k', 'SYNTHETIC_OP', '{}',
			strftime('%Y-%m-%dT%H:%M:%fZ', ?, printf('+%d seconds', i)), NULLIF(?, '') FROM n`,
		n, prefix, aggregate, day, delivered)
}

func (rig *outboxRig) ack(id, delivered string) {
	rig.t.Helper()
	rig.exec(`INSERT INTO command_ack_outbox(command_id, payload_json, created_at, delivered_at)
		VALUES (?, '{}', '2025-01-01T00:00:00.000Z', NULLIF(?, ''))`, id, delivered)
}

func (rig *outboxRig) texts(query string, args ...any) []string {
	rig.t.Helper()
	rows, err := rig.b.db.QueryContext(context.Background(), query, args...)
	if err != nil {
		rig.t.Fatal(err)
	}
	defer rows.Close()
	var values []string
	for rows.Next() {
		var value string
		if err := rows.Scan(&value); err != nil {
			rig.t.Fatal(err)
		}
		values = append(values, value)
	}
	if err := rows.Err(); err != nil {
		rig.t.Fatal(err)
	}
	return values
}

func (rig *outboxRig) ids() []string {
	rig.t.Helper()
	return rig.texts("SELECT event_uuid FROM sync_outbox ORDER BY event_uuid")
}

func (rig *outboxRig) acks() []string {
	rig.t.Helper()
	return rig.texts("SELECT command_id FROM command_ack_outbox ORDER BY command_id")
}

func (rig *outboxRig) count(where string) int {
	rig.t.Helper()
	var n int
	if err := rig.b.db.QueryRowContext(context.Background(), "SELECT COUNT(*) FROM sync_outbox WHERE "+where).Scan(&n); err != nil {
		rig.t.Fatal(err)
	}
	return n
}

func (rig *outboxRig) prune() outboxPrune {
	rig.t.Helper()
	result, err := rig.b.pruneSyncOutbox(context.Background(), rig.b.calendarNow())
	if err != nil {
		rig.t.Fatal(err)
	}
	return result
}

func TestOutboxRetentionCutoffsAreStrict(t *testing.T) {
	rig := newOutboxRig(t)
	rig.event("delivered-before", "ZONE", "2026-06-11T01:59:59.999Z", "")
	rig.event("delivered-at", "ZONE", "2026-06-11T02:00:00.000Z", "")
	rig.event("delivered-after", "ZONE", "2026-06-11T02:00:00.001Z", "")
	rig.event("delivered-before-unknown", "FUTURE_TYPE", "2026-06-11T01:59:59.999Z", "")
	rig.event("rejected-before", "DEVICE_DATA", "", "2026-06-27T01:59:59.999Z")
	rig.event("rejected-at", "DEVICE_DATA", "", "2026-06-27T02:00:00.000Z")
	rig.event("rejected-after", "DEVICE_DATA", "", "2026-06-27T02:00:00.001Z")
	rig.event("pending-old", "DEVICE_DATA", "", "")
	rig.ack("ack-before", "2026-06-27T01:59:59.999Z")
	rig.ack("ack-at", "2026-06-27T02:00:00.000Z")
	rig.ack("ack-after", "2026-06-27T02:00:00.001Z")
	rig.ack("ack-pending-old", "")

	if got, want := rig.prune(), (outboxPrune{delivered: 2, rejected: 1, commandAcks: 1, total: 5}); got != want {
		t.Errorf("result = %+v, want %+v", got, want)
	}
	if got, want := rig.ids(), []string{"delivered-after", "delivered-at", "pending-old", "rejected-after", "rejected-at"}; !slices.Equal(got, want) {
		t.Errorf("events = %v, want %v", got, want)
	}
	if got, want := rig.acks(), []string{"ack-after", "ack-at", "ack-pending-old"}; !slices.Equal(got, want) {
		t.Errorf("acks = %v, want %v", got, want)
	}
}

// OSI_OUTBOX_RETENTION_DAYS moves the delivered cutoff only, read as
// parseInt reads it.
func TestOutboxRetentionDaysOverride(t *testing.T) {
	defaults := []string{"age-06", "age-08", "age-29"}
	for _, c := range []struct {
		value string
		want  []string
	}{
		{"", defaults}, {"none", defaults}, {"0", defaults}, {"-3", defaults},
		{" 7.9 days", []string{"age-06"}},
		{"40", []string{"age-06", "age-08", "age-29", "age-31"}},
	} {
		t.Run(c.value, func(t *testing.T) {
			rig := newOutboxRig(t)
			t.Setenv("OSI_OUTBOX_RETENTION_DAYS", c.value)
			rig.event("age-06", "ZONE", "2026-07-05T02:00:00.000Z", "")
			rig.event("age-08", "ZONE", "2026-07-03T02:00:00.000Z", "")
			rig.event("age-29", "ZONE", "2026-06-12T02:00:00.000Z", "")
			rig.event("age-31", "ZONE", "2026-06-10T02:00:00.000Z", "")
			rig.event("rejected-15", "ZONE", "", "2026-06-26T02:00:00.000Z")
			rig.ack("ack-15", "2026-06-26T02:00:00.000Z")
			rig.prune()
			if got := rig.ids(); !slices.Equal(got, c.want) {
				t.Errorf("events = %v, want %v", got, c.want)
			}
			if got := rig.acks(); len(got) != 0 {
				t.Errorf("acks = %v", got)
			}
		})
	}
}

// A retention that puts the cutoff outside the Date range fails the run before
// any statement, as toISOString throws before the node opens the database.
func TestOutboxRetentionOutOfRangeDaysRemovesNothing(t *testing.T) {
	rig := newOutboxRig(t)
	t.Setenv("OSI_OUTBOX_RETENTION_DAYS", "999999999999")
	rig.event("delivered", "ZONE", "2025-01-01T00:00:00.000Z", "")
	rig.event("rejected", "ZONE", "", "2025-01-01T00:00:00.000Z")
	rig.ack("ack", "2025-01-01T00:00:00.000Z")
	if _, err := rig.b.pruneSyncOutbox(context.Background(), rig.b.calendarNow()); err == nil {
		t.Fatal("no error")
	}
	if len(rig.ids()) != 2 || len(rig.acks()) != 1 {
		t.Errorf("events = %v, acks = %v", rig.ids(), rig.acks())
	}
}

func TestOutboxRetentionRowCapAndFloor(t *testing.T) {
	for _, c := range []struct {
		value   string
		rows    int
		evicted int64
	}{
		{"10", 1002, 2}, // floor 1000
		{"1001", 1002, 1},
		{"0", 1002, 0},
		{"-1", 1002, 0},
		{"none", 1002, 0},
		{"", 50001, 1}, // default 50000
	} {
		t.Run(c.value, func(t *testing.T) {
			rig := newOutboxRig(t)
			t.Setenv("OSI_OUTBOX_MAX_ROWS", c.value)
			rig.events("e", "CHAMELEON_READING", c.rows, "2026-01-01", "")
			got := rig.prune()
			if got.evicted != c.evicted || got.total != int64(c.rows)-c.evicted || got.protectedOverCap {
				t.Errorf("result = %+v", got)
			}
		})
	}
}

// outboxMixed is 2505 events against a cap of 1000: 600 delivered telemetry
// newer than 1900 pending ones, and five older protected ones.
func outboxMixed(t *testing.T) *outboxRig {
	t.Helper()
	rig := newOutboxRig(t)
	t.Setenv("OSI_OUTBOX_MAX_ROWS", "1000")
	rig.events("zone", "ZONE", 5, "2025-01-01", "")
	rig.events("pending", "DEVICE_DATA", 1900, "2026-01-01", "")
	rig.events("sent", "DEVICE_DATA", 600, "2026-05-01", "2026-07-10T00:00:00.000Z")
	return rig
}

func TestOutboxRetentionEvictsDeliveredThenOldest(t *testing.T) {
	rig := outboxMixed(t)
	if got, want := rig.prune(), (outboxPrune{evicted: 1505, total: 1000}); got != want {
		t.Errorf("result = %+v, want %+v", got, want)
	}
	if n := rig.count("event_uuid LIKE 'sent-%'"); n != 0 {
		t.Errorf("delivered telemetry left: %d", n)
	}
	if n := rig.count("aggregate_type = 'ZONE'"); n != 5 {
		t.Errorf("protected left: %d", n)
	}
	oldest := rig.texts("SELECT MIN(event_uuid) FROM sync_outbox WHERE event_uuid LIKE 'pending-%'")
	if !slices.Equal(oldest, []string{"pending-000906"}) {
		t.Errorf("oldest pending left = %v", oldest)
	}
}

// Each batch of 1000 commits on its own: a failure in the second keeps the
// first. The trigger on the disposable copy refuses the 1001st eviction.
func TestOutboxRetentionEvictsInBatchesOfThousand(t *testing.T) {
	rig := outboxMixed(t)
	rig.exec(`CREATE TEMP TRIGGER test_refuse_eviction BEFORE DELETE ON sync_outbox
		WHEN OLD.event_uuid = 'pending-000401' BEGIN SELECT RAISE(ABORT, 'synthetic refusal'); END`)
	result, err := rig.b.pruneSyncOutbox(context.Background(), rig.b.calendarNow())
	if err == nil {
		t.Fatal("no error")
	}
	if result.evicted != 1000 || rig.count("1") != 1505 {
		t.Errorf("evicted %d, left %d", result.evicted, rig.count("1"))
	}
}

// Protected and unlisted types stay even when delivered and oldest, which
// eviction order would otherwise take first.
func TestOutboxRetentionPreservesProtectedAndUnknownTypes(t *testing.T) {
	rig := newOutboxRig(t)
	t.Setenv("OSI_OUTBOX_MAX_ROWS", "1000")
	kept := append(slices.Clone(outboxProtectedTypes), "FUTURE_TYPE", "device_data")
	for _, aggregate := range kept {
		rig.event(aggregate, aggregate, "2026-07-10T00:00:00.000Z", "")
	}
	for _, aggregate := range outboxTelemetryTypes {
		rig.events(aggregate, aggregate, 150, "2026-01-01", "")
	}
	total := int64(len(kept) + 150*len(outboxTelemetryTypes))
	if got, want := rig.prune(), (outboxPrune{evicted: total - 1000, total: 1000}); got != want {
		t.Errorf("result = %+v, want %+v", got, want)
	}
	for _, aggregate := range kept {
		if rig.count("event_uuid = '"+aggregate+"'") != 1 {
			t.Errorf("%s was evicted", aggregate)
		}
	}
}

func TestOutboxRetentionReportsProtectedOverflow(t *testing.T) {
	const message = "outbox size cap exceeded by protected rows: 1001 protected > cap 1000"
	for _, c := range []struct {
		name            string
		unknown         int
		telemetry, over bool
	}{
		{"at the cap, mixed", 500, true, false},
		{"over the cap, mixed", 501, true, true},
		{"over the cap, no telemetry", 501, false, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			rig := newOutboxRig(t)
			t.Setenv("OSI_OUTBOX_MAX_ROWS", "1000")
			rig.events("zone", "ZONE", 500, "2026-01-01", "")
			rig.events("unknown", "FUTURE_TYPE", c.unknown, "2026-01-01", "")
			want := outboxPrune{total: int64(500 + c.unknown), protectedOverCap: c.over}
			if c.telemetry {
				for _, aggregate := range outboxTelemetryTypes {
					rig.event(aggregate, aggregate, "", "")
				}
				want.evicted = int64(len(outboxTelemetryTypes))
			}
			var logs bytes.Buffer
			previous := log.Writer()
			log.SetOutput(&logs)
			defer log.SetOutput(previous)
			if got := rig.prune(); got != want {
				t.Errorf("result = %+v, want %+v", got, want)
			}
			if strings.Contains(logs.String(), message) != c.over {
				t.Errorf("log = %q", logs.String())
			}
		})
	}
}

// The WAL is truncated after a run that removed something, by any of the four
// ways, and left alone after one that removed nothing.
func TestOutboxRetentionCheckpointsOnlyAfterRemoval(t *testing.T) {
	for _, c := range []struct {
		name string
		seed func(*outboxRig)
	}{
		{"nothing", func(rig *outboxRig) { rig.ack("pending", "") }},
		{"delivered", func(rig *outboxRig) { rig.event("x", "ZONE", "2025-01-01T00:00:00.000Z", "") }},
		{"rejected", func(rig *outboxRig) { rig.event("x", "ZONE", "", "2025-01-01T00:00:00.000Z") }},
		{"command ack", func(rig *outboxRig) { rig.ack("x", "2025-01-01T00:00:00.000Z") }},
		{"evicted", func(rig *outboxRig) { rig.events("x", "DEVICE_DATA", 1001, "2026-01-01", "") }},
	} {
		t.Run(c.name, func(t *testing.T) {
			rig := newOutboxRig(t)
			t.Setenv("OSI_OUTBOX_MAX_ROWS", "1000")
			c.seed(rig)
			walSize := func() int64 {
				info, err := os.Stat(rig.b.db.path + "-wal")
				if err != nil {
					t.Fatal(err)
				}
				return info.Size()
			}
			if walSize() == 0 {
				t.Fatal("the seeding left no WAL")
			}
			rig.prune()
			if truncated := walSize() == 0; truncated != (c.name != "nothing") {
				t.Errorf("WAL size after the run = %d", walSize())
			}
		})
	}
}

// outboxWrapTimer replaces the registered run until the test ends. Call it
// before the timers start, so it is restored after they stop.
func outboxWrapTimer(t *testing.T, wrap func(timerFunc) timerFunc) {
	t.Helper()
	timer := timers[outboxRetentionCron]
	registered := timer.fn
	timer.fn = wrap(registered)
	t.Cleanup(func() { timer.fn = registered })
}

func TestOutboxRetentionRunsAtTwo(t *testing.T) {
	withProcessZone(t, time.FixedZone("UTC+1", 3600))
	i := slices.IndexFunc(nodeRedCrons, func(c nodeRedCron) bool { return c.name == outboxRetentionCron })
	if i < 0 || nodeRedCrons[i].hour != 2 || nodeRedCrons[i].minute != 0 || !nodeRedCrons[i].crontab {
		t.Fatalf("not the 02:00 crontab cron: %+v", nodeRedCrons)
	}
	timer := timers[outboxRetentionCron]
	if timer == nil || timer.next == nil {
		t.Fatalf("timer = %+v", timer)
	}
	if next := timer.next(dailyInstant("2026-07-11T02:00:00+01:00")); !next.Equal(dailyInstant("2026-07-12T02:00:00+01:00")) {
		t.Errorf("next run = %s", next)
	}

	runs := make(chan error, 8)
	outboxWrapTimer(t, func(run timerFunc) timerFunc {
		return func(b *backend, ctx context.Context) error {
			err := run(b, ctx)
			runs <- err
			return err
		}
	})
	rig := newOutboxRig(t)
	// The cutoff follows the calendar clock, not the host's.
	rig.event("before", "ZONE", "2026-06-11T00:59:59.999Z", "")
	rig.event("at", "ZONE", "2026-06-11T01:00:00.000Z", "")
	clock, _ := dendroStart(t, rig.b, "2026-07-11T01:59:00+01:00")
	clock.advanceTo(time.Minute - time.Millisecond)
	select {
	case <-runs:
		t.Fatal("ran before 02:00")
	case <-time.After(50 * time.Millisecond):
	}
	clock.advanceTo(time.Minute)
	select {
	case err := <-runs:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no run at 02:00")
	}
	if got := rig.ids(); !slices.Equal(got, []string{"at"}) {
		t.Errorf("events = %v", got)
	}
}

// A run held on the farm connection: a second tick skips it, and stop cancels
// it and returns only after it has.
func TestOutboxRetentionSkipsOverlapAndDrainsOnStop(t *testing.T) {
	withProcessZone(t, time.UTC)
	entered, returned, release := make(chan struct{}, 8), make(chan error, 8), make(chan struct{})
	outboxWrapTimer(t, func(run timerFunc) timerFunc {
		return func(b *backend, ctx context.Context) error {
			entered <- struct{}{}
			err := run(b, ctx)
			returned <- ctx.Err()
			<-release
			return err
		}
	})
	rig := newOutboxRig(t)
	rig.event("expired", "ZONE", "2025-01-01T00:00:00.000Z", "")
	clock, stop := dendroStart(t, rig.b, "2026-07-11T01:59:00Z")
	held, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	free, err := rig.b.db.gate.acquire(held)
	if err != nil {
		t.Fatal(err)
	}
	unblock := sync.OnceFunc(func() { close(release) })
	t.Cleanup(func() { free(); unblock() }) // runs before stop, so a failed test still drains

	clock.advanceTo(time.Minute)
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("no run at 02:00")
	}
	if err := rig.b.tick(t.Context(), outboxRetentionCron); err != nil {
		t.Fatal(err)
	}
	if len(entered) != 0 {
		t.Fatal("a second run overlapped the first")
	}

	stopped := make(chan struct{})
	go func() {
		stop()
		close(stopped)
	}()
	select {
	case err := <-returned:
		if err != context.Canceled {
			t.Fatalf("run ended with context error %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("stop did not cancel the run")
	}
	free()
	select {
	case <-stopped:
		t.Fatal("stop returned while the run was running")
	case <-time.After(50 * time.Millisecond):
	}
	unblock()
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("stop did not return after the run")
	}
	if got := rig.ids(); !slices.Equal(got, []string{"expired"}) {
		t.Errorf("events = %v", got)
	}
}
