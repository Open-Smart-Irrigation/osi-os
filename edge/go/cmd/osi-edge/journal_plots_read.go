package main

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"time"

	"osi-edge/internal/httpbody"
	"osi-edge/internal/jsdate"
	"osi-edge/internal/jsvalue"
)

func init() {
	registerWithCatch("GET", "/api/journal/plots", (*backend).getJournalPlots, journalReadCatch)
}

func (b *backend) getJournalPlots(w http.ResponseWriter, r *http.Request, _ params, _ httpbody.Body) {
	b.serveJournalPlots(w, r, false)
}

func (b *backend) serveJournalPlots(w http.ResponseWriter, r *http.Request, userSurface bool) {
	ctx := r.Context()
	principal, ok := b.admitJournal(w, r, userSurface)
	if !ok {
		return
	}
	if r.Method != http.MethodGet || requestTargetPath(r) != "/api/journal/plots" {
		sendJournalNotFound(w)
		return
	}
	// Factory listPlots uses individual reads on its shared DatabaseFacade.
	body, err := b.listJournalPlots(ctx, b.db, principal, scopedAccess())
	if err != nil {
		var problem *journalReadProblem
		if errors.As(err, &problem) {
			sendJournalProblem(w, *problem)
		} else {
			sendJournalProblem(w, journalReadError)
		}
		return
	}
	sendJournalJSON(w, 200, body)
}

func (b *backend) listJournalPlots(ctx context.Context, q farmReadQueries, p journalReadPrincipal, scoped bool) (jsvalue.Value, error) {
	const settingsJoin = "SELECT p.*,s.layout_code,s.context_json,s.updated_at AS settings_updated_at," +
		"s.updated_by_principal_uuid,s.sync_version AS settings_sync_version " +
		"FROM journal_plots AS p JOIN journal_plot_settings AS s ON s.plot_uuid=p.plot_uuid"
	query := settingsJoin + " WHERE p.gateway_device_eui=? AND p.deleted_at IS NULL"
	args := []any{p.gateway}
	if scoped {
		scope, err := b.resolveScopeWithInvalidationRetry(ctx, q, storedOf(p.actor))
		if err != nil {
			return jsvalue.Value{}, journalScopeFailure(err)
		}
		if scope.disabled {
			return jsvalue.Value{}, &journalReadProblem{403, "forbidden", "Account is disabled"}
		}
	} else {
		query = settingsJoin + " LEFT JOIN irrigation_zones AS z ON z.zone_uuid=p.zone_uuid AND z.deleted_at IS NULL " +
			"WHERE p.owner_user_uuid=? AND p.gateway_device_eui=? AND p.deleted_at IS NULL " +
			"AND (p.zone_uuid IS NULL OR (z.user_id=? AND (z.gateway_device_eui=? OR z.gateway_device_eui IS NULL)))"
		args = []any{p.owner.arg(), p.gateway, p.userID, p.gateway}
	}
	rows, err := queryZones(ctx, q, query+" ORDER BY p.plot_code,p.plot_uuid", args...)
	if err != nil {
		return jsvalue.Value{}, err
	}

	// Promise.all queues the crop queries before their weather continuations.
	today := journalPlotDay(time.Now())
	crops := make([]jsvalue.Value, len(rows))
	for i, row := range rows {
		crops[i], err = journalPlotActiveCrops(ctx, q, storedOfJS(row.Get("plot_uuid")), today)
		if err != nil {
			return jsvalue.Value{}, err
		}
	}
	plots := make([]jsvalue.Value, len(rows))
	for i, row := range rows {
		weather, err := journalPlotHasWeather(ctx, q, storedOfJS(row.Get("zone_uuid")), p, scoped)
		if err != nil {
			return jsvalue.Value{}, err
		}
		plots[i] = journalPlotDTO(row, crops[i], weather)
	}
	return jsvalue.Obj(jsvalue.Property("plots", jsvalue.Arr(plots...))), nil
}

func journalPlotDay(at time.Time) string {
	return at.In(jsdate.ProcessZone()).Format(time.DateOnly)
}

