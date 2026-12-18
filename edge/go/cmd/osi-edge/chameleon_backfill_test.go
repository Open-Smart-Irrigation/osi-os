package main

// The backfill cases of scripts/test-chameleon-reading-link-ingest.js on
// synthetic rows and uplinks and a disposable copy of the seed database.

import (
	"context"
	"fmt"
	"strings"
	"testing"
)

const (
	cbArray      = "AABBCCDDEEFF0011"
	cbOtherArray = "0011223344556677"
	cbOtherEUI   = "A840410000000002"
	cbAt         = "2026-10-08T10:00:00.000Z"

	cbTension = `SELECT swt_1, swt_2, swt_3 FROM device_data ORDER BY id`
	cbLinks   = `SELECT chameleon_reading_id AS reading, device_data_id AS data, linked_at FROM chameleon_reading_links
		ORDER BY 1`
	cbDirty = `SELECT table_name, row_key, change_kind, source_row_id AS id FROM sync_history_dirty_keys
		ORDER BY source_row_id`
	cbAppends = `SELECT COUNT(*) AS n FROM sync_outbox WHERE upper(op) LIKE '%APPENDED%'`
)

// newCBHarness has the test array calibrated with 20000 Ohm as 20 kPa and a
// second node for rows of another device.
func newCBHarness(t *testing.T) *lsn50DendroHarness {
	t.Helper()
	h := newLSN50ChameleonHarness(t)
	h.exec(`INSERT INTO devices(deveui,name,type_id,user_id,irrigation_zone_id,chameleon_enabled,created_at,updated_at) VALUES
		('` + cbOtherEUI + `','TestLSN50 other','DRAGINO_LSN50',1,1,1,'2026-01-01','2026-01-01')`)
	return h
}

// cbLink links the gateway to the cloud, so rows emit events and dirty keys.
func cbLink(h *lsn50DendroHarness) {
	h.t.Helper()
	h.exec(`INSERT INTO sync_link_state(peer_node,linked,gateway_device_eui,updated_at)
		VALUES ('cloud',1,'0016C001F1000001','2026-01-01T00:00:00.000Z')`)
}

func cbInsert(h *lsn50DendroHarness, query string, args ...any) int64 {
	h.t.Helper()
	result, err := h.b.db.ExecContext(h.t.Context(), query, args...)
	if err != nil {
		h.t.Fatalf("%s: %v", query, err)
	}
	id, err := result.LastInsertId()
	if err != nil {
		h.t.Fatal(err)
	}
	return id
}

// cbData is a device_data row without tension.
func cbData(h *lsn50DendroHarness, eui, at string) int64 {
	h.t.Helper()
	return cbInsert(h, "INSERT INTO device_data (deveui, recorded_at) VALUES (?, ?)", eui, at)
}

// cbReading is a diagnostic with three compensated resistances; nil is none.
func cbReading(h *lsn50DendroHarness, eui, at, array string, r1, r2, r3 any) int64 {
	h.t.Helper()
	return cbInsert(h, `INSERT INTO chameleon_readings (deveui, recorded_at, array_id, r1_ohm_comp, r2_ohm_comp,
		r3_ohm_comp) VALUES (?, ?, ?, ?, ?, ?)`, eui, at, array, r1, r2, r3)
}

func cbJoin(h *lsn50DendroHarness, readingID, dataID int64) {
	h.t.Helper()
	cbInsert(h, "INSERT INTO chameleon_reading_links (chameleon_reading_id, device_data_id) VALUES (?, ?)", readingID, dataID)
}

func cbBackfill(h *lsn50DendroHarness, arrayIDs ...string) {
	h.t.Helper()
	if err := h.b.backfillChameleonCalibration(h.t.Context(), arrayIDs); err != nil {
		h.t.Fatal(err)
	}
}

