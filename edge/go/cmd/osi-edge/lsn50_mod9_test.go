package main

// The MOD9 cases of scripts/test-lsn50-counter-concurrency.js and
// scripts/test-lsn50-flow-only-zone-row.js, plus mode routing, counter states
// and day bounds, on synthetic TestLSN50 uplinks and a disposable copy of the
// seed database.

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"osi-edge/internal/ingest"
	"osi-edge/internal/jsdate"
	"osi-edge/internal/jsvalue"
)

const (
	lsn50EUI = "A840410000000001"
	// Every day under test has ended at this instant.
	lsn50Later = "2026-10-10T00:00:00.000Z"
)

// lsn50Payload is a 17 byte MOD9 frame: 3.3 V, no temperature, both counters.
func lsn50Payload(rain, flow uint32) []byte {
	frame := make([]byte, 17)
	binary.BigEndian.PutUint16(frame[0:], 3300)
	for _, at := range []int{2, 4, 7} {
		binary.BigEndian.PutUint16(frame[at:], 0x7fff)
	}
	frame[6] = 0x20 // MOD9
	binary.BigEndian.PutUint32(frame[9:], rain)
	binary.BigEndian.PutUint32(frame[13:], flow)
	return frame
}

// lsn50Body is one uplink; extra adds members.
func lsn50Body(at string, payload []byte, extra string) string {
	return `{"deviceInfo":{"devEui":"` + lsn50EUI + `","deviceProfileName":"TestLSN50 profile"},"time":"` + at +
		`","fPort":2,"data":"` + base64.StdEncoding.EncodeToString(payload) + `"` + extra + `}`
}

func lsn50ID(id string) string { return `,"deduplicationId":"` + id + `"` }

// lsn50Harness reuses the S2120 harness for its query helpers.
type lsn50Harness struct {
	*s2120Harness
	// now is the gateway clock of the next delivery.
	now string
	// lsn50 is the handler main.go registers; restart replaces it.
	lsn50 *lsn50DendroIngest
}

