package main

// The cases of scripts/test-lorain-{ingest,ingest-concurrency,rain-contract,
// dry-zone-row}.js on the rain-replay fixtures and a disposable copy of the
// seed database. No build is pinned on a gateway, so every persisted
// observation is received only; the fixtures' promoted column is hypothetical
// and is checked against the chain alone, or with a pinned build set here.

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"math"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/eclipse/paho.mqtt.golang/packets"

	"osi-edge/internal/ingest"
	"osi-edge/internal/jsdate"
	"osi-edge/internal/jsvalue"
)

const (
	loRainEUI        = "A840410000000001"
	loRainFixtureDir = "../../../../scripts/fixtures/lorain-rain"
)

type loRainFixtureFrame struct {
	DeduplicationID string         `json:"deduplicationId"`
	DevAddr         string         `json:"devAddr"`
	FCnt            int            `json:"fCnt"`
	Time            string         `json:"time"`
	FPort           int            `json:"fPort"`
	BytesHex        string         `json:"bytesHex"`
	Object          map[string]any `json:"object"`
}

type loRainExpected struct {
	FrameIndex int      `json:"frameIndex"`
	Counted    bool     `json:"counted"`
	Tips       any      `json:"tips"`
	AmountMM   *float64 `json:"amount_mm"`
	FrameKind  string   `json:"frame_kind"`
	Promoted   string   `json:"interval_basis_promoted"`
	Reason     string   `json:"reason"`
}

// repeat reports a frame that stores no observation.
func (e loRainExpected) repeat() bool {
	return e.Reason == "duplicate" || e.Reason == "identity_conflict"
}

type loRainFixture struct {
	ID     string               `json:"id"`
	Frames []loRainFixtureFrame `json:"frames"`
	Expect struct {
		Observations []loRainExpected `json:"observations"`
	} `json:"expect"`
}

func loRainFixtures(t *testing.T) map[string]loRainFixture {
	t.Helper()
	paths, err := filepath.Glob(filepath.Join(loRainFixtureDir, "*.json"))
	if err != nil {
		t.Fatal(err)
	}
	out := make(map[string]loRainFixture, len(paths))
	for _, path := range paths {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var fixture loRainFixture
		if err := json.Unmarshal(data, &fixture); err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		out[fixture.ID] = fixture
	}
	if len(paths) != 17 || len(out) != 17 {
		t.Fatalf("%d fixture files with %d ids, want 17", len(paths), len(out))
	}
	return out
}

