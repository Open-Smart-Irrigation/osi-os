package main

// calibration-persist and its handoff to the backfill, on synthetic decoded
// lookup responses and a disposable copy of the seed database.

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"osi-edge/internal/jsvalue"
)

const (
	cpThirdArray = "FFEEDDCCBBAA9988"
	cpAt         = "2026-12-14T12:34:56.789Z"
	cpNoTension  = `{"swt_1":null,"swt_2":null,"swt_3":null}`

	cpCalibrations = `SELECT array_id, sensor_id, typeof(sensor_id) AS id_type, sensor1_a, sensor1_b, sensor1_c, sensor1_r2,
		sensor2_a, sensor2_b, sensor2_c, sensor2_r2, sensor3_a, sensor3_b, sensor3_c, sensor3_r2,
		test_rig_run_start_date AS run_start, source, fetched_at FROM chameleon_calibrations ORDER BY array_id`
	cpMisses   = `SELECT array_id, last_tried, reason FROM chameleon_calibration_misses ORDER BY array_id`
	cpStatuses = `SELECT array_id, calibration_status AS status FROM chameleon_readings ORDER BY id`
	// A linked gateway also marks a diagnostic whose status changed.
	cpDataKeys = `SELECT table_name, row_key, change_kind, source_row_id AS id FROM sync_history_dirty_keys
		WHERE table_name='device_data' ORDER BY source_row_id`
	cpReadingKeys = `SELECT COUNT(*) AS n FROM sync_history_dirty_keys WHERE table_name='chameleon_readings'`
)

var cpNow = time.Date(2026, 12, 14, 12, 34, 56, 789_000_000, time.UTC)

// Keep only the synthetic calibration in this disposable seed copy.
// The bundled seed also contains calibration rows for unrelated arrays.
func newCPHarness(t *testing.T) *lsn50DendroHarness {
	t.Helper()
	h := newCBHarness(t)
	h.exec("DELETE FROM chameleon_calibrations WHERE array_id <> '" + cbArray + "'")
	h.exec("DELETE FROM chameleon_calibration_misses")
	return h
}

// cpRow is a calibration of a response with kPa = b*kOhm on all channels and no
// metadata; extra adds or, coming last, replaces members.
func cpRow(arrayID string, b float64, extra string) string {
	row := fmt.Sprintf(`{"array_id":%q,"sensor_id":"S-TEST-NEW"`, arrayID)
	for _, channel := range []string{"1", "2", "3"} {
		row += fmt.Sprintf(`,"sensor%[1]s_a":0,"sensor%[1]s_b":%[2]g,"sensor%[1]s_c":0`, channel, b)
	}
	if extra != "" {
		row += "," + extra
	}
	return row + "}"
}

func cpParse(t *testing.T, response string) jsvalue.Value {
	t.Helper()
	value, err := jsvalue.Parse([]byte(response))
	if err != nil {
		t.Fatalf("%s: %v", response, err)
	}
	return value
}

func cpApply(h *lsn50DendroHarness, response string) {
	h.t.Helper()
	if err := h.b.applyChameleonCalibrations(h.t.Context(), cpParse(h.t, response), cpNow); err != nil {
		h.t.Fatal(err)
	}
}

// cpStatus is a diagnostic with a stored status; nil is none.
func cpStatus(h *lsn50DendroHarness, array string, status any) {
	h.t.Helper()
	cbInsert(h, "INSERT INTO chameleon_readings (deveui, recorded_at, array_id, calibration_status) VALUES (?, ?, ?, ?)",
		lsn50EUI, cbAt, array, status)
}

// cpEverything adds the calibrations and misses to what a backfill can change.
func cpEverything(h *lsn50DendroHarness) string {
	h.t.Helper()
	return cbEverything(h) + "\n" + fmt.Sprint(daRows(h.t, h.b, cpCalibrations)) + "\n" + fmt.Sprint(daRows(h.t, h.b, cpMisses))
}

// cpCoefficients is a row of cpCalibrations made from cpRow.
func cpCoefficients(array string, b float64, sensorID, idType, runStart, source, at string) string {
	row := fmt.Sprintf(`{"array_id":%q,"sensor_id":%q,"id_type":%q`, array, sensorID, idType)
	for _, channel := range []string{"1", "2", "3"} {
		row += fmt.Sprintf(`,"sensor%[1]s_a":0,"sensor%[1]s_b":%[2]g,"sensor%[1]s_c":0,"sensor%[1]s_r2":null`, channel, b)
	}
	return row + fmt.Sprintf(`,"run_start":%s,"source":%q,"fetched_at":%q}`, runStart, source, at)
}