// newLSN50Harness seeds one TestLSN50 counter node in MOD9 in zone 1.
func newLSN50Harness(t *testing.T, timezone string, gauge bool) *lsn50Harness {
	t.Helper()
	db, err := openDB(copySeed(t, t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	b := &backend{db: db}
	enabled := "0"
	if gauge {
		enabled = "1"
	}
	daStatements(t, b,
		`INSERT INTO users(id,username,password_hash,created_at,user_uuid) VALUES (1,'owner','synthetic-unused','2026-01-01','u-owner')`,
		`INSERT INTO irrigation_zones(id,name,user_id,zone_uuid,timezone,scheduling_mode) VALUES
			(1,'Z One',1,'z-1','`+timezone+`','local'), (2,'Z Two',1,'z-2','UTC','local')`,
		`INSERT INTO devices(deveui,name,type_id,user_id,irrigation_zone_id,device_mode,rain_gauge_enabled,created_at,updated_at) VALUES
			('`+lsn50EUI+`','TestLSN50 counter','DRAGINO_LSN50',1,1,9,`+enabled+`,'2026-01-01','2026-01-01')`,
	)
	return &lsn50Harness{s2120Harness: &s2120Harness{t: t, b: b}, now: lsn50Later, lsn50: &lsn50DendroIngest{}}
}

func (h *lsn50Harness) instant(text string) time.Time {
	h.t.Helper()
	at, ok := jsdate.Parse(text, time.UTC)
	if !ok {
		h.t.Fatalf("instant %q", text)
	}
	return at
}

// hear delivers one uplink to the LSN50 handler, its in-memory guard included.
func (h *lsn50Harness) hear(body string) error {
	return h.lsn50.ingestAt(h.b, context.Background(), ingest.Uplink{Payload: []byte(body)}, h.instant(h.now))
}

// write is the handler's write path without the guard, for what the writer
// itself must settle: a replay the guard no longer remembers.
func (h *lsn50Harness) write(body string) error {
	h.t.Helper()
	read, err := readLSN50Uplink([]byte(body))
	if err != nil || read == nil {
		h.t.Fatalf("read %v: %v", read, err)
	}
	return h.lsn50.store(h.b, context.Background(), read, h.instant(h.now))
}

// later moves the gateway clock past the guard's ten minutes.
func (h *lsn50Harness) later() {
	h.t.Helper()
	h.now = jsdate.ISOString(h.instant(h.now).Add(10*time.Minute + time.Second))
}

func (h *lsn50Harness) mustHear(body string) {
	h.t.Helper()
	if err := h.hear(body); err != nil {
		h.t.Fatal(err)
	}
}

// count delivers a new counter frame and returns its body.
func (h *lsn50Harness) count(at string, rain, flow uint32) string {
	h.t.Helper()
	h.seq++
	body := lsn50Body(at, lsn50Payload(rain, flow), lsn50ID(fmt.Sprintf("lsn50-event-%d", h.seq)))
	h.mustHear(body)
	return body
}

// restart reopens the same database under a new backend.
func (h *lsn50Harness) restart() {
	h.t.Helper()
	path := h.b.db.path
	if err := h.b.db.Close(); err != nil {
		h.t.Fatal(err)
	}
	db, err := openDB(path)
	if err != nil {
		h.t.Fatal(err)
	}
	h.t.Cleanup(func() { db.Close() })
	h.b = &backend{db: db}
	h.lsn50 = &lsn50DendroIngest{}
}

func (h *lsn50Harness) exec(statements ...string) {
	h.t.Helper()
	daStatements(h.t, h.b, statements...)
}

// frame writes a counter frame without its zone days, a writer-only step: the
// first half of the counter writer's transaction, committed alone so a test can
// change the database before project runs the second half.
func (h *lsn50Harness) frame(at string, rain, flow uint32) *lsn50Frame {
	h.t.Helper()
	h.seq++
	body := lsn50Body(at, lsn50Payload(rain, flow), lsn50ID(fmt.Sprintf("lsn50-event-%d", h.seq)))
	read, err := readLSN50Uplink([]byte(body))
	if err != nil || read == nil {
		h.t.Fatalf("read %v: %v", read, err)
	}
	frame, err := lsn50CounterFrame(read, h.instant(h.now))
	if err != nil || frame == nil {
		h.t.Fatalf("frame %v: %v", frame, err)
	}
	var stored bool
	if err := h.b.db.withImmediateTx(context.Background(), func(tx *farmConn) (err error) {
		stored, err = writeLSN50Mod9(context.Background(), tx, frame)
		return err
	}); err != nil || !stored {
		h.t.Fatalf("stored %v: %v", stored, err)
	}
	return frame
}

func (h *lsn50Harness) project(frame *lsn50Frame) {
	h.t.Helper()
	if err := h.b.db.withImmediateTx(context.Background(), func(tx *farmConn) error {
		return projectLSN50Frame(context.Background(), tx, frame)
	}); err != nil {
		h.t.Fatal(err)
	}
}

// aggregate runs the zone-day step alone on the given counter outcome; liters
// below zero leaves the flow delta unset.
func (h *lsn50Harness) aggregate(at, rainStatus string, rainMm float64, flowStatus string, liters float64) {
	h.t.Helper()
	frame := &lsn50Frame{eui: lsn50EUI, timestamp: at, now: h.instant(h.now), rainStatus: rainStatus, flowStatus: flowStatus}
	if rainStatus == "ok" {
		frame.rainMm = lsn50Round(rainMm, 10)
	}
	if liters >= 0 {
		frame.flowLiters = lsn50Round(liters, 1)
	}
	if err := h.b.db.QueryRowContext(context.Background(), `SELECT COALESCE((SELECT o.id FROM rain_observations o JOIN device_data d
		ON d.id = o.device_data_id WHERE d.deveui = ? AND d.recorded_at = ? ORDER BY o.id DESC LIMIT 1), 0)`,
		lsn50EUI, at).Scan(&frame.observationID); err != nil {
		h.t.Fatal(err)
	}
	h.project(frame)
}

// legacy inserts a counter row written before observations existed.
func (h *lsn50Harness) legacy(at string, count int, status, delta, seconds string) {
	h.t.Helper()
	h.exec(fmt.Sprintf(`INSERT INTO device_data (deveui, recorded_at, rain_count_cumulative, rain_mm_delta, rain_delta_status,
		counter_interval_seconds) VALUES ('%s','%s',%d,%s,'%s',%s)`, lsn50EUI, at, count, delta, status, seconds))
}

func (h *lsn50Harness) resolve(zone float64, date string) *rainProjection {
	h.t.Helper()
	var out *rainProjection
	if err := h.b.db.withImmediateTx(context.Background(), func(tx *farmConn) (err error) {
		out, err = projectRainZoneDay(context.Background(), tx, zone, date, h.instant(h.now).UnixMilli())
		return err
	}); err != nil || out == nil {
		h.t.Fatalf("zone %v %s: %v %v", zone, date, out, err)
	}
	return out
}

// lsn50Check compares a projection; want is amount, received and coverage, then
// reasons that must be present and, after "!", reasons that must be absent.
func lsn50Check(t *testing.T, p *rainProjection, want string, reasons ...string) {
	t.Helper()
	text := func(value *float64) string {
		if value == nil {
			return "null"
		}
		return fmt.Sprint(*value)
	}
	if got := text(p.amount) + " " + text(p.received) + " " + p.coverage; got != want {
		t.Errorf("projection %q, want %q (%v)", got, want, p.reasons)
	}
	for _, reason := range reasons {
		name, absent := strings.CutPrefix(reason, "!")
		if slices.Contains(p.reasons, name) == absent {
			t.Errorf("reason %s in %v", reason, p.reasons)
		}
	}
}

const (
	lsn50Day = `SELECT rainfall_mm AS rainfall, rain_received_mm AS received, rain_coverage AS coverage, flow_liters AS flow,
		rain_source AS source FROM zone_daily_environment WHERE zone_id=1 AND date='2026-10-08'`
	lsn50ZoneRows = `SELECT COUNT(*) AS n FROM zone_daily_environment`
	// lsn50Mod9DeadLetters are the dead letters of one MOD9 row.
	lsn50Mod9DeadLetters = `[{"deveui":"` + lsn50EUI + `","channel":"adcV","reason":"unknown_channel","raw":null},
		{"deveui":"` + lsn50EUI + `","channel":"adcCh1V","reason":"unknown_channel","raw":null},
		{"deveui":"` + lsn50EUI + `","channel":"swt1Kpa","reason":"unknown_channel","raw":null},
		{"deveui":"` + lsn50EUI + `","channel":"swt2Kpa","reason":"unknown_channel","raw":null},
		{"deveui":"` + lsn50EUI + `","channel":"swt3Kpa","reason":"unknown_channel","raw":null},
		{"deveui":"` + lsn50EUI + `","channel":"dendroRatio","reason":"unknown_channel","raw":null},
		{"deveui":"` + lsn50EUI + `","channel":"dendroModeUsed","reason":"unknown_channel","raw":null},
		{"deveui":"` + lsn50EUI + `","channel":"positionRawMm","reason":"unknown_channel","raw":null},
		{"deveui":"` + lsn50EUI + `","channel":"positionMm","reason":"unknown_channel","raw":null},
		{"deveui":"` + lsn50EUI + `","channel":"dendroValid","reason":"unknown_channel","raw":null},
		{"deveui":"` + lsn50EUI + `","channel":"deltaMm","reason":"unknown_channel","raw":null},
		{"deveui":"` + lsn50EUI + `","channel":"dendroStemChangeUm","reason":"unknown_channel","raw":null},
		{"deveui":"` + lsn50EUI + `","channel":"dendroSaturated","reason":"unknown_channel","raw":"0"},
		{"deveui":"` + lsn50EUI + `","channel":"dendroSaturationSide","reason":"unknown_channel","raw":null}]`
	lsn50Counts = `SELECT (SELECT COUNT(*) FROM device_data) AS d, (SELECT COUNT(*) FROM rain_observations) AS o,
		(SELECT COUNT(*) FROM ingest_quarantine) AS q`
	lsn50Legacy = `SELECT rainfall_mm AS rainfall, rain_received_mm AS received, rain_coverage AS coverage, rain_source AS source,
		rain_policy_version AS policy, rain_quality_reasons AS reasons, rain_selected_deveui AS selected FROM zone_daily_environment
		WHERE zone_id=1 AND date='2026-10-08'`
)

func (h *lsn50Harness) snapshot() string {
	h.t.Helper()
	var out []string
	for _, table := range []string{"device_data", "rain_observations", "ingest_quarantine", "zone_daily_environment"} {
		out = append(out, fmt.Sprint(daRows(h.t, h.b, "SELECT * FROM "+table+" ORDER BY 1, 2")))
	}
	return strings.Join(out, "\n")
}

// state is snapshot with the other tables a frame's transaction can reach.
func (h *lsn50Harness) state() string {
	h.t.Helper()
	out := h.snapshot()
	for _, table := range []string{"rain_instrument_days", "sync_outbox", "sync_history_dirty_keys"} {
		out += "\n" + fmt.Sprint(daRows(h.t, h.b, "SELECT * FROM "+table+" ORDER BY 1, 2"))
	}
	return out
}

// together delivers one uplink from several goroutines at once to the
// handler; the guard lets one through.
func (h *lsn50Harness) together(body string) {
	h.t.Helper()
	h.concurrently(func() error { return h.hear(body) })
}

// togetherWrite gives one uplink to the write path from several goroutines at
// once, as redeliveries the guard no longer remembers.
func (h *lsn50Harness) togetherWrite(body string) {
	h.t.Helper()
	h.concurrently(func() error { return h.write(body) })
}

func (h *lsn50Harness) concurrently(deliver func() error) {
	h.t.Helper()
	errs := make([]error, 8)
	start := make(chan struct{})
	var wait sync.WaitGroup
	for i := range errs {
		wait.Add(1)
		go func() {
			defer wait.Done()
			<-start
			errs[i] = deliver()
		}()
	}
	close(start)
	wait.Wait()
	for i, err := range errs {
		if err != nil {
			h.t.Fatalf("delivery %d: %v", i, err)
		}
	}
}

func TestLSN50Mod9StoredRowAndSnapshot(t *testing.T) {
	h := newLSN50Harness(t, "UTC", true)
	first := lsn50Payload(10, 100)
	binary.BigEndian.PutUint16(first[2:], 215)
	h.mustHear(lsn50Body("2026-10-08T10:00:00Z", first, lsn50ID("test-lsn50-first")))
	h.rows(`SELECT recorded_at, ext_temperature_c AS temp, bat_v, rain_count_cumulative AS rain, flow_count_cumulative AS flow,
		rain_delta_status AS rs, flow_delta_status AS fs, rain_mm_today AS today, flow_liters_today AS liters,
		counter_interval_seconds AS seconds, lsn50_mode_code AS mode, lsn50_mode_label AS label, lsn50_mode_observed_at AS observed,
		length(uplink_key) AS key FROM device_data`,
		`[{"recorded_at":"2026-10-08T10:00:00.000Z","temp":21.5,"bat_v":3.3,"rain":10,"flow":100,"rs":"first_sample","fs":"first_sample",
		"today":0,"liters":0,"seconds":null,"mode":9,"label":"MOD9","observed":"2026-10-08T10:00:00.000Z","key":64}]`)
	// The decoder keys without a MOD9 column are dead-lettered, as
	// osi-lsn50-normalize leaves them in its unknown map.
	h.rows(`SELECT deveui, channel, reason, raw_value AS raw FROM ingest_quarantine ORDER BY id`, lsn50Mod9DeadLetters)
	digest := sha256.Sum256([]byte(`{"deveui":"` + lsn50EUI + `","frame":{"counter_interval_seconds":0,"rain_count_cumulative":10,` +
		`"rain_delta_status":"first_sample","rain_mm_delta":null},"recordedAt":"2026-10-08T10:00:00.000Z"}`))
	if got := h.text("SELECT payload_digest FROM rain_observations"); got != hex.EncodeToString(digest[:]) {
		t.Errorf("payload digest %s", got)
	}

	h.count("2026-10-08T10:10:00Z", 12, 103)
	want := `{"frame":{"rain_count_cumulative":12,"rain_mm_delta":0.4,"rain_delta_status":"ok","counter_interval_seconds":600},` +
		`"zones":[1],"zone_snapshots":[{"zone_id":1,"zone_uuid":"z-1","timezone":"UTC"}],"rain_gauge_enabled":true}`
	if got := h.text("SELECT config_json FROM rain_observations ORDER BY id DESC LIMIT 1"); got != want {
		t.Errorf("config_json %s", got)
	}
	h.rows(`SELECT instrument_type AS type, frame_kind AS kind, status, amount_mm AS mm, interval_basis AS basis, measured_start,
		measured_end, quality_reasons AS reasons, zone_id, zone_uuid, timezone FROM rain_observations ORDER BY id DESC LIMIT 1`,
		`[{"type":"DRAGINO_LSN50","kind":"counter","status":"accepted","mm":0.4,"basis":"protocol_verified",
		"measured_start":"2026-10-08T10:00:00.000Z","measured_end":"2026-10-08T10:10:00.000Z","reasons":"[]","zone_id":1,
		"zone_uuid":"z-1","timezone":"UTC"}]`)

	// Conflict evidence from the gauges' own writer stays until the counter
	// frames' dead letters push it out of the newest 1000 quarantine rows.
	conflict := rainUplinkIdentity{eui: "A840410000000002", eventID: "test-gauge-conflict", devAddr: "01000002", fCnt: jsvalue.Num(7),
		digest: strings.Repeat("a", 64), receivedAt: "2026-10-08T10:15:00.000Z"}
	if err := h.b.db.withImmediateTx(context.Background(), func(tx *farmConn) error {
		return quarantineRainConflict(context.Background(), tx, conflict, 0)
	}); err != nil {
		t.Fatal(err)
	}
	const evidence = `SELECT * FROM ingest_quarantine WHERE reason = 'identity_conflict'`
	seeded := fmt.Sprint(daRows(t, h.b, evidence))
	h.rows(`SELECT COUNT(*) AS n FROM ingest_quarantine WHERE reason = 'identity_conflict'`, `[{"n":1}]`)
	start := h.instant("2026-10-08T10:10:00Z")
	for i := 1; i <= 80; i++ {
		h.count(start.Add(time.Duration(i)*time.Minute).UTC().Format(time.RFC3339), uint32(12+i), uint32(103+i))
		// Counter frames leave the evidence as it is until the writer's cap of
		// the newest 1000 quarantine rows reaches it, as in osi-device-writer.
		if i == 60 {
			if got := fmt.Sprint(daRows(t, h.b, evidence)); got != seeded {
				t.Errorf("quarantine evidence %s, was %s", got, seeded)
			}
		}
	}
	h.rows(`SELECT COUNT(*) AS n FROM device_data`, `[{"n":82}]`)
	h.rows(`SELECT COUNT(*) AS n, MIN(reason) AS reason FROM ingest_quarantine`, `[{"n":1000,"reason":"unknown_channel"}]`)
	// Fail an update to an existing day with conflict evidence already present.
	h.exec(`CREATE TEMP TRIGGER reject_day_update BEFORE UPDATE ON zone_daily_environment BEGIN SELECT RAISE(ABORT,'day update rejected'); END`)
	body := lsn50Body("2026-10-08T11:31:00Z", lsn50Payload(93, 184), lsn50ID("update-retry"))
	before := h.state()
	if err := h.hear(body); err == nil || !strings.Contains(err.Error(), "day update rejected") {
		t.Fatalf("expected zone update failure, got %v", err)
	}
	if h.state() != before {
		t.Fatal("failed update changed the stored state")
	}
	h.restart() // Closing the connection drops the temporary trigger.
	h.mustHear(body)
	h.mustHear(body)
	h.rows(`SELECT flow_liters AS flow FROM zone_daily_environment WHERE zone_id=1 AND date='2026-10-08'`, `[{"flow":84}]`)
	h.rows(lsn50Counts, `[{"d":83,"o":83,"q":1000}]`)
}

func TestLSN50CounterReplayAfterRestart(t *testing.T) {
	for _, c := range []struct{ name, identity string }{
		{"deduplication id", lsn50ID("mod9-replay")},
		{"frame counter", `,"devAddr":"01000001","fCnt":7`},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newLSN50Harness(t, "UTC", true)
			h.count("2026-10-08T09:50:00Z", 90, 0)
			body := lsn50Body("2026-10-08T10:00:00Z", lsn50Payload(100, 5), c.identity)
			h.mustHear(body)
			h.rows(lsn50Counts, `[{"d":2,"o":2,"q":28}]`)
			before := h.snapshot()
			h.mustHear(body)
			h.restart()
			for range 3 {
				h.mustHear(body)
			}
			if after := h.snapshot(); after != before {
				t.Errorf("a replay changed the database:\n%s\n%s", before, after)
			}
		})
	}
}

