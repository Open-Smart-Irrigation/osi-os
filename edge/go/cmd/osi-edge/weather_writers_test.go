package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"reflect"
	"testing"
	"time"

	"osi-edge/internal/jsvalue"
)

// The reference runs the two writers with prefilled hours. The Go provider
// receives only a refused fetch. Compare the complete provider table before
// and after that step so pruning or an accidental write cannot go unnoticed.
func TestWeatherWritersDifferential(t *testing.T) {
	const dir = "testdata/weather-writers/"
	read := func(file string, v any) []byte {
		t.Helper()
		raw, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(raw, v); err != nil {
			t.Fatal(err)
		}
		return raw
	}
	var cases struct {
		Scenarios []struct {
			Name, DeploymentDefault string
			SQL, Ticks              []string
			Before                  [][]string
		}
	}
	raw := read(dir+"scenarios.json", &cases)
	var golden struct {
		Node, ScenariosSHA256, SeedSHA256 string
		Scenarios                         []struct {
			Name  string
			Ticks []struct {
				NowIso                                                           string
				Hours, Days                                                      json.RawMessage
				StationSummary, DailySummary, Warnings, AfterStation, AfterDaily json.RawMessage
			}
		}
	}
	if sha256Hex(read(dir+"golden.json", &golden)) != "409057eb348d73496a077bf38bda17e3fb4997d1f4e890912475661b0dff0ba1" {
		t.Fatal("wrong writer golden")
	}
	seed, err := os.ReadFile("../../../../database/farming.db")
	if err != nil {
		t.Fatal(err)
	}
	if golden.Node != "v20.18.3" || golden.ScenariosSHA256 != sha256Hex(raw) || golden.SeedSHA256 != sha256Hex(seed) || len(cases.Scenarios) != 24 || len(golden.Scenarios) != len(cases.Scenarios) {
		t.Fatal("wrong oracle inputs")
	}
	for i, c := range cases.Scenarios {
		t.Run(c.Name, func(t *testing.T) {
			want := golden.Scenarios[i]
			if c.Name != want.Name || len(want.Ticks) != len(c.Ticks) || len(c.Before) != len(c.Ticks) {
				t.Fatal("wrong scenario")
			}
			db := weatherTestDB(t, t.TempDir(), c.SQL)
			defer db.Close()
			b := &backend{db: db}
			ctx := context.Background()
			for j, stamp := range c.Ticks {
				now, err := time.Parse(time.RFC3339Nano, stamp)
				if err != nil || stamp != want.Ticks[j].NowIso {
					t.Fatal("wrong clock")
				}
				for _, sql := range c.Before[j] {
					if _, err := db.ExecContext(ctx, sql); err != nil {
						t.Fatal(err)
					}
				}
				providerRows := func() string {
					t.Helper()
					rows, err := queryValues(ctx, db, "SELECT * FROM weather_provider_hours ORDER BY location_key,hour_start")
					if err != nil {
						t.Fatal(err)
					}
					return weatherStringify(t, jsvalue.Arr(rows...))
				}
				before := providerRows()
				_, err = b.runWeatherTick(ctx, now, c.DeploymentDefault, func(context.Context, string) ([]byte, error) { return nil, errors.New("fixture refusal") }, func(string) {})
				if err != nil {
					t.Fatal(err)
				}
				if providerRows() != before {
					t.Fatalf("tick %d: provider hours changed", j)
				}
				expect := func(label string, got any, expected json.RawMessage) {
					t.Helper()
					raw, err := json.Marshal(got)
					if err != nil {
						t.Fatal(err)
					}
					var a, b any
					if json.Unmarshal(raw, &a) != nil || json.Unmarshal(expected, &b) != nil || !reflect.DeepEqual(a, b) {
						t.Fatalf("tick %d %s: got %s want %s", j, label, raw, expected)
					}
				}
				events := func() json.RawMessage {
					t.Helper()
					rows, err := queryValues(ctx, db, "SELECT aggregate_key, op, payload_json, sync_version FROM sync_outbox WHERE aggregate_type='ZONE_AGRONOMY' ORDER BY rowid")
					if err != nil {
						t.Fatal(err)
					}
					for i, r := range rows {
						payload, e := jsvalue.Parse([]byte(r.Get("payload_json").MustString()))
						if e != nil {
							t.Fatal(e)
						}
						rows[i] = jsvalue.Obj(jsvalue.Property("aggregate_key", r.Get("aggregate_key")), jsvalue.Property("op", r.Get("op")), jsvalue.Property("payload", payload), jsvalue.Property("sync_version", r.Get("sync_version")))
					}
					return json.RawMessage(weatherStringify(t, jsvalue.Arr(rows...)))
				}
				check := func(sql string, expected json.RawMessage) {
					t.Helper()
					rows, err := queryValues(ctx, db, sql)
					if err != nil {
						t.Fatal(err)
					}
					ref, err := jsvalue.Parse(expected)
					if err != nil {
						t.Fatal(err)
					}
					if got, want := weatherStringify(t, jsvalue.Arr(rows...)), weatherStringify(t, ref); got != want {
						t.Fatalf("tick %d %s: %s", j, sql, weatherFirstDifference(got, want))
					}
				}
				tick := want.Ticks[j]
				warnings := []string{}
				say := func(s string) { warnings = append(warnings, s) }
				station, err := b.stationHours(ctx, now, say)
				if err != nil {
					t.Fatal(err)
				}
				expect("station", station, tick.StationSummary)
				expect("station events", events(), tick.AfterStation)
				check("SELECT * FROM weather_station_hours ORDER BY deveui, hour_start", want.Ticks[j].Hours)
				daily := b.agronomyDaily(ctx, now, c.DeploymentDefault, say)
				expect("daily", daily, tick.DailySummary)
				expect("daily events", events(), tick.AfterDaily)
				expect("warnings", warnings, tick.Warnings)
				check("SELECT * FROM zone_daily_agronomy ORDER BY zone_id, date", want.Ticks[j].Days)
			}
		})
	}
}