func TestChameleonPersistUpsert(t *testing.T) {
	h := newCPHarness(t)
	// The stored row has values the response lacks; a replaced row loses them.
	h.exec(`UPDATE chameleon_calibrations SET sensor1_r2=0.5, sensor2_r2=0.5, sensor3_r2=0.5,
		test_rig_run_start_date='2025-01-01'`)
	for _, status := range []any{nil, "pending", "unknown", "calibrated"} {
		cpStatus(h, cbArray, status)
	}
	cpStatus(h, cpThirdArray, "pending")

	full := cpRow(cbOtherArray, 3, `"sensor1_r2":0.25,"sensor2_r2":0.5,"sensor3_r2":0.75,"sensor1_a":1.5,
		"sensor2_c":-2.25,"test_rig_run_start_date":"2026-01-02","source":"test-source"`)
	cpApply(h, `{"calibrations":[`+cpRow(strings.ToLower(cbArray), 2, "")+`,`+full+`]}`)

	h.rows(cpCalibrations, `[{"array_id":"`+cbOtherArray+`","sensor_id":"S-TEST-NEW","id_type":"text",
		"sensor1_a":1.5,"sensor1_b":3,"sensor1_c":0,"sensor1_r2":0.25,"sensor2_a":0,"sensor2_b":3,"sensor2_c":-2.25,
		"sensor2_r2":0.5,"sensor3_a":0,"sensor3_b":3,"sensor3_c":0,"sensor3_r2":0.75,"run_start":"2026-01-02",
		"source":"test-source","fetched_at":"`+cpAt+`"},`+
		cpCoefficients(cbArray, 2, "S-TEST-NEW", "text", "null", "via_api", cpAt)+`]`)
	calibrated := `{"array_id":"` + cbArray + `","status":"calibrated"}`
	h.rows(cpStatuses, `[`+strings.Repeat(calibrated+",", 4)+`{"array_id":"`+cpThirdArray+`","status":"pending"}]`)
	h.rows(cpMisses, `[]`)
}

func TestChameleonPersistMetadata(t *testing.T) {
	for _, c := range []struct {
		name, members                    string
		sensorID, idType, runStart, from string
	}{
		{"absent", "", "S-TEST-NEW", "text", "null", "via_api"},
		{"null", `"test_rig_run_start_date":null,"source":null`, "S-TEST-NEW", "text", "null", "via_api"},
		{"empty", `"test_rig_run_start_date":"","source":""`, "S-TEST-NEW", "text", "null", "via_api"},
		{"zero", `"test_rig_run_start_date":0,"source":0`, "S-TEST-NEW", "text", "null", "via_api"},
		{"false", `"test_rig_run_start_date":false,"source":false`, "S-TEST-NEW", "text", "null", "via_api"},
		{"whole numbers", `"sensor_id":5,"test_rig_run_start_date":2026,"source":7`, "5", "text", `"2026"`, "7"},
		{"a fraction", `"sensor_id":5.5`, "5.5", "text", "null", "via_api"},
		{"an object", `"sensor_id":{"a":1}`, "[object Object]", "text", "null", "via_api"},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newCPHarness(t)
			cpApply(h, `{"calibrations":[`+cpRow(cbArray, 2, c.members)+`]}`)
			h.rows(cpCalibrations, `[`+cpCoefficients(cbArray, 2, c.sensorID, c.idType, c.runStart, c.from, cpAt)+`]`)
		})
	}
}

func TestChameleonPersistMisses(t *testing.T) {
	h := newCPHarness(t)
	h.exec(`INSERT INTO chameleon_calibration_misses(array_id, last_tried, reason)
		VALUES ('` + cbOtherArray + `','2026-01-01T00:00:00.000Z','old')`)
	for _, status := range []any{nil, "pending", "unknown", "calibrated"} {
		cpStatus(h, cbOtherArray, status)
	}
	cpStatus(h, cpThirdArray, nil)
	// The array that is also calibrated keeps its status and gets a miss.
	cpStatus(h, cbArray, nil)

	cpApply(h, `{"calibrations":[`+cpRow(cbArray, 2, "")+`],"not_found":["`+cbOtherArray+`","`+
		strings.ToLower(cbArray)+`","`+cbOtherArray+`",null,12,{},[],"","not-an-array-id","`+cpThirdArray+`00"]}`)

	h.rows(cpMisses, `[{"array_id":"`+cbOtherArray+`","last_tried":"`+cpAt+`","reason":"not_found"},
		{"array_id":"`+cbArray+`","last_tried":"`+cpAt+`","reason":"not_found"}]`)
	other := func(status string) string { return `{"array_id":"` + cbOtherArray + `","status":` + status + `}` }
	h.rows(cpStatuses, `[`+other(`"unknown"`)+`,`+other(`"pending"`)+`,`+other(`"unknown"`)+`,`+other(`"calibrated"`)+`,
		{"array_id":"`+cpThirdArray+`","status":null},{"array_id":"`+cbArray+`","status":"calibrated"}]`)
}