func TestLSN50CounterArrivalOrders(t *testing.T) {
	const stored = `SELECT rain_count_cumulative AS n, rain_delta_status AS status, rain_mm_delta AS mm FROM device_data ORDER BY id`
	const accepted = `SELECT ROUND(SUM(rain_mm_delta), 1) AS mm FROM device_data WHERE rain_delta_status='ok'`
	const linked = `SELECT COUNT(*) AS n, COUNT(DISTINCT dd.id) AS rows, COUNT(DISTINCT ro.id) AS observations,
		SUM(ro.zone_id=1 AND ro.timezone='UTC' AND json_extract(ro.config_json,'$.frame.rain_count_cumulative')=dd.rain_count_cumulative
		AND json_extract(ro.config_json,'$.rain_gauge_enabled')=1 AND json_extract(ro.config_json,'$.zones')='[1]') AS snapshots
		FROM device_data dd JOIN rain_observations ro ON ro.device_data_id=dd.id AND ro.instrument_type='DRAGINO_LSN50'`
	const whole = `[{"n":3,"rows":3,"observations":3,"snapshots":3}]`
	t.Run("101 first", func(t *testing.T) {
		h := newLSN50Harness(t, "UTC", true)
		h.count("2026-10-08T10:00:00Z", 100, 0)
		h.count("2026-10-08T10:10:00Z", 101, 0)
		h.count("2026-10-08T10:10:10Z", 102, 0)
		h.rows(stored, `[{"n":100,"status":"first_sample","mm":null},{"n":101,"status":"ok","mm":0.2},{"n":102,"status":"ok","mm":0.2}]`)
		h.rows(accepted, `[{"mm":0.4}]`)
		h.rows(linked, whole)
		h.rows(lsn50Day, `[{"rainfall":null,"received":0.4,"coverage":"partial","flow":0,"source":"local_gauge"}]`)
	})
	t.Run("102 first", func(t *testing.T) {
		h := newLSN50Harness(t, "UTC", true)
		h.count("2026-10-08T10:00:00Z", 100, 0)
		h.count("2026-10-08T10:10:10Z", 102, 0)
		h.count("2026-10-08T10:10:00Z", 101, 0)
		h.rows(stored, `[{"n":100,"status":"first_sample","mm":null},{"n":102,"status":"ok","mm":0.4},
			{"n":101,"status":"out_of_order","mm":null}]`)
		h.rows(accepted, `[{"mm":0.4}]`)
		h.rows(linked, whole)
		h.rows(lsn50Day, `[{"rainfall":null,"received":0.4,"coverage":"partial","flow":0,"source":"local_gauge"}]`)
	})
	t.Run("in flight together", func(t *testing.T) {
		h := newLSN50Harness(t, "UTC", true)
		h.count("2026-10-08T10:00:00Z", 100, 0)
		bodies := []string{
			lsn50Body("2026-10-08T10:10:00Z", lsn50Payload(101, 0), lsn50ID("together-101")),
			lsn50Body("2026-10-08T10:10:10Z", lsn50Payload(102, 0), lsn50ID("together-102")),
		}
		errs := make([]error, len(bodies))
		start := make(chan struct{})
		var wait sync.WaitGroup
		for i, body := range bodies {
			wait.Add(1)
			go func() {
				defer wait.Done()
				<-start
				errs[i] = h.hear(body)
			}()
		}
		close(start)
		wait.Wait()
		for i, err := range errs {
			if err != nil {
				t.Fatalf("delivery %d: %v", i, err)
			}
		}
		h.rows(accepted, `[{"mm":0.4}]`)
		h.rows(linked, whole)
	})
}

