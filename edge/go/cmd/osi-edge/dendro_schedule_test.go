package main

// The "08:00 Daily" timer through startTimers on a virtual calendar clock and a
// disposable copy of the seed: no test here opens a connection.

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"osi-edge/internal/jstimezone"
)

// dendroRuns reports every admitted run of the registered timer.
func dendroRuns(t *testing.T) <-chan error {
	t.Helper()
	timer := timers[dendroDailyCron]
	registered := timer.fn
	runs := make(chan error, 8)
	timer.fn = func(b *backend, ctx context.Context) error {
		err := registered(b, ctx)
		runs <- err
		return err
	}
	t.Cleanup(func() { timer.fn = registered })
	return runs
}

// dendroStart starts the production timers with the calendar clock at wall.
func dendroStart(t *testing.T, b *backend, wall string) (clock *virtualLoopClock, stop func()) {
	t.Helper()
	clock = newVirtualLoopClock(nil)
	clock.step(time.Duration(dailyInstant(wall).UnixNano()))
	b.calendarClock = clock
	stop = b.startTimers(context.Background())
	t.Cleanup(stop)
	clock.waitIdle() // the flows have started
	return clock, stop
}

// dendroRan waits for one run and for its overlap guard to be free again.
func dendroRan(t *testing.T, runs <-chan error) {
	t.Helper()
	select {
	case err := <-runs:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no dendrometer run was delivered")
	}
	timers[dendroDailyCron].running.Lock()
	timers[dendroDailyCron].running.Unlock()
}

func dendroNoRun(t *testing.T, runs <-chan error) {
	t.Helper()
	select {
	case err := <-runs:
		t.Fatalf("unexpected dendrometer run (error %v)", err)
	case <-time.After(50 * time.Millisecond):
	}
}

func TestDendroScheduleDeliversPreviousZoneDay(t *testing.T) {
	// 08:00 here is 15:00Z, when Kiritimati is already a day ahead of UTC.
	withProcessZone(t, jstimezone.Location("America/Los_Angeles"))
	runs := dendroRuns(t)
	b := daSeeded(t)
	daStatements(t, b,
		// The 06:00 check has already adopted the saved gateway zone.
		`INSERT OR REPLACE INTO app_settings(key,value) VALUES ('gateway_timezone','Asia/Kolkata')`,
		`INSERT OR REPLACE INTO app_settings(key,value) VALUES ('daily_irrigation_tick','{"v":1,"zone":"Asia/Kolkata"}')`,
		`INSERT INTO irrigation_zones(id, name, user_id, created_at, updated_at, timezone)
			VALUES (2, 'Ahead Zone', 1, '2026-07-01T00:00:00.000Z', '2026-07-01T00:00:00.000Z', 'Pacific/Kiritimati')`,
		`INSERT INTO devices(deveui, name, type_id, user_id, created_at, updated_at, irrigation_zone_id, dendro_enabled, is_reference_tree)
			VALUES ('DENDRO0000000003', 'Ahead Tree', 'DRAGINO_LSN50', 1, '2026-07-01T00:00:00.000Z', '2026-07-01T00:00:00.000Z', 2, 1, 0)`,
		// Linked, so the delivered recommendations reach the outbox and history.
		`INSERT INTO sync_link_state(peer_node,linked,gateway_device_eui,updated_at)
			VALUES ('cloud',1,'0016C001F1000001','2026-01-01T00:00:00.000Z')`,
	)
	const daily = "SELECT deveui, date, computed_at FROM dendrometer_daily WHERE date >= '2026-07-10' ORDER BY deveui, date"

	clock, _ := dendroStart(t, b, "2026-07-11T14:59:00Z")
	clock.advanceTo(29 * time.Second)
	dendroNoRun(t, runs)
	daEqual(t, "before the startup run", daRows(t, b, "SELECT COUNT(*) AS n FROM zone_daily_recommendations"), daJSON(t, `[{"n":0}]`))

	clock.advanceTo(30 * time.Second)
	dendroRan(t, runs)
	daEqual(t, "startup daily", daRows(t, b, daily), daJSON(t, `[
		{"deveui":"DENDRO0000000001","date":"2026-07-10","computed_at":"2026-07-11T14:59:30.000Z"},
		{"deveui":"DENDRO0000000002","date":"2026-07-10","computed_at":"2026-07-11T14:59:30.000Z"},
		{"deveui":"DENDRO0000000003","date":"2026-07-11","computed_at":"2026-07-11T14:59:30.000Z"}]`))
	daEqual(t, "recommendations", daRows(t, b, "SELECT zone_id, date FROM zone_daily_recommendations ORDER BY zone_id"),
		daJSON(t, `[{"zone_id":1,"date":"2026-07-10"},{"zone_id":2,"date":"2026-07-11"}]`))
	// One outbox event and one history key per delivered zone day.
	daEqual(t, "recommendation events", daRows(t, b, `SELECT COUNT(DISTINCT aggregate_key) AS n FROM sync_outbox
		WHERE aggregate_type='ZONE_RECOMMENDATION' AND op='ZONE_RECOMMENDATION_UPSERTED'`), daJSON(t, `[{"n":2}]`))
	daEqual(t, "recommendation history keys", daRows(t, b, `SELECT COUNT(*) AS n FROM sync_history_dirty_keys
		WHERE table_name='zone_daily_recommendations'`), daJSON(t, `[{"n":2}]`))

	clock.advanceTo(time.Minute - time.Millisecond)
	dendroNoRun(t, runs)
	clock.advanceTo(time.Minute) // 08:00 process time
	dendroRan(t, runs)
	daEqual(t, "08:00 daily", daRows(t, b, daily), daJSON(t, `[
		{"deveui":"DENDRO0000000001","date":"2026-07-10","computed_at":"2026-07-11T15:00:00.000Z"},
		{"deveui":"DENDRO0000000002","date":"2026-07-10","computed_at":"2026-07-11T15:00:00.000Z"},
		{"deveui":"DENDRO0000000003","date":"2026-07-11","computed_at":"2026-07-11T15:00:00.000Z"}]`))
}