func journalPlotActiveCrops(ctx context.Context, q farmReadQueries, plot storedValue, today string) (jsvalue.Value, error) {
	if !plot.notNull() {
		return jsvalue.Arr(), nil
	}
	rows, err := queryZones(ctx, q, "SELECT cc.cycle_uuid,cc.crop_code,cc.variety,cc.starts_on,cc.opened_by_entry_uuid "+
		"FROM journal_crop_cycle_plots AS ccp "+
		"JOIN journal_crop_cycles AS cc ON cc.cycle_uuid=ccp.cycle_uuid AND cc.deleted_at IS NULL "+
		"WHERE ccp.plot_uuid=? AND ccp.ends_on IS NULL AND cc.starts_on<=? "+
		"ORDER BY cc.starts_on DESC,cc.cycle_uuid", plot.arg(), today)
	if err != nil {
		return jsvalue.Value{}, err
	}
	crops := make([]jsvalue.Value, len(rows))
	for i, row := range rows {
		crops[i] = jsvalue.Obj(
			jsvalue.Property("cycle_uuid", row.Get("cycle_uuid")),
			jsvalue.Property("crop_code", row.Get("crop_code")),
			jsvalue.Property("variety", storedOfJS(row.Get("variety")).json()),
			jsvalue.Property("seeded_on", row.Get("starts_on")),
			jsvalue.Property("opened_by_entry_uuid", row.Get("opened_by_entry_uuid")),
		)
	}
	return jsvalue.Arr(crops...), nil
}

func journalPlotHasWeather(ctx context.Context, q farmReadQueries, zone storedValue, p journalReadPrincipal, scoped bool) (bool, error) {
	if !zone.truthy() {
		return false, nil
	}
	query := "SELECT 1 FROM irrigation_zones AS z " +
		"JOIN devices AS d ON (d.irrigation_zone_id=z.id OR EXISTS (" +
		"SELECT 1 FROM weather_station_zones AS wsz WHERE wsz.deveui=d.deveui AND wsz.zone_id=z.id" +
		")) WHERE z.zone_uuid=?"
	args := []any{zone.arg()}
	if !scoped {
		query += " AND z.user_id=?"
		args = append(args, p.userID)
	}
	query += " AND (z.gateway_device_eui=? OR z.gateway_device_eui IS NULL)" +
		" AND z.deleted_at IS NULL AND d.deleted_at IS NULL AND UPPER(d.type_id)='SENSECAP_S2120' LIMIT 1"
	args = append(args, p.gateway)
	var one int
	err := q.QueryRowContext(ctx, query, args...).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

func journalPlotDTO(row, crops jsvalue.Value, weather bool) jsvalue.Value {
	area := storedOfJS(row.Get("area_m2"))
	areaValue := jsvalue.Nil()
	if area.notNull() {
		areaValue = jsvalue.Num(area.number())
	}
	return jsvalue.Obj(
		jsvalue.Property("contract_version", jsvalue.Num(1)),
		jsvalue.Property("plot_uuid", row.Get("plot_uuid")),
		jsvalue.Property("plot_code", row.Get("plot_code")),
		jsvalue.Property("name", storedOfJS(row.Get("name")).json()),
		jsvalue.Property("zone_uuid", storedOfJS(row.Get("zone_uuid")).json()),
		jsvalue.Property("station_code", storedOfJS(row.Get("station_code")).json()),
		jsvalue.Property("crop_hint", storedOfJS(row.Get("crop_hint")).json()),
		jsvalue.Property("area_m2", areaValue),
		jsvalue.Property("active", jsvalue.Num(storedOfJS(row.Get("active")).number())),
		jsvalue.Property("sync_version", jsvalue.Num(storedOfJS(row.Get("sync_version")).number())),
		jsvalue.Property("owner_user_uuid", row.Get("owner_user_uuid")),
		jsvalue.Property("gateway_device_eui", row.Get("gateway_device_eui")),
		jsvalue.Property("created_at", row.Get("created_at")),
		jsvalue.Property("updated_at", row.Get("updated_at")),
		jsvalue.Property("deleted_at", storedOfJS(row.Get("deleted_at")).json()),
		jsvalue.Property("active_crop_cycles", crops),
		jsvalue.Property("zone_has_weather_source", jsvalue.Bool(weather)),
		jsvalue.Property("settings", jsvalue.Obj(
			jsvalue.Property("layout_code", row.Get("layout_code")),
			jsvalue.Property("updated_at", row.Get("settings_updated_at")),
			jsvalue.Property("updated_by_principal_uuid", row.Get("updated_by_principal_uuid")),
			jsvalue.Property("sync_version", jsvalue.Num(storedOfJS(row.Get("settings_sync_version")).number())),
			jsvalue.Property("context_json", storedOfJS(row.Get("context_json")).json()),
		)),
	)
}
