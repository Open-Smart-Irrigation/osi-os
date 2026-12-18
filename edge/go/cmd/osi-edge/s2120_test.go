package main

// The cases of scripts/test-s2120-rain-ingest.js and
// scripts/test-s2120-ingest-concurrency.js, on synthetic uplinks and a
// disposable copy of the seed database.

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"osi-edge/internal/ingest"
	"osi-edge/internal/jsdate"
	"osi-edge/internal/jsvalue"
)

const (
	s2120EUI    = "A840410000000001"
	s2120EUI2   = "A840410000000002"
	s2120Weathr = `{"messages":[[{"measurementId":4097,"measurementValue":23.4},{"measurementId":4098,"measurementValue":60},
		{"measurementId":4099,"measurementValue":0},{"measurementId":4101,"measurementValue":95000},
		{"measurementId":4103,"measurementValue":87}]]}`
)

type s2120Harness struct {
	t      *testing.T
	b      *backend
	ingest *s2120Ingest
	seq    int
}

// newS2120Harness seeds two stations: the first in zone 1, the second without a
// zone, so each zone has at most one gauge.
func newS2120Harness(t *testing.T, timezone string) *s2120Harness {
	t.Helper()
	db, err := openDB(copySeed(t, t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	b := &backend{db: db}
	daStatements(t, b,
		`INSERT INTO users(id,username,password_hash,created_at,user_uuid) VALUES (1,'owner','synthetic-unused','2026-01-01','u-owner')`,
		`INSERT INTO irrigation_zones(id,name,user_id,zone_uuid,timezone,scheduling_mode) VALUES
			(1,'Z One',1,'z-1','`+timezone+`','local'), (2,'Z Two',1,'z-2','UTC','local')`,
		`INSERT INTO devices(deveui,name,type_id,user_id,irrigation_zone_id,created_at,updated_at) VALUES
			('`+s2120EUI+`','Station 1','SENSECAP_S2120',1,1,'2026-01-01','2026-01-01'),
			('`+s2120EUI2+`','Station 2','SENSECAP_S2120',1,NULL,'2026-01-01','2026-01-01')`,
	)
	return &s2120Harness{t: t, b: b, ingest: &s2120Ingest{}}
}

// s2120At is minutes after 2026-10-08T10:00Z.
func s2120At(minutes float64) string {
	t0 := time.Date(2026, time.October, 8, 10, 0, 0, 0, time.UTC)
	return jsdate.ISOString(t0.Add(time.Duration(minutes * float64(time.Minute))))
}

func s2120V2(intensity, cumulative float64) string {
	return fmt.Sprintf(`{"messages":[[{"measurementId":4113,"measurementValue":%v},{"measurementId":4213,"measurementValue":%v}]]}`,
		intensity, cumulative)
}

func s2120Legacy(intensity float64) string {
	return fmt.Sprintf(`{"messages":[{"measurementId":4113,"measurementValue":%v}]}`, intensity)
}

// s2120Body is one uplink. An empty id leaves out deduplicationId; extra adds
// further members.
func s2120Body(eui, id, at, object, extra string) string {
	identity := ""
	if id != "" {
		identity = `"deduplicationId":"` + id + `",`
	}
	return `{"deviceInfo":{"devEui":"` + eui + `"},` + identity + `"time":"` + at + `","fPort":3,"object":` + object + extra + `}`
}

func (h *s2120Harness) deliver(body string) error {
	return h.ingest.handle(h.b, context.Background(), ingest.Uplink{Payload: []byte(body)})
}

func (h *s2120Harness) mustDeliver(body string) {
	h.t.Helper()
	if err := h.deliver(body); err != nil {
		h.t.Fatal(err)
	}
}

// send delivers a new observation and returns its body.
func (h *s2120Harness) send(eui, at, object, extra string) string {
	h.t.Helper()
	h.seq++
	body := s2120Body(eui, fmt.Sprintf("s2120-event-%d", h.seq), at, object, extra)
	h.mustDeliver(body)
	return body
}

func (h *s2120Harness) rows(query, want string) {
	h.t.Helper()
	daEqual(h.t, query, daRows(h.t, h.b, query), daJSON(h.t, want))
}

func (h *s2120Harness) text(query string) string {
	h.t.Helper()
	var out string
	if err := h.b.db.QueryRowContext(context.Background(), query).Scan(&out); err != nil {
		h.t.Fatalf("%s: %v", query, err)
	}
	return out
}

const (
	s2120Data = `SELECT rain_delta_status AS status, rain_mm_delta AS delta, rain_gauge_cumulative_mm AS cumulative
		FROM device_data WHERE deveui='` + s2120EUI + `' ORDER BY id`
	s2120Counts = `SELECT (SELECT COUNT(*) FROM rain_observations) AS o, (SELECT COUNT(*) FROM device_data) AS d,
		(SELECT COUNT(*) FROM zone_daily_environment) AS z, (SELECT COUNT(*) FROM ingest_quarantine) AS q`
	s2120Received = `SELECT zone_id, date, rain_received_mm AS mm FROM zone_daily_environment ORDER BY zone_id, date`
)

func TestS2120IdentityMatchesFlows(t *testing.T) {
	now := time.Date(2026, time.October, 8, 12, 0, 0, 0, time.UTC)
	for _, c := range []struct{ body, digest, receivedAt string }{
		// sha256 of "5:TAAL", of `3:{"a":[{"c":"x","d":0.254}],"b":null}` and of "undefined:{}".
		{`{"fPort":5,"data":"TAAL","object":{"a":1},"time":"2026-10-08 10:00:00"}`,
			"0e5a8e4e4acac864faeadbd8485d3f2e66daebf9027c87ed239f3358bb285701", "2026-10-08T10:00:00.000Z"},
		{`{"fPort":3,"data":"","object":{"b":null,"a":[{"d":0.254,"c":"x"}]},"time":"2023-12-31T23:59:59Z"}`,
			"bf1fa2110cb3e2c643310520f6315067d3e0e3fa7597e869318e8291e5b835b8", "2026-10-08T12:00:00.000Z"},
		{`{"time":"2026-10-08T13:00:01Z"}`,
			"e2300d8c31bffab3d4ebf836193f05c8bbd930216ef19afad0b42b245dfd8ff4", "2026-10-08T12:00:00.000Z"},
	} {
		event, err := jsvalue.Parse([]byte(c.body))
		if err != nil {
			t.Fatal(err)
		}
		id := rainIdentity(" a840410000000001 ", event, now)
		if id.eui != s2120EUI || id.digest != c.digest || id.receivedAt != c.receivedAt {
			t.Errorf("%s: identity %q %q %q", c.body, id.eui, id.digest, id.receivedAt)
		}
	}
}

func TestS2120CounterBaselineIncrementAndReset(t *testing.T) {
	h := newS2120Harness(t, "UTC")
	h.send(s2120EUI, s2120At(0), s2120V2(0.254, 1.778), "")
	second := h.send(s2120EUI, s2120At(10), s2120V2(0.254, 2.032), "")

	h.rows(`SELECT rain_delta_status AS status, rain_mm_delta AS delta, rain_gauge_cumulative_mm AS cumulative,
		rain_mm_per_hour AS rate, rain_mm_per_10min AS per10, rain_mm_today AS today, counter_interval_seconds AS seconds
		FROM device_data ORDER BY id`,
		`[{"status":"cumulative_baseline","delta":null,"cumulative":1.778,"rate":0.254,"per10":null,"today":0,"seconds":null},
		  {"status":"ok","delta":0.254,"cumulative":2.032,"rate":0.254,"per10":0.254,"today":0.254,"seconds":600}]`)
	h.rows(`SELECT status, frame_kind, amount_mm AS mm, interval_basis AS basis, measured_start, measured_end, quality_reasons AS reasons,
		zone_id, zone_uuid, timezone, instrument_type AS instrument, device_data_id IS NOT NULL AS linked FROM rain_observations ORDER BY id`,
		`[{"status":"not_additive","frame_kind":"counter","mm":null,"basis":"unknown","measured_start":null,"measured_end":null,
		   "reasons":"[\"cumulative_baseline\"]","zone_id":1,"zone_uuid":"z-1","timezone":"UTC","instrument":"SENSECAP_S2120","linked":1},
		  {"status":"accepted","frame_kind":"counter","mm":0.254,"basis":"protocol_verified","measured_start":"2026-10-08T10:00:00.000Z",
		   "measured_end":"2026-10-08T10:10:00.000Z","reasons":"[]","zone_id":1,"zone_uuid":"z-1","timezone":"UTC",
		   "instrument":"SENSECAP_S2120","linked":1}]`)
	if got, want := h.text(`SELECT config_json FROM rain_observations ORDER BY id DESC LIMIT 1`),
		`{"frame":{"fPort":3,"cumulativeMm":2.032,"intensityMmH":0.254},"counter":{"previousAt":"2026-10-08T10:00:00.000Z","previousMm":1.778,"differenceMm":null},"zones":[1]}`; got != want {
		t.Errorf("config_json = %s", got)
	}
	h.rows(`SELECT zone_id, date, rainfall_mm, rain_received_mm AS mm, rain_source, rain_coverage, rain_selected_deveui AS gauge,
		rain_policy_version AS policy, rain_quality_reasons AS reasons FROM zone_daily_environment`,
		`[{"zone_id":1,"date":"2026-10-08","rainfall_mm":null,"mm":0.254,"rain_source":"sensecap_s2120","rain_coverage":"partial",
		   "gauge":"A840410000000001","policy":1,"reasons":"[\"frame_gap\",\"cumulative_baseline\"]"}]`)

	h.send(s2120EUI, s2120At(20), s2120V2(0, 0.254), "")
	h.send(s2120EUI, s2120At(30), s2120V2(1.524, 0.508), "")
	h.rows(s2120Data, `[{"status":"cumulative_baseline","delta":null,"cumulative":1.778},{"status":"ok","delta":0.254,"cumulative":2.032},
		{"status":"counter_reset","delta":null,"cumulative":0.254},{"status":"ok","delta":0.254,"cumulative":0.508}]`)
	h.rows(s2120Received, `[{"zone_id":1,"date":"2026-10-08","mm":0.508}]`)
	// A redelivery changes nothing.
	h.mustDeliver(second)
	h.rows(s2120Counts, `[{"o":4,"d":4,"z":1,"q":0}]`)
}

func TestS2120CompleteDayIsCertified(t *testing.T) {
	h := newS2120Harness(t, "UTC")
	h.send(s2120EUI, "2026-10-07T23:00:00.000Z", s2120V2(0, 100), "")
	h.send(s2120EUI, "2026-10-08T00:00:00.000Z", s2120V2(0, 100), "")
	h.send(s2120EUI, "2026-10-08T04:00:00.000Z", s2120V2(0, 102), "")
	const day = `SELECT rainfall_mm, rain_received_mm AS mm, rain_coverage AS coverage, rain_quality_reasons AS reasons
		FROM zone_daily_environment WHERE zone_id=1 AND date='2026-10-08'`
	h.rows(day, `[{"rainfall_mm":null,"mm":2,"coverage":"partial","reasons":"[\"frame_gap\"]"}]`)
	before := h.text(`SELECT CAST(sync_version AS TEXT) FROM zone_daily_environment WHERE zone_id=1 AND date='2026-10-08'`)

	// The next frame closes the day.
	h.send(s2120EUI, "2026-10-09T00:00:00.000Z", s2120V2(0, 102), "")
	h.rows(day, `[{"rainfall_mm":2,"mm":2,"coverage":"complete","reasons":"[]"}]`)
	h.rows(`SELECT amount_mm, received_mm, coverage, reasons, accepted_count, observed_cutoff FROM rain_instrument_days
		WHERE deveui='`+s2120EUI+`' AND date='2026-10-08' AND timezone='UTC'`,
		`[{"amount_mm":2,"received_mm":2,"coverage":"complete","reasons":"[]","accepted_count":2,"observed_cutoff":"2026-10-08T04:00:00.000Z"}]`)
	if after := h.text(`SELECT CAST(sync_version AS TEXT) FROM zone_daily_environment WHERE zone_id=1 AND date='2026-10-08'`); after == before {
		t.Errorf("sync_version stayed %s when the day was certified", after)
	}
}

func TestS2120LegacyIntensity(t *testing.T) {
	h := newS2120Harness(t, "UTC")
	h.send(s2120EUI, s2120At(0), s2120Legacy(0), "")
	h.send(s2120EUI, s2120At(11), s2120Legacy(1.524), "")        // 660 s: inside the tolerance
	h.send(s2120EUI, s2120At(22+1.0/60), s2120Legacy(1.524), "") // 661 s
	h.send(s2120EUI, s2120At(27), s2120Legacy(1.524), "")        // five-minute cadence
	h.rows(`SELECT rain_delta_status AS status, rain_mm_delta AS delta, rain_mm_per_10min AS per10, rain_mm_per_hour AS rate,
		rain_gauge_cumulative_mm AS cumulative, counter_interval_seconds AS seconds FROM device_data ORDER BY id`,
		`[{"status":"first_sample","delta":null,"per10":null,"rate":0,"cumulative":null,"seconds":null},
		  {"status":"ok","delta":0.254,"per10":0.254,"rate":1.524,"cumulative":null,"seconds":660},
		  {"status":"intensity_only","delta":null,"per10":null,"rate":1.524,"cumulative":null,"seconds":661},
		  {"status":"intensity_only","delta":null,"per10":null,"rate":1.524,"cumulative":null,"seconds":299}]`)
	h.rows(`SELECT status, frame_kind, amount_mm AS mm, interval_basis AS basis, measured_start, quality_reasons AS reasons
		FROM rain_observations WHERE status='accepted'`,
		`[{"status":"accepted","frame_kind":"ordinary","mm":0.254,"basis":"reception_gap","measured_start":"2026-10-08T10:01:00.000Z",
		   "reasons":"[\"legacy_intensity_window\"]"}]`)

	// Intensity integrated before the first 4213 row is not counted again, and a
	// counter device never integrates intensity.
	h.send(s2120EUI2, s2120At(0), s2120Legacy(0), "")
	h.send(s2120EUI2, s2120At(10), s2120Legacy(1.524), "")
	h.send(s2120EUI2, s2120At(20), s2120V2(1.524, 30), "")
	h.send(s2120EUI2, s2120At(30), s2120Legacy(1.524), "")
	h.send(s2120EUI2, s2120At(40), s2120V2(1.524, 30.508), "")
	h.rows(`SELECT rain_delta_status AS status, rain_mm_delta AS delta, rain_mm_today AS today, counter_interval_seconds AS seconds
		FROM device_data WHERE deveui='`+s2120EUI2+`' ORDER BY id`,
		`[{"status":"first_sample","delta":null,"today":0,"seconds":null},{"status":"ok","delta":0.254,"today":0.254,"seconds":600},
		  {"status":"cumulative_baseline","delta":null,"today":0.254,"seconds":null},
		  {"status":"intensity_only","delta":null,"today":0.254,"seconds":null},
		  {"status":"ok","delta":0.508,"today":0.762,"seconds":1200}]`)
}

func TestS2120LateAndDuplicateFrames(t *testing.T) {
	h := newS2120Harness(t, "UTC")
	h.send(s2120EUI, s2120At(0), s2120V2(0, 100), "")
	h.send(s2120EUI, s2120At(20), s2120V2(6, 102), "")
	h.send(s2120EUI, s2120At(10), s2120V2(6, 101), "")
	h.rows(`SELECT status, frame_kind, amount_mm AS mm, quality_reasons AS reasons FROM rain_observations ORDER BY id DESC LIMIT 1`,
		`[{"status":"not_additive","frame_kind":"counter","mm":null,"reasons":"[\"late_counter_frame\",\"out_of_order\"]"}]`)
	if got, want := h.text(`SELECT json_extract(config_json,'$.counter') FROM rain_observations ORDER BY id DESC LIMIT 1`),
		`{"previousAt":"2026-10-08T10:00:00.000Z","previousMm":100,"differenceMm":1}`; got != want {
		t.Errorf("late counter = %s", got)
	}
	h.send(s2120EUI, s2120At(30), s2120V2(6, 102.254), "")
	h.send(s2120EUI, s2120At(30), s2120V2(9, 103), "")
	h.rows(s2120Data, `[{"status":"cumulative_baseline","delta":null,"cumulative":100},{"status":"ok","delta":2,"cumulative":102},
		{"status":"out_of_order","delta":null,"cumulative":101},{"status":"ok","delta":0.254,"cumulative":102.254},
		{"status":"duplicate_timestamp","delta":null,"cumulative":103}]`)
	h.rows(s2120Received, `[{"zone_id":1,"date":"2026-10-08","mm":2.254}]`)
}

func TestS2120DuplicateAndConflictingClaims(t *testing.T) {
	h := newS2120Harness(t, "UTC")
	daStatements(t, h.b, `INSERT INTO sync_link_state(peer_node,linked,gateway_device_eui,updated_at)
		VALUES ('cloud',1,'0016C001F1000001','2026-01-01T00:00:00.000Z')`)
	h.send(s2120EUI, s2120At(0), s2120V2(0, 100), `,"devAddr":"01000001","fCnt":41`)
	wet := h.send(s2120EUI, s2120At(10), s2120V2(6, 101), `,"devAddr":"01000001","fCnt":42`)
	h.mustDeliver(wet)
	// A confirmed-uplink retransmission carries a new deduplicationId.
	h.mustDeliver(s2120Body(s2120EUI, "s2120-retransmit", s2120At(10.1), s2120V2(6, 101), `,"devAddr":"01000001","fCnt":42`))
	h.rows(s2120Counts, `[{"o":2,"d":2,"z":1,"q":0}]`)
	h.rows(`SELECT COUNT(*) AS n FROM sync_outbox WHERE op='DEVICE_DATA_APPENDED'`, `[{"n":2}]`)

	// The same identity with another payload, and the same frame slot with
	// another payload: each quarantined once, nothing overwritten.
	sameID := s2120Body(s2120EUI, fmt.Sprintf("s2120-event-%d", h.seq), s2120At(10), s2120V2(6, 150), `,"devAddr":"01000001","fCnt":42`)
	sameSlot := s2120Body(s2120EUI, "s2120-other", s2120At(11), s2120V2(6, 160), `,"devAddr":"01000001","fCnt":41`)
	for range 3 {
		h.mustDeliver(sameID)
		h.mustDeliver(sameSlot)
	}
	h.rows(s2120Counts, `[{"o":2,"d":2,"z":1,"q":2}]`)
	h.rows(`SELECT DISTINCT deveui, channel, reason FROM ingest_quarantine`,
		`[{"deveui":"A840410000000001","channel":"rain_observation","reason":"identity_conflict"}]`)
	h.rows(`SELECT amount_mm AS mm FROM rain_observations ORDER BY id`, `[{"mm":null},{"mm":1}]`)
	h.rows(s2120Received, `[{"zone_id":1,"date":"2026-10-08","mm":1}]`)

	// Without a deduplicationId a reused frame counter keeps both episodes.
	for _, hour := range []float64{120, 240} {
		slot := `,"devAddr":"02000002","fCnt":1`
		h.mustDeliver(s2120Body(s2120EUI2, "", s2120At(hour), s2120V2(0, 100), slot))
		conflict := s2120Body(s2120EUI2, "", s2120At(hour+0.5), s2120V2(6, 150), slot)
		for range 3 {
			h.mustDeliver(conflict)
		}
	}
	h.rows(`SELECT (SELECT COUNT(*) FROM rain_observations WHERE deveui='`+s2120EUI2+`') AS o,
		(SELECT COUNT(*) FROM ingest_quarantine WHERE deveui='`+s2120EUI2+`') AS q`, `[{"o":2,"q":2}]`)
}

func TestS2120MissingIdentity(t *testing.T) {
	h := newS2120Harness(t, "UTC")
	h.send(s2120EUI, "2026-10-07T23:00:00.000Z", s2120V2(0, 100), "")
	h.send(s2120EUI, "2026-10-08T00:00:00.000Z", s2120V2(0, 100), "")
	h.send(s2120EUI, "2026-10-08T04:00:00.000Z", s2120V2(0, 102), "")
	h.mustDeliver(s2120Body(s2120EUI, "", "2026-10-08T12:00:00.000Z", s2120V2(0, 103), ""))
	h.rows(`SELECT o.status, o.event_id, d.rain_delta_status AS delta_status, d.rain_mm_delta AS delta, d.rain_gauge_cumulative_mm AS cumulative
		FROM rain_observations o JOIN device_data d ON d.id=o.device_data_id ORDER BY o.id DESC LIMIT 1`,
		`[{"status":"ambiguous_identity","event_id":null,"delta_status":"ambiguous_identity","delta":null,"cumulative":103}]`)
	h.send(s2120EUI, "2026-10-08T20:00:00.000Z", s2120V2(0, 104), "")
	h.send(s2120EUI, "2026-10-09T00:00:00.000Z", s2120V2(0, 104), "")
	// The identityless frame is not a counter predecessor, and it keeps the
	// day from being certified.
	h.rows(`SELECT rainfall_mm, rain_received_mm AS mm, rain_coverage AS coverage,
		instr(rain_quality_reasons,'"ambiguous_identity"')>0 AS flagged FROM zone_daily_environment WHERE date='2026-10-08'`,
		`[{"rainfall_mm":null,"mm":4,"coverage":"unknown","flagged":1}]`)
}

func TestS2120ZoneDaysAndSelection(t *testing.T) {
	t.Run("farm day is the zone timezone", func(t *testing.T) {
		h := newS2120Harness(t, "Europe/Zurich")
		h.send(s2120EUI, "2026-10-08T21:40:00.000Z", s2120V2(0, 100), "")
		h.send(s2120EUI, "2026-10-08T21:50:00.000Z", s2120V2(3, 100.5), "")
		h.send(s2120EUI, "2026-10-08T22:10:00.000Z", s2120V2(3, 101), "")
		h.rows(`SELECT rain_mm_today AS today FROM device_data ORDER BY id`, `[{"today":0},{"today":0.5},{"today":0.5}]`)
		h.rows(s2120Received, `[{"zone_id":1,"date":"2026-10-08","mm":0.5},{"zone_id":1,"date":"2026-10-09","mm":0.5}]`)
		h.rows(`SELECT DISTINCT timezone FROM rain_observations`, `[{"timezone":"Europe/Zurich"}]`)
	})

	t.Run("weather station zones and legacy days", func(t *testing.T) {
		h := newS2120Harness(t, "UTC")
		daStatements(t, h.b,
			`INSERT INTO weather_station_zones(deveui,zone_id,created_at) VALUES ('`+s2120EUI+`',2,'2026-01-01')`,
			`INSERT INTO zone_daily_environment(zone_id,date,rainfall_mm,flow_liters,rain_source,computed_at)
				VALUES (2,'2026-10-08',5,0,'aquascope_lorain','2026-10-08T09:00:00.000Z')`)
		const days = `SELECT zone_id, rainfall_mm, rain_received_mm AS mm, rain_source, rain_coverage AS coverage
			FROM zone_daily_environment ORDER BY zone_id`
		h.send(s2120EUI, s2120At(0), s2120V2(0, 100), "")
		h.send(s2120EUI, s2120At(10), s2120V2(0, 100), "")
		// A measured zero never takes over a legacy day of another source.
		h.rows(days, `[{"zone_id":1,"rainfall_mm":null,"mm":0,"rain_source":"sensecap_s2120","coverage":"partial"},
			{"zone_id":2,"rainfall_mm":5,"mm":null,"rain_source":"aquascope_lorain","coverage":null}]`)
		h.rows(`SELECT zone_id FROM rain_observations ORDER BY id DESC LIMIT 1`, `[{"zone_id":2}]`)
		h.send(s2120EUI, s2120At(20), s2120V2(1.524, 100.254), "")
		h.rows(days, `[{"zone_id":1,"rainfall_mm":null,"mm":0.254,"rain_source":"sensecap_s2120","coverage":"partial"},
			{"zone_id":2,"rainfall_mm":null,"mm":0.254,"rain_source":"sensecap_s2120","coverage":"partial"}]`)
	})

	t.Run("two gauges are never added", func(t *testing.T) {
		h := newS2120Harness(t, "UTC")
		daStatements(t, h.b, `UPDATE devices SET irrigation_zone_id=1 WHERE deveui='`+s2120EUI2+`'`)
		h.send(s2120EUI, s2120At(0), s2120V2(0, 100), "")
		h.send(s2120EUI, s2120At(10), s2120V2(6, 101), "")
		const day = `SELECT rainfall_mm, rain_received_mm AS mm, rain_source, rain_selected_deveui AS gauge,
			instr(rain_quality_reasons,'"gauge_ambiguous"')>0 AS ambiguous FROM zone_daily_environment WHERE zone_id=1`
		h.rows(day, `[{"rainfall_mm":null,"mm":null,"rain_source":"none","gauge":null,"ambiguous":1}]`)
		daStatements(t, h.b, `INSERT INTO zone_rain_source(zone_id,selected_deveui,updated_at) VALUES (1,'`+s2120EUI+`','2026-10-08T00:00:00.000Z')`)
		h.send(s2120EUI, s2120At(20), s2120V2(6, 101.5), "")
		h.rows(day, `[{"rainfall_mm":null,"mm":1.5,"rain_source":"sensecap_s2120","gauge":"A840410000000001","ambiguous":0}]`)
	})
}

// An S2120 observation triggers a projection even if the zone explicitly
// selects a different gauge. Silence from that gauge is still unknown.
func TestS2120OtherGaugeSelected(t *testing.T) {
	for _, kind := range []string{"AQUASCOPE_LORAIN", "DRAGINO_LSN50"} {
		t.Run(kind, func(t *testing.T) {
			h := newS2120Harness(t, "UTC")
			daStatements(t, h.b,
				`INSERT INTO devices(deveui,name,type_id,user_id,irrigation_zone_id,rain_gauge_enabled,created_at,updated_at)
					VALUES ('A840410000000003','Gauge','`+kind+`',1,1,1,'2026-01-01','2026-01-01')`,
				`INSERT INTO zone_rain_source(zone_id,selected_deveui,updated_at) VALUES (1,'A840410000000003','2026-10-08T00:00:00.000Z')`)
			h.send(s2120EUI, s2120At(0), s2120V2(0, 10), "")
			h.send(s2120EUI, s2120At(10), s2120V2(6, 11), "")
			h.rows(`SELECT rain_selected_deveui AS gauge,rainfall_mm,rain_received_mm,rain_coverage FROM zone_daily_environment WHERE zone_id=1`,
				`[{"gauge":"A840410000000003","rainfall_mm":null,"rain_received_mm":null,"rain_coverage":"unknown"}]`)
			h.rows(`SELECT rain_mm_delta AS mm FROM device_data ORDER BY id`, `[{"mm":null},{"mm":1}]`)
		})
	}
}

func TestS2120Isolation(t *testing.T) {
	h := newS2120Harness(t, "UTC")
	daStatements(t, h.b,
		`INSERT INTO devices(deveui,name,type_id,user_id,irrigation_zone_id,created_at,updated_at,deleted_at) VALUES
			('A840410000000003','Probe','DRAGINO_LSN50',1,1,'2026-01-01','2026-01-01',NULL),
			('A840410000000004','Gone','SENSECAP_S2120',1,NULL,'2026-01-01','2026-01-01','2026-01-02')`)
	for _, eui := range []string{"A840410000000003", "A840410000000004", "A840410000000009", ""} {
		h.send(eui, s2120At(0), s2120V2(0, 1), "")
	}
	h.mustDeliver(`{"object":{}}`)
	if err := h.deliver(`not json`); err == nil {
		t.Error("an unreadable payload reported no error")
	}
	h.rows(s2120Counts, `[{"o":0,"d":0,"z":0,"q":0}]`)

	// Each device has its own counter; a gauge without a zone gets a UTC
	// instrument day and no zone day.
	h.send(strings.ToLower(s2120EUI2), s2120At(0), s2120V2(0, 500), "")
	h.send(s2120EUI, s2120At(5), s2120V2(0, 10), "")
	h.send(s2120EUI2, s2120At(10), s2120V2(0, 501), "")
	h.rows(`SELECT deveui, rain_delta_status AS status, rain_mm_delta AS delta FROM device_data ORDER BY id`,
		`[{"deveui":"A840410000000002","status":"cumulative_baseline","delta":null},
		  {"deveui":"A840410000000001","status":"cumulative_baseline","delta":null},
		  {"deveui":"A840410000000002","status":"ok","delta":1}]`)
	h.rows(`SELECT COUNT(*) AS n FROM zone_daily_environment`, `[{"n":0}]`)
	h.rows(`SELECT received_mm, timezone FROM rain_instrument_days WHERE deveui='`+s2120EUI2+`'`, `[{"received_mm":1,"timezone":"UTC"}]`)

	// A weather-only frame stores its readings and carries no rain evidence.
	h.send(s2120EUI2, s2120At(11), s2120Weathr, "")
	h.rows(`SELECT ambient_temperature AS t, relative_humidity AS h, light_lux AS lux, barometric_pressure_hpa AS p, bat_pct AS bat,
		rain_delta_status AS status, rain_mm_today AS today FROM device_data ORDER BY id DESC LIMIT 1`,
		`[{"t":23.4,"h":60,"lux":0,"p":950,"bat":87,"status":"no_rain_sensor","today":null}]`)
	h.rows(`SELECT frame_kind, status FROM rain_observations ORDER BY id DESC LIMIT 1`, `[{"frame_kind":"status","status":"not_additive"}]`)
}

func TestS2120CachedBaselineWhoseRowsAreGone(t *testing.T) {
	h := newS2120Harness(t, "UTC")
	h.send(s2120EUI, s2120At(0), s2120V2(0, 60), "")
	h.send(s2120EUI, s2120At(10), s2120V2(0, 60.254), "")
	daStatements(t, h.b, `DELETE FROM device_data`)
	h.send(s2120EUI, s2120At(20), s2120V2(0, 3), "")
	h.send(s2120EUI, s2120At(30), s2120V2(0, 3.254), "")
	h.rows(s2120Data, `[{"status":"cumulative_baseline","delta":null,"cumulative":3},{"status":"ok","delta":0.254,"cumulative":3.254}]`)

	// A restart after the baseline row alone was deleted starts a new one.
	daStatements(t, h.b, `DELETE FROM device_data WHERE rain_delta_status='cumulative_baseline'`)
	h.ingest = &s2120Ingest{}
	h.send(s2120EUI, s2120At(40), s2120V2(0, 3.508), "")
	h.rows(`SELECT rain_delta_status AS status, rain_mm_delta AS delta FROM device_data ORDER BY id DESC LIMIT 1`,
		`[{"status":"cumulative_baseline","delta":null}]`)
}

func TestS2120RollbackAndRestart(t *testing.T) {
	for _, table := range []string{"device_data", "zone_daily_environment"} {
		t.Run(table, func(t *testing.T) {
			h := newS2120Harness(t, "UTC")
			daStatements(t, h.b, `INSERT INTO sync_link_state(peer_node,linked,gateway_device_eui,updated_at)
				VALUES ('cloud',1,'0016C001F1000001','2026-01-01T00:00:00.000Z')`)
			fail := `CREATE TEMP TRIGGER s2120_injected BEFORE INSERT ON ` + table + ` BEGIN SELECT RAISE(ABORT,'injected failure'); END`
			baseline := s2120Body(s2120EUI, "s2120-a", s2120At(0), s2120V2(0, 100), "")
			wet := s2120Body(s2120EUI, "s2120-b", s2120At(10), s2120V2(6, 101), "")

			// The first frame writes no zone day, so it fails on device_data only.
			daStatements(t, h.b, fail)
			if table == "device_data" {
				if err := h.deliver(baseline); err == nil || !strings.Contains(err.Error(), "injected failure") {
					t.Fatalf("first frame: %v", err)
				}
				h.rows(s2120Counts, `[{"o":0,"d":0,"z":0,"q":0}]`)
				h.rows(`SELECT COUNT(*) AS n FROM sync_outbox WHERE aggregate_type IN ('DEVICE_DATA','ZONE_ENVIRONMENT')`, `[{"n":0}]`)
				if _, cached := h.ingest.cached(s2120EUI); cached {
					t.Error("the rolled-back baseline is cached")
				}
				daStatements(t, h.b, `DROP TRIGGER s2120_injected`)
			}
			h.mustDeliver(baseline)
			if table == "device_data" {
				daStatements(t, h.b, fail)
			}
			if err := h.deliver(wet); err == nil || !strings.Contains(err.Error(), "injected failure") {
				t.Fatalf("second frame: %v", err)
			}
			h.rows(`SELECT (SELECT COUNT(*) FROM rain_observations) AS o, (SELECT COUNT(*) FROM device_data) AS d,
				(SELECT COUNT(*) FROM zone_daily_environment) AS z`, `[{"o":1,"d":1,"z":0}]`)
			daStatements(t, h.b, `DROP TRIGGER s2120_injected`)
			h.mustDeliver(wet)
			h.mustDeliver(wet)

			// Reopen the same database with a cold marker cache.
			path := h.b.db.path
			if err := h.b.db.Close(); err != nil {
				t.Fatal(err)
			}
			db, err := openDB(path)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { db.Close() })
			h.b = &backend{db: db}
			h.ingest = &s2120Ingest{}
			h.mustDeliver(wet)
			h.send(s2120EUI, s2120At(20), s2120V2(6, 101.5), "")
			h.rows(s2120Data, `[{"status":"cumulative_baseline","delta":null,"cumulative":100},{"status":"ok","delta":1,"cumulative":101},
				{"status":"ok","delta":0.5,"cumulative":101.5}]`)
			h.rows(s2120Received, `[{"zone_id":1,"date":"2026-10-08","mm":1.5}]`)
			view, _ := rainHistoryAt(t, h.b, s2120EUI, 1, []any{1}, s2120At(60))
			if len(view.Days) != 1 || view.Days[0].TotalMM == nil || *view.Days[0].TotalMM != 1.5 ||
				view.Days[0].Samples != 2 || view.Days[0].Quality != "partial" {
				t.Fatalf("history after reopen: %v", view.lines())
			}
		})
	}
}

// s2120Together delivers the bodies from concurrent callers.
func s2120Together(t *testing.T, h *s2120Harness, bodies ...string) {
	t.Helper()
	errs := make([]error, len(bodies))
	start := make(chan struct{})
	var wait sync.WaitGroup
	for i, body := range bodies {
		wait.Add(1)
		go func() {
			defer wait.Done()
			<-start
			errs[i] = h.deliver(body)
		}()
	}
	close(start)
	wait.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("delivery %d: %v", i, err)
		}
	}
}