// cbEverything adds the history dirty keys to what a Chameleon uplink can change.
func cbEverything(h *lsn50DendroHarness) string {
	h.t.Helper()
	return lsn50ChameleonEverything(h) + "\n" + fmt.Sprint(daRows(h.t, h.b, "SELECT * FROM sync_history_dirty_keys ORDER BY 1, 2, 3"))
}

func cbDirtyKeys(ids ...int64) string {
	keys := make([]string, len(ids))
	for i, id := range ids {
		keys[i] = fmt.Sprintf(`{"table_name":"device_data","row_key":"DEVICE_DATA|0016C001F1000001|%d",
			"change_kind":"correction","id":%d}`, id, id)
	}
	return "[" + strings.Join(keys, ",") + "]"
}

func cbSame(h *lsn50DendroHarness, query string, before string) {
	h.t.Helper()
	if after := fmt.Sprint(daRows(h.t, h.b, query)); after != before {
		h.t.Errorf("%s changed:\n%s\n%s", query, before, after)
	}
}

func TestChameleonBackfillLinkedRows(t *testing.T) {
	h := newCBHarness(t)
	cbLink(h)
	h.exec("UPDATE chameleon_calibrations SET sensor2_c=1, sensor3_c=2")
	first := cbData(h, lsn50EUI, cbAt)
	second := cbData(h, lsn50EUI, cbAt)
	// The diagnostics are stored in the opposite order of their rows.
	secondReading := cbReading(h, lsn50EUI, cbAt, cbArray, 100000, 60000, 70000)
	firstReading := cbReading(h, lsn50EUI, cbAt, cbArray, 20000, 30000, nil)
	cbJoin(h, firstReading, first)
	cbJoin(h, secondReading, second)
	links := fmt.Sprint(daRows(t, h.b, cbLinks))
	readings := fmt.Sprint(daRows(t, h.b, "SELECT * FROM chameleon_readings ORDER BY id"))
	outbox := fmt.Sprint(daRows(t, h.b, "SELECT * FROM sync_outbox ORDER BY 1, 2"))
	appends := fmt.Sprint(daRows(t, h.b, cbAppends))
	// The fixture is linked: the inserted rows emitted their own events.
	h.rows(`SELECT COUNT(*) > 0 AS n FROM sync_outbox WHERE upper(op) LIKE '%APPENDED%'`, `[{"n":1}]`)
	h.rows(cbDirty, `[]`)

	cbBackfill(h, cbArray)
	h.rows(cbTension, `[{"swt_1":20,"swt_2":31,"swt_3":null},{"swt_1":100,"swt_2":61,"swt_3":72}]`)
	h.rows(cbDirty, cbDirtyKeys(first, second))
	cbSame(h, cbLinks, links)
	cbSame(h, "SELECT * FROM chameleon_readings ORDER BY id", readings)
	cbSame(h, "SELECT * FROM sync_outbox ORDER BY 1, 2", outbox)
	cbSame(h, cbAppends, appends)
}