func TestCropStageDay(t *testing.T) {
	for _, tc := range []struct {
		date    string
		day, kc float64
		over    bool
	}{
		{"2026-02-28", 0, 0.6, false}, {"2026-03-01", 1, 0.61, false}, {"2026-04-09", 40, 1.15, false}, {"2026-04-10", 41, 1.15, true},
	} {
		r := zoneEnvResolveKc(jsvalue.Str("tomato"), jsvalue.Str("development"), jsvalue.Str("2026-03-01"), tc.date)
		if r.stageDay.Kind != jsvalue.Number || r.stageDay.Num != tc.day || r.kc != tc.kc || r.stageOverrun.Kind != jsvalue.Boolean || r.stageOverrun.Bool != tc.over {
			t.Errorf("%s: %+v", tc.date, r)
		}
	}
	r := zoneEnvResolveKc(jsvalue.Str("tomato"), jsvalue.Str("development"), jsvalue.Str("2026-02-29"), "2026-03-01")
	if r.stageDay.Kind != jsvalue.Null || r.stageOverrun.Kind != jsvalue.Null || r.kc != 1.15 {
		t.Errorf("invalid date: %+v", r)
	}
}

// Observe real commits between the three clock samples of the production
// chain. The station day must win even when provider hours are available.
func writerFixture(t *testing.T, name string) []string {
	t.Helper()
	var cases struct {
		Scenarios []struct {
			Name string
			SQL  []string
		}
	}
	data, err := os.ReadFile("testdata/weather-writers/scenarios.json")
	if err != nil {
		t.Fatal(err)
	}
	if err = json.Unmarshal(data, &cases); err != nil {
		t.Fatal(err)
	}
	for _, c := range cases.Scenarios {
		if c.Name == name {
			return c.SQL
		}
	}
	t.Fatalf("missing writer fixture %q", name)
	return nil
}

