package main

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"osi-edge/internal/jsdate"
	"osi-edge/internal/jsvalue"
)

type journalPlotBoundaryReader struct {
	farmReadQueries
	commit func(context.Context) error
}

func (r *journalPlotBoundaryReader) QueryContext(ctx context.Context, query string, args ...any) (*farmRows, error) {
	if r.commit != nil && strings.HasPrefix(query, "SELECT cc.cycle_uuid,") {
		if err := r.commit(ctx); err != nil {
			return nil, err
		}
		r.commit = nil
	}
	return r.farmReadQueries.QueryContext(ctx, query, args...)
}

func TestJournalPlotsSharedReadBoundary(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	db, err := openDB(copySeed(t, t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var fixture struct{ Steps []struct{ SQL string } }
	if err := json.Unmarshal(readFixture(t, "../../../harness/scenarios/wp15-journal-plots.json"), &fixture); err != nil {
		t.Fatal(err)
	}
	for _, step := range fixture.Steps {
		if step.SQL != "" {
			if _, err := db.ExecContext(ctx, step.SQL); err != nil {
				t.Fatal(err)
			}
		}
	}

	zone, err := time.LoadLocation("Pacific/Auckland")
	if err != nil {
		t.Fatal(err)
	}
	oldZone := jsdate.ConfiguredProcessZone()
	jsdate.SetProcessZone(zone)
	defer jsdate.SetProcessZone(oldZone)
	at := time.Date(2026, 5, 31, 12, 30, 0, 0, time.UTC)
	day := journalPlotDay(at)
	if day != "2026-06-01" {
		t.Fatalf("gateway local day = %s, want 2026-06-01", day)
	}
	const plotID = "53020000-0000-4000-8000-000000000001"
	crops, err := journalPlotActiveCrops(ctx, db, storedOf(plotID), day)
	if err != nil || len(crops.List) != 3 || crops.List[0].Get("seeded_on").MustString() != day {
		t.Fatalf("boundary crops = %+v, err = %v", crops, err)
	}

	write := string(readFixture(t, "../../../harness/fixtures/wp15-plots-projection-writer.sql"))
	q := &journalPlotBoundaryReader{farmReadQueries: db, commit: func(ctx context.Context) error {
		return db.withImmediateTx(ctx, func(conn *farmConn) error {
			_, err := conn.ExecContext(ctx, write)
			return err
		})
	}}
	b := &backend{db: db}
	owner := storedOf("53010000-0000-4000-8000-000000000001")
	principal := journalReadPrincipal{userID: 5301, owner: owner, actor: owner.jsString(), gateway: "0016C001F1000001"}
	page, err := b.listJournalPlots(ctx, q, principal, false)
	if err != nil {
		t.Fatal(err)
	}
	if q.commit != nil {
		t.Fatal("writer was never called")
	}
	fresh, err := b.listJournalPlots(ctx, db, principal, false)
	if err != nil {
		t.Fatal(err)
	}
	trace := func(page jsvalue.Value) string {
		for _, plot := range page.Get("plots").List {
			if plot.Get("plot_uuid").MustString() == plotID {
				return fmt.Sprintf("%s/%s/%t", plot.Get("settings").Get("layout_code").MustString(),
					plot.Get("active_crop_cycles").List[0].Get("variety").MustString(), plot.Get("zone_has_weather_source").Bool)
			}
		}
		t.Fatal("fixture Alpha plot missing")
		return ""
	}
	a, z := trace(page), trace(fresh)
	if a != "fixture-layout/after-change/false" || z != "changed-layout/after-change/false" {
		t.Fatalf("mixed read=%s fresh=%s", a, z)
	}
	t.Logf("WP15-PLOTS-BOUNDARY local-day=%s first=%s fresh=%s", day, a, z)
}