func TestChameleonBackfillLegacyRows(t *testing.T) {
	const later = "2026-10-08T10:10:00.000Z"
	const none = `{"swt_1":null,"swt_2":null,"swt_3":null}`
	for _, c := range []struct {
		name  string
		setup func(*lsn50DendroHarness)
		want  string
	}{
		{"filled by device and time", func(h *lsn50DendroHarness) {
			cbData(h, lsn50EUI, cbAt)
			cbReading(h, lsn50EUI, cbAt, cbArray, 80000, 30000, 40000)
		}, `{"swt_1":80,"swt_2":30,"swt_3":40}`},
		{"the last diagnostic wins", func(h *lsn50DendroHarness) {
			cbData(h, lsn50EUI, cbAt)
			cbReading(h, lsn50EUI, cbAt, cbArray, 80000, 30000, 40000)
			cbReading(h, lsn50EUI, cbAt, cbArray, 90000, 50000, nil)
		}, `{"swt_1":90,"swt_2":50,"swt_3":null}`},
		{"the last diagnostic wins without resistances", func(h *lsn50DendroHarness) {
			cbData(h, lsn50EUI, cbAt)
			cbReading(h, lsn50EUI, cbAt, cbArray, 80000, 30000, 40000)
			cbReading(h, lsn50EUI, cbAt, cbArray, nil, nil, nil)
		}, none},
		{"a diagnostic linked to another row", func(h *lsn50DendroHarness) {
			owner := cbData(h, lsn50EUI, cbAt)
			cbJoin(h, cbReading(h, lsn50EUI, cbAt, cbArray, 20000, 30000, 40000), owner)
			cbData(h, lsn50EUI, cbAt)
		}, `{"swt_1":20,"swt_2":30,"swt_3":40},` + none},
		{"a linked row and an unlinked diagnostic", func(h *lsn50DendroHarness) {
			row := cbData(h, lsn50EUI, cbAt)
			cbJoin(h, cbReading(h, lsn50EUI, cbAt, cbOtherArray, 20000, 30000, 40000), row)
			cbReading(h, lsn50EUI, cbAt, cbArray, 80000, 30000, 40000)
		}, none},
		{"another device at the same time", func(h *lsn50DendroHarness) {
			cbData(h, lsn50EUI, cbAt)
			cbReading(h, cbOtherEUI, cbAt, cbArray, 80000, 30000, 40000)
		}, none},
		{"another time", func(h *lsn50DendroHarness) {
			cbData(h, lsn50EUI, cbAt)
			cbReading(h, lsn50EUI, later, cbArray, 80000, 30000, 40000)
		}, none},
		{"another array", func(h *lsn50DendroHarness) {
			cbData(h, lsn50EUI, cbAt)
			cbReading(h, lsn50EUI, cbAt, cbOtherArray, 80000, 30000, 40000)
		}, none},
		{"resistances out of range", func(h *lsn50DendroHarness) {
			cbData(h, lsn50EUI, cbAt)
			cbReading(h, lsn50EUI, cbAt, cbArray, 0, 10000000, "not a number")
		}, none},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newCBHarness(t)
			c.setup(h)
			links := fmt.Sprint(daRows(t, h.b, cbLinks))
			cbBackfill(h, cbArray)
			h.rows(cbTension, `[`+c.want+`]`)
			cbSame(h, cbLinks, links)
		})
	}
}

func TestChameleonBackfillIngestThenCalibration(t *testing.T) {
	h := newCBHarness(t)
	cbLink(h)
	h.exec("DELETE FROM chameleon_calibrations")
	for i, ohms := range []int{20000, 100000} {
		h.mustSend(lsn50ChameleonBody("2026-10-08T10:00:00Z", fmt.Sprintf("pending-%d", i), 1000,
			map[string]any{"Chameleon_R1_Ohm_Comp": ohms}))
	}
	h.rows(cbTension, `[{"swt_1":null,"swt_2":null,"swt_3":null},{"swt_1":null,"swt_2":null,"swt_3":null}]`)
	h.rows(`SELECT calibration_status AS status FROM chameleon_readings`, `[{"status":"pending"},{"status":"pending"}]`)

	before := cbEverything(h)
	cbBackfill(h, cbArray)
	if after := cbEverything(h); after != before {
		t.Fatalf("a backfill without a calibration changed the database:\n%s\n%s", before, after)
	}

	lsn50ChameleonCalibrate(h, 0, 1, 0)
	links := fmt.Sprint(daRows(t, h.b, cbLinks))
	outbox := fmt.Sprint(daRows(t, h.b, "SELECT * FROM sync_outbox ORDER BY 1, 2"))
	cbBackfill(h, cbArray)
	h.rows(`SELECT dd.swt_1, dd.swt_2, dd.swt_3, cr.r1_ohm_comp AS r1 FROM chameleon_reading_links l
		JOIN device_data dd ON dd.id = l.device_data_id JOIN chameleon_readings cr ON cr.id = l.chameleon_reading_id
		ORDER BY dd.id`,
		`[{"swt_1":20,"swt_2":30,"swt_3":40,"r1":20000},{"swt_1":100,"swt_2":30,"swt_3":40,"r1":100000}]`)
	h.rows(`SELECT COUNT(*) AS n FROM sync_history_dirty_keys WHERE table_name='device_data'`, `[{"n":2}]`)
	cbSame(h, cbLinks, links)
	cbSame(h, "SELECT * FROM sync_outbox ORDER BY 1, 2", outbox)
}