func TestWeatherWriterStageOrder(t *testing.T) {
	setup := writerFixture(t, "fao-before-provider")
	db := weatherTestDB(t, t.TempDir(), setup)
	defer db.Close()
	ctx := context.Background()
	b := &backend{db: db}
	stamp := time.Date(2026, 3, 30, 12, 0, 0, 0, time.UTC)
	count := func(sql string) int {
		t.Helper()
		var n int
		if err := db.QueryRowContext(ctx, sql).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	clocks, fetches := 0, 0
	b.weatherStages(ctx, func() time.Time {
		clocks++
		if clocks == 2 && (fetches == 0 || count("SELECT COUNT(*) FROM weather_locations WHERE last_error IS NOT NULL") == 0) {
			t.Fatal("provider failure not stored before station")
		}
		if clocks == 3 && (count("SELECT COUNT(*) FROM weather_station_hours WHERE computed_at='2026-03-30T12:00:02.000Z'") != 24 || count("SELECT COUNT(*) FROM zone_daily_agronomy") != 0) {
			t.Fatal("station did not commit before daily")
		}
		return stamp.Add(time.Duration(clocks) * time.Second)
	}, "", func(context.Context, string) ([]byte, error) { fetches++; return nil, errors.New("fixture refusal") })
	if clocks != 3 || count("SELECT COUNT(*) FROM zone_daily_agronomy WHERE et0_tier='station_fao56' AND computed_at='2026-03-30T12:00:03.000Z'") != 2 {
		t.Fatal("daily did not consume both station links")
	}
}

// These Go-only checks extend the frozen scenarios on disposable databases.
func TestWeatherWriterBoundaries(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 3, 30, 12, 0, 0, 0, time.UTC)
	const events = "SELECT count(*) FROM sync_outbox WHERE aggregate_type='ZONE_AGRONOMY'"
	for _, name := range []string{"linked", "fao-before-provider", "day-rollback", "retraction"} {
		t.Run(name, func(t *testing.T) {
			db := weatherTestDB(t, t.TempDir(), writerFixture(t, name))
			defer db.Close()
			b := &backend{db: db}
			exec := func(sql string) {
				t.Helper()
				if _, err := db.ExecContext(ctx, sql); err != nil {
					t.Fatal(err)
				}
			}
			count := func(want int, sql string, args ...any) {
				t.Helper()
				var n int
				if err := db.QueryRowContext(ctx, sql, args...).Scan(&n); err != nil {
					t.Fatal(err)
				}
				if n != want {
					t.Fatalf("%s %v: got %d, want %d", sql, args, n, want)
				}
			}
			var warnings []string
			say := func(s string) { warnings = append(warnings, s) }
			daily := func(at time.Time) dailySummary {
				t.Helper()
				s := b.agronomyDaily(ctx, at, "", say)
				if s.Error != "" || s.Skipped != "" {
					t.Fatalf("daily: %+v", s)
				}
				return s
			}
			switch name {
			case "linked":
				daily(now)
				count(7, events)
				exec("UPDATE irrigation_zones SET phenological_stage='initial'")
				exec("UPDATE weather_provider_hours SET et0_mm=0.2 WHERE hour_start='2026-03-29T12:00:00Z'")
				exec(`INSERT INTO weather_provider_hours(location_key,hour_start,et0_mm,station_id,fetched_at)
 SELECT location_key,replace(hour_start,'2026-03-29','2026-03-30'),0.1,station_id,fetched_at
 FROM weather_provider_hours WHERE hour_start LIKE '2026-03-29%'`)
				daily(now.Add(24 * time.Hour))
				count(9, events)
				// The corrected day keeps its snapshot. Only the new day takes the new stage.
				const snapshot = `SELECT count(*) FROM zone_daily_agronomy d JOIN sync_outbox o
 ON o.aggregate_type='ZONE_AGRONOMY' AND o.op='ZONE_AGRONOMY_UPSERTED'
 AND o.sync_version=d.sync_version AND json_extract(o.payload_json,'$.date')=d.date
 AND json_extract(o.payload_json,'$.phenological_stage')=d.phenological_stage
 AND json_extract(o.payload_json,'$.kc')=d.kc AND json_extract(o.payload_json,'$.kc_stage_day')=d.kc_stage_day
 AND json_extract(o.payload_json,'$.et0_mm')=d.et0_mm
 WHERE d.date=? AND d.phenological_stage=? AND d.kc=? AND d.kc_stage_day=? AND d.et0_mm=? AND d.sync_version=?`
				count(1, snapshot, "2026-03-29", "development", 0.61, 1, 2.5, 2)
				count(1, snapshot, "2026-03-30", "initial", 0.6, 2, 2.4, 1)
			case "fao-before-provider":
				for i, tier := range []string{"station_fao56", "provider_hourly_sum"} {
					if i == 1 {
						exec("DELETE FROM device_data WHERE recorded_at='2026-03-29T12:10:00.000Z'")
					}
					if _, err := b.stationHours(ctx, now, say); err != nil {
						t.Fatal(err)
					}
					count(1, "SELECT count(*) FROM weather_station_hours WHERE hour_start='2026-03-29T12:00:00Z' AND sample_count=?", 3-i)
					daily(now)
					count(2, "SELECT count(*) FROM zone_daily_agronomy WHERE date='2026-03-29' AND et0_tier=? AND sync_version=?", tier, i+1)
				}
			case "day-rollback":
				exec("INSERT INTO sync_link_state(peer_node,linked,updated_at) VALUES('cloud',1,'2026-03-30T12:00:00.000Z')")
				exec("DROP TRIGGER reject")
				// Fail only after the first row and its event are visible inside the transaction.
				exec(`CREATE TRIGGER reject BEFORE INSERT ON zone_daily_agronomy
 WHEN NEW.zone_id=1 AND NEW.date='2026-03-24'
 AND EXISTS(SELECT 1 FROM zone_daily_agronomy WHERE zone_id=1 AND date='2026-03-23')
 AND EXISTS(SELECT 1 FROM sync_outbox WHERE aggregate_type='ZONE_AGRONOMY'
 AND json_extract(payload_json,'$.zone_id')=1 AND json_extract(payload_json,'$.date')='2026-03-23')
 BEGIN SELECT RAISE(ABORT,'fixture rejection'); END`)
				if s := daily(now); s.Zones != 1 {
					t.Fatalf("daily: %+v", s)
				}
				count(0, "SELECT count(*) FROM zone_daily_agronomy WHERE zone_id=1")
				count(7, "SELECT count(*) FROM zone_daily_agronomy WHERE zone_id=2")
				count(7, events)
				count(7, events+" AND json_extract(payload_json,'$.zone_id')=2")
			case "retraction":
				daily(now)
				earlier := now.Add(-24 * time.Hour)
				if s := daily(earlier); s.Retracted != 1 {
					t.Fatalf("first: %+v", s)
				}
				count(9, events)
				// The backward clock exposes a day with no source. The frozen second tick warns once.
				if !reflect.DeepEqual(warnings, []string{"zone 1: no_source (0/24 hours)"}) {
					t.Fatalf("first warnings %q", warnings)
				}
				warnings = nil
				if s := daily(earlier); s.Retracted != 0 || s.Written != 0 {
					t.Fatalf("repeat: %+v", s)
				}
				count(1, "SELECT count(*) FROM zone_daily_agronomy WHERE date='2026-03-29' AND null_reason='retracted' AND sync_version=2")
				count(9, events)
			}
			var want []string
			if name == "day-rollback" {
				want = []string{"zone 1 failed: SQLITE_CONSTRAINT: fixture rejection"}
			}
			if !reflect.DeepEqual(warnings, want) {
				t.Fatalf("warnings %q, want %q", warnings, want)
			}
		})
	}
}

