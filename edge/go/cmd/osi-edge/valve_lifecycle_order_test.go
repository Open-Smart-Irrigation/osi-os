package main

import (
	"context"
	"strings"
	"testing"

	"osi-edge/internal/jsvalue"
)

// push.js lifecycleScheduleSort is a stable localeCompare sort. The expected
// order below is Node 22's ['...'].sort((a, b) => a.localeCompare(b)) for
// UUID-shaped values that differ only in case: lower case first.
func TestLifecycleScheduleOrderMatchesLocaleCompare(t *testing.T) {
	db, err := openTestFarmDB("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := context.Background()
	if _, err := db.ExecContext(ctx, "CREATE TABLE valve_schedules(schedule_uuid TEXT UNIQUE, device_eui TEXT, deleted_at TEXT)"); err != nil {
		t.Fatal(err)
	}
	inserted := []string{
		"0B8F6A3E-6C1A-4F61-9A43-2F1D8B3E9C21",
		"1a000000-0000-4000-8000-000000000000",
		"0b8F6a3e-6c1a-4f61-9a43-2f1d8b3e9c21",
		"0b8f6a3e-6c1a-4f61-9a43-2f1d8b3e9c21",
		"0B8f6a3e-6c1a-4f61-9a43-2f1d8b3e9c21",
	}
	for _, id := range inserted {
		if _, err := db.ExecContext(ctx, "INSERT INTO valve_schedules VALUES (?, 'A840410000000001', NULL)", id); err != nil {
			t.Fatal(err)
		}
	}
	rows, err := queryZones(ctx, db, "SELECT schedule_uuid FROM valve_schedules WHERE UPPER(device_eui)=? AND deleted_at IS NULL"+
		" ORDER BY schedule_uuid COLLATE NOCASE, schedule_uuid DESC", "A840410000000001")
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, row := range rows {
		got = append(got, row.Get("schedule_uuid").MustString())
	}
	want := []string{
		"0b8f6a3e-6c1a-4f61-9a43-2f1d8b3e9c21",
		"0b8F6a3e-6c1a-4f61-9a43-2f1d8b3e9c21",
		"0B8f6a3e-6c1a-4f61-9a43-2f1d8b3e9c21",
		"0B8F6A3E-6C1A-4F61-9A43-2F1D8B3E9C21",
		"1a000000-0000-4000-8000-000000000000",
	}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("order = %q\nwant    %q", got, want)
	}
}

// The order below is Node 20.18.3's (the oracle's, ICU 75.1, locale en-US)
// [...].sort((a, b) => a.localeCompare(b)) for values outside the UUID
// alphabet: a leading NUL or BOM is ignorable, punctuation and spaces sort
// before digits, digits before letters.
func TestLifecycleScheduleSortIsLocaleCompare(t *testing.T) {
	want := []string{
		"\u0009ceaa2200-0000-4000-8000-000000000002",
		"\u00a0lead",
		"[bracket",
		"~tilde",
		"0b8f6a3e-6c1a-4f61-9a43-2f1d8b3e9c21",
		"10",
		"9",
		"a_b",
		"a-b",
		"ab",
		"ceaa2200 0000",
		"ceaa2200_0000",
		"ceaa2200-0000-4000-8000-000000000001",
		"Ceaa2200-0000-4000-8000-000000000001",
		"CEAA2200-0000-4000-8000-000000000001",
		"ceaa2200.0000",
		"\ufefffeff",
		"\u0000synthetic-review-weekly",
		"synthetic-review-weekly2",
		"zz-e",
		"zz-\u00e9",
		"zz-f",
	}
	rows := make([]jsvalue.Value, len(want))
	for i := range want {
		rows[i] = jsvalue.Obj(jsvalue.Property("schedule_uuid", jsvalue.Str(want[len(want)-1-i])))
	}
	lifecycleScheduleSort(rows)
	for i, row := range rows {
		if got := row.Get("schedule_uuid").MustString(); got != want[i] {
			t.Fatalf("position %d = %q, want %q", i, got, want[i])
		}
	}
}
