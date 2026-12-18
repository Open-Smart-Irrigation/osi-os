package main

// GET /api/irrigation-zones/:zone_id/environment-summary: the port of
// zone-env-fn (osi-zone-env/http-facade.js) at e1274a8c.
//
// The Node handler's per-request ALTER/CREATE block is left to the ordered
// migrations. The route writes only the current-weather and forecast
// refreshes and the OSI Server bundle, and only with backend.forecastHTTP set.
// Without it the shared summary comes from zone_shared_environment, with the
// answers Node gives when a fetch fails.

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"net/http"
	"strconv"
	"time"

	"osi-edge/internal/auth"
	"osi-edge/internal/httpbody"
	"osi-edge/internal/jsdate"
	"osi-edge/internal/jsvalue"
)

func init() {
	registerWithCatch("GET", "/api/irrigation-zones/:zone_id/environment-summary", (*backend).readZoneEnvironment,
		func(w http.ResponseWriter, err *jsvalue.JSError) {
			zoneEnvError(w, http.StatusInternalServerError, err.Message)
		})
	register("OPTIONS", "/api/irrigation-zones/:zone_id/environment-summary", (*backend).zoneEnvOptions)
}

func (b *backend) zoneEnvOptions(w http.ResponseWriter, _ *http.Request, _ params, _ httpbody.Body) {
	zoneEnvHeaders(w)
	w.WriteHeader(http.StatusNoContent)
}

func zoneEnvHeaders(w http.ResponseWriter) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.Header().Set("Access-Control-Allow-Methods", "GET,PUT,POST,DELETE,OPTIONS")
	w.Header().Set("Access-Control-Allow-Headers", "Authorization,Content-Type")
}

func zoneEnvError(w http.ResponseWriter, status int, text string) {
	zoneEnvHeaders(w)
	sendJSON(w, status, jsvalue.Obj(jsvalue.Property("error", jsvalue.Str(text))))
}

// zoneEnvID is parseInt(raw, 10): this route, unlike its neighbours, accepts
// a numeric prefix ("7abc" and "7.5" are zone 7).
func zoneEnvID(raw string) (float64, bool) {
	n, err := strconv.ParseFloat(zoneIDPrefix.FindString(jsvalue.Trim(raw)), 64)
	return n, err == nil && !math.IsInf(n, 0)
}

func (b *backend) readZoneEnvironment(w http.ResponseWriter, r *http.Request, path params, _ httpbody.Body) {
	session, failure := b.zoneBearer(r)
	if failure != nil {
		if signedNullPayload(failure) {
			zoneEnvError(w, http.StatusInternalServerError, nullPayloadMessage)
		} else {
			zoneEnvError(w, failure.Status, failure.Message)
		}
		return
	}
	id, valid := zoneEnvID(path["zone_id"])
	if !valid {
		zoneEnvError(w, http.StatusBadRequest, "Invalid zone ID")
		return
	}
	summary, problem := b.zoneEnvSummary(r.Context(), session, id, time.Now())
	if problem != nil {
		zoneEnvError(w, problem.status, problem.text)
		return
	}
	zoneEnvHeaders(w)
	sendJSON(w, http.StatusOK, summary)
}

// zoneEnvAccess is the scoped W1 read rule: reads are account-wide, a zone
// without a live UUID is missing, and the account must be enabled.
func (b *backend) zoneEnvAccess(ctx context.Context, session auth.Session, id float64) *zoneFailure {
	var userUUID, zoneUUID storedValue
	err := b.db.QueryRowContext(ctx, "SELECT user_uuid FROM users WHERE id = ? AND username = ?",
		session.UserID, session.Username.MustString()).Scan(&userUUID)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && !userUUID.truthy()) {
		return &zoneFailure{http.StatusForbidden, "forbidden"}
	}
	if err != nil {
		return &zoneFailure{http.StatusInternalServerError, zoneDBMessage(err)}
	}
	err = b.db.QueryRowContext(ctx, "SELECT zone_uuid FROM irrigation_zones WHERE id = ? AND deleted_at IS NULL", id).Scan(&zoneUUID)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && !zoneUUID.truthy()) {
		return &zoneFailure{http.StatusNotFound, "zone not found"}
	}
	if err != nil {
		return &zoneFailure{http.StatusInternalServerError, zoneDBMessage(err)}
	}
	if problem := b.assertEnabledAccount(ctx, userUUID); problem != nil {
		return &zoneFailure{problem.status, problem.message}
	}
	return nil
}