func loRainMarshal(t *testing.T, value any) string {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// loRainDecode mirrors aquascope_lorain_decoder.js for the fixtures' blocks.
func loRainDecode(t *testing.T, raw []byte) map[string]any {
	t.Helper()
	out := map[string]any{}
	word := func(i int) int { return int(raw[i])<<8 | int(raw[i+1]) }
	for i := 0; i < len(raw); {
		switch raw[i] {
		case 0x03:
			out["hw_version"], out["capabilities"] = int(raw[i+1]), word(i+2)
			i += 4
		case 0x04:
			key, known := map[byte]string{2: "conf_heartbeat", 3: "conf_heavyrain", 4: "conf_interval",
				5: "conf_temperature_calibration"}[raw[i+1]]
			if !known {
				t.Fatalf("config index %d", raw[i+1])
			}
			out[key] = word(i + 2)
			i += 4
		case 0x06:
			value := word(i + 2)
			switch raw[i+1] {
			case 0x81:
				out["rainlevel"], out["rain_tips_delta"], out["rain_mm_delta"] = value, value, float64(value)*0.5
			case 0x01:
				temperature := float64(int16(value)) / 10
				out["ambient_temperature"], out["temperature_C"] = temperature, temperature
			case 0x03:
				out["uptime_days"] = value
			default:
				t.Fatalf("sensor %d", raw[i+1])
			}
			i += 4
		case 0x0a:
			out["fw_version"] = word(i+1)<<16 | word(i+3)
			i += 5
		case 0x0b:
			out["alarm_status"], out["alarm_type"], out["alarm_value"] = int(raw[i+1]), int(raw[i+2]), word(i+3)
			i += 5
		case 0x12:
			out["bat_v"], out["bat_mAh"] = float64(raw[i+1])/10, word(i+2)
			i += 4
		default:
			t.Fatalf("block 0x%02x", raw[i])
		}
	}
	return out
}

func (f loRainFixtureFrame) bytes(t *testing.T) []byte {
	t.Helper()
	raw, err := hex.DecodeString(f.BytesHex)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func (f loRainFixtureFrame) object(t *testing.T) map[string]any {
	t.Helper()
	if f.Object != nil {
		return f.Object
	}
	return loRainDecode(t, f.bytes(t))
}

// message is the frame as ChirpStack delivers it.
func (f loRainFixtureFrame) message(t *testing.T, eui string) map[string]any {
	t.Helper()
	out := map[string]any{
		"deviceInfo": map[string]any{"devEui": strings.ToLower(eui), "deviceProfileName": "Aqua-Scope LoRain",
			"applicationId": "app-sensors"},
		"devAddr": f.DevAddr, "fCnt": f.FCnt, "time": f.Time, "fPort": f.FPort, "object": f.object(t),
	}
	if f.DeduplicationID != "" {
		out["deduplicationId"] = f.DeduplicationID
	}
	if f.BytesHex != "" {
		out["data"] = base64.StdEncoding.EncodeToString(f.bytes(t))
	}
	return out
}

// loRainWire is one FPort-2 frame; n is the last two digits of its event id.
func loRainWire(n int, devAddr string, fCnt int, at, bytesHex string) loRainFixtureFrame {
	return loRainFixtureFrame{DeduplicationID: fmt.Sprintf("00000000-0000-4000-8000-%012d", n), DevAddr: devAddr,
		FCnt: fCnt, Time: at, FPort: 2, BytesHex: bytesHex}
}

// loRainHarness reuses the S2120 harness for its query helpers and for the
// mixed-gauge case.
type loRainHarness struct {
	*s2120Harness
	lorain *loRainIngest
}

// newLoRainHarness seeds one LoRain gauge in zone 1.
func newLoRainHarness(t *testing.T, timezone string) *loRainHarness {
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
			('`+loRainEUI+`','Gauge','AQUASCOPE_LORAIN',1,1,'2026-01-01','2026-01-01')`,
	)
	return &loRainHarness{s2120Harness: &s2120Harness{t: t, b: b, ingest: &s2120Ingest{}}, lorain: &loRainIngest{}}
}

func (h *loRainHarness) hear(body string) error {
	return h.lorain.handle(h.b, context.Background(), ingest.Uplink{Payload: []byte(body)})
}

func (h *loRainHarness) mustHear(body string) {
	h.t.Helper()
	if err := h.hear(body); err != nil {
		h.t.Fatal(err)
	}
}

func (h *loRainHarness) frames(frames ...loRainFixtureFrame) {
	h.t.Helper()
	for _, frame := range frames {
		h.mustHear(loRainMarshal(h.t, frame.message(h.t, loRainEUI)))
	}
}

func (h *loRainHarness) link() {
	h.t.Helper()
	daStatements(h.t, h.b, `INSERT INTO sync_link_state(peer_node,linked,gateway_device_eui,updated_at)
		VALUES ('cloud',1,'0016C001F1000001','2026-01-01T00:00:00.000Z')`)
}

const (
	loRainCounts = `SELECT (SELECT COUNT(*) FROM rain_observations) AS o, (SELECT COUNT(*) FROM device_data) AS d,
		(SELECT COUNT(*) FROM zone_daily_environment) AS z, (SELECT COUNT(*) FROM ingest_quarantine) AS q`
	loRainDays      = `SELECT date, rain_received_mm AS mm FROM zone_daily_environment WHERE zone_id=1 ORDER BY date`
	loRainAmounts   = `SELECT status, amount_mm AS mm FROM rain_observations ORDER BY id`
	loRainDeltas    = `SELECT rain_mm_delta AS mm, rain_delta_status AS status FROM device_data ORDER BY id`
	loRainDurable   = `SELECT (SELECT COUNT(*) FROM rain_observations)||'/'||(SELECT COUNT(*) FROM device_data)||'/'||(SELECT COUNT(*) FROM ingest_quarantine)`
	loRainFirst     = "build_unpinned session_reset received_only"
	loRainNext      = "build_unpinned received_only"
	loRainOverlap   = "build_unpinned overlap_unqualified received_only"
	loRainMissed    = "build_unpinned frame_gap received_only"
	loRainAlarm     = "alarm_event " + loRainNext
	loRainBadFirst  = "invalid_tips " + loRainFirst
	loRainBadNext   = "invalid_tips " + loRainNext
	loRainKnown     = "build_unpinned"
	loRainReconfig  = "build_unpinned config_change"
	loRainTwoBlocks = "build_unpinned multi_block received_only"
)

// The quality reasons the shipped writer stores, per fixture and stored frame
// in arrival order.
var loRainShippedReasons = map[string][]string{
	"wet-ordinary":         {loRainFirst, loRainNext},
	"zero-ordinary":        {loRainFirst, loRainNext, loRainNext},
	"dry-heartbeat":        {loRainFirst, loRainNext},
	"missed-frame":         {loRainFirst, loRainMissed},
	"duplicate":            {loRainFirst, loRainNext},
	"delayed-distinct":     {loRainFirst, loRainNext, loRainNext},
	"rejoin-fcnt-reuse":    {loRainFirst, loRainNext, loRainFirst, loRainNext},
	"alarm-only":           {loRainFirst, loRainAlarm},
	"alarm-then-ordinary":  {loRainFirst, loRainAlarm, loRainNext, loRainNext},
	"button-then-ordinary": {loRainFirst, loRainOverlap, loRainOverlap},
	"config-change-midday": {"build_unpinned session_reset", loRainKnown, loRainReconfig, loRainReconfig, loRainKnown},
	"invalid-tips":         {loRainBadFirst, loRainBadNext, loRainBadNext, loRainBadNext},
	"dry-heartbeat-chain":  {loRainFirst, loRainNext, loRainNext},
	"heartbeat-fcnt-gap":   {loRainFirst, loRainMissed},
	"fport10-unpinned":     {loRainFirst, loRainKnown, loRainKnown, loRainKnown},
	"multi-block":          {loRainFirst, loRainTwoBlocks},
	"button-same-slot":     {loRainFirst, loRainOverlap, loRainOverlap, loRainOverlap},
}

func TestLoRainFixtureReplay(t *testing.T) {
	fixtures := loRainFixtures(t)
	if len(loRainShippedReasons) != len(fixtures) {
		t.Fatalf("%d reason rows for %d fixtures", len(loRainShippedReasons), len(fixtures))
	}
	for id, reasons := range loRainShippedReasons {
		t.Run(id, func(t *testing.T) {
			fixture, ok := fixtures[id]
			if !ok {
				t.Fatal("no such fixture")
			}
			h := newLoRainHarness(t, "UTC")
			h.frames(fixture.Frames...)

			want := []map[string]any{}
			total, conflicts := 0.0, 0
			for _, exp := range fixture.Expect.Observations {
				if exp.Reason == "identity_conflict" {
					conflicts++
				}
				if exp.repeat() {
					continue
				}
				if len(want) == len(reasons) {
					t.Fatalf("more stored frames than the %d reason rows", len(reasons))
				}
				frame := fixture.Frames[exp.FrameIndex]
				status := "accepted"
				switch {
				case exp.Counted:
					total += *exp.AmountMM
				case exp.FrameKind == "alarm":
					status = "not_additive"
				case exp.Reason == "invalid_tips":
					status = "rejected_invalid"
				default:
					status = "overlap_unqualified"
				}
				var tips any
				if n, ok := exp.Tips.(float64); ok && n >= 0 && n == math.Trunc(n) {
					tips = n
				}
				var tipsDelta, amount any
				if exp.Counted {
					tipsDelta, amount = tips, *exp.AmountMM
				}
				want = append(want, map[string]any{
					"event_id": frame.DeduplicationID, "status": status, "frame_kind": exp.FrameKind, "tips": tips,
					"amount_mm": amount, "interval_basis": "unknown", "measured_start": nil, "measured_end": nil,
					"quality_reasons": loRainMarshal(t, strings.Fields(reasons[len(want)])), "received_at": frame.Time,
					"zone_id": 1, "recorded_at": frame.Time, "rain_tips_delta": tipsDelta, "rain_mm_delta": amount,
					"rain_mm_per_hour": nil, "rain_mm_per_10min": nil, "counter_interval_seconds": nil,
					"rain_delta_status": map[string]string{"accepted": "ok", "not_additive": "no_rain_sensor",
						"rejected_invalid": "invalid_rain_delta", "overlap_unqualified": "overlap_unqualified"}[status],
				})
			}
			if len(want) != len(reasons) {
				t.Fatalf("%d stored frames for %d reason rows", len(want), len(reasons))
			}
			h.rows(`SELECT o.event_id, o.status, o.frame_kind, o.tips, o.amount_mm, o.interval_basis, o.measured_start, o.measured_end,
				o.quality_reasons, o.received_at, o.zone_id, d.recorded_at, d.rain_tips_delta, d.rain_mm_delta, d.rain_mm_per_hour,
				d.rain_mm_per_10min, d.counter_interval_seconds, d.rain_delta_status
				FROM rain_observations o JOIN device_data d ON d.id=o.device_data_id ORDER BY o.id`, loRainMarshal(t, want))
			h.rows(`SELECT (SELECT COUNT(*) FROM rain_observations) AS o, (SELECT COUNT(*) FROM device_data) AS d,
				(SELECT COUNT(*) FROM ingest_quarantine) AS q`,
				loRainMarshal(t, []map[string]any{{"o": len(want), "d": len(want), "q": conflicts}}))

			// No certified amount: what was received, coverage unknown.
			days := []map[string]any{}
			if id != "invalid-tips" {
				days = append(days, map[string]any{"date": "2026-10-08", "rainfall_mm": nil, "mm": total,
					"rain_source": "aquascope_lorain", "rain_coverage": "unknown", "gauge": loRainEUI})
			}
			h.rows(`SELECT date, rainfall_mm, rain_received_mm AS mm, rain_source, rain_coverage, rain_selected_deveui AS gauge
				FROM zone_daily_environment WHERE zone_id=1`, loRainMarshal(t, days))

			durable := h.text(loRainDurable)
			h.frames(fixture.Frames...)
			if got := h.text(loRainDurable); got != durable {
				t.Errorf("a second delivery changed %s to %s", durable, got)
			}
		})
	}
}

// loRainChainFrame is the frame as the chain reads it.
func loRainChainFrame(t *testing.T, f loRainFixtureFrame) loRainFrame {
	t.Helper()
	object, err := jsvalue.Parse([]byte(loRainMarshal(t, f.object(t))))
	if err != nil {
		t.Fatal(err)
	}
	at, ok := rainInstant(jsvalue.Str(f.Time))
	if !ok {
		t.Fatalf("time %q", f.Time)
	}
	data := jsvalue.Nil()
	if f.BytesHex != "" {
		data = jsvalue.Str(base64.StdEncoding.EncodeToString(f.bytes(t)))
	}
	return loRainFrame{devAddr: f.DevAddr, fCnt: jsvalue.Num(float64(f.FCnt)), fPort: jsvalue.Num(float64(f.FPort)),
		atMs: at, facts: loRainFrameFacts(object, loRainPayloadBlocks(data))}
}

func TestLoRainPromotedClassification(t *testing.T) {
	config, err := jsvalue.Parse([]byte(`{"confInterval":900,"confHeartbeatWakes":16,"fPort":2,"buildDate":"241015"}`))
	if err != nil {
		t.Fatal(err)
	}
	pinned := []loRainPinnedBuild{{fPort: 2, buildDate: "241015"}}
	for id, fixture := range loRainFixtures(t) {
		t.Run(id, func(t *testing.T) {
			var frames []loRainFrame
			var want []loRainExpected
			for _, exp := range fixture.Expect.Observations {
				if !exp.repeat() {
					frames = append(frames, loRainChainFrame(t, fixture.Frames[exp.FrameIndex]))
					want = append(want, exp)
				}
			}
			for i, got := range assessLoRainChain(frames, config, pinned, true) {
				exp := want[i]
				reason := ""
				if len(got.reasons) > 0 {
					reason = got.reasons[0]
				}
				counted := got.amount.Kind == jsvalue.Number
				if got.basis != exp.Promoted || reason != exp.Reason || counted != exp.Counted || got.kind != exp.FrameKind {
					t.Errorf("frame %d: basis %s reason %q counted %v kind %s", exp.FrameIndex, got.basis, reason, counted, got.kind)
				}
				if (got.basis == "protocol_verified") != (got.measuredStart.Kind == jsvalue.String) {
					t.Errorf("frame %d: bounds do not follow the basis %s", exp.FrameIndex, got.basis)
				}
			}
		})
	}
}

func TestLoRainPayloadBlocks(t *testing.T) {
	text := func(bytesHex string) string {
		return base64.StdEncoding.EncodeToString(loRainFixtureFrame{BytesHex: bytesHex}.bytes(t))
	}
	for _, c := range []struct{ name, data, want string }{
		{"two blocks", text("06030005060100b8068100031221000a06030005060100b8068100011221000a"), `[3,1]`},
		{"no rain block", text("0b0103005a"), `[]`},
		{"unknown layout", text("7f000000"), `null`},
		{"truncated", text("068100"), `null`},
		{"absent", "", `null`},
	} {
		t.Run(c.name, func(t *testing.T) {
			daEqual(t, c.name, jsvalue.Arr(loRainPayloadBlocks(jsvalue.Str(c.data))), daJSON(t, "["+c.want+"]"))
		})
	}
}

// Build date 241015, hardware, configuration reply 900 s / 16 wakes, no rain.
const loRainJoinHex = "0a0003ad7703050001040403840402001006030000060100b8068100001221000a"

const loRainOneTipHex = "06030000060100b8068100011221000a"

func TestLoRainVerifiedInterval(t *testing.T) {
	join := loRainWire(81, "01000009", 0, "2026-10-08T09:45:00.000Z", loRainJoinHex)
	const observation = `SELECT interval_basis, measured_start, measured_end, amount_mm FROM rain_observations WHERE f_cnt=%d`
	const data = `SELECT d.rain_mm_delta, d.rain_mm_per_hour, d.rain_mm_per_10min, d.counter_interval_seconds, d.rain_delta_status
		FROM device_data d JOIN rain_observations o ON o.device_data_id=d.id WHERE o.f_cnt=%d`
	const verified = `[{"interval_basis":"protocol_verified","measured_start":"%s","measured_end":"%s","amount_mm":0.5}]`
	const rate = `[{"rain_mm_delta":0.5,"rain_mm_per_hour":2,"rain_mm_per_10min":null,"counter_interval_seconds":900,"rain_delta_status":"ok"}]`
	const noRate = `[{"rain_mm_delta":0.5,"rain_mm_per_hour":null,"rain_mm_per_10min":null,"counter_interval_seconds":null,"rain_delta_status":"ok"}]`
	const unverified = `[{"interval_basis":"unknown","measured_start":null,"measured_end":null,"amount_mm":0.5}]`
	pinned := []loRainPinnedBuild{{fPort: 2, buildDate: "241015"}}

	t.Run("a pinned 900 s window gives the rate", func(t *testing.T) {
		h := newLoRainHarness(t, "UTC")
		h.lorain.pinned = pinned
		h.frames(join, loRainWire(82, "01000009", 1, "2026-10-08T10:00:01.000Z", loRainOneTipHex))
		h.rows(fmt.Sprintf(observation, 1), fmt.Sprintf(verified, "2026-10-08T09:45:01.000Z", "2026-10-08T10:00:01.000Z"))
		h.rows(fmt.Sprintf(data, 1), rate)
	})

	t.Run("an unpinned build keeps the amount over a 90 minute gap", func(t *testing.T) {
		h := newLoRainHarness(t, "UTC")
		h.frames(join, loRainWire(83, "01000009", 1, "2026-10-08T11:15:00.000Z", loRainOneTipHex))
		h.rows(fmt.Sprintf(observation, 1), unverified)
		h.rows(fmt.Sprintf(data, 1), noRate)
	})

	t.Run("a late frame closes the gap and reassesses the stored row", func(t *testing.T) {
		h := newLoRainHarness(t, "UTC")
		h.link()
		h.lorain.pinned = pinned
		h.frames(join, loRainWire(84, "01000009", 2, "2026-10-08T10:15:01.000Z", loRainOneTipHex))
		h.rows(fmt.Sprintf(observation, 2), unverified)
		h.rows(fmt.Sprintf(data, 2), noRate)
		daStatements(t, h.b, "DELETE FROM sync_history_dirty_keys")
		h.frames(loRainWire(85, "01000009", 1, "2026-10-08T10:00:01.000Z", loRainOneTipHex))
		h.rows(fmt.Sprintf(observation, 2), fmt.Sprintf(verified, "2026-10-08T10:00:01.000Z", "2026-10-08T10:15:01.000Z"))
		h.rows(fmt.Sprintf(data, 2), rate)
		// The reassessment's UPDATE of the stored f_cnt 2 device_data row is a
		// history correction (lorain.go reassess, trg_sync_device_data_dirty_au).
		h.rows(`SELECT change_kind FROM sync_history_dirty_keys WHERE table_name='device_data'
			AND source_row_id=(SELECT device_data_id FROM rain_observations WHERE f_cnt=2)`, `[{"change_kind":"correction"}]`)
	})
}

func TestLoRainDuplicateAndConflict(t *testing.T) {
	h := newLoRainHarness(t, "UTC")
	h.link()
	frame := loRainFixtures(t)["wet-ordinary"].Frames[1]
	h.frames(frame, frame)
	// A confirmed-uplink retransmission carries a new deduplicationId.
	again := frame
	again.DeduplicationID, again.Time = "00000000-0000-4000-8000-000000000099", "2026-10-08T10:15:05.000Z"
	h.frames(again)
	h.rows(loRainCounts, `[{"o":1,"d":1,"z":1,"q":0}]`)
	h.rows(`SELECT COUNT(*) AS n FROM sync_outbox WHERE op='DEVICE_DATA_APPENDED'`, `[{"n":1}]`)
	digest := h.text(`SELECT payload_digest FROM rain_observations`)

	other := frame
	other.BytesHex = "06030005060100b8068100041221000a"
	h.frames(other, other, other)
	h.rows(loRainCounts, `[{"o":1,"d":1,"z":1,"q":1}]`)
	h.rows(loRainAmounts, `[{"status":"accepted","mm":0.5}]`)
	h.rows(`SELECT deveui, channel, reason FROM ingest_quarantine`,
		`[{"deveui":"A840410000000001","channel":"rain_observation","reason":"identity_conflict"}]`)
	if got := h.text(`SELECT payload_digest FROM rain_observations`); got != digest {
		t.Errorf("payload_digest %s, was %s", got, digest)
	}
}

func TestLoRainButtonSameSlotWithdraws(t *testing.T) {
	h := newLoRainHarness(t, "UTC")
	frames := loRainFixtures(t)["button-same-slot"].Frames
	h.frames(frames[0], frames[1])
	h.rows(loRainDays, `[{"date":"2026-10-08","mm":1.5}]`)
	h.frames(frames[2])
	h.rows(loRainDays, `[{"date":"2026-10-08","mm":0.5}]`)
	h.rows(loRainDeltas, `[{"mm":0.5,"status":"ok"},{"mm":null,"status":"overlap_unqualified"},{"mm":null,"status":"overlap_unqualified"}]`)
}

func TestLoRainDelayedDistinct(t *testing.T) {
	t.Run("the gap closes and the day gains the amount once", func(t *testing.T) {
		h := newLoRainHarness(t, "UTC")
		frames := loRainFixtures(t)["delayed-distinct"].Frames
		const gaps = `SELECT f_cnt, instr(quality_reasons,'frame_gap')>0 AS gap FROM rain_observations ORDER BY f_cnt`
		h.frames(frames[0], frames[1])
		h.rows(gaps, `[{"f_cnt":60,"gap":0},{"f_cnt":62,"gap":1}]`)
		h.frames(frames[2], frames[2])
		h.rows(gaps, `[{"f_cnt":60,"gap":0},{"f_cnt":61,"gap":0},{"f_cnt":62,"gap":0}]`)
		h.rows(loRainDays, `[{"date":"2026-10-08","mm":2}]`)
	})

	t.Run("an earlier zone day, in either order", func(t *testing.T) {
		h := newLoRainHarness(t, "Europe/Zurich")
		h.frames(
			loRainWire(72, "01000001", 6, "2026-10-08T22:00:01.000Z", "06030005060100b8068100011221000a"),
			loRainWire(71, "01000001", 5, "2026-10-08T21:45:00.000Z", "06030005060100b8068100021221000a"))
		h.rows(loRainDays, `[{"date":"2026-10-08","mm":1},{"date":"2026-10-09","mm":0.5}]`)
	})
}

func TestLoRainRejoinReplay(t *testing.T) {
	h := newLoRainHarness(t, "UTC")
	frames := loRainFixtures(t)["rejoin-fcnt-reuse"].Frames
	h.frames(frames...)
	h.rows(`SELECT dev_addr, f_cnt, status, amount_mm FROM rain_observations ORDER BY received_at`,
		`[{"dev_addr":"01000001","f_cnt":1,"status":"accepted","amount_mm":0.5},
		  {"dev_addr":"01000001","f_cnt":2,"status":"accepted","amount_mm":0.5},
		  {"dev_addr":"01000002","f_cnt":0,"status":"accepted","amount_mm":0.5},
		  {"dev_addr":"01000002","f_cnt":1,"status":"accepted","amount_mm":1}]`)
	repeat := frames[3]
	repeat.DeduplicationID, repeat.Time = "00000000-0000-4000-8000-000000000098", "2026-10-08T11:40:00.000Z"
	h.frames(repeat)
	h.rows(loRainCounts, `[{"o":4,"d":4,"z":1,"q":0}]`)
	h.rows(loRainDays, `[{"date":"2026-10-08","mm":2.5}]`)
}

func TestLoRainMissingIdentity(t *testing.T) {
	h := newLoRainHarness(t, "UTC")
	frame := loRainFixtures(t)["wet-ordinary"].Frames[0]
	frame.DeduplicationID = ""
	h.frames(frame)
	h.rows(`SELECT event_id, status, tips FROM rain_observations`, `[{"event_id":null,"status":"ambiguous_identity","tips":2}]`)
	h.rows(loRainDeltas, `[{"mm":null,"status":"ambiguous_identity"}]`)
	h.rows(loRainCounts, `[{"o":1,"d":1,"z":0,"q":0}]`)
}

func TestLoRainRouting(t *testing.T) {
	frame := loRainFixtures(t)["wet-ordinary"].Frames[0]
	const nothing = `[{"o":0,"d":0,"z":0,"q":0}]`

	t.Run("another device type or a deleted gauge", func(t *testing.T) {
		h := newLoRainHarness(t, "UTC")
		daStatements(t, h.b, `UPDATE devices SET type_id='SENSECAP_S2120'`)
		h.frames(frame)
		daStatements(t, h.b, `UPDATE devices SET type_id='AQUASCOPE_LORAIN', deleted_at='2026-01-02'`)
		h.frames(frame)
		h.rows(loRainCounts, nothing)
	})

	t.Run("another profile, no device or unreadable", func(t *testing.T) {
		h := newLoRainHarness(t, "UTC")
		message := frame.message(t, loRainEUI)
		message["deviceInfo"].(map[string]any)["deviceProfileName"] = "SenseCAP S2120"
		h.mustHear(loRainMarshal(t, message))
		h.mustHear(`{"object":{}}`)
		h.mustHear(loRainMarshal(t, frame.message(t, "A840410000000009")))
		if err := h.hear(`not json`); err == nil {
			t.Error("an unreadable payload reported no error")
		}
		h.rows(loRainCounts, nothing)
	})

	t.Run("the configured profile id", func(t *testing.T) {
		t.Setenv("CHIRPSTACK_PROFILE_LORAIN", "configured-lorain")
		h := newLoRainHarness(t, "UTC")
		message := frame.message(t, loRainEUI)
		message["deviceInfo"] = map[string]any{"devEui": loRainEUI, "deviceProfileId": "configured-lorain"}
		h.mustHear(loRainMarshal(t, message))
		h.rows(loRainCounts, `[{"o":1,"d":1,"z":1,"q":0}]`)
	})
}

func TestLoRainTelemetryColumns(t *testing.T) {
	h := newLoRainHarness(t, "UTC")
	frames := loRainFixtures(t)["wet-ordinary"].Frames
	for i, temperature := range []float64{18.4, -273.1} {
		frame := frames[i]
		frame.Object = loRainDecode(t, frame.bytes(t))
		frame.Object["ambient_temperature"] = temperature
		h.frames(frame)
	}
	h.rows(`SELECT ambient_temperature AS t, bat_v, rain_tips_delta AS tips, rain_mm_today AS today FROM device_data ORDER BY recorded_at`,
		`[{"t":18.4,"bat_v":3.3,"tips":2,"today":1},{"t":null,"bat_v":3.3,"tips":1,"today":1.5}]`)
}

// loRainDry is a decoded report without payload bytes or a session.
func loRainDry(t *testing.T, at string, tips any, identified bool) string {
	t.Helper()
	message := map[string]any{
		"deviceInfo": map[string]any{"devEui": loRainEUI, "deviceProfileName": "Aqua-Scope LoRain"},
		"time":       at, "fCnt": 1, "object": map[string]any{"rain_tips_delta": tips},
	}
	if identified {
		message["deduplicationId"] = "dedup-" + at
	}
	return loRainMarshal(t, message)
}

func TestLoRainDryDays(t *testing.T) {
	const row = `SELECT rainfall_mm, rain_received_mm AS mm, rain_source, rain_coverage, flow_liters, computed_at, sync_version
		FROM zone_daily_environment WHERE zone_id=1 AND date='2026-10-08'`
	hear := func(h *loRainHarness, at string, tips any) {
		h.t.Helper()
		h.mustHear(loRainDry(h.t, at, tips, true))
	}
	seedDay := func(h *loRainHarness, source string, mm float64) {
		h.t.Helper()
		daStatements(h.t, h.b, fmt.Sprintf(`INSERT INTO zone_daily_environment(zone_id,date,rainfall_mm,flow_liters,rain_source,computed_at,sync_version)
			VALUES (1,'2026-10-08',%v,12,'%s','2026-10-08T09:00:00.000Z',4)`, mm, source))
	}

	t.Run("a silent gauge has no day and a zero report a received zero", func(t *testing.T) {
		h := newLoRainHarness(t, "UTC")
		h.rows(loRainDays, `[]`)
		hear(h, "2026-10-08T10:00:00.000Z", 0)
		h.rows(`SELECT rainfall_mm, rain_received_mm AS mm, rain_source, rain_coverage, sync_version FROM zone_daily_environment`,
			`[{"rainfall_mm":null,"mm":0,"rain_source":"aquascope_lorain","rain_coverage":"unknown","sync_version":0}]`)
	})

	t.Run("a zero that is not accepted never reaches the zone", func(t *testing.T) {
		h := newLoRainHarness(t, "UTC")
		hear(h, "2026-10-08T10:00:00.000Z", "0")
		h.mustHear(loRainDry(t, "2026-10-08T11:00:00.000Z", 0, false))
		h.rows(loRainDays, `[]`)
		hear(h, "2026-10-08T12:00:00.000Z", 1)
		hear(h, "2026-10-08T12:00:00.000Z", 1)
		hear(h, "2026-10-08T09:00:00.000Z", 0)
		h.rows(loRainDays, `[{"date":"2026-10-08","mm":0.5}]`)
	})

	t.Run("a dry report after rain writes nothing", func(t *testing.T) {
		h := newLoRainHarness(t, "UTC")
		hear(h, "2026-10-08T10:00:00.000Z", 2)
		const stamp = `SELECT sync_version||' '||computed_at FROM zone_daily_environment WHERE zone_id=1`
		before := h.text(stamp)
		hear(h, "2026-10-08T11:00:00.000Z", 0)
		h.rows(loRainDays, `[{"date":"2026-10-08","mm":1}]`)
		if after := h.text(stamp); after != before {
			t.Errorf("zone day %s became %s", before, after)
		}
	})

	t.Run("repeated heartbeats emit one event and one dirty key", func(t *testing.T) {
		h := newLoRainHarness(t, "UTC")
		h.link()
		for _, at := range []string{"00:30", "04:30", "08:30", "12:30"} {
			hear(h, "2026-10-08T"+at+":00.000Z", 0)
		}
		h.rows(`SELECT (SELECT COUNT(*) FROM sync_outbox WHERE aggregate_type='ZONE_ENVIRONMENT') AS events,
			(SELECT COUNT(*) FROM sync_history_dirty_keys WHERE table_name='zone_daily_environment') AS dirty`,
			`[{"events":1,"dirty":1}]`)
	})

	for _, owner := range []struct {
		source string
		mm     float64
	}{{"sensecap_s2120", 3.2}, {"local_gauge", 0}} {
		t.Run("a zero leaves a "+owner.source+" legacy day", func(t *testing.T) {
			h := newLoRainHarness(t, "UTC")
			seedDay(h, owner.source, owner.mm)
			hear(h, "2026-10-08T10:00:00.000Z", 0)
			hear(h, "2026-10-08T14:00:00.000Z", 0)
			h.rows(row, fmt.Sprintf(`[{"rainfall_mm":%v,"mm":null,"rain_source":"%s","rain_coverage":null,"flow_liters":12,
				"computed_at":"2026-10-08T09:00:00.000Z","sync_version":4}]`, owner.mm, owner.source))
		})
	}

	t.Run("rain re-projects a legacy day and keeps the flow", func(t *testing.T) {
		h := newLoRainHarness(t, "UTC")
		seedDay(h, "sensecap_s2120", 3.2)
		hear(h, "2026-10-08T10:00:00.000Z", 2)
		h.rows(`SELECT rainfall_mm, rain_received_mm AS mm, rain_source, rain_coverage, flow_liters, sync_version FROM zone_daily_environment`,
			`[{"rainfall_mm":null,"mm":1,"rain_source":"aquascope_lorain","rain_coverage":"unknown","flow_liters":12,"sync_version":5}]`)
	})

	t.Run("the 25 hour day is the zone day", func(t *testing.T) {
		h := newLoRainHarness(t, "Europe/Zurich")
		hear(h, "2025-10-25T20:00:00.000Z", 20)
		hear(h, "2025-10-25T23:15:00.000Z", 1)
		h.rows(loRainDays, `[{"date":"2025-10-25","mm":10},{"date":"2025-10-26","mm":0.5}]`)
	})

	t.Run("an invalid zone timezone reads as UTC and is flagged", func(t *testing.T) {
		h := newLoRainHarness(t, "Mars/Olympus")
		hear(h, "2026-10-07T23:00:00.000Z", 1)
		hear(h, "2026-10-08T00:30:00.000Z", 0)
		h.rows(`SELECT date, rain_received_mm AS mm, rain_coverage, instr(rain_quality_reasons,'timezone_invalid')>0 AS flagged
			FROM zone_daily_environment ORDER BY date`,
			`[{"date":"2026-10-07","mm":0.5,"rain_coverage":"unknown","flagged":1},
			  {"date":"2026-10-08","mm":0,"rain_coverage":"unknown","flagged":1}]`)
	})

	t.Run("a padded zone timezone", func(t *testing.T) {
		h := newLoRainHarness(t, " Europe/Zurich")
		hear(h, "2026-10-08T22:30:00.000Z", 1)
		h.rows(loRainDays, `[{"date":"2026-10-09","mm":0.5}]`)
	})
}

func TestLoRainMixedGaugeSelection(t *testing.T) {
	const gauge = "A840410000000003"
	// The S2120 harness has a station in zone 1; add the LoRain gauge beside it.
	s := newS2120Harness(t, "UTC")
	h := &loRainHarness{s2120Harness: s, lorain: &loRainIngest{}}
	daStatements(t, h.b, `INSERT INTO devices(deveui,name,type_id,user_id,irrigation_zone_id,created_at,updated_at)
		VALUES ('`+gauge+`','Gauge','AQUASCOPE_LORAIN',1,1,'2026-01-01','2026-01-01')`)
	lorain := func(fCnt int, minutes float64) {
		t.Helper()
		frame := loRainWire(fCnt, "01000001", fCnt, s2120At(minutes), loRainOneTipHex)
		h.mustHear(loRainMarshal(t, frame.message(t, gauge)))
	}
	const day = `SELECT rainfall_mm, rain_received_mm AS mm, rain_source, rain_selected_deveui AS gauge,
		instr(rain_quality_reasons,'gauge_ambiguous')>0 AS ambiguous FROM zone_daily_environment WHERE zone_id=1`

	lorain(1, 0)
	h.rows(day, `[{"rainfall_mm":null,"mm":null,"rain_source":"none","gauge":null,"ambiguous":1}]`)
	daStatements(t, h.b, `INSERT INTO zone_rain_source(zone_id,selected_deveui,updated_at) VALUES (1,'`+gauge+`','2026-10-08T00:00:00.000Z')`)
	lorain(2, 15)
	const fromLoRain = `[{"rainfall_mm":null,"mm":1,"rain_source":"aquascope_lorain","gauge":"A840410000000003","ambiguous":0}]`
	h.rows(day, fromLoRain)
	h.send(s2120EUI, s2120At(20), s2120V2(0, 100), "")
	h.send(s2120EUI, s2120At(30), s2120V2(6, 101), "")
	h.rows(day, fromLoRain)
	daStatements(t, h.b, `UPDATE zone_rain_source SET selected_deveui='`+s2120EUI+`' WHERE zone_id=1`)
	h.send(s2120EUI, s2120At(40), s2120V2(3, 101.5), "")
	h.rows(day, `[{"rainfall_mm":null,"mm":1.5,"rain_source":"sensecap_s2120","gauge":"A840410000000001","ambiguous":0}]`)
}

func TestLoRainRollbackAndRestart(t *testing.T) {
	const fail = `CREATE TEMP TRIGGER lorain_injected BEFORE %s ON %s BEGIN SELECT RAISE(ABORT,'injected failure'); END`
	inject := func(h *loRainHarness, frame loRainFixtureFrame, operation, table string) {
		h.t.Helper()
		daStatements(h.t, h.b, fmt.Sprintf(fail, operation, table))
		err := h.hear(loRainMarshal(h.t, frame.message(h.t, loRainEUI)))
		if err == nil || !strings.Contains(err.Error(), "injected failure") {
			h.t.Fatalf("injected %s on %s: %v", operation, table, err)
		}
		daStatements(h.t, h.b, `DROP TRIGGER lorain_injected`)
	}

	for _, table := range []string{"device_data", "zone_daily_environment"} {
		t.Run(table, func(t *testing.T) {
			h := newLoRainHarness(t, "UTC")
			h.link()
			frame := loRainFixtures(t)["wet-ordinary"].Frames[0]
			inject(h, frame, "INSERT", table)
			h.rows(loRainCounts, `[{"o":0,"d":0,"z":0,"q":0}]`)
			h.rows(`SELECT COUNT(*) AS n FROM sync_outbox WHERE aggregate_type IN ('DEVICE_DATA','ZONE_ENVIRONMENT')`, `[{"n":0}]`)
			h.frames(frame)
			h.rows(loRainCounts, `[{"o":1,"d":1,"z":1,"q":0}]`)
			h.rows(`SELECT COUNT(*) AS n FROM sync_outbox WHERE op='DEVICE_DATA_APPENDED'`, `[{"n":1}]`)
		})
	}

	t.Run("the reassessment rolls back with the frame and survives a restart", func(t *testing.T) {
		h := newLoRainHarness(t, "UTC")
		frames := loRainFixtures(t)["button-same-slot"].Frames
		h.frames(frames[0], frames[1])
		inject(h, frames[2], "UPDATE", "zone_daily_environment")
		h.rows(loRainAmounts, `[{"status":"accepted","mm":0.5},{"status":"accepted","mm":1}]`)
		h.rows(loRainDeltas, `[{"mm":0.5,"status":"ok"},{"mm":1,"status":"ok"}]`)
		h.frames(frames[2])
		h.rows(loRainAmounts, `[{"status":"accepted","mm":0.5},{"status":"overlap_unqualified","mm":null},
			{"status":"overlap_unqualified","mm":null}]`)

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
		h.lorain = &loRainIngest{}
		retransmission := frames[0]
		retransmission.DeduplicationID = "00000000-0000-4000-8000-000000000097"
		h.frames(frames[0], retransmission)
		h.rows(loRainCounts, `[{"o":3,"d":3,"z":1,"q":0}]`)
		h.rows(loRainDays, `[{"date":"2026-10-08","mm":0.5}]`)
	})
}

// loRainTogether delivers the frames from concurrent callers.
func loRainTogether(t *testing.T, h *loRainHarness, frames ...loRainFixtureFrame) {
	t.Helper()
	bodies := make([]string, len(frames))
	for i, frame := range frames {
		bodies[i] = loRainMarshal(t, frame.message(t, loRainEUI))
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
}

func TestLoRainConcurrentClaims(t *testing.T) {
	// The n-th 15 minute wake of one session, one tip.
	wake := func(n int) loRainFixtureFrame {
		start := time.Date(2026, time.October, 8, 0, 0, 0, 0, time.UTC)
		return loRainWire(100+n, "01000001", 100+n, jsdate.ISOString(start.Add(time.Duration(n)*15*time.Minute)),
			"06030005060100b8068100011221000a")
	}

	t.Run("duplicates and conflicts claim one observation", func(t *testing.T) {
		h := newLoRainHarness(t, "UTC")
		frame := wake(0)
		loRainTogether(t, h, frame, frame, frame, frame)
		h.rows(loRainCounts, `[{"o":1,"d":1,"z":1,"q":0}]`)
		other := frame
		other.BytesHex = "06030005060100b8068100041221000a"
		loRainTogether(t, h, other, other, other, other)
		h.rows(loRainCounts, `[{"o":1,"d":1,"z":1,"q":1}]`)
	})

	t.Run("distinct uplinks count every report once", func(t *testing.T) {
		h := newLoRainHarness(t, "UTC")
		h.frames(wake(0))
		var batch []loRainFixtureFrame
		for n := 1; n <= 20; n++ {
			batch = append(batch, wake(n))
		}
		loRainTogether(t, h, batch...)
		h.rows(`SELECT COUNT(*) AS n, SUM(amount_mm) AS mm FROM rain_observations WHERE status='accepted'`, `[{"n":21,"mm":10.5}]`)
		h.rows(loRainCounts, `[{"o":21,"d":21,"z":1,"q":0}]`)
		h.rows(loRainDays, `[{"date":"2026-10-08","mm":10.5}]`)
	})
}

// The query is planned only when a sink takes it.
func TestLoRainConfigQueryIntent(t *testing.T) {
	const recorded = `SELECT COUNT(*) AS n FROM rain_observations WHERE json_extract(config_json,'$.query') IS NOT NULL`
	capture := func(h *loRainHarness) *[]loRainDownlink {
		intents := &[]loRainDownlink{}
		h.lorain.configQuery = func(d loRainDownlink) { *intents = append(*intents, d) }
		return intents
	}

	t.Run("without a sink no query is recorded", func(t *testing.T) {
		h := newLoRainHarness(t, "UTC")
		h.frames(loRainFixtures(t)["wet-ordinary"].Frames...)
		h.rows(recorded, `[{"n":0}]`)
	})

	t.Run("one query per gauge", func(t *testing.T) {
		h := newLoRainHarness(t, "UTC")
		intents := capture(h)
		h.frames(loRainFixtures(t)["wet-ordinary"].Frames...)
		if len(*intents) != 1 {
			t.Fatalf("%d intents", len(*intents))
		}
		raw, err := hex.DecodeString("000000000000000000000402040404030a00")
		if err != nil {
			t.Fatal(err)
		}
		got := (*intents)[0]
		want := `{"devEui":"a840410000000001","confirmed":false,"fPort":2,"data":"` + base64.StdEncoding.EncodeToString(raw) + `"}`
		if got.topic != "application/app-sensors/device/a840410000000001/command/down" || string(got.payload) != want {
			t.Errorf("intent %s %s", got.topic, got.payload)
		}
		h.rows(recorded, `[{"n":1}]`)
	})

	t.Run("no documented form on FPort 10", func(t *testing.T) {
		h := newLoRainHarness(t, "UTC")
		intents := capture(h)
		h.frames(loRainFixtures(t)["fport10-unpinned"].Frames[0])
		if len(*intents) != 0 {
			t.Errorf("%d intents", len(*intents))
		}
		h.rows(recorded, `[{"n":0}]`)
	})

	t.Run("a build upgrade allows one more", func(t *testing.T) {
		h := newLoRainHarness(t, "UTC")
		intents := capture(h)
		const wet = "06030005060100b8068100011221000a"
		for _, step := range []struct {
			frame loRainFixtureFrame
			total int
		}{
			{loRainWire(91, "01000005", 40, "2026-10-08T08:00:00.000Z", wet), 1},
			{loRainWire(92, "01000005", 41, "2026-10-08T08:15:01.000Z", wet), 1},
			// The rejoin carries build date 241015 and still no configuration reply.
			{loRainWire(93, "01000006", 0, "2026-10-08T10:00:00.000Z", "0a0003ad770305000106030000060100b8068100011221000a"), 1},
			{loRainWire(94, "01000006", 1, "2026-10-08T10:15:01.000Z", loRainOneTipHex), 1},
			{loRainWire(95, "01000007", 0, "2026-10-08T12:00:00.000Z", "0a0003d1bd0305000106030000060100b8068100011221000a"), 2},
			{loRainWire(96, "01000007", 1, "2026-10-08T12:15:01.000Z", loRainOneTipHex), 2},
		} {
			h.frames(step.frame)
			if len(*intents) != step.total {
				t.Fatalf("%s: %d intents, want %d", step.frame.DeduplicationID, len(*intents), step.total)
			}
		}
	})
}

const loRainQueryRecords = `SELECT COUNT(*) AS n FROM rain_observations WHERE json_extract(config_json,'$.query.requestedAt') IS NOT NULL`

// newLoRainGateway is the harness with the production ingest and an unstarted
// local MQTT client. setting is OSI_LORAIN_CONFIG_QUERY.
func newLoRainGateway(t *testing.T, setting string) *loRainHarness {
	t.Helper()
	t.Setenv("OSI_LORAIN_CONFIG_QUERY", setting)
	h := newLoRainHarness(t, "UTC")
	h.b.ingest = ingest.New()
	t.Cleanup(h.b.ingest.Stop)
	h.lorain = newProductionLoRainIngest(h.b)
	return h
}

// loRainSent returns every message the gateway put on the broker connection
// before this call. A marker published behind them ends the read.
func loRainSent(t *testing.T, h *loRainHarness, conn net.Conn) []*packets.PublishPacket {
	t.Helper()
	const marker = "test/marker"
	if err := h.b.ingest.Publish(marker, nil); err != nil {
		t.Fatal(err)
	}
	if err := conn.SetReadDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatal(err)
	}
	var sent []*packets.PublishPacket
	for {
		packet, err := packets.ReadPacket(conn)
		if err != nil {
			t.Fatal(err)
		}
		publish, ok := packet.(*packets.PublishPacket)
		if !ok {
			t.Fatalf("unexpected packet %v", packet)
		}
		if publish.TopicName == marker {
			return sent
		}
		sent = append(sent, publish)
	}
}

func loRainLogged(t *testing.T) *strings.Builder {
	t.Helper()
	var logged strings.Builder
	prior := log.Writer()
	log.SetOutput(&logged)
	t.Cleanup(func() { log.SetOutput(prior) })
	return &logged
}

// The topic and payload are the output of buildLoRainConfigQueryDownlink in
// osi-rain at f7466016 for this gauge.
func TestLoRainConfigQueryPublish(t *testing.T) {
	const (
		topic   = "application/app-sensors/device/a840410000000001/command/down"
		payload = `{"devEui":"a840410000000001","confirmed":false,"fPort":2,"data":"AAAAAAAAAAAAAAQCBAQEAwoA"}`
	)
	expectOne := func(t *testing.T, sent []*packets.PublishPacket) {
		t.Helper()
		if len(sent) != 1 {
			t.Fatalf("%d downlinks, want 1", len(sent))
		}
		p := sent[0]
		if p.TopicName != topic || string(p.Payload) != payload || p.Qos != 0 || p.Retain || p.Dup {
			t.Fatalf("downlink %v %s", p, p.Payload)
		}
	}
	expectNone := func(t *testing.T, sent []*packets.PublishPacket) {
		t.Helper()
		if len(sent) != 0 {
			t.Fatalf("unexpected downlinks %v", sent)
		}
	}
	wet := loRainFixtures(t)["wet-ordinary"].Frames

	for _, setting := range []string{"", "0", "true", "11"} {
		t.Run(fmt.Sprintf("off with the setting %q", setting), func(t *testing.T) {
			h := newLoRainGateway(t, setting)
			conn := sdi12StartLocal(t, h.b.ingest)
			h.frames(wet...)
			expectNone(t, loRainSent(t, h, conn))
			h.rows(loRainCounts, `[{"o":2,"d":2,"z":1,"q":0}]`)
			h.rows(loRainQueryRecords, `[{"n":0}]`)
		})
	}

	for _, setting := range []string{"1", " 1 "} {
		t.Run(fmt.Sprintf("sent once with the setting %q", setting), func(t *testing.T) {
			h := newLoRainGateway(t, setting)
			conn := sdi12StartLocal(t, h.b.ingest)
			logged := loRainLogged(t)
			h.frames(wet[0])
			expectOne(t, loRainSent(t, h, conn))
			if !strings.Contains(logged.String(), "configuration query sent once on "+topic) {
				t.Errorf("logged %q", logged)
			}
			h.rows(loRainQueryRecords, `[{"n":1}]`)
			// The same delivery again, then the gauge's next frame.
			h.frames(wet[0], wet[1])
			expectNone(t, loRainSent(t, h, conn))
			h.rows(loRainCounts, `[{"o":2,"d":2,"z":1,"q":0}]`)
			h.rows(loRainQueryRecords, `[{"n":1}]`)
		})
	}

	t.Run("published after the commit", func(t *testing.T) {
		h := newLoRainGateway(t, "1")
		conn := sdi12StartLocal(t, h.b.ingest)
		publish, calls := h.lorain.configQuery, 0
		h.lorain.configQuery = func(d loRainDownlink) {
			calls++
			// A second connection sees committed rows only.
			other, err := openDB(h.b.db.path)
			if err != nil {
				t.Error(err)
				return
			}
			defer other.Close()
			var n int
			if err := other.QueryRowContext(context.Background(), loRainQueryRecords).Scan(&n); err != nil || n != 1 {
				t.Errorf("%d committed query records before the publish, want 1 (%v)", n, err)
			}
			publish(d)
		}
		h.frames(wet[0])
		if calls != 1 {
			t.Errorf("%d publishes", calls)
		}
		expectOne(t, loRainSent(t, h, conn))
	})

	t.Run("a rolled back uplink sends nothing", func(t *testing.T) {
		h := newLoRainGateway(t, "1")
		conn := sdi12StartLocal(t, h.b.ingest)
		// The zone day is written after the query is planned.
		daStatements(t, h.b, `CREATE TEMP TRIGGER lorain_injected BEFORE INSERT ON zone_daily_environment
			BEGIN SELECT RAISE(ABORT,'injected failure'); END`)
		if err := h.hear(loRainMarshal(t, wet[0].message(t, loRainEUI))); err == nil || !strings.Contains(err.Error(), "injected failure") {
			t.Fatalf("handle: %v", err)
		}
		expectNone(t, loRainSent(t, h, conn))
		h.rows(loRainCounts, `[{"o":0,"d":0,"z":0,"q":0}]`)
		daStatements(t, h.b, `DROP TRIGGER lorain_injected`)
		h.frames(wet[0])
		expectOne(t, loRainSent(t, h, conn))
	})

	t.Run("a failed publish keeps the record and is not repeated", func(t *testing.T) {
		h := newLoRainGateway(t, "1")
		logged := loRainLogged(t)
		h.frames(wet[0])
		if text := logged.String(); !strings.Contains(text, "configuration query not sent on "+topic+": "+ingest.ErrNotConnected.Error()) ||
			strings.Contains(text, "sent once") {
			t.Errorf("logged %q", text)
		}
		h.rows(loRainCounts, `[{"o":1,"d":1,"z":1,"q":0}]`)
		h.rows(loRainQueryRecords, `[{"n":1}]`)
		conn := sdi12StartLocal(t, h.b.ingest)
		h.frames(wet[0], wet[1])
		expectNone(t, loRainSent(t, h, conn))
		h.rows(loRainQueryRecords, `[{"n":1}]`)
	})

	t.Run("another profile or device type", func(t *testing.T) {
		t.Setenv("CHIRPSTACK_PROFILE_LORAIN", "")
		h := newLoRainGateway(t, "1")
		conn := sdi12StartLocal(t, h.b.ingest)
		message := wet[0].message(t, loRainEUI)
		message["deviceInfo"].(map[string]any)["deviceProfileName"] = "Dragino LSN50"
		h.mustHear(loRainMarshal(t, message))
		daStatements(t, h.b, `UPDATE devices SET type_id='SENSECAP_S2120' WHERE deveui='`+loRainEUI+`'`)
		h.frames(wet[0])
		expectNone(t, loRainSent(t, h, conn))
		h.rows(loRainCounts, `[{"o":0,"d":0,"z":0,"q":0}]`)
	})

	t.Run("no documented form on FPort 10", func(t *testing.T) {
		h := newLoRainGateway(t, "1")
		conn := sdi12StartLocal(t, h.b.ingest)
		h.frames(loRainFixtures(t)["fport10-unpinned"].Frames[0])
		expectNone(t, loRainSent(t, h, conn))
		h.rows(loRainQueryRecords, `[{"n":0}]`)
	})

	t.Run("without an application id the query is recorded but not sent", func(t *testing.T) {
		h := newLoRainGateway(t, "1")
		conn := sdi12StartLocal(t, h.b.ingest)
		message := wet[0].message(t, loRainEUI)
		delete(message["deviceInfo"].(map[string]any), "applicationId")
		h.mustHear(loRainMarshal(t, message))
		expectNone(t, loRainSent(t, h, conn))
		h.rows(loRainQueryRecords, `[{"n":1}]`)
	})
}