func TestChameleonBackfillPreservesValues(t *testing.T) {
	for _, column := range []string{"swt_1", "swt_2", "swt_3"} {
		t.Run(column, func(t *testing.T) {
			h := newCBHarness(t)
			cbLink(h)
			// One linked and one unlinked row that each hold a single value.
			linked := cbData(h, lsn50EUI, cbAt)
			cbJoin(h, cbReading(h, lsn50EUI, cbAt, cbArray, 20000, 30000, 40000), linked)
			cbData(h, lsn50EUI, "2026-10-08T10:10:00.000Z")
			cbReading(h, lsn50EUI, "2026-10-08T10:10:00.000Z", cbArray, 20000, 30000, 40000)
			h.exec("UPDATE device_data SET " + column + "=7.5")
			before := cbEverything(h)
			cbBackfill(h, cbArray)
			if after := cbEverything(h); after != before {
				t.Errorf("a partly filled row changed:\n%s\n%s", before, after)
			}
		})
	}
	t.Run("a second run", func(t *testing.T) {
		h := newCBHarness(t)
		cbLink(h)
		linked := cbData(h, lsn50EUI, cbAt)
		cbJoin(h, cbReading(h, lsn50EUI, cbAt, cbArray, 20000, 30000, 40000), linked)
		cbData(h, lsn50EUI, "2026-10-08T10:10:00.000Z")
		cbReading(h, lsn50EUI, "2026-10-08T10:10:00.000Z", cbArray, 80000, nil, nil)
		cbBackfill(h, cbArray)
		h.rows(cbTension, `[{"swt_1":20,"swt_2":30,"swt_3":40},{"swt_1":80,"swt_2":null,"swt_3":null}]`)
		// A second update would reset the dirty key that was sent in between.
		h.exec("UPDATE sync_history_dirty_keys SET status='sent', changed_at='2026-01-01T00:00:00.000Z'")
		before := cbEverything(h)
		cbBackfill(h, cbArray)
		if after := cbEverything(h); after != before {
			t.Errorf("a second backfill changed the database:\n%s\n%s", before, after)
		}
	})
}

func TestChameleonBackfillArrayIDs(t *testing.T) {
	seed := func(t *testing.T) *lsn50DendroHarness {
		t.Helper()
		h := newCBHarness(t)
		cbData(h, lsn50EUI, cbAt)
		cbReading(h, lsn50EUI, cbAt, cbArray, 20000, 30000, 40000)
		cbData(h, cbOtherEUI, cbAt)
		cbReading(h, cbOtherEUI, cbAt, cbOtherArray, 50000, 60000, 70000)
		return h
	}
	const none = `{"swt_1":null,"swt_2":null,"swt_3":null}`
	const first = `{"swt_1":20,"swt_2":30,"swt_3":40}`
	calibrateOther := `INSERT INTO chameleon_calibrations (array_id, sensor_id, sensor1_a, sensor1_b, sensor1_c, sensor2_a,
		sensor2_b, sensor2_c, sensor3_a, sensor3_b, sensor3_c, source, fetched_at)
		VALUES ('` + cbOtherArray + `','S-TEST-2',0,1,0,0,1,0,0,1,0,'test','2026-01-01')`
	// A canceled context fails any transaction, so only no transaction passes.
	t.Run("an empty list opens no transaction", func(t *testing.T) {
		h := seed(t)
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if err := h.b.backfillChameleonCalibration(ctx, nil); err != nil {
			t.Fatal(err)
		}
		if err := h.b.backfillChameleonCalibration(ctx, []string{cbArray}); err == nil {
			t.Fatal("expected the canceled context to fail the transaction")
		}
		h.rows(cbTension, `[`+none+`,`+none+`]`)
	})
	for _, c := range []struct {
		name string
		ids  []string
		want string
	}{
		{"invalid ids", []string{"", "not-an-array-id", cbArray + "00", " " + cbArray}, none + `,` + none},
		{"lower case, repeated and invalid beside it", []string{"not-an-array-id", strings.ToLower(cbArray), cbArray},
			first + `,` + none},
		{"an array without a calibration", []string{cbOtherArray, cbArray}, first + `,` + none},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := seed(t)
			cbBackfill(h, c.ids...)
			h.rows(cbTension, `[`+c.want+`]`)
		})
	}
	t.Run("two calibrated arrays", func(t *testing.T) {
		h := seed(t)
		h.exec(calibrateOther)
		cbBackfill(h, cbArray, cbOtherArray)
		h.rows(cbTension, `[`+first+`,{"swt_1":50,"swt_2":60,"swt_3":70}]`)
	})
}