func TestLSN50CounterStates(t *testing.T) {
	h := newLSN50Harness(t, "UTC", true)
	h.count("2026-10-08T10:00:00Z", 10, 100)
	h.count("2026-10-08T10:10:00Z", 12, 103)
	h.count("2026-10-08T10:20:00Z", 1, 104)
	h.count("2026-10-08T10:15:00Z", 2, 105)
	h.count("2026-10-08T10:20:00Z", 3, 106)
	h.count("2026-10-08T10:20:00.200Z", 4, 107)
	h.rows(`SELECT rain_delta_status AS rs, flow_delta_status AS fs, rain_tips_delta AS tips, rain_mm_delta AS mm,
		rain_mm_per_hour AS hour, rain_mm_per_10min AS ten, flow_liters_delta AS l, flow_liters_per_min AS minute,
		flow_liters_per_10min AS lten, counter_interval_seconds AS s FROM device_data ORDER BY id`, `[
		{"rs":"first_sample","fs":"first_sample","tips":null,"mm":null,"hour":null,"ten":null,"l":null,"minute":null,"lten":null,"s":null},
		{"rs":"ok","fs":"ok","tips":2,"mm":0.4,"hour":2.4,"ten":0.4,"l":3,"minute":0.3,"lten":3,"s":600},
		{"rs":"counter_reset","fs":"ok","tips":null,"mm":null,"hour":null,"ten":null,"l":1,"minute":0.1,"lten":1,"s":600},
		{"rs":"out_of_order","fs":"out_of_order","tips":null,"mm":null,"hour":null,"ten":null,"l":null,"minute":null,"lten":null,"s":null},
		{"rs":"duplicate_timestamp","fs":"duplicate_timestamp","tips":null,"mm":null,"hour":null,"ten":null,"l":null,"minute":null,
		"lten":null,"s":null},
		{"rs":"invalid_interval","fs":"invalid_interval","tips":null,"mm":null,"hour":null,"ten":null,"l":null,"minute":null,"lten":null,
		"s":null}]`)

	h = newLSN50Harness(t, "UTC", true)
	h.legacy("2026-10-08T09:50:00.000Z", 10, "first_sample", "NULL", "NULL")
	h.count("2026-10-08T10:00:00Z", 11, 5)
	h.rows(`SELECT rain_delta_status AS rs, flow_delta_status AS fs, rain_mm_delta AS mm FROM device_data ORDER BY id DESC LIMIT 1`,
		`[{"rs":"ok","fs":"missing_previous_count","mm":0.2}]`)
}