func TestS2120ConcurrentObservationClaims(t *testing.T) {
	const accepted = `SELECT ROUND(COALESCE(SUM(amount_mm),0),3) AS mm FROM rain_observations WHERE status='accepted'`

	t.Run("distinct uplinks count every increment once", func(t *testing.T) {
		h := newS2120Harness(t, "UTC")
		h.send(s2120EUI, s2120At(0), s2120V2(0, 50), "")
		var batch []string
		for n := 2; n <= 21; n++ {
			batch = append(batch, s2120Body(s2120EUI, fmt.Sprintf("s2120-batch-%d", n), s2120At(float64(n-1)*10),
				s2120V2(0, 50+float64(n-1)*0.254), ""))
		}
		s2120Together(t, h, batch...)
		h.rows(accepted, `[{"mm":5.08}]`)
		h.rows(s2120Received, `[{"zone_id":1,"date":"2026-10-08","mm":5.08}]`)
		h.rows(s2120Counts, `[{"o":21,"d":21,"z":1,"q":0}]`)
	})

	t.Run("duplicates and conflicts claim one observation", func(t *testing.T) {
		h := newS2120Harness(t, "UTC")
		h.send(s2120EUI, s2120At(0), s2120V2(0, 100), "")
		wet := s2120Body(s2120EUI, "s2120-wet", s2120At(10), s2120V2(6, 101), "")
		s2120Together(t, h, wet, wet, wet, wet)
		h.rows(s2120Counts, `[{"o":2,"d":2,"z":1,"q":0}]`)
		other := s2120Body(s2120EUI, "s2120-wet", s2120At(10), s2120V2(6, 150), "")
		s2120Together(t, h, other, other, other, other)
		h.rows(s2120Counts, `[{"o":2,"d":2,"z":1,"q":1}]`)
		h.rows(accepted, `[{"mm":1}]`)
	})

	t.Run("two first frames make one baseline", func(t *testing.T) {
		h := newS2120Harness(t, "UTC")
		s2120Together(t, h,
			s2120Body(s2120EUI, "s2120-first", s2120At(0), s2120V2(0, 100), ""),
			s2120Body(s2120EUI, "s2120-second", s2120At(10), s2120V2(0, 101), ""))
		h.rows(`SELECT COUNT(*) AS n FROM device_data WHERE rain_delta_status='cumulative_baseline'`, `[{"n":1}]`)
	})
}

// On a linked gateway the S2120 zone day is marked for the history correction.
func TestS2120LinkedZoneDayHistory(t *testing.T) {
	h := newS2120Harness(t, "UTC")
	daStatements(t, h.b, `INSERT INTO sync_link_state(peer_node,linked,gateway_device_eui,updated_at)
		VALUES ('cloud',1,'0016C001F1000001','2026-01-01T00:00:00.000Z')`)
	h.send(s2120EUI, s2120At(0), s2120V2(0, 100), "")
	h.send(s2120EUI, s2120At(10), s2120V2(3, 100.5), "")
	h.rows(`SELECT zone_id, date FROM zone_daily_environment`, `[{"zone_id":1,"date":"2026-10-08"}]`)
	h.rows(`SELECT row_key FROM sync_history_dirty_keys WHERE table_name='zone_daily_environment'`,
		`[{"row_key":"ZONE_ENVIRONMENT|z-1|2026-10-08"}]`)
}
