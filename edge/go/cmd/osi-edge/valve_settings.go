package main

import (
	"context"
	"math"
	"net/http"
	"regexp"
	"strings"
	"time"

	"osi-edge/internal/httpbody"
	"osi-edge/internal/jsvalue"
)

// The valve settings and policy routes queue through ChirpStack under the
// valve writer; a disposable backend's recorder replaces only the transport.
func init() {
	registerWithCatch("POST", "/api/irrigation-zones/schedules/disable-all", (*backend).disableAll, valveAPICoercionCatch)
	registerWithCatch("PUT", "/api/valves/:deveui/schedules/:uuid", (*backend).editValve, valveAPICoercionCatch)
	registerWithCatch("DELETE", "/api/valves/:deveui/schedules/:uuid", (*backend).editValve, valveAPICoercionCatch)
	registerWithCatch("POST", "/api/valves/:deveui/scheduler-status", (*backend).editValve, valveAPICoercionCatch)
	registerWithCatch("PUT", "/api/valves/:deveui/settings", (*backend).editValve, valveAPICoercionCatch)
	registerWithCatch("GET", "/api/irrigation-zones/:id/irrigation-policy", (*backend).policyOperation, valveAPICoercionCatch)
	registerWithCatch("PUT", "/api/irrigation-zones/:id/irrigation-policy", (*backend).policyOperation, valveAPICoercionCatch)
	registerWithCatch("GET", "/api/irrigation-zones/:id/irrigation-policy/decisions", (*backend).policyOperation, valveAPICoercionCatch)
	registerWithCatch("POST", "/api/irrigation-zones/:id/irrigation-policy/pause", (*backend).policyOperation, valveAPICoercionCatch)
	registerWithCatch("POST", "/api/irrigation-zones/:id/irrigation-policy/retry-valve", (*backend).policyOperation, valveAPICoercionCatch)
}

var valveEditPath = regexp.MustCompile("^/api/valves/([a-fA-F0-9]{16})/(settings|scheduler-status|schedules/([a-fA-F0-9-]{36}))$")

