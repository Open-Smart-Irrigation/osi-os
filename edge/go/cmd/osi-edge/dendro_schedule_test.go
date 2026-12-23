package main

// The "08:00 Daily" timer through startTimers on a virtual calendar clock and a
// disposable copy of the seed: no test here opens a connection, except the
// restart test, whose provider is a loopback server.

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"osi-edge/internal/jstimezone"
	"osi-edge/internal/jsvalue"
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

// dendroRestartChild is one gateway process on the shared database, as in
// scripts/test-dendro-provider-restart.js. "success" runs the daily job with a
// provider that answers; "restart" is the next start, five minutes later, with
// a provider that drops every connection, and lets the registered 30 s startup
// delay run it.
func dendroRestartChild(t *testing.T, path, phase string) {
	fmt.Printf("CHILD PID %d\n", os.Getpid())
	withProcessZone(t, time.UTC)
	logs := respawnLog(t)
	var requests atomic.Int32
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		if phase == "restart" {
			panic(http.ErrAbortHandler) // closes the connection without an answer
		}
		hours := strings.TrimSuffix(strings.Repeat(`{"values":{"temperature_2m":35,"relative_humidity_2m":20,"precipitation":0}},`, 24), ",")
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"data":[`+hours+`]}`)
	}))
	defer provider.Close()
	for name, value := range map[string]string{"URL": provider.URL, "BEARER_TOKEN": "synthetic-weather-token",
		"BASE_URL": "", "USERNAME": "", "PASSWORD": "", "RADIUS_KM": ""} {
		t.Setenv("OPENAGRI_WEATHER_"+name, value)
	}
	db, err := openDB(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	// Every provider host is dialled at the loopback server; the guard refuses
	// any other address.
	guard := installWeatherGuard("go test binary", t.TempDir(), strings.TrimPrefix(provider.URL, "http://"), time.Now)
	b := &backend{db: db, forecastHTTP: &forecastRoundTripper{transport: newWeatherTransport(nil, guard.dialForecast), guard: guard}}

	if phase == "success" {
		clock := newVirtualLoopClock(nil)
		clock.step(time.Duration(dailyInstant("2026-07-11T12:00:00Z").UnixNano()))
		b.calendarClock = clock
		if err := b.tick(t.Context(), dendroDailyCron); err != nil {
			t.Fatal(err)
		}
		if requests.Load() == 0 || strings.Contains(logs.String(), "failed zone") {
			t.Fatalf("%d provider requests\n%s", requests.Load(), logs)
		}
		return
	}
	i := slices.IndexFunc(nodeRedCrons, func(c nodeRedCron) bool { return c.name == dendroDailyCron })
	if i < 0 || nodeRedCrons[i].once != 30*time.Second {
		t.Fatalf("the dendrometer job is not registered with its 30 s startup delay: %d %+v", i, nodeRedCrons)
	}
	runs := dendroRuns(t)
	clock, stop := dendroStart(t, b, "2026-07-11T12:05:00Z")
	clock.advanceTo(30*time.Second - time.Millisecond)
	dendroNoRun(t, runs)
	clock.advanceTo(30 * time.Second)
	dendroRan(t, runs)
	stop()
	if requests.Load() == 0 {
		t.Fatal("the restart made no provider request")
	}
	for _, zone := range []string{"Fixture zone 1", "Fixture zone 2"} {
		for _, provider := range []string{"OpenAgri weather", "Weather API"} {
			if !strings.Contains(logs.String(), provider+" failed zone "+zone) {
				t.Errorf("no failure of %s for %s was logged\n%s", provider, zone, logs)
			}
		}
	}
}

// A gateway that restarts while its weather provider is down keeps the stored
// recommendations of the day, unchanged and with their time and version. Two
// operating-system processes share one database. The gate then decides the
// watering: 20 minutes become 18 with it on and 22 with it off.
func TestDendroProviderFailedRestartRetainsRecommendations(t *testing.T) {
	const name = "TestDendroProviderFailedRestartRetainsRecommendations"
	if path := os.Getenv("OSI_DENDRO_RESTART_DB"); path != "" {
		dendroRestartChild(t, path, os.Getenv("OSI_DENDRO_RESTART_PHASE"))
		return
	}
	const day, now = "2026-07-10", "'2026-07-11T11:00:00.000Z'"
	for _, tc := range []struct {
		gate    string
		minutes float64
	}{{"0", 22}, {"1", 18}} {
		t.Run("gate "+tc.gate, func(t *testing.T) {
			path := copySeed(t, t.TempDir())
			// use opens the database for one step, so that no connection of
			// this process is open while a child runs.
			use := func(step func(*backend)) {
				t.Helper()
				db, err := openDB(path)
				if err != nil {
					t.Fatal(err)
				}
				step(&backend{db: db})
				if err := db.Close(); err != nil {
					t.Fatal(err)
				}
			}
			use(func(b *backend) {
				daStatements(t, b,
					`INSERT INTO app_settings(key,value) VALUES ('`+daProviderSetting+`','`+tc.gate+`') ON CONFLICT(key) DO UPDATE SET value=excluded.value`,
					`INSERT INTO users(id,username,password_hash,created_at) VALUES (1,'fixture','synthetic',`+now+`)`)
				for id := 1; id <= 2; id++ {
					eui := fmt.Sprintf("A84041000000000%d", id)
					daStatements(t, b,
						fmt.Sprintf(`INSERT INTO irrigation_zones(id,name,user_id,timezone,latitude,longitude) VALUES (%d,'Fixture zone %[1]d',1,'UTC',0,0)`, id),
						fmt.Sprintf(`INSERT INTO devices(deveui,name,type_id,user_id,irrigation_zone_id,dendro_enabled,created_at,updated_at)
							VALUES ('%s','Fixture tree %d','DRAGINO_LSN50',1,%[2]d,1,%[3]s,%[3]s)`, eui, id, now),
						`INSERT INTO dendro_baselines(deveui,mds_max_reference_um,mds_mean_um,baseline_days,baseline_complete,computed_at) VALUES ('`+eui+`',45,38,14,1,`+now+`)`)
					for _, reading := range []struct {
						position int
						at       string
					}{{121, "05:05"}, {124, "05:35"}, {122, "06:10"}, {108, "09:00"}, {92, "13:05"}, {90, "14:00"}, {93, "15:30"}, {101, "18:00"}} {
						daStatements(t, b, fmt.Sprintf(`INSERT INTO dendrometer_readings(deveui,position_um,is_valid,recorded_at) VALUES ('%s',%d,1,'%sT%s:00.000Z')`,
							eui, (reading.position-90)*4+90, day, reading.at))
					}
					for offset := 1; offset <= 6; offset++ {
						daStatements(t, b, fmt.Sprintf(`INSERT INTO zone_daily_recommendations(zone_id,date,zone_stress_summary,rainfall_mm,irrigation_action,computed_at)
							VALUES (%d,date('%s','-%d days'),'none',0,'maintain',%s)`, id, day, offset, now))
					}
				}
			})

			run := func(phase string) (pid, stored string) {
				t.Helper()
				ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
				defer cancel()
				cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^"+name+"$", "-test.count=1", "-test.v")
				cmd.Env = append(os.Environ(), "OSI_DENDRO_RESTART_DB="+path, "OSI_DENDRO_RESTART_PHASE="+phase)
				out, err := cmd.CombinedOutput()
				if err != nil || !strings.Contains(string(out), "--- PASS: "+name) {
					t.Fatalf("%s process: %v\n%s", phase, err, out)
				}
				pid = strconv.Itoa(cmd.Process.Pid)
				if !strings.Contains(string(out), "CHILD PID "+pid+"\n") {
					t.Fatalf("the %s process did not report pid %s\n%s", phase, pid, out)
				}
				use(func(b *backend) {
					rows := daRows(t, b, `SELECT zone_id,rainfall_mm,vpd_max_kpa,vpd_source,irrigation_action,action_reasoning,computed_at,
						sync_version,rain_suppression_active FROM zone_daily_recommendations WHERE date=? ORDER BY zone_id`, day)
					if len(rows.List) != 2 {
						t.Fatalf("%s: %d recommendations, want 2", phase, len(rows.List))
					}
					for i, row := range rows.List {
						if row.Get("zone_id").MustNumber() != float64(i+1) || row.Get("vpd_source").MustString() != "openagri" ||
							row.Get("rainfall_mm").Kind != jsvalue.Number || row.Get("rainfall_mm").Num != 0 ||
							row.Get("computed_at").MustString() != "2026-07-11T12:00:00.000Z" {
							t.Fatalf("%s: not the first process's provider day: %s", phase, valveJSON(row))
						}
					}
					stored = valveJSON(rows)
				})
				return pid, stored
			}
			firstPID, first := run("success")
			secondPID, second := run("restart")
			if firstPID == secondPID || firstPID == strconv.Itoa(os.Getpid()) {
				t.Fatalf("pids %s and %s, want two processes", firstPID, secondPID)
			}
			t.Logf("gate %s: processes %s and %s: %s", tc.gate, firstPID, secondPID, second)
			if second != first {
				t.Fatalf("the failed restart changed the recommendations:\n%s\nwant\n%s", second, first)
			}

			// The daily check applies the stored action to a 20 minute zone.
			use(func(b *backend) {
				p := jsvalue.Property
				for _, rec := range daRows(t, b, `SELECT irrigation_action,action_reasoning,zone_stress_summary,date AS analytics_date,
					computed_at AS analytics_computed_at FROM zone_daily_recommendations WHERE date=? ORDER BY zone_id`, day).List {
					zone := jsvalue.Obj(p("zone_id", jsvalue.Num(1)), p("trigger_metric", jsvalue.Str("DENDRO")), p("duration_minutes", jsvalue.Num(20)),
						p("valve_deveui", jsvalue.Str(dispatchDevice)))
					d := decideDailyZone(zone, rec, "DENDRO", dailyInstant("2026-07-11T12:06:00Z"), false)
					if d.action != "IRRIGATE" || d.minutes != tc.minutes {
						t.Fatalf("20 minutes became %s %s %v, want %v: %s", d.action, d.reason, d.minutes, tc.minutes, valveJSON(rec))
					}
				}
			})
		})
	}
}