func TestDendroScheduleSameDayRestartKeepsOneDay(t *testing.T) {
	withProcessZone(t, time.UTC)
	runs := dendroRuns(t)
	b := daSeeded(t)
	clock, stop := dendroStart(t, b, "2026-07-11T12:00:00Z")
	clock.advanceTo(30 * time.Second)
	dendroRan(t, runs)
	stop()
	path := b.db.path
	if err := b.db.Close(); err != nil {
		t.Fatal(err)
	}

	db, err := openDB(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	b = &backend{db: db}
	clock, _ = dendroStart(t, b, "2026-07-11T12:05:00Z")
	clock.advanceTo(30 * time.Second)
	dendroRan(t, runs)

	daEqual(t, "recommendation", daRows(t, b, "SELECT date, sync_version, computed_at FROM zone_daily_recommendations"),
		daJSON(t, `[{"date":"2026-07-10","sync_version":0,"computed_at":"2026-07-11T12:00:30.000Z"}]`))
	daEqual(t, "daily", daRows(t, b, "SELECT deveui, sync_version, computed_at FROM dendrometer_daily WHERE date = ? ORDER BY deveui", daDate),
		daJSON(t, `[{"deveui":"DENDRO0000000001","sync_version":1,"computed_at":"2026-07-11T12:05:30.000Z"},
			{"deveui":"DENDRO0000000002","sync_version":1,"computed_at":"2026-07-11T12:05:30.000Z"}]`))
}

// A run held in its weather request: the 08:00 delivery and a direct tick skip
// it, and stop cancels it and returns only after it has.
func TestDendroScheduleSkipsOverlapAndDrainsOnStop(t *testing.T) {
	withProcessZone(t, time.UTC)
	for _, name := range []string{"URL", "BASE_URL"} {
		t.Setenv("OPENAGRI_WEATHER_"+name, "")
	}
	runs := dendroRuns(t)
	b := daSeeded(t)
	daStatements(t, b, "UPDATE irrigation_zones SET latitude=46.5, longitude=7 WHERE id=1")
	var requests atomic.Int32
	entered, cancelled, release := make(chan struct{}, 8), make(chan struct{}, 8), make(chan struct{})
	b.forecastHTTP = &zoneForecastFake{answer: func(request *http.Request) (int, string, error) {
		requests.Add(1)
		entered <- struct{}{}
		<-request.Context().Done()
		cancelled <- struct{}{}
		<-release
		return 0, "", request.Context().Err()
	}}
	var released atomic.Bool
	unblock := func() {
		if released.CompareAndSwap(false, true) {
			close(release)
		}
	}

	clock, stop := dendroStart(t, b, "2026-07-11T07:59:00Z")
	t.Cleanup(unblock) // runs before stop, so a failed test still drains
	clock.advanceTo(30 * time.Second)
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the startup run did not reach its weather request")
	}
	clock.advanceTo(time.Minute) // 08:00 while the startup run is held
	if err := b.tick(t.Context(), dendroDailyCron); err != nil {
		t.Fatal(err)
	}

	stopped := make(chan struct{})
	go func() {
		stop()
		close(stopped)
	}()
	select {
	case <-cancelled:
	case <-time.After(5 * time.Second):
		t.Fatal("stop did not cancel the running tick")
	}
	select {
	case <-stopped:
		t.Fatal("stop returned while the tick was running")
	case <-time.After(50 * time.Millisecond):
	}
	unblock()
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("stop did not return after the tick")
	}

	select {
	case err := <-runs:
		if err == nil {
			t.Error("the cancelled run reported success")
		}
	default:
		t.Fatal("stop returned before the tick finished")
	}
	if len(runs) != 0 || requests.Load() != 1 {
		t.Errorf("further runs = %d, weather requests = %d; want 0 and 1", len(runs), requests.Load())
	}
	daEqual(t, "recommendations", daRows(t, b, "SELECT COUNT(*) AS n FROM zone_daily_recommendations"), daJSON(t, `[{"n":0}]`))
}