// zoneEnvRows reads rows as node-sqlite3 objects: a repeated column name
// keeps its first position and its last value.
func (b *backend) zoneEnvRows(ctx context.Context, query string, args ...any) ([]jsvalue.Value, error) {
	rows, err := queryZones(ctx, b.db, query, args...)
	if err != nil {
		return nil, err
	}
	for i, row := range rows {
		merged := jsvalue.Obj()
		for _, field := range row.Fields {
			merged.Set(field)
		}
		rows[i] = merged
	}
	return rows, nil
}

// zoneEnvRow is rows[0], Undefined when there is none.
func (b *backend) zoneEnvRow(ctx context.Context, query string, args ...any) (jsvalue.Value, error) {
	rows, err := b.zoneEnvRows(ctx, query, args...)
	if err != nil || len(rows) == 0 {
		return jsvalue.Value{}, err
	}
	return rows[0], nil
}

const zoneEnvDeviceSelect = `SELECT d.deveui,d.name,d.type_id,d.rain_gauge_enabled,d.flow_meter_enabled,latest.recorded_at,latest.*
	FROM devices d
	LEFT JOIN (
		SELECT dd1.* FROM device_data dd1
		JOIN (SELECT deveui,MAX(recorded_at) AS max_time FROM device_data GROUP BY deveui) latest
		ON dd1.deveui = latest.deveui AND dd1.recorded_at = latest.max_time
	) latest ON latest.deveui = d.deveui `

func (b *backend) zoneEnvDevices(ctx context.Context, session auth.Session, id float64, scoped bool) ([]jsvalue.Value, error) {
	owner, args := "", []any{id}
	if !scoped {
		owner, args = " AND d.user_id=?", []any{id, session.UserID}
	}
	devices, err := b.zoneEnvRows(ctx, zoneEnvDeviceSelect+"WHERE d.irrigation_zone_id=?"+owner+
		" AND d.deleted_at IS NULL ORDER BY d.created_at ASC", args...)
	if err != nil {
		return nil, err
	}
	// Weather stations assigned to the zone through weather_station_zones.
	stations, err := b.zoneEnvRows(ctx, zoneEnvDeviceSelect+
		"WHERE d.deveui IN (SELECT deveui FROM weather_station_zones WHERE zone_id=?) AND d.deleted_at IS NULL", id)
	return append(devices, stations...), err
}