func (b *backend) editValve(w http.ResponseWriter, r *http.Request, _ params, body httpbody.Body) {
	now := time.Now()
	session, ok := valveAPISession(w, r, now)
	if !ok {
		return
	}
	path := valveEditPath.FindStringSubmatch(requestTargetPath(r))
	if path == nil {
		replyScheduleError(w, scheduleRefusal(404, "not_found", "Unknown valve-control route"))
		return
	}
	ctx := context.WithoutCancel(r.Context())
	eui, scoped := jsvalue.Upper(path[1]), scopedAccess()
	large := r.ContentLength > 256*1024
	sizeError := scheduleRefusal(413, "body_too_large", "Request body exceeds 256 KiB")
	status := ""
	if path[2] == "scheduler-status" {
		if large {
			replyScheduleError(w, sizeError)
			return
		}
		status = jsvalue.Upper(body.Value.Get("status").OrEmpty().MustString())
		if status != "ACTIVE" && status != "SKIP_TODAY" && status != "DEACTIVATED" {
			replyScheduleError(w, scheduleRefusal(422, "invalid_status", "status must be ACTIVE, SKIP_TODAY or DEACTIVATED"))
			return
		}
	}
	fallback := timezoneChain(storedGatewaySetting(ctx, b.db, "gateway_timezone"))
	tz, err := authorizeValveSchedule(ctx, b.db, eui, session, scoped)
	if err != nil {
		replyScheduleError(w, err)
		return
	}
	var patch jsvalue.Value
	var reason string
	var current jsvalue.Value
	switch path[2] {
	case "scheduler-status":
		skip := jsvalue.Nil()
		if status == "SKIP_TODAY" {
			skip = jsvalue.Str(now.In(timezoneChain(tz, fallback).location()).Format("2006-01-02"))
		}
		patch = jsvalue.Obj(jsvalue.Property("scheduler_status", jsvalue.Str(status)), jsvalue.Property("skip_today_date", skip))
	case "settings":
		if large {
			replyScheduleError(w, sizeError)
			return
		}
		patch, err = valveSettingsPatch(body.Value, now)
	default:
		rows, e := queryZones(ctx, b.db, planRowsSQL, eui)
		if e != nil {
			replyScheduleError(w, e)
			return
		}
		for i, row := range rows {
			if row.Get("schedule_uuid").MustString() != path[3] {
				continue
			}
			current = row
			if r.Method == "DELETE" {
				reason = "schedule_deleted"
				break
			}
			if large {
				replyScheduleError(w, sizeError)
				return
			}
			merged := jsvalue.Obj(append([]jsvalue.Field(nil), row.Fields...)...)
			for _, field := range body.Value.Fields {
				merged.Set(field)
			}
			merged.Set(jsvalue.Property("kind", row.Get("kind")))
			patch, err = parseValveSchedule(merged)
			if err == nil {
				for _, field := range patch.Fields {
					rows[i].Set(field)
				}
				if plan := compileValvePlan(rows); len(plan.errors) > 0 {
					err = plan.conflict(false)
				}
			}
			break
		}
		if current.Kind == jsvalue.Undefined {
			err = missingValveSchedule()
		}
	}
	if err != nil {
		replyScheduleError(w, err)
		return
	}
	b.writes.RLock()
	defer b.writes.RUnlock()
	unlock, err := b.valves.lock(ctx, eui, "")
	if err != nil {
		replyScheduleError(w, err)
		return
	}
	defer unlock()
	p := jsvalue.Property
	if status != "" {
		if _, err = authorizeValveSchedule(ctx, b.db, eui, session, scoped); err == nil {
			err = b.recordSchedulerStatus(ctx, eui, fallback.jsString(), patch, now)
		}
		if err != nil {
			replyScheduleError(w, err)
			return
		}
		respond(w, 202, p("ok", jsvalue.Bool(true)), p("status", jsvalue.Str(status)))
		return
	}

	// Match the router's commit boundary. Settings and schedule edits commit
	// before compilation. A scheduler status instead commits with its snapshot.
	tx, err := b.db.BeginTx(ctx, nil)
	if err != nil {
		replyScheduleError(w, err)
		return
	}
	defer tx.Rollback()
	if _, err = authorizeValveSchedule(ctx, tx, eui, session, scoped); err != nil {
		replyScheduleError(w, err)
		return
	}
	settings := path[2] == "settings"
	if settings {
		before, e := planSettings(ctx, tx, eui)
		if e != nil {
			replyScheduleError(w, e)
			return
		}
		err = writeValveSettings(ctx, tx, eui, patch)
		if gen := patch.Get("strega_generation"); gen.Truthy() && gen.MustString() != before.Get("strega_generation").MustString() {
			reason = "generation_changed"
		}
	} else {
		reason, err = editScheduleTx(ctx, tx, eui, path[3], patch, reason == "schedule_deleted", &current)
	}
	if err == nil && reason != "" {
		err = invalidatePlanFor(ctx, tx, eui, now, reason)
	}
	if err == nil {
		err = tx.Commit()
	}
	if err != nil {
		replyScheduleError(w, err)
		return
	}
	var count int
	var waits jsvalue.Value
	if reason == "generation_changed" || current.Get("kind").MustString() == "WEEKLY" {
		count, waits, err = b.recordValvePlan(ctx, eui, fallback.jsString(), settings, now)
		if err != nil {
			replyScheduleError(w, err)
			return
		}
	}
	result := []jsvalue.Field{p("ok", jsvalue.Bool(true))}
	if settings {
		updated, e := planSettings(ctx, b.db, eui)
		if e != nil {
			replyScheduleError(w, e)
			return
		}
		result = append(result, p("settings", updated))
	}
	result = append(result, p("pushes_queued", jsvalue.Num(float64(count))))
	if !settings && waits.Truthy() {
		result = append(result, p("conversion_waits_for", waits))
	}
	respond(w, 200, result...)
}

func missingValveSchedule() error { return scheduleRefusal(404, "not_found", "Schedule not found") }

