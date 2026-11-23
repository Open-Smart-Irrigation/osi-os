package main

import (
	"context"
	"database/sql"
	"errors"
	"log"
	"net/http"
	"time"

	"osi-edge/internal/auth"
	"osi-edge/internal/httpbody"
	"osi-edge/internal/jsvalue"
)

func init() {
	registerWithCatch("GET", "/api/valves", (*backend).listValves, valveAPICoercionCatch)
	registerWithCatch("POST", "/api/valve/:deveui/cancel", (*backend).cancelValve, cancelCoercionCatch)
	registerWithCatch("POST", "/api/v1/valves/:deveui/cancel", (*backend).cancelValve, cancelCoercionCatch)
}

func (b *backend) valveScope(ctx context.Context, session auth.Session, eui string, mutate bool) (int, string) {
	var userUUID, disabled sql.NullString
	var role string
	err := b.db.QueryRowContext(ctx, `SELECT user_uuid, role, disabled_at FROM users WHERE id=? AND username=?`,
		session.UserID, session.Username.MustString()).Scan(&userUUID, &role, &disabled)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && userUUID.String == "") {
		return 401, "Unauthorized"
	}
	if err != nil {
		log.Printf("valve scope user: %v", err)
		return 500, "unable to resolve scope"
	}
	if disabled.String != "" {
		return 403, "Forbidden"
	}
	if eui != "" {
		var allowed bool
		err = b.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM devices d
			JOIN irrigation_zones z ON z.id=d.irrigation_zone_id AND z.deleted_at IS NULL
			WHERE d.deveui=? AND d.deleted_at IS NULL AND z.zone_uuid IS NOT NULL
			AND (z.user_id=? OR EXISTS(SELECT 1 FROM user_zone_assignments a
				WHERE a.zone_uuid=z.zone_uuid AND a.user_uuid=? AND a.deleted_at IS NULL)))`,
			eui, session.UserID, userUUID).Scan(&allowed)
		if err != nil {
			log.Printf("valve scope device: %v", err)
			return 500, "unable to resolve scope"
		}
		if !allowed {
			return 404, "device not found"
		}
	}
	if mutate && role != "admin" && role != "researcher" {
		return 403, "Forbidden"
	}
	return 0, ""
}

const valveListSQL = `
	SELECT d.deveui, d.name, d.irrigation_zone_id, z.name, z.zone_uuid, z.timezone,
		d.current_state, d.target_state, COALESCE(s.strega_generation,'GEN1'),
		COALESCE(s.flow_rate_lpm,c.measured_flow_rate_lpm),
		CASE WHEN s.flow_rate_lpm IS NOT NULL THEN COALESCE(s.flow_rate_source,'estimated')
		     WHEN c.measured_flow_rate_lpm IS NOT NULL THEN 'zone' END,
		s.default_open_minutes, COALESCE(s.scheduler_status,'ACTIVE'), s.skip_today_date,
		(SELECT MAX(recorded_at) FROM device_data WHERE deveui=d.deveui),
		(SELECT ambient_temperature FROM device_data WHERE deveui=d.deveui AND ambient_temperature IS NOT NULL
			AND recorded_at >= strftime('%Y-%m-%dT%H:%M:%fZ','now','-7 day') ORDER BY recorded_at DESC LIMIT 1),
		(SELECT relative_humidity FROM device_data WHERE deveui=d.deveui AND relative_humidity IS NOT NULL
			AND recorded_at >= strftime('%Y-%m-%dT%H:%M:%fZ','now','-7 day') ORDER BY recorded_at DESC LIMIT 1),
		(SELECT MAX(recorded_at) FROM device_data WHERE deveui=d.deveui AND (ambient_temperature IS NOT NULL OR relative_humidity IS NOT NULL)
			AND recorded_at >= strftime('%Y-%m-%dT%H:%M:%fZ','now','-7 day')),
		(SELECT reconciliation_state FROM valve_actuation_expectations WHERE device_eui=d.deveui
			AND reconciliation_state LIKE 'STALE_%' AND datetime(commanded_at) > datetime('now','-1 day')
			ORDER BY commanded_at DESC LIMIT 1),
		(SELECT COUNT(*) FROM valve_schedules WHERE UPPER(device_eui)=UPPER(d.deveui) AND deleted_at IS NULL),
		s.last_clock_sync_acked_at
	FROM devices d
	LEFT JOIN irrigation_zones z ON z.id=d.irrigation_zone_id AND z.deleted_at IS NULL
	LEFT JOIN valve_settings s ON s.device_eui=d.deveui
	LEFT JOIN zone_irrigation_calibration c ON c.zone_id=d.irrigation_zone_id
	WHERE d.type_id='STREGA_VALVE' AND d.deleted_at IS NULL AND d.user_id=?
	ORDER BY COALESCE(z.name,'~'), d.name`

type valveListRow struct {
	eui, generation, scheduler string
	name, zoneName, zoneUUID, timezone, current, target, flowSource, skipDate,
	lastUplink, measuredAt, staleState, clockAck sql.NullString
	zoneID, defaultMinutes      sql.NullInt64
	rate, temperature, humidity sql.NullFloat64
	scheduleCount               int
}

func (b *backend) listValves(w http.ResponseWriter, r *http.Request, _ params, _ httpbody.Body) {
	now := time.Now()
	session, ok := valveAPISession(w, r, now)
	if !ok {
		return
	}
	ctx := r.Context()
	scoped := scopedAccess()
	if scoped {
		if status, detail := b.valveScope(ctx, session, "", true); status != 0 {
			label := "forbidden"
			if status == 401 {
				label = "unauthorized"
			}
			if status == 403 && detail == "Forbidden" {
				detail = "insufficient role"
			}
			respond(w, status, jsvalue.Property("error", jsvalue.Str(label)), jsvalue.Property("message", jsvalue.Str(detail)))
			return
		}
	}
	valves, err := b.valveListRows(ctx, session.UserID)
	if err != nil {
		valveServerError(w, err)
		return
	}
	fallback := "UTC"
	var configured sql.NullString
	err = b.db.QueryRowContext(ctx, "SELECT value FROM app_settings WHERE key='gateway_timezone'").Scan(&configured)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		log.Printf("valve list timezone: %v", err)
	}
	if configured.String != "" {
		fallback = configured.String
	}
	result := make([]jsvalue.Value, 0, len(valves))
	for _, row := range valves {
		if scoped {
			status, detail := b.valveScope(ctx, session, jsvalue.Upper(row.eui), false)
			if status == 404 {
				continue
			}
			if status != 0 {
				message(w, status, detail)
				return
			}
		}
		active, err := b.cancellableValves(ctx, row.eui)
		if err != nil {
			valveServerError(w, err)
			return
		}
		actuation := jsvalue.Nil()
		if len(active) > 0 {
			actuation = active[0].wire()
		}
		timezone := row.timezone.String
		if timezone == "" {
			timezone = fallback
		}
		next, err := b.nextValveRun(ctx, row.eui, timezone, now)
		if err != nil {
			valveServerError(w, err)
			return
		}
		pushes, err := valvePushSummary(ctx, b.db, row.eui, now)
		if err != nil {
			valveServerError(w, err)
			return
		}
		result = append(result, row.wire(timezone, actuation, next, pushes))
	}
	respond(w, 200,
		jsvalue.Property("generatedAt", jsvalue.Str(valveISO(now))),
		jsvalue.Property("valves", jsvalue.Arr(result...)),
	)
}

func (b *backend) valveListRows(ctx context.Context, userID float64) ([]valveListRow, error) {
	rows, err := b.db.QueryContext(ctx, valveListSQL, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var valves []valveListRow
	for rows.Next() {
		var row valveListRow
		if err := rows.Scan(&row.eui, &row.name, &row.zoneID, &row.zoneName, &row.zoneUUID, &row.timezone,
			&row.current, &row.target, &row.generation, &row.rate, &row.flowSource, &row.defaultMinutes,
			&row.scheduler, &row.skipDate, &row.lastUplink, &row.temperature, &row.humidity, &row.measuredAt,
			&row.staleState, &row.scheduleCount, &row.clockAck); err != nil {
			return nil, err
		}
		valves = append(valves, row)
	}
	return valves, rows.Err()
}

func (row valveListRow) wire(timezone string, actuation, next, pushes jsvalue.Value) jsvalue.Value {
	return jsvalue.Obj(
		jsvalue.Property("device_eui", jsvalue.Str(row.eui)),
		jsvalue.Property("name", nullableText(row.name)),
		jsvalue.Property("zone_id", valveInt(row.zoneID)),
		jsvalue.Property("zone_name", valveText(row.zoneName)),
		jsvalue.Property("zone_uuid", valveText(row.zoneUUID)),
		jsvalue.Property("timezone", jsvalue.Str(timezone)),
		jsvalue.Property("current_state", valveText(row.current)),
		jsvalue.Property("target_state", valveText(row.target)),
		jsvalue.Property("strega_generation", jsvalue.Str(row.generation)),
		jsvalue.Property("flow_rate_lpm", valveFloat(row.rate)),
		jsvalue.Property("flow_rate_source", valveText(row.flowSource)),
		jsvalue.Property("default_open_minutes", valveInt(row.defaultMinutes)),
		jsvalue.Property("scheduler_status", jsvalue.Str(row.scheduler)),
		jsvalue.Property("skip_today_date", valveText(row.skipDate)),
		jsvalue.Property("last_uplink_at", valveText(row.lastUplink)),
		jsvalue.Property("enclosure_temperature_c", valveFloat(row.temperature)),
		jsvalue.Property("enclosure_humidity_pct", valveFloat(row.humidity)),
		jsvalue.Property("enclosure_measured_at", valveText(row.measuredAt)),
		jsvalue.Property("active_actuation", actuation),
		jsvalue.Property("recent_stale_state", valveText(row.staleState)),
		jsvalue.Property("next_run", next),
		jsvalue.Property("schedule_count", jsvalue.Num(float64(row.scheduleCount))),
		jsvalue.Property("push_state", pushes),
		jsvalue.Property("last_clock_sync_acked_at", valveText(row.clockAck)),
	)
}

type cancellableValve struct {
	id, state, commandedAt, expectedCloseAt string
	trigger                                 sql.NullString
	seconds                                 int
	queueID                                 string
	transport                               sql.NullString
	commandID                               sql.NullString
	conditional                             bool
}

func (v cancellableValve) wire() jsvalue.Value {
	return jsvalue.Obj(
		jsvalue.Property("expectation_id", jsvalue.Str(v.id)),
		jsvalue.Property("reconciliation_state", jsvalue.Str(v.state)),
		jsvalue.Property("commanded_at", jsvalue.Str(v.commandedAt)),
		jsvalue.Property("expected_close_at", jsvalue.Str(v.expectedCloseAt)),
		jsvalue.Property("duration_seconds", jsvalue.Num(float64(v.seconds))),
		jsvalue.Property("trigger", valveText(v.trigger)),
	)
}

func (b *backend) cancellableValves(ctx context.Context, eui string) ([]cancellableValve, error) {
	rows, err := b.db.QueryContext(ctx, `SELECT expectation_id, reconciliation_state, commanded_at,
		expected_close_at, commanded_duration_seconds, trigger, transport_json, command_id,
		EXISTS(SELECT 1 FROM irrigation_occurrences o WHERE UPPER(o.device_eui)=UPPER(e.device_eui) AND o.command_id IS NOT NULL
			AND (o.command_id=e.command_id OR o.state IN ('RESERVED','ATTEMPTED','SENT','UNKNOWN')))
		FROM valve_actuation_expectations e WHERE UPPER(device_eui)=UPPER(?)
		AND reconciliation_state IN ('PENDING_OBSERVATION','OBSERVED_RUNNING')
		AND commanded_duration_seconds > 0 ORDER BY commanded_at DESC, rowid DESC`, eui)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var active []cancellableValve
	for rows.Next() {
		var v cancellableValve
		err := rows.Scan(&v.id, &v.state, &v.commandedAt, &v.expectedCloseAt, &v.seconds,
			&v.trigger, &v.transport, &v.commandID, &v.conditional)
		if err != nil {
			return nil, err
		}
		transport, _ := valveStoredJSON(v.transport.String)
		seen := transport.Get("untrusted_report")
		if transport.Get("physical_run").Kind == jsvalue.Object || (seen.Get("open").Truthy() && seen.Get("closed").Truthy()) {
			continue
		}
		if q := transport.Get("queue_id"); q.Kind != jsvalue.Null && q.Kind != jsvalue.Undefined {
			// storedQueueId catches coercion errors and treats the ID as absent.
			v.queueID, _ = q.CoerceString()
		}
		active = append(active, v)
	}
	return active, rows.Err()
}

func (b *backend) cancelValve(w http.ResponseWriter, r *http.Request, p params, request httpbody.Body) {
	session, ok := b.valveUser(w, r, true)
	if !ok {
		return
	}
	reply := func(status int, message string, extra ...jsvalue.Field) {
		sendJSON(w, status, jsvalue.Obj(append([]jsvalue.Field{jsvalue.Property("message", jsvalue.Str(message))}, extra...)...))
	}
	eui := jsvalue.Upper(jsvalue.Trim(p["deveui"]))
	if eui == "" {
		reply(400, "Missing valve deveui")
		return
	}
	body := request.Value
	rawReason := zoneFallback(body.Get("reason"), jsvalue.Str("operator_cancel"))
	reason := rawReason.TrimmedString().MustString()
	if reason == "" {
		reason = "operator_cancel"
	}
	ctx := r.Context()
	scoped := scopedAccess()
	if scoped {
		var actor sql.NullString
		err := b.db.QueryRowContext(ctx, "SELECT user_uuid FROM users WHERE id=? AND username=?",
			session.UserID, session.Username.MustString()).Scan(&actor)
		if errors.Is(err, sql.ErrNoRows) || (err == nil && actor.String == "") {
			reply(401, "Unauthorized")
			return
		}
		if err != nil {
			reply(500, err.Error())
			return
		}
		if problem := b.assertFreshDeviceAccess(ctx, actor.String, eui); problem != nil {
			reply(problem.status, problem.message)
			return
		}
		user, problem := b.loadScopeUser(ctx, actor.String)
		if problem != nil {
			reply(problem.status, problem.message)
			return
		}
		if !scopeCanMutate(user.role) {
			reply(403, "insufficient role")
			return
		}
	}
	b.writes.RLock()
	defer b.writes.RUnlock()
	valveWriter.Lock()
	defer valveWriter.Unlock()
	valve, err := b.findValve(ctx, eui, true)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		reply(404, "Valve not found in devices table")
		return
	case err != nil:
		log.Printf("cancel valve lookup: %v", err)
		reply(500, "Valve request failed")
		return
	case valve.kind != valveType:
		reply(409, "Device "+eui+" is not a STREGA_VALVE")
		return
	case !scoped && valve.user.Valid && float64(valve.user.Int64) != session.UserID:
		reply(403, "Valve is claimed by another user")
		return
	}
	rawExpectation := body.Get("expectation_id")
	var expectation string
	if rawExpectation.Kind != jsvalue.Undefined && rawExpectation.Kind != jsvalue.Null {
		expectation = rawExpectation.TrimmedString().MustString()
	}
	active, err := b.cancellableValves(ctx, eui)
	if err != nil {
		log.Printf("cancel valve active commands: %v", err)
		reply(500, "Valve request failed")
		return
	}
	ctx = context.WithoutCancel(ctx)
	target, queue, ambiguity, err := b.selectValveCancel(ctx, eui, active, expectation)
	if err != nil {
		log.Printf("select valve cancellation: %v", err)
		reply(500, "Unable to cancel STREGA actuation")
		return
	}
	if ambiguity != "" {
		reply(409, "More than one actuation is active; name the one to cancel (expectation_id)",
			jsvalue.Property("error", jsvalue.Str("ambiguous_actuation")), jsvalue.Property("ambiguity", jsvalue.Str(ambiguity)))
		return
	}
	if target.id == "" {
		reply(404, "No active actuation to cancel", jsvalue.Property("error", jsvalue.Str("no_active_actuation")))
		return
	}
	if target.state == "" {
		reply(409, "That actuation is no longer active", jsvalue.Property("error", jsvalue.Str("actuation_not_active")))
		return
	}
	b.cancelSelectedValve(w, ctx, eui, target, active, queue, reason)
}