func TestLSN50ModeRouting(t *testing.T) {
	const at = "2026-10-08T10:00:00Z"
	noData := func(id, object string) string {
		return `{"deviceInfo":{"devEui":"` + lsn50EUI + `","deviceProfileName":"Dragino node"},"time":"` + at +
			`","fPort":2,"object":` + object + lsn50ID(id) + `}`
	}
	h := newLSN50Harness(t, "UTC", true)
	mod1 := lsn50Payload(1, 1)
	mod1[6] = 0
	h.mustHear(lsn50Body(at, mod1, lsn50ID("other-mode")))
	h.mustHear(strings.Replace(lsn50Body(at, lsn50Payload(1, 1), lsn50ID("watermark")), `"fPort":2`, `"fPort":11`, 1))
	h.mustHear(strings.Replace(lsn50Body(at, lsn50Payload(1, 1), lsn50ID("kiwi")), "TestLSN50 profile", "KIWI", 1))
	// The frame's MOD1 wins over the configured MOD9: a row of the other modes
	// with their 15 dead letters, and no counters.
	h.rows(`SELECT lsn50_mode_code AS mode, rain_count_cumulative AS rain FROM device_data`, `[{"mode":1,"rain":null}]`)
	h.rows(lsn50Counts, `[{"d":1,"o":0,"q":15}]`)

	// No mode in the frame: the configured MOD9 stores a row without counters.
	h.mustHear(noData("configured", `{"BatV":3.1,"TempC1":"19.5"}`))
	h.rows(`SELECT bat_v, ext_temperature_c AS temp, rain_count_cumulative AS rain, rain_delta_status AS rs, flow_delta_status AS fs,
		rain_mm_today AS today, lsn50_mode_code AS mode FROM device_data WHERE lsn50_mode_code = 9`,
		`[{"bat_v":3.1,"temp":19.5,"rain":null,"rs":"missing_current","fs":"missing_current","today":null,"mode":9}]`)
	h.rows(lsn50Counts, `[{"d":2,"o":0,"q":29}]`)
	h.rows(lsn50ZoneRows, `[{"n":0}]`)

	// Configured MOD1: the same modeless frame is a row of the other modes.
	h.exec("UPDATE devices SET device_mode=1")
	h.mustHear(noData("unconfigured", `{"BatV":3.1}`))
	h.rows(`SELECT bat_v, lsn50_mode_code AS mode, rain_delta_status AS rs FROM device_data ORDER BY id DESC LIMIT 1`,
		`[{"bat_v":3.1,"mode":1,"rs":null}]`)
	h.rows(lsn50Counts, `[{"d":3,"o":0,"q":44}]`)
	// The frame's own mode wins over the configured one.
	h.mustHear(lsn50Body("2026-10-08T10:10:00Z", lsn50Payload(1, 1)[:7], lsn50ID("short")))
	h.rows(`SELECT bat_v, rain_count_cumulative AS rain, rain_delta_status AS rs FROM device_data ORDER BY id DESC LIMIT 1`,
		`[{"bat_v":3.3,"rain":null,"rs":"missing_current"}]`)

	t.Setenv("CHIRPSTACK_PROFILE_LSN50", "test-lsn50-profile-id")
	h.mustHear(strings.Replace(lsn50Body("2026-10-08T10:20:00Z", lsn50Payload(1, 1), lsn50ID("by-id")),
		`"deviceProfileName":"TestLSN50 profile"`, `"deviceProfileId":"test-lsn50-profile-id"`, 1))
	h.rows(lsn50Counts, `[{"d":5,"o":1,"q":72}]`)

	// Without a network identity nothing is suppressed.
	bare := lsn50Body("2026-10-08T10:30:00Z", lsn50Payload(2, 2), "")
	h.mustHear(bare)
	h.mustHear(bare)
	h.rows(`SELECT rain_delta_status AS rs FROM device_data ORDER BY id DESC LIMIT 2`, `[{"rs":"duplicate_timestamp"},{"rs":"ok"}]`)
}

func TestLSN50TimestampClamp(t *testing.T) {
	h := newLSN50Harness(t, "UTC", true)
	h.now = "2026-10-08T10:00:00.000Z"
	h.count("2026-10-08T12:00:00Z", 1, 1)
	h.rows(`SELECT recorded_at, lsn50_mode_observed_at AS observed FROM device_data`,
		`[{"recorded_at":"2026-10-08T10:00:00.000Z","observed":"2026-10-08T12:00:00.000Z"}]`)
}

func TestLSN50CounterDayBounds(t *testing.T) {
	before := jsdate.ConfiguredProcessZone()
	jsdate.SetProcessZone(time.FixedZone("test+2", 2*3600))
	t.Cleanup(func() { jsdate.SetProcessZone(before) })
	h := newLSN50Harness(t, "UTC", true)
	h.count("2026-10-08T21:30:00Z", 100, 10)
	h.count("2026-10-08T21:50:00Z", 101, 11)
	h.count("2026-10-08T22:10:00Z", 103, 14)
	h.rows(`SELECT rain_mm_today AS mm, flow_liters_today AS l FROM device_data ORDER BY id`,
		`[{"mm":0,"l":0},{"mm":0.2,"l":1},{"mm":0.4,"l":3}]`)
}