// Regression: tick used to hold the write gate's read lock across the provider
// request, so one exclusive caller waiting for it stopped every other writer
// for the whole request.
func TestDendroProviderRequestHoldsNoWriteLock(t *testing.T) {
	timer := timers[dendroDailyCron]
	if !timer.ownLocks {
		t.Fatal("dendro-daily-inject runs under the tick's read lock")
	}
	entered, release := make(chan struct{}), make(chan struct{})
	b, fake := daWeatherTestBackend(t, func(*http.Request) (int, string, error) {
		entered <- struct{}{}
		<-release
		return 200, daWeatherTestArchive, nil
	})
	b.testHooks = true
	daStatements(t, b, daWeatherTestNoStation)
	clock := newVirtualLoopClock(nil)
	clock.step(time.Duration(dailyInstant(daFixedNow).UnixNano()))
	b.calendarClock = clock
	const count = "SELECT COUNT(*) AS n FROM zone_daily_recommendations WHERE date='2026-07-10'"

	done := make(chan error, 1)
	go func() { done <- b.tick(context.Background(), dendroDailyCron) }()
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	defer unblock()
	wait := func(what string, ch <-chan struct{}) {
		t.Helper()
		select {
		case <-ch:
		case err := <-done:
			t.Fatalf("%s: the run ended first (error %v)", what, err)
		case <-time.After(5 * time.Second):
			t.Fatalf("%s: timed out", what)
		}
	}
	wait("provider request", entered)

	// The request stays in flight until release closes, so each of these
	// finishing proves that the run holds no lock.
	settled := make(chan struct{})
	response := httptest.NewRecorder()
	go func() {
		defer close(settled)
		b.ServeHTTP(response, httptest.NewRequest("POST", "/__test/settle", nil))
	}()
	wait("settle during the request", settled)
	if response.Code != 200 {
		t.Fatalf("settle: %d %s", response.Code, response.Body)
	}
	daEqual(t, "during the request", daRows(t, b, count), daJSON(t, `[{"n":0}]`))

	// Hold the gate exclusively while the request returns: the results must
	// wait for it, so the writes do take the read lock.
	b.writes.Lock()
	held := true
	defer func() {
		if held {
			b.writes.Unlock()
		}
	}()
	unblock()
	select {
	case err := <-done:
		t.Fatalf("the run wrote past an exclusive holder (error %v)", err)
	case <-time.After(100 * time.Millisecond):
	}
	daEqual(t, "behind the exclusive holder", daRows(t, b, count), daJSON(t, `[{"n":0}]`))
	b.writes.Unlock()
	held = false
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the run did not finish after its request")
	}

	daEqual(t, "recommendation", daRows(t, b, `SELECT zone_id, date, computed_at, rainfall_mm, vpd_source
		FROM zone_daily_recommendations WHERE date='2026-07-10'`), daJSON(t, `[{"zone_id":1,"date":"2026-07-10",
		"computed_at":"2026-07-11T12:00:00.000Z","rainfall_mm":2.5,"vpd_source":"open_meteo"}]`))
	if len(fake.requests) != 1 {
		t.Errorf("requests %q", daWeatherTestPaths(fake))
	}
	if !b.writes.TryLock() {
		t.Fatal("the run left the write gate locked")
	}
	b.writes.Unlock()
}