func (b *backend) zoneEnvSummary(ctx context.Context, session auth.Session, id float64, now time.Time) (jsvalue.Value, *zoneFailure) {
	none := jsvalue.Value{}
	scoped := scopedAccess()
	if scoped {
		if problem := b.zoneEnvAccess(ctx, session, id); problem != nil {
			return none, problem
		}
	}
	fail := func(err error) (jsvalue.Value, *zoneFailure) {
		return none, &zoneFailure{http.StatusInternalServerError, zoneDBMessage(err)}
	}

	owner, args := "", []any{id}
	if !scoped {
		owner, args = " AND iz.user_id=?", []any{id, session.UserID}
	}
	zone, err := b.zoneEnvRow(ctx, `SELECT iz.id,iz.name,iz.zone_uuid,iz.timezone,iz.latitude,iz.longitude,iz.gateway_device_eui,
		iz.phenological_stage,iz.stage_started_on,iz.crop_type,iz.area_m2,iz.irrigation_efficiency_pct,
		COALESCE(iz.scheduling_mode,'local') AS scheduling_mode,
		(SELECT trigger_metric FROM irrigation_schedules WHERE irrigation_zone_id = iz.id ORDER BY id DESC LIMIT 1) AS schedule_trigger_metric,
		gl.latitude AS gateway_latitude,gl.longitude AS gateway_longitude
		FROM irrigation_zones iz
		LEFT JOIN gateway_locations gl ON gl.gateway_device_eui = iz.gateway_device_eui
		WHERE iz.id=?`+owner+" AND iz.deleted_at IS NULL LIMIT 1", args...)
	if err != nil {
		return fail(err)
	}
	if !zone.Truthy() {
		return none, &zoneFailure{http.StatusNotFound, "Zone not found"}
	}
	devices, err := b.zoneEnvDevices(ctx, session, id, scoped)
	if err != nil {
		return fail(err)
	}

	p := jsvalue.Property
	nowIso := jsdate.ISOString(now)
	location := zoneEnvLocation(zone)
	local := zoneEnvLocal(devices, now)
	online := b.zoneEnvOnline(ctx, id, location, now)
	forecast := b.zoneEnvForecast(ctx, id, location, zone, now)
	cache, err := b.zoneEnvCache(ctx, id, zoneEnvForecastKey)
	if err != nil {
		return fail(err)
	}
	agronomic := zoneEnvAgronomic(local, online, forecast, zone, cache, now)
	water, err := b.zoneEnvWater(ctx, id, zone, devices, local, agronomic, forecast, cache.payload, now)
	if err != nil {
		return fail(err)
	}

	link, err := b.zoneEnvLinked(ctx, session)
	if err != nil {
		return fail(err)
	}
	shared, err := b.zoneEnvShared(ctx, zone.Get("zone_uuid"))
	if err != nil {
		return fail(err)
	}
	schedulingMode := zoneEnvSchedulingMode(zone.Get("scheduling_mode"))
	choice := zoneEnvChooseShared(shared, link.server != "", zone, now)
	if b.forecastHTTP != nil && link.server != "" && choice.mode != "shared_server" {
		shared, choice = b.zoneEnvRefreshShared(ctx, id, zone, link, shared, choice, nowIso)
	}

	head := []jsvalue.Field{p("latitude", location.latitude), p("longitude", location.longitude),
		p("timezone", jsvalue.Str(location.timezone)), p("source", jsvalue.Str(location.source))}
	if !choice.summary.Truthy() || (choice.summary.Kind != jsvalue.Object && choice.summary.Kind != jsvalue.Array) {
		label := "Local fallback"
		if choice.mode == "unlinked_local" {
			label = "Local environment"
		}
		return jsvalue.Obj(
			p("zoneId", zone.Get("id")),
			p("zoneName", zoneEnvOr(zone.Get("name"), jsvalue.Nil())),
			p("generatedAt", jsvalue.Str(nowIso)),
			p("location", jsvalue.Obj(head...)),
			p("water", water),
			p("local", local),
			p("online", online),
			p("agronomic", agronomic),
			p("forecast", forecast),
			p("display", zoneEnvDisplay(choice.mode, schedulingMode, label, jsvalue.Nil(),
				water.Get("observedAt"), shared.lastReceivedAt, choice.reason)),
			p("drift", jsvalue.Nil()),
		), nil
	}

	summary := choice.summary
	display := summary.Get("display")
	zoneID := summary.Get("zoneId")
	if zoneEnvNullish(zoneID) {
		zoneID = zone.Get("id")
	}
	label := "Local fallback"
	if choice.mode == "shared_server" || choice.mode == "shared_server_stale" {
		label = "OSI Server"
	}
	return jsvalue.Obj(
		p("zoneId", jsvalue.Num(zoneID.MustNumber())),
		p("zoneName", zoneEnvOr(summary.Get("zoneName"), zone.Get("name"), jsvalue.Nil())),
		p("generatedAt", jsvalue.Str(nowIso)),
		p("location", zoneEnvOr(summary.Get("location"), jsvalue.Obj(head...))),
		p("water", zoneEnvOverlayWater(summary.Get("water"), water)),
		p("local", local),
		p("online", zoneEnvOr(summary.Get("online"), online)),
		p("agronomic", zoneEnvOr(summary.Get("agronomic"), agronomic)),
		p("forecast", zoneEnvOr(summary.Get("forecast"), forecast)),
		p("display", zoneEnvDisplay(choice.mode, schedulingMode, label,
			zoneEnvOr(zoneEnvTrim(display.Get("sharedGeneratedAt")), zoneEnvTrim(summary.Get("generatedAt")),
				shared.generatedAt, jsvalue.Str(nowIso)),
			zoneEnvOr(zoneEnvTrim(display.Get("sharedObservedAt")), shared.observedAt,
				summary.Get("water").Get("observedAt"), jsvalue.Nil()),
			zoneEnvOr(shared.lastReceivedAt, zoneEnvTrim(display.Get("lastReceivedAt")), jsvalue.Str(nowIso)),
			zoneEnvOr(choice.reason, zoneEnvTrim(display.Get("fallbackReason"))))),
		p("drift", zoneEnvDrift(zone, water, summary.Get("water"), schedulingMode)),
	), nil
}