func TestLSN50FlowAndRainZoneRows(t *testing.T) {
	const at = "2026-10-08T10:00:00.000Z"
	t.Run("a flow-only insert writes no rain and labels the row", func(t *testing.T) {
		h := newLSN50Harness(t, "UTC", false)
		h.count("2026-10-08T09:50:00Z", 10, 100)
		h.count(at, 10, 112)
		h.rows(lsn50Day, `[{"rainfall":null,"received":null,"coverage":"unknown","flow":12,"source":"none"}]`)
	})
	t.Run("rain after a flow-only insert is the gauge projection and flow keeps adding", func(t *testing.T) {
		h := newLSN50Harness(t, "UTC", true)
		h.count("2026-10-08T09:50:00Z", 10, 100)
		h.aggregate("2026-10-08T09:55:00.000Z", "first_sample", 0, "ok", 12)
		h.count(at, 12, 103)
		h.rows(lsn50Day, `[{"rainfall":null,"received":0.4,"coverage":"partial","flow":15,"source":"local_gauge"}]`)
	})
	t.Run("rain re-projects a legacy row without rain", func(t *testing.T) {
		h := newLSN50Harness(t, "UTC", true)
		h.exec(`INSERT INTO zone_daily_environment(zone_id,date,rainfall_mm,flow_liters,rain_source,computed_at)
			VALUES(1,'2026-10-08',NULL,4,'none','2026-10-08T09:00:00.000Z')`)
		h.count("2026-10-08T09:50:00Z", 10, 0)
		h.count(at, 12, 0)
		h.rows(lsn50Day, `[{"rainfall":null,"received":0.4,"coverage":"partial","flow":4,"source":"local_gauge"}]`)
	})
	t.Run("a flow-only update keeps the rain projection", func(t *testing.T) {
		h := newLSN50Harness(t, "UTC", true)
		h.count("2026-10-08T09:50:00Z", 10, 0)
		h.count(at, 13, 0)
		h.count("2026-10-08T10:10:00Z", 2, 5)
		h.rows(lsn50Day, `[{"rainfall":null,"received":0.6,"coverage":"partial","flow":5,"source":"local_gauge"}]`)
	})
	t.Run("a valid zero rain delta is a dry reading received", func(t *testing.T) {
		h := newLSN50Harness(t, "UTC", true)
		h.count("2026-10-08T09:50:00Z", 10, 0)
		h.count(at, 10, 0)
		h.rows(lsn50Day, `[{"rainfall":null,"received":0,"coverage":"partial","flow":0,"source":"local_gauge"}]`)
	})
	t.Run("a flow-only write on a legacy LoRain day labels it", func(t *testing.T) {
		h := newLSN50Harness(t, "UTC", false)
		h.exec(`INSERT INTO devices(deveui,name,type_id,user_id,irrigation_zone_id,created_at,updated_at)
			VALUES ('A840410000000002','Gauge','AQUASCOPE_LORAIN',1,1,'2026-01-01','2026-01-01')`,
			`INSERT INTO device_data (deveui, recorded_at, rain_mm_delta, rain_delta_status)
			VALUES ('A840410000000002','2026-10-08T08:00:00.000Z',2.5,'ok')`,
			`INSERT INTO zone_daily_environment(zone_id,date,rainfall_mm,flow_liters,rain_source,computed_at)
			VALUES(1,'2026-10-08',2.5,0,'aquascope_lorain','2026-10-08T09:00:00.000Z')`)
		h.aggregate(at, "duplicate_timestamp", 0, "ok", 7)
		h.rows(lsn50Day, `[{"rainfall":null,"received":2.5,"coverage":"unknown","flow":7,"source":"aquascope_lorain"}]`)
	})
	t.Run("rain from a node that is no gauge preserves another legacy source", func(t *testing.T) {
		h := newLSN50Harness(t, "UTC", false)
		h.exec(`INSERT INTO zone_daily_environment(zone_id,date,rainfall_mm,flow_liters,rain_source,computed_at,sync_version)
			VALUES(1,'2026-10-08',3,2,'sensecap_s2120','2026-10-08T09:00:00.000Z',7)`)
		h.count("2026-10-08T09:50:00Z", 10, 0)
		h.count(at, 12, 4)
		h.rows(lsn50Legacy, `[{"rainfall":3,"received":null,"coverage":null,"source":"sensecap_s2120","policy":null,"reasons":null,
			"selected":null}]`)
		h.rows(`SELECT flow_liters AS flow, sync_version AS v FROM zone_daily_environment`, `[{"flow":6,"v":8}]`)
	})
	t.Run("a flow write keeps a legacy amount it cannot cover", func(t *testing.T) {
		h := newLSN50Harness(t, "UTC", true)
		h.exec(`INSERT INTO zone_daily_environment(zone_id,date,rainfall_mm,flow_liters,rain_source,computed_at)
			VALUES(1,'2026-10-08',5,1,'local_gauge','2026-10-08T09:00:00.000Z')`)
		h.count("2026-10-08T09:50:00Z", 10, 0)
		h.aggregate(at, "counter_reset", 0, "ok", 2)
		h.rows(lsn50Legacy, `[{"rainfall":5,"received":null,"coverage":null,"source":"local_gauge","policy":null,"reasons":null,
			"selected":null}]`)
		h.rows(`SELECT flow_liters AS flow, sync_version AS v FROM zone_daily_environment`, `[{"flow":3,"v":1}]`)
	})
	t.Run("each write that changes the row bumps sync_version once", func(t *testing.T) {
		h := newLSN50Harness(t, "UTC", false)
		const version = `SELECT sync_version AS v FROM zone_daily_environment WHERE zone_id=1 AND date='2026-10-08'`
		h.aggregate(at, "first_sample", 0, "ok", 1)
		h.aggregate(at, "first_sample", 0, "ok", 1)
		h.rows(version, `[{"v":1}]`)
		h.aggregate(at, "first_sample", 0, "ok", 0)
		h.rows(version, `[{"v":1}]`)
	})
}

func TestLSN50CapturedZoneAttribution(t *testing.T) {
	h := newLSN50Harness(t, "UTC", true)
	h.count("2026-10-08T09:50:00Z", 0, 0)
	frame := h.frame("2026-10-08T10:00:00Z", 5, 0)
	h.rows(`SELECT zone_id, json_extract(config_json,'$.zones') AS zones FROM rain_observations ORDER BY id DESC LIMIT 1`,
		`[{"zone_id":1,"zones":"[1]"}]`)
	h.exec("UPDATE devices SET irrigation_zone_id=2")
	h.project(frame)
	// The zero flow follows the current zone; the rain stays where it was heard.
	h.rows(`SELECT zone_id, rainfall_mm AS rainfall, rain_received_mm AS received, rain_coverage AS coverage, flow_liters AS flow
		FROM zone_daily_environment ORDER BY zone_id`, `[{"zone_id":1,"rainfall":null,"received":1,"coverage":"partial","flow":0},
		{"zone_id":2,"rainfall":null,"received":null,"coverage":"unknown","flow":0}]`)
}

func TestLSN50PreviousDayClose(t *testing.T) {
	const closed = `SELECT rainfall_mm AS rainfall, rain_received_mm AS received, rain_coverage AS coverage, flow_liters AS flow,
		sync_version AS v, instr(rain_quality_reasons,'ongoing') AS ongoing FROM zone_daily_environment
		WHERE zone_id=1 AND date='2026-10-08'`
	const next = `SELECT rain_source AS source FROM zone_daily_environment WHERE zone_id=1 AND date='2026-10-09'`
	t.Run("a reset closes the captured zone day without replaying rain", func(t *testing.T) {
		h := newLSN50Harness(t, "UTC", true)
		h.now = "2026-10-09T00:10:00.000Z"
		h.count("2026-10-08T23:50:00Z", 0, 0)
		h.count("2026-10-08T23:55:00Z", 5, 0)
		h.rows(closed, `[{"rainfall":null,"received":1,"coverage":"partial","flow":0,"v":0,"ongoing":0}]`)
		h.exec("UPDATE devices SET irrigation_zone_id=2")
		h.count("2026-10-09T00:10:00Z", 0, 0)
		h.rows(closed, `[{"rainfall":null,"received":1,"coverage":"partial","flow":0,"v":1,"ongoing":0}]`)
		h.rows(next, `[]`)
	})
	open := func(t *testing.T, timezone, previousEvening string) *lsn50Harness {
		h := newLSN50Harness(t, timezone, true)
		h.now = "2026-10-08T10:00:00.000Z"
		h.count(previousEvening, 10, 5)
		h.count("2026-10-08T09:50:00Z", 10, 5)
		h.count("2026-10-08T10:00:00Z", 12, 5)
		h.rows(`SELECT rain_coverage AS coverage, rain_received_mm AS received, sync_version AS v FROM zone_daily_environment
			WHERE zone_id=1 AND date='2026-10-08'`, `[{"coverage":"complete_so_far","received":0.4,"v":1}]`)
		return h
	}
	const complete = `[{"rainfall":0.4,"received":0.4,"coverage":"complete","flow":0,"v":2,"ongoing":0}]`
	t.Run("the next day closes the prior day once", func(t *testing.T) {
		h := open(t, "UTC", "2026-10-07T23:50:00Z")
		h.now = "2026-10-09T00:10:00.000Z"
		h.count("2026-10-09T00:10:00Z", 12, 5)
		h.rows(closed, complete)
		before := h.snapshot()
		h.aggregate("2026-10-09T00:10:00.000Z", "ok", 0, "ok", 0)
		if after := h.snapshot(); after != before {
			t.Errorf("a repeated reassessment changed the database:\n%s\n%s", before, after)
		}
	})
	t.Run("a reset-only successor creates no current day", func(t *testing.T) {
		h := open(t, "UTC", "2026-10-07T23:50:00Z")
		h.now = "2026-10-09T00:10:00.000Z"
		h.count("2026-10-09T00:10:00Z", 0, 0)
		h.rows(closed, `[{"rainfall":null,"received":0.4,"coverage":"partial","flow":0,"v":2,"ongoing":0}]`)
		h.rows(next, `[]`)
	})
	t.Run("zone midnight closes the farm date inside one UTC date", func(t *testing.T) {
		h := open(t, "Europe/Zurich", "2026-10-07T21:50:00Z")
		h.now = "2026-10-08T22:10:00.000Z"
		h.count("2026-10-08T22:10:00Z", 12, 5)
		h.rows(closed, complete)
		h.rows(next, `[{"source":"local_gauge"}]`)
	})
}