func editScheduleTx(ctx context.Context, tx *farmTx, eui, id string, patch jsvalue.Value, remove bool, current *jsvalue.Value) (string, error) {
	rows, err := queryZones(ctx, tx, "SELECT * FROM valve_schedules WHERE schedule_uuid=? AND UPPER(device_eui)=? AND deleted_at IS NULL", id, eui)
	if err != nil {
		return "", err
	}
	if len(rows) == 0 {
		return "", missingValveSchedule()
	}
	const where = " WHERE schedule_uuid=? AND UPPER(device_eui)=? AND deleted_at IS NULL"
	const bump = ",sync_version=COALESCE(sync_version,0)+1,updated_at=datetime('now')"
	if remove {
		// A concurrent revive may have changed kind during writer admission.
		*current = rows[0]
		_, err = tx.ExecContext(ctx, "UPDATE valve_schedules SET deleted_at=datetime('now')"+bump+where, id, eui)
		return "schedule_deleted", err
	}
	before := rows[0]
	state := before.Get("once_state").MustString()
	if before.Get("kind").MustString() == "ONCE" && (state == "FIRED" || state == "SKIPPED") && before.Get("fire_at").MustString() != patch.Get("fire_at").MustString() {
		return "", scheduleRefusal(409, "once_fire_at_immutable", "A live terminal ONCE schedule cannot change fire_at; delete and revive it with the new time.")
	}
	var args []any
	reason := ""
	if !valveEffectValuesEqual(before.Get("kind"), patch.Get("kind")) {
		reason = "schedule_changed"
	}
	for _, col := range []string{"label", "weekdays_mask", "start_time", "fire_at", "duration_minutes", "enabled"} {
		v := scheduleSQLValue(patch.Get(col))
		args = append(args, v)
		if v != scheduleSQLValue(before.Get(col)) {
			reason = "schedule_changed"
		}
	}
	_, err = tx.ExecContext(ctx, "UPDATE valve_schedules SET label=?,weekdays_mask=?,start_time=?,fire_at=?,duration_minutes=?,enabled=?"+bump+where, append(args, id, eui)...)
	if err != nil {
		return "", err
	}
	rows, err = queryZones(ctx, tx, planRowsSQL, eui)
	if err == nil {
		_, err = planScheduleMode(ctx, tx, rows)
	}
	return reason, err
}

func valveSettingsPatch(body jsvalue.Value, now time.Time) (jsvalue.Value, error) {
	patch := jsvalue.Obj()
	p := jsvalue.Property
	if gen := body.Get("strega_generation"); gen.Kind != jsvalue.Undefined {
		if gen.Kind != jsvalue.String || (gen.MustString() != "GEN1" && gen.MustString() != "GEN2") {
			return patch, scheduleRefusal(422, "invalid_generation", "")
		}
		patch.Set(p("strega_generation", gen))
	}
	if rate := body.Get("flow_rate_lpm"); rate.Kind != jsvalue.Undefined {
		source, at := jsvalue.Nil(), jsvalue.Nil()
		if rate.Kind != jsvalue.Null {
			n := rate.MustNumber()
			if math.IsNaN(n) || n <= 0 || n > 10000 {
				return patch, scheduleRefusal(422, "invalid_flow_rate", "")
			}
			rate, source, at = jsvalue.Num(n), jsvalue.Str("estimated"), jsvalue.Str(valveISO(now))
			if v := body.Get("flow_rate_source"); v.Kind == jsvalue.String && v.MustString() == "measured" {
				source = v
			}
		}
		patch.Set(p("flow_rate_lpm", rate))
		patch.Set(p("flow_rate_source", source))
		patch.Set(p("flow_rate_updated_at", at))
	}
	if minutes := body.Get("default_open_minutes"); minutes.Kind != jsvalue.Undefined {
		n := jsvalue.Num(minutes.MustNumber())
		if !valveWhole(n, 1, 255) {
			return patch, scheduleRefusal(422, "invalid_default_open_minutes", "")
		}
		patch.Set(p("default_open_minutes", n))
	}
	return patch, nil
}
func writeValveSettings(ctx context.Context, tx *farmTx, eui string, patch jsvalue.Value) error {
	var cols []string
	var args []any
	for _, col := range []string{"strega_generation", "flow_rate_lpm", "flow_rate_source", "flow_rate_updated_at", "default_open_minutes", "scheduler_status", "skip_today_date"} {
		if v := patch.Get(col); v.Kind != jsvalue.Undefined {
			cols = append(cols, col+"=?")
			args = append(args, scheduleSQLValue(v))
		}
	}
	if len(cols) == 0 {
		return nil
	}
	if _, err := tx.ExecContext(ctx, "INSERT OR IGNORE INTO valve_settings(device_eui) VALUES (?)", eui); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, "UPDATE valve_settings SET "+strings.Join(cols, ",")+",sync_version=COALESCE(sync_version,0)+1,updated_at=datetime('now') WHERE device_eui=?", append(args, eui)...)
	return err
}