// The test array is calibrated and has a row without tension, so a backfill of
// it would show.
func TestChameleonPersistInvalidInput(t *testing.T) {
	for _, c := range []struct{ name, response string }{
		{"null", `null`},
		{"a string", `"` + cbArray + `"`},
		{"an array", `[]`},
		{"an empty object", `{}`},
		{"lists that are not arrays", `{"calibrations":{"array_id":"` + cbArray + `"},"not_found":"` + cbOtherArray + `"}`},
		{"empty lists", `{"calibrations":[],"not_found":[]}`},
		{"rows without a usable id", `{"calibrations":[7,"` + cbArray + `",[],{},{"array_id":12},{"array_id":null},
			{"array_id":["` + cbArray + `"]},` + cpRow("not-an-array-id", 2, "") + `,` + cpRow(cbArray+"00", 2, "") + `]}`},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newCPHarness(t)
			cbData(h, lsn50EUI, cbAt)
			cbReading(h, lsn50EUI, cbAt, cbArray, 20000, 30000, 40000)
			before := cpEverything(h)
			cpApply(h, c.response)
			if after := cpEverything(h); after != before {
				t.Errorf("the database changed:\n%s\n%s", before, after)
			}
		})
	}
}

// The stored calibration of the test array would fill its row, so a handoff
// after a failed persist would show.
func TestChameleonPersistRollback(t *testing.T) {
	both := `{"calibrations":[` + cpRow(cbArray, 2, "") + `,` + cpRow(cbOtherArray, 3, "") + `],
		"not_found":["` + cpThirdArray + `"]}`
	for _, c := range []struct{ name, response, reject, want string }{
		{"a null row", `{"calibrations":[` + cpRow(cbArray, 2, "") + `,null]}`, "", "calibration row is null"},
		{"a row without a coefficient", `{"calibrations":[` + cpRow(cbArray, 2, "") + `,` +
			cpRow(cbOtherArray, 3, `"sensor1_a":null`) + `]}`, "", "NOT NULL"},
		{"a refused calibration", both, `BEFORE INSERT ON chameleon_calibrations WHEN NEW.array_id='` + cbOtherArray + `'`,
			"test rejection"},
		{"a refused calibrated status", both, `BEFORE UPDATE ON chameleon_readings WHEN OLD.array_id='` + cbOtherArray + `'`,
			"test rejection"},
		{"a refused miss", both, `BEFORE INSERT ON chameleon_calibration_misses`, "test rejection"},
		{"a refused unknown status", both, `BEFORE UPDATE ON chameleon_readings WHEN NEW.calibration_status='unknown'`,
			"test rejection"},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newCPHarness(t)
			cbLink(h)
			row := cbData(h, lsn50EUI, cbAt)
			cbJoin(h, cbReading(h, lsn50EUI, cbAt, cbArray, 20000, 30000, 40000), row)
			cpStatus(h, cbOtherArray, nil)
			cpStatus(h, cpThirdArray, nil)
			if c.reject != "" {
				h.exec(`CREATE TRIGGER test_reject ` + c.reject + ` BEGIN SELECT RAISE(ABORT,'test rejection'); END`)
			}
			before := cpEverything(h)
			err := h.b.applyChameleonCalibrations(t.Context(), cpParse(t, c.response), cpNow)
			if err == nil || !strings.Contains(err.Error(), "chameleon calibration persist: ") ||
				!strings.Contains(err.Error(), c.want) {
				t.Fatalf("expected a persist failure with %q, got %v", c.want, err)
			}
			if after := cpEverything(h); after != before {
				t.Errorf("a failed persist changed the database:\n%s\n%s", before, after)
			}
			h.rows(cbTension, `[`+cpNoTension+`]`)
		})
	}
}