func TestChameleonBackfillRollback(t *testing.T) {
	const none = `{"swt_1":null,"swt_2":null,"swt_3":null}`
	for _, c := range []struct {
		name   string
		linked bool
	}{{"a linked row of the second array", true}, {"an unlinked row of the second array", false}} {
		t.Run(c.name, func(t *testing.T) {
			h := newCBHarness(t)
			cbLink(h)
			h.exec(`INSERT INTO chameleon_calibrations (array_id, sensor_id, sensor1_a, sensor1_b, sensor1_c, sensor2_a,
				sensor2_b, sensor2_c, sensor3_a, sensor3_b, sensor3_c, source, fetched_at)
				VALUES ('` + cbOtherArray + `','S-TEST-2',0,1,0,0,1,0,0,1,0,'test','2026-01-01')`)
			// The first array has a linked and an unlinked row, both written first.
			linked := cbData(h, lsn50EUI, cbAt)
			cbJoin(h, cbReading(h, lsn50EUI, cbAt, cbArray, 20000, 30000, 40000), linked)
			unlinked := cbData(h, lsn50EUI, "2026-10-08T10:10:00.000Z")
			cbReading(h, lsn50EUI, "2026-10-08T10:10:00.000Z", cbArray, 80000, 30000, 40000)
			refused := cbData(h, cbOtherEUI, cbAt)
			reading := cbReading(h, cbOtherEUI, cbAt, cbOtherArray, 50000, 60000, 70000)
			if c.linked {
				cbJoin(h, reading, refused)
			}
			h.exec(fmt.Sprintf(`CREATE TRIGGER test_reject BEFORE UPDATE ON device_data WHEN OLD.id = %d
				BEGIN SELECT RAISE(ABORT,'test rejection'); END`, refused))
			before := cbEverything(h)
			err := h.b.backfillChameleonCalibration(t.Context(), []string{cbArray, cbOtherArray})
			if err == nil || !strings.Contains(err.Error(), "test rejection") {
				t.Fatalf("expected the rejection, got %v", err)
			}
			if after := cbEverything(h); after != before {
				t.Errorf("a failed backfill changed the database:\n%s\n%s", before, after)
			}
			h.rows(cbTension, `[`+none+`,`+none+`,`+none+`]`)
			h.rows(cbDirty, `[]`)

			h.exec("DROP TRIGGER test_reject")
			cbBackfill(h, cbArray, cbOtherArray)
			h.rows(cbTension, `[{"swt_1":20,"swt_2":30,"swt_3":40},{"swt_1":80,"swt_2":30,"swt_3":40},
				{"swt_1":50,"swt_2":60,"swt_3":70}]`)
			h.rows(cbDirty, cbDirtyKeys(linked, unlinked, refused))
		})
	}
}