// The two Payerne cases in osi-agronomy-daily/index.test.js differ only in
// whether the previous evening supplies a radiation ratio for the night.
func TestWeatherEveningCarry(t *testing.T) {
	data, err := os.ReadFile("../../../../docs/contracts/agronomy/et0-vectors.json")
	if err != nil {
		t.Fatal(err)
	}
	var vectors struct{ Fao56HourlyDays []struct{ Input etInput } }
	if err = json.Unmarshal(data, &vectors); err != nil {
		t.Fatal(err)
	}
	if len(vectors.Fao56HourlyDays) != 1 || len(vectors.Fao56HourlyDays[0].Input.Hours) != 24 {
		t.Fatal("expected one 24-hour Payerne day")
	}
	ctx := context.Background()
	now := time.Date(2026, 7, 20, 6, 0, 0, 0, time.UTC)
	const station = "A840410000000001"
	for prior, want := range []float64{4.85, 4.79} {
		db := weatherTestDB(t, t.TempDir(), []string{
			"INSERT INTO users(id,username,password_hash,created_at,role,user_uuid) VALUES(1,'farmer','synthetic-unused','2026-01-01','researcher','owner-a-account')",
			"INSERT INTO irrigation_zones(id,name,user_id,timezone,latitude,longitude,weather_source,zone_uuid,gateway_device_eui) VALUES(1,'Payerne',1,'Europe/Zurich',46.8,6.95,'auto','00000000-0000-4000-8000-000000000001','0016C001F1000001')",
			"INSERT INTO gateway_locations(gateway_device_eui,altitude_m,updated_at) VALUES('0016C001F1000001',490,'2026-07-20T05:00:00Z')",
			"INSERT INTO devices(deveui,name,type_id,created_at,updated_at) VALUES('" + station + "','station','SENSECAP_S2120','2026-01-01','2026-01-01')",
			"INSERT INTO weather_station_zones(deveui,zone_id) VALUES('" + station + "',1)",
			"INSERT INTO sync_link_state(peer_node,linked,updated_at) VALUES('cloud',1,'2026-07-20T05:00:00Z')",
		})
		defer db.Close()
		for shift := -prior; shift <= 0; shift++ {
			for _, h := range vectors.Fao56HourlyDays[0].Input.Hours {
				_, err := db.ExecContext(ctx, `INSERT INTO weather_station_hours
 (deveui,hour_start,air_temperature_c,air_temperature_min_c,air_temperature_max_c,
 relative_humidity_pct,wind_speed_mps,global_radiation_wm2,pressure_hpa,sample_count,computed_at)
 VALUES(?,?,?,?,?,?,?,?,955,6,'2026-07-20T05:00:00Z')`, station, h.HourStartUTC.AddDate(0, 0, shift).Format(time.RFC3339),
					h.TMeanC, h.TMeanC-1, h.TMeanC+1, h.RhPct, h.WindSpeedMs, h.SolarRadMjM2h/0.0036)
				if err != nil {
					t.Fatal(err)
				}
			}
		}
		b := &backend{db: db}
		b.agronomyDaily(ctx, now, "", func(w string) { t.Fatal(w) })
		var mm float64
		var matches int
		err := db.QueryRowContext(ctx, `SELECT d.et0_mm, (SELECT count(*) FROM sync_outbox o
 WHERE o.aggregate_type='ZONE_AGRONOMY' AND o.op='ZONE_AGRONOMY_UPSERTED'
 AND json_extract(o.payload_json,'$.date')=d.date AND json_extract(o.payload_json,'$.zone_id')=d.zone_id
 AND json_extract(o.payload_json,'$.et0_mm')=d.et0_mm AND json_extract(o.payload_json,'$.et0_tier')=d.et0_tier
 AND json_extract(o.payload_json,'$.et0_station_id')=d.et0_station_id)
 FROM zone_daily_agronomy d WHERE zone_id=1 AND date='2026-07-19'
 AND et0_tier='station_fao56' AND et0_source='fao56_hourly' AND et0_station_id=?
 AND hours_present=24 AND expected_hours=24`, station).Scan(&mm, &matches)
		if err != nil {
			t.Fatalf("prior days %d: %v", prior, err)
		}
		t.Logf("prior days %d: %.2f mm, station_fao56, 24/24, %d matching event(s)", prior, mm, matches)
		if mm != want || matches != 1 {
			t.Fatalf("want %.2f mm and one matching event", want)
		}
	}
}