// cpBackfillRows gives the test array a linked and an unlinked row and another,
// locally calibrated array a row that the response reports as not found.
func cpBackfillRows(h *lsn50DendroHarness) (linked, unlinked int64) {
	h.t.Helper()
	cbLink(h)
	h.exec("UPDATE chameleon_calibrations SET array_id='" + cbOtherArray + "'")
	linked = cbData(h, lsn50EUI, cbAt)
	cbJoin(h, cbReading(h, lsn50EUI, cbAt, cbArray, 20000, 30000, 40000), linked)
	unlinked = cbData(h, lsn50EUI, "2026-10-08T10:10:00.000Z")
	cbReading(h, lsn50EUI, "2026-10-08T10:10:00.000Z", cbArray, 50000, 60000, 70000)
	cbData(h, cbOtherEUI, cbAt)
	cbReading(h, cbOtherEUI, cbAt, cbOtherArray, 80000, 90000, 100000)
	return linked, unlinked
}

const (
	cpBackfillResponse = `"not_found":["` + cbOtherArray + `"]}`
	cpFilled           = `[{"swt_1":40,"swt_2":60,"swt_3":80},{"swt_1":100,"swt_2":120,"swt_3":140},` + cpNoTension + `]`
)

func TestChameleonPersistBackfillHandoff(t *testing.T) {
	h := newCPHarness(t)
	linked, unlinked := cpBackfillRows(h)
	outbox := fmt.Sprint(daRows(t, h.b, "SELECT * FROM sync_outbox ORDER BY 1, 2"))
	appends := fmt.Sprint(daRows(t, h.b, cbAppends))
	links := fmt.Sprint(daRows(t, h.b, cbLinks))

	cpApply(h, `{"calibrations":[`+cpRow(strings.ToLower(cbArray), 2, "")+`],`+cpBackfillResponse)
	h.rows(cbTension, cpFilled)
	h.rows(cpDataKeys, cbDirtyKeys(linked, unlinked))
	h.rows(cpReadingKeys, `[{"n":3}]`)
	cbSame(h, "SELECT * FROM sync_outbox ORDER BY 1, 2", outbox)
	cbSame(h, cbAppends, appends)
	cbSame(h, cbLinks, links)
}

func TestChameleonPersistBackfillFailure(t *testing.T) {
	h := newCPHarness(t)
	linked, unlinked := cpBackfillRows(h)
	// The linked row is written first, so its update has to be rolled back.
	h.exec(fmt.Sprintf(`CREATE TRIGGER test_reject BEFORE UPDATE ON device_data WHEN OLD.id = %d
		BEGIN SELECT RAISE(ABORT,'test rejection'); END`, unlinked))
	outbox := fmt.Sprint(daRows(t, h.b, "SELECT * FROM sync_outbox ORDER BY 1, 2"))
	appends := fmt.Sprint(daRows(t, h.b, cbAppends))
	response := `{"calibrations":[` + cpRow(cbArray, 2, "") + `],` + cpBackfillResponse

	err := h.b.applyChameleonCalibrations(t.Context(), cpParse(t, response), cpNow)
	if err == nil || !strings.Contains(err.Error(), "chameleon calibration backfill: ") ||
		!strings.Contains(err.Error(), "test rejection") {
		t.Fatalf("expected a backfill failure, got %v", err)
	}
	stored := func(at string) {
		t.Helper()
		h.rows(`SELECT array_id, sensor1_b AS b, fetched_at FROM chameleon_calibrations ORDER BY array_id`,
			`[{"array_id":"`+cbOtherArray+`","b":1,"fetched_at":"2026-01-01"},
			{"array_id":"`+cbArray+`","b":2,"fetched_at":"`+at+`"}]`)
		h.rows(cpMisses, `[{"array_id":"`+cbOtherArray+`","last_tried":"`+at+`","reason":"not_found"}]`)
		h.rows(cpStatuses, `[{"array_id":"`+cbArray+`","status":"calibrated"},
			{"array_id":"`+cbArray+`","status":"calibrated"},{"array_id":"`+cbOtherArray+`","status":"unknown"}]`)
		cbSame(h, "SELECT * FROM sync_outbox ORDER BY 1, 2", outbox)
		cbSame(h, cbAppends, appends)
	}
	stored(cpAt)
	h.rows(cbTension, `[`+cpNoTension+`,`+cpNoTension+`,`+cpNoTension+`]`)
	h.rows(cpDataKeys, `[]`)
	h.rows(cpReadingKeys, `[{"n":3}]`)

	h.exec("DROP TRIGGER test_reject")
	if err := h.b.applyChameleonCalibrations(t.Context(), cpParse(t, response), cpNow.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	stored("2026-12-14T12:35:56.789Z")
	h.rows(cbTension, cpFilled)
	h.rows(cpDataKeys, cbDirtyKeys(linked, unlinked))
}