func TestLSN50AtomicSteps(t *testing.T) {
	const reject = `CREATE TEMP TRIGGER test_lsn50_reject BEFORE INSERT ON %s BEGIN SELECT RAISE(ABORT,'insert rejected'); END`
	const newest = `SELECT rain_delta_status AS rs, rain_mm_delta AS mm, flow_delta_status AS fs, flow_liters_delta AS l
		FROM device_data ORDER BY id DESC LIMIT 1`
	const counted = `[{"rs":"ok","mm":0.6,"fs":"ok","l":7}]`
	// failOnce hears a counting frame while inserts into table fail and checks
	// that nothing changed. The guard has the uplink, as Decode LSN50's has, so
	// it drops a redelivery at once and stores one after ten minutes.
	failOnce := func(h *lsn50Harness, table, step string) string {
		h.t.Helper()
		h.count("2026-10-08T09:50:00Z", 5, 5)
		h.exec(fmt.Sprintf(reject, table))
		body := lsn50Body("2026-10-08T10:00:00Z", lsn50Payload(8, 12), lsn50ID("retried"))
		before := h.state()
		if err := h.hear(body); err == nil || !strings.Contains(err.Error(), step) || !strings.Contains(err.Error(), "insert rejected") {
			h.t.Fatalf("injected: %v", err)
		}
		if after := h.state(); after != before {
			h.t.Errorf("a failed uplink changed the database:\n%s\n%s", before, after)
		}
		h.exec("DROP TRIGGER test_lsn50_reject")
		h.mustHear(body)
		if after := h.state(); after != before {
			h.t.Errorf("a redelivery inside the guard window changed the database:\n%s\n%s", before, after)
		}
		h.later()
		h.mustHear(body)
		h.rows(newest, counted)
		h.rows(lsn50Counts, `[{"d":2,"o":2,"q":28}]`)
		return body
	}
	t.Run("a failed snapshot rolls back the counter row", func(t *testing.T) {
		h := newLSN50Harness(t, "UTC", true)
		failOnce(h, "rain_observations", "rolled back")
		h.rows(lsn50Day, `[{"rainfall":null,"received":0.6,"coverage":"partial","flow":7,"source":"local_gauge"}]`)
	})
	for _, c := range []struct {
		name        string
		gauge       bool
		first, next string
	}{
		{"a failed zone day rolls back rain and flow", true,
			`[{"rainfall":null,"received":0.6,"coverage":"partial","flow":7,"source":"local_gauge"}]`,
			`[{"rainfall":null,"received":1,"coverage":"partial","flow":15,"source":"local_gauge"}]`},
		{"a failed zone day rolls back a flow-only frame", false,
			`[{"rainfall":null,"received":null,"coverage":"unknown","flow":7,"source":"none"}]`,
			`[{"rainfall":null,"received":null,"coverage":"unknown","flow":15,"source":"none"}]`},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newLSN50Harness(t, "UTC", c.gauge)
			body := failOnce(h, "zone_daily_environment", "zone aggregation")
			h.rows(lsn50Day, c.first)

			before := h.state()
			h.mustHear(body)
			h.restart()
			h.mustHear(body)
			h.together(body)
			h.togetherWrite(body)
			if after := h.state(); after != before {
				t.Errorf("a redelivery changed the database:\n%s\n%s", before, after)
			}

			// A frame that first arrives several times at once counts once.
			h.together(lsn50Body("2026-10-08T10:10:00Z", lsn50Payload(10, 20), lsn50ID("together")))
			h.rows(lsn50Counts, `[{"d":3,"o":3,"q":42}]`)
			h.rows(lsn50Day, c.next)
		})
	}
	for _, c := range []struct{ name, update string }{
		{"another device type", "UPDATE devices SET type_id='KIWI_SENSOR'"},
		{"a deleted device", "UPDATE devices SET deleted_at='2026-10-01T00:00:00.000Z'"},
	} {
		t.Run(c.name+" stores no counter row", func(t *testing.T) {
			h := newLSN50Harness(t, "UTC", true)
			h.exec(c.update)
			err := h.hear(lsn50Body("2026-10-08T10:00:00Z", lsn50Payload(5, 5), lsn50ID("unowned")))
			if err == nil || !strings.Contains(err.Error(), "snapshot was not captured") {
				t.Fatalf("unowned: %v", err)
			}
			h.rows(lsn50Counts, `[{"d":0,"o":0,"q":0}]`)
		})
	}
}

func TestLSN50ZoneProvenance(t *testing.T) {
	const eve, after = "2026-10-07T23:50:00Z", "2026-10-09T00:10:00Z"
	t.Run("legacy rows are not assigned to the current zone", func(t *testing.T) {
		h := newLSN50Harness(t, "UTC", true)
		h.legacy("2026-10-08T09:50:00.000Z", 10, "first_sample", "NULL", "NULL")
		h.legacy("2026-10-08T10:00:00.000Z", 15, "ok", "1", "600")
		lsn50Check(t, h.resolve(1, "2026-10-08"), "null null unknown", "zone_provenance_unknown", "!zone_reassigned")
		h.aggregate("2026-10-08T10:00:00.000Z", "ok", 1, "missing_current", -1)
		h.rows(lsn50ZoneRows, `[{"n":0}]`)
	})
	t.Run("an unknown frame keeps the proven share", func(t *testing.T) {
		h := newLSN50Harness(t, "UTC", true)
		h.count("2026-10-08T09:50:00Z", 10, 0)
		h.count("2026-10-08T10:00:00Z", 12, 0)
		h.legacy("2026-10-08T10:10:00.000Z", 15, "ok", "0.6", "600")
		lsn50Check(t, h.resolve(1, "2026-10-08"), "null 0.4 unknown", "zone_provenance_unknown", "!zone_reassigned")
	})
	t.Run("zero bounds across a zone move certify nothing", func(t *testing.T) {
		h := newLSN50Harness(t, "UTC", true)
		h.count(eve, 10, 0)
		h.exec("UPDATE devices SET irrigation_zone_id=2")
		h.count(after, 10, 0)
		lsn50Check(t, h.resolve(2, "2026-10-08"), "null null unknown", "zone_reassigned")
		if err := h.b.db.withImmediateTx(context.Background(), func(tx *farmConn) error {
			return recomputeRainZoneDay(context.Background(), tx, 2, "2026-10-08", "flow", 0, 1, h.instant(h.now).UnixMilli())
		}); err != nil {
			t.Fatal(err)
		}
		h.rows(`SELECT rainfall_mm AS rainfall, rain_received_mm AS received, rain_coverage AS coverage,
			instr(rain_quality_reasons,'zone_reassigned') > 0 AS moved FROM zone_daily_environment WHERE zone_id=2 AND date='2026-10-08'`,
			`[{"rainfall":null,"received":null,"coverage":"unknown","moved":1}]`)
	})
	t.Run("stationary zero bounds certify a dry day", func(t *testing.T) {
		h := newLSN50Harness(t, "UTC", true)
		h.count(eve, 10, 0)
		h.count(after, 10, 0)
		p := h.resolve(1, "2026-10-08")
		// The bounds prove a zero amount; no frame arrived inside the day, so
		// nothing is received.
		lsn50Check(t, p, "0 null complete")
		if len(p.reasons) != 0 {
			t.Errorf("reasons %v", p.reasons)
		}
	})
	t.Run("legacy zero bounds certify nothing", func(t *testing.T) {
		h := newLSN50Harness(t, "UTC", true)
		h.legacy("2026-10-07T23:50:00.000Z", 10, "ok", "0", "600")
		h.legacy("2026-10-09T00:10:00.000Z", 10, "ok", "0", "87600")
		lsn50Check(t, h.resolve(1, "2026-10-08"), "null null unknown", "zone_provenance_unknown")
	})
	t.Run("an enablement change is neither missing provenance nor a move", func(t *testing.T) {
		h := newLSN50Harness(t, "UTC", false)
		h.count(eve, 10, 0)
		h.exec("UPDATE devices SET rain_gauge_enabled=1")
		h.count(after, 10, 0)
		lsn50Check(t, h.resolve(1, "2026-10-08"), "null null unknown", "config_change", "!zone_provenance_unknown", "!zone_reassigned")
	})
	t.Run("disabled bounds certify no dry day", func(t *testing.T) {
		h := newLSN50Harness(t, "UTC", false)
		h.count(eve, 10, 0)
		h.count(after, 10, 0)
		h.exec("UPDATE devices SET rain_gauge_enabled=1")
		lsn50Check(t, h.resolve(1, "2026-10-08"), "null null unknown", "no_gauge", "!zone_provenance_unknown", "!zone_reassigned")
	})
}

func TestLSN50OngoingDay(t *testing.T) {
	const noon = "2026-10-08T12:00:00.000Z"
	day := func(h *lsn50Harness) {
		h.count("2026-10-08T00:00:00Z", 10, 0)
		h.count("2026-10-08T10:00:00Z", 15, 0)
	}
	t.Run("a legacy bound before the day", func(t *testing.T) {
		h := newLSN50Harness(t, "UTC", true)
		h.now = noon
		h.legacy("2026-10-07T23:50:00.000Z", 10, "first_sample", "NULL", "NULL")
		day(h)
		lsn50Check(t, h.resolve(1, "2026-10-08"), "null 1 unknown", "zone_provenance_unknown", "!zone_reassigned")
	})
	t.Run("a zone move seen from the bound", func(t *testing.T) {
		h := newLSN50Harness(t, "UTC", true)
		h.now = noon
		h.count("2026-10-07T23:50:00Z", 10, 0)
		h.exec("UPDATE devices SET irrigation_zone_id=2")
		day(h)
		p := h.resolve(2, "2026-10-08")
		if p.coverage == "complete_so_far" || p.amount != nil || p.received == nil || *p.received != 1 ||
			!slices.Contains(p.reasons, "zone_reassigned") || slices.Contains(p.reasons, "zone_provenance_unknown") {
			t.Errorf("projection %+v", p)
		}
	})
	t.Run("an enablement change seen from the bound", func(t *testing.T) {
		h := newLSN50Harness(t, "UTC", false)
		h.now = noon
		h.count("2026-10-07T23:50:00Z", 10, 0)
		h.exec("UPDATE devices SET rain_gauge_enabled=1")
		day(h)
		lsn50Check(t, h.resolve(1, "2026-10-08"), "null 1 unknown", "config_change", "!zone_provenance_unknown", "!zone_reassigned")
	})
}

// On a linked gateway each stored counter row is one append event, and the
// projected zone day is marked for the history correction. All of it is in the
// frame's transaction behind the handler's guard: a rolled back frame leaves
// neither, a redelivery inside ten minutes is dropped, a later one stores both,
// and a replay after a restart adds nothing.
func TestLSN50LinkedOutboxAndHistory(t *testing.T) {
	h := newLSN50Harness(t, "UTC", true)
	h.exec(`INSERT INTO sync_link_state(peer_node,linked,gateway_device_eui,updated_at)
		VALUES ('cloud',1,'0016C001F1000001','2026-01-01T00:00:00.000Z')`)
	const linked = `SELECT (SELECT COUNT(*) FROM device_data) AS d,
		(SELECT COUNT(*) FROM sync_outbox WHERE op='DEVICE_DATA_APPENDED') AS o`
	const marks = `SELECT row_key, change_kind AS kind, status FROM sync_history_dirty_keys WHERE table_name='zone_daily_environment'`
	// The first sample is only the counter baseline: a row, no zone day.
	h.count("2026-10-08T09:50:00Z", 10, 100)
	h.rows(linked, `[{"d":1,"o":1}]`)
	h.rows(marks, `[]`)
	h.count("2026-10-08T10:00:00Z", 12, 103)
	h.rows(linked, `[{"d":2,"o":2}]`)
	h.rows(marks, `[{"row_key":"ZONE_ENVIRONMENT|z-1|2026-10-08","kind":"upsert","status":"pending"}]`)
	// The history worker has sent the day.
	h.exec(`DELETE FROM sync_history_dirty_keys`)

	h.exec(`CREATE TEMP TRIGGER test_lsn50_reject BEFORE UPDATE ON zone_daily_environment BEGIN SELECT RAISE(ABORT,'day update rejected'); END`)
	body := lsn50Body("2026-10-08T10:10:00Z", lsn50Payload(14, 106), lsn50ID("linked-retry"))
	before := h.state()
	if err := h.hear(body); err == nil || !strings.Contains(err.Error(), "day update rejected") {
		t.Fatalf("injected: %v", err)
	}
	if after := h.state(); after != before {
		t.Errorf("a failed uplink changed the database:\n%s\n%s", before, after)
	}
	h.exec("DROP TRIGGER test_lsn50_reject")
	h.mustHear(body)
	if after := h.state(); after != before {
		t.Errorf("a redelivery inside the guard window changed the database:\n%s\n%s", before, after)
	}
	h.later()
	h.mustHear(body)
	h.rows(linked, `[{"d":3,"o":3}]`)
	h.rows(lsn50ZoneRows, `[{"n":1}]`)
	// The update of a day already sent marks it for the history correction again.
	h.rows(marks, `[{"row_key":"ZONE_ENVIRONMENT|z-1|2026-10-08","kind":"upsert","status":"pending"}]`)

	stored := h.state()
	h.restart()
	h.mustHear(body)
	if after := h.state(); after != stored {
		t.Errorf("a replay after a restart changed the database:\n%s\n%s", stored, after)
	}
}
