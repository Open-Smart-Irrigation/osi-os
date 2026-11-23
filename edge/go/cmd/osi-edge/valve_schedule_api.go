package main

import (
	"context"
	"database/sql"
	"errors"
	"log"
	"math"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"osi-edge/internal/auth"
	"osi-edge/internal/httpbody"
	"osi-edge/internal/jsvalue"
)

func init() {
	register("GET", "/api/valves/:deveui/schedules", (*backend).valveSchedules)
	register("POST", "/api/valves/:deveui/schedules", (*backend).valveSchedules)
	register("POST", "/api/valves/:deveui/plan/resend", (*backend).valveSchedules)
}

var valveSchedulesPath = regexp.MustCompile(`^/api/valves/([0-9a-fA-F]{16})/(schedules|plan/resend)$`)

type scheduleError struct {
	status  int
	code    string
	message string
	details jsvalue.Value
}

func (e *scheduleError) Error() string { return e.message }

func scheduleRefusal(status int, code, text string) *scheduleError {
	return &scheduleError{status: status, code: code, message: text}
}

func replyScheduleError(w http.ResponseWriter, err error) {
	var refusal *scheduleError
	if !errors.As(err, &refusal) {
		log.Printf("valve schedules: %v", err)
		refusal = scheduleRefusal(500, "internal_error", "Valve request failed")
	}
	p := jsvalue.Property
	fields := []jsvalue.Field{p("error", jsvalue.Str(refusal.code))}
	if refusal.message != "" {
		fields = append(fields, p("message", jsvalue.Str(refusal.message)))
	}
	respond(w, refusal.status, append(fields, p("details", refusal.details))...)
}

type scheduleQueryer interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func scheduleAuthSecret() (string, error) {
	if secret := configuredAuthSecret(); secret != "" {
		return secret, nil
	}
	if _, secret := existingAuthSecret(authSecretPaths()); secret != "" {
		return secret, nil
	}
	return "", scheduleRefusal(503, "auth_unavailable", "Valve authentication is unavailable")
}

func (b *backend) valveSchedules(w http.ResponseWriter, r *http.Request, _ params, body httpbody.Body) {
	secret, err := scheduleAuthSecret()
	if err != nil {
		replyScheduleError(w, err)
		return
	}
	now := time.Now()
	header := r.Header.Get("Authorization")
	session, failure := auth.VerifyBearer(header, now.UnixMilli(), func() (string, error) { return secret, nil })
	// The valve API requires an integer id, a short username and a positive expiry.
	if failure == nil {
		part, _, _ := strings.Cut(jsvalue.Trim(header[7:]), ".")
		token, _ := auth.DecodeTokenPart(part)
		exp := token.Get("exp").ToNumber()
		if exp <= 0 || math.IsNaN(exp) || math.IsInf(exp, 0) ||
			session.UserID <= 0 || math.Trunc(session.UserID) != session.UserID ||
			len(session.Username.Text) > 120 {
			failure = &auth.AuthError{Status: 401}
		}
	}
	if failure != nil {
		replyScheduleError(w, scheduleRefusal(401, "unauthorized", "Unauthorized"))
		return
	}
	path := valveSchedulesPath.FindStringSubmatch(r.URL.EscapedPath())
	if path == nil || r.Method == http.MethodHead {
		replyScheduleError(w, scheduleRefusal(404, "not_found", "Unknown valve-control route"))
		return
	}
	ctx := context.WithoutCancel(r.Context())
	eui := strings.ToUpper(path[1])
	scoped := scopedAccess()
	tz, err := authorizeValveSchedule(ctx, b.db, eui, session, scoped)
	if err != nil {
		replyScheduleError(w, err)
		return
	}
	if path[2] == "plan/resend" {
		b.resendValvePlan(w, ctx, eui, session, scoped, now)
		return
	}

	if r.Method == http.MethodGet {
		result, err := b.readValveSchedule(ctx, eui, now)
		if err != nil {
			replyScheduleError(w, err)
		} else {
			respond(w, 200, result.Fields...)
		}
		return
	}
	if r.ContentLength > 256*1024 {
		replyScheduleError(w, scheduleRefusal(413, "body_too_large", "Request body exceeds 256 KiB"))
		return
	}
	row, err := parseValveSchedule(body.Value)
	if err != nil {
		replyScheduleError(w, err)
		return
	}
	fallback := scheduleGatewaySetting(ctx, b.db, "gateway_timezone")
	if fallback == "" {
		fallback = "UTC"
	}
	if tz == "" {
		tz = fallback
	}
	p := jsvalue.Property
	row = jsvalue.Obj(append([]jsvalue.Field{
		p("schedule_uuid", jsvalue.Str(uuid.NewString())), p("device_eui", jsvalue.Str(eui)),
		p("timezone", jsvalue.Str(tz)),
	}, row.Fields...)...)
	b.writes.RLock()
	defer b.writes.RUnlock()
	valveWriter.Lock()
	defer valveWriter.Unlock()
	result, err := b.createValveSchedule(ctx, eui, fallback, session, scoped, row, now)
	if err != nil {
		replyScheduleError(w, err)
		return
	}
	respond(w, 201, result.Fields...)
}

func (b *backend) resendValvePlan(w http.ResponseWriter, ctx context.Context, eui string, session auth.Session, scoped bool, now time.Time) {
	fallback := scheduleGatewaySetting(ctx, b.db, "gateway_timezone")
	if fallback == "" {
		fallback = "UTC"
	}
	b.writes.RLock()
	defer b.writes.RUnlock()
	valveWriter.Lock()
	defer valveWriter.Unlock()
	if _, err := authorizeValveSchedule(ctx, b.db, eui, session, scoped); err != nil {
		replyScheduleError(w, err)
		return
	}
	count, waitsFor, err := b.queueValvePlanResend(ctx, eui, fallback, now)
	if err != nil {
		replyScheduleError(w, err)
		return
	}
	p := jsvalue.Property
	respond(w, 202, p("ok", jsvalue.Bool(true)), p("pushes_queued", jsvalue.Num(float64(count))),
		p("conversion_waits_for", waitsFor))
}

func authorizeValveSchedule(ctx context.Context, db scheduleQueryer, eui string, session auth.Session, scoped bool) (string, error) {
	if scoped {
		var user, role, disabled sql.NullString
		err := db.QueryRowContext(ctx, "SELECT user_uuid, role, disabled_at FROM users WHERE id=? AND username=?",
			session.UserID, session.Username.ToString()).Scan(&user, &role, &disabled)
		if errors.Is(err, sql.ErrNoRows) || (err == nil && user.String == "") {
			return "", scheduleRefusal(401, "unauthorized", "Unauthorized")
		}
		if err != nil {
			return "", err
		}
		var accessible bool
		err = db.QueryRowContext(ctx, `SELECT d.type_id IN ('SENSECAP_S2120','AQUASCOPE_LORAIN') OR
			(COALESCE(z.zone_uuid,'')<>'' AND (z.user_id=? OR EXISTS(
			SELECT 1 FROM user_zone_assignments a WHERE a.user_uuid=? AND a.zone_uuid=z.zone_uuid AND a.deleted_at IS NULL)))
			FROM devices d LEFT JOIN irrigation_zones z ON z.id=d.irrigation_zone_id AND z.deleted_at IS NULL
			WHERE d.deveui=? AND d.deleted_at IS NULL`, session.UserID, user.String, eui).Scan(&accessible)
		if errors.Is(err, sql.ErrNoRows) {
			return "", scheduleRefusal(404, "error", "device not found")
		}
		if err != nil {
			return "", err
		}
		if disabled.String != "" {
			return "", scheduleRefusal(403, "error", "account disabled")
		}
		if !accessible {
			return "", scheduleRefusal(404, "error", "device not found")
		}
		if role.String != "admin" && role.String != "researcher" {
			return "", scheduleRefusal(403, "forbidden", "insufficient role")
		}
	}
	var kind string
	var owner sql.NullInt64
	var tz sql.NullString
	err := db.QueryRowContext(ctx, `SELECT d.type_id,d.user_id,z.timezone FROM devices d
		LEFT JOIN irrigation_zones z ON z.id=d.irrigation_zone_id
		WHERE UPPER(d.deveui)=? AND d.deleted_at IS NULL`, eui).Scan(&kind, &owner, &tz)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return "", scheduleRefusal(404, "not_found", "Valve not found")
	case err != nil:
		return "", err
	case kind != valveType:
		return "", scheduleRefusal(409, "not_a_valve", "Device is not a STREGA valve")
	case owner.Valid && float64(owner.Int64) != session.UserID:
		return "", scheduleRefusal(403, "forbidden", "Valve is claimed by another user")
	}
	return tz.String, nil
}

func scheduleGatewaySetting(ctx context.Context, db scheduleQueryer, key string) string {
	var value sql.NullString
	err := db.QueryRowContext(ctx, "SELECT value FROM app_settings WHERE key=?", key).Scan(&value)
	if err != nil && !errors.Is(err, sql.ErrNoRows) && !strings.Contains(err.Error(), "no such table: app_settings") {
		log.Printf("valve schedules setting %s: %v", key, err)
	}
	return value.String
}

var valveFireAt = regexp.MustCompile(`^(\d{4})-(\d{2})-(\d{2})T(\d{2}):(\d{2})(?::(\d{2})(?:\.(\d+))?)?([Zz]|[+-]\d{2}:?\d{2})?$`)

func scheduleFireAt(raw string, loc *time.Location) (time.Time, bool) {
	match := valveFireAt.FindStringSubmatch(raw)
	if match == nil || match[3] == "00" || match[3] > "31" {
		return time.Time{}, false
	}
	// Date.parse accepts a day up to 31 even if it overflows the month.
	day := match[3]
	match[3] = "01"
	hour := match[4]
	if hour == "24" {
		if match[5] != "00" || (match[6] != "" && match[6] != "00") || strings.Trim(match[7], "0") != "" {
			return time.Time{}, false
		}
		match[4] = "00"
	}
	second := match[6]
	if second == "" {
		second = "00"
	}
	fraction := ""
	if match[7] != "" {
		fraction = "." + match[7][:min(3, len(match[7]))]
	}
	offset := strings.ToUpper(match[8])
	if len(offset) == 5 {
		offset = offset[:3] + ":" + offset[3:]
	}
	if len(offset) == 6 && (offset[1:3] > "23" || offset[4:6] > "59") {
		return time.Time{}, false
	}
	dayOffset := int(day[0]-'0')*10 + int(day[1]-'0') - 1
	if hour == "24" {
		dayOffset++
	}
	date, err := time.Parse("2006-01-02", strings.Join(match[1:4], "-"))
	if err != nil {
		return time.Time{}, false
	}
	wall := date.AddDate(0, 0, dayOffset).Format("2006-01-02") +
		"T" + match[4] + ":" + match[5] + ":" + second + fraction
	if offset == "" {
		naive, err := time.Parse("2006-01-02T15:04:05", wall)
		if err != nil {
			return time.Time{}, false
		}
		return resolveScheduleWall(naive, loc), true
	}
	at, err := time.Parse(time.RFC3339Nano, wall+offset)
	return at, err == nil
}

func parseValveSchedule(body jsvalue.Value) (jsvalue.Value, error) {
	invalid := func(code, message string) (jsvalue.Value, error) {
		return jsvalue.Value{}, scheduleRefusal(422, code, message)
	}
	label := body.Get("label")
	switch label.Kind {
	case jsvalue.String:
		label.Text = label.Text[:min(len(label.Text), 80)]
	case jsvalue.Null, jsvalue.Undefined:
		label = jsvalue.Nil()
	default:
		return invalid("invalid_label", "label must be a string")
	}
	kind := strings.ToUpper(body.Get("kind").OrEmpty().ToString())
	duration := jsvalue.Num(body.Get("duration_minutes").ToNumber())
	mask, start, fire := jsvalue.Nil(), jsvalue.Nil(), jsvalue.Nil()
	switch kind {
	case "WEEKLY":
		mask, start = jsvalue.Num(body.Get("weekdays_mask").ToNumber()), body.Get("start_time")
		if !valveWhole(mask, 1, 127) {
			return invalid("invalid_weekdays", "weekdays_mask must be 1..127")
		}
		if start.Kind != jsvalue.String {
			return invalid("invalid_start_time", "start_time must be a string HH:MM")
		}
		if _, ok := planStart(start.ToString()); !ok {
			return invalid("invalid_start_time", "start_time must be HH:MM")
		}
		if !valveWhole(duration, 1, 1439) {
			return invalid("invalid_duration", "duration_minutes must be 1..1439")
		}
	case "ONCE":
		input := body.Get("fire_at")
		at, valid := scheduleFireAt(input.ToString(), dailyScheduleLocation())
		if input.Kind != jsvalue.String || !valid {
			return invalid("invalid_fire_at", "fire_at must be an ISO instant")
		}
		if !valveWhole(duration, 1, 255) {
			return invalid("invalid_duration", "duration_minutes must be 1..255 for one-time opens")
		}
		fire = jsvalue.Str(valveISO(at))
	default:
		return invalid("invalid_kind", "kind must be WEEKLY or ONCE")
	}
	enabled := 1.0
	if v := body.Get("enabled"); v.Kind != jsvalue.Undefined && !v.Truthy() {
		enabled = 0
	}
	p := jsvalue.Property
	return jsvalue.Obj(p("kind", jsvalue.Str(kind)), p("weekdays_mask", mask), p("start_time", start),
		p("fire_at", fire), p("duration_minutes", duration), p("label", label),
		p("enabled", jsvalue.Num(enabled))), nil
}

const valveScheduleRowsSQL = `SELECT vs.*, i.state AS dispatch_state, i.command_id AS dispatch_command_id,
	i.created_at AS dispatch_created_at, i.attempted_at AS dispatch_attempted_at,
	vae.expectation_id, vae.transport_json AS dispatch_transport_json
	FROM valve_schedules vs LEFT JOIN valve_once_dispatch_intents i ON i.schedule_uuid=vs.schedule_uuid
	LEFT JOIN valve_actuation_expectations vae ON vae.command_id=i.command_id
	WHERE UPPER(vs.device_eui)=? AND vs.deleted_at IS NULL ORDER BY vs.kind, vs.start_time, vs.fire_at`

func (b *backend) readValveSchedule(ctx context.Context, eui string, now time.Time) (jsvalue.Value, error) {
	schedules, err := queryZones(ctx, b.db, valveScheduleRowsSQL, eui)
	if err != nil {
		return jsvalue.Value{}, err
	}
	p := jsvalue.Property
	for i := range schedules {
		row := &schedules[i]
		state, _ := valveStoredJSON(row.Get("dispatch_transport_json").OrEmpty().ToString())
		phase := state.Get("phase").OrEmpty().ToString()
		evidence := phase == "ATTEMPTED" || phase == "UNKNOWN" || state.Get("attempt_receipt").Truthy() ||
			(state.Get("attempted_at").Truthy() && phase != "" && phase != "INTENT" && phase != "SNAPSHOT")
		deadline, proof, outcome := jsvalue.Nil(), jsvalue.Nil(), jsvalue.Nil()
		if candidate := state.Get("proof"); slices.Contains([]string{"receipt", "queue", "observed_open"}, candidate.ToString()) {
			proof = candidate
		}
		onceState, dispatchState := row.Get("once_state").ToString(), row.Get("dispatch_state").ToString()
		if onceState == "SKIPPED" && dispatchState == "SKIPPED" {
			outcome = state.Get("once_settlement")
			if outcome.ToString() != "missed" && outcome.ToString() != "uncertain" {
				outcome = jsvalue.Str("missed")
				if evidence {
					outcome = jsvalue.Str("uncertain")
				}
			}
		}
		attempted := zoneFallback(row.Get("dispatch_attempted_at"), zoneFallback(state.Get("attempted_at"), jsvalue.Nil()))
		row.Set(p("dispatch_attempted_at", attempted))
		if row.Get("kind").ToString() == "ONCE" && onceState == "PENDING" && evidence &&
			(dispatchState == "ATTEMPTED" || dispatchState == "UNKNOWN") {
			once := valveOnceIntent{valve: valveDevice{eui: eui}, fireAt: row.Get("fire_at").ToString(),
				expectation: sql.NullString{String: row.Get("expectation_id").OrEmpty().ToString(), Valid: row.Get("expectation_id").Truthy()},
				attempted:   sql.NullString{String: attempted.OrEmpty().ToString(), Valid: attempted.Truthy()}}
			confirmation, err := b.valveOnceConfirmation(ctx, once, &state)
			if err != nil {
				return jsvalue.Value{}, err
			}
			if !confirmation.at.Before(now.Truncate(time.Millisecond)) {
				deadline = jsvalue.Str(valveISO(confirmation.at))
			}
		}
		row.Fields = slices.DeleteFunc(row.Fields, func(f jsvalue.Field) bool {
			key := (jsvalue.Value{Kind: jsvalue.String, Text: f.Key}).ToString()
			return key == "dispatch_transport_json" || key == "expectation_id"
		})
		row.Set(p("awaiting_confirmation_until", deadline))
		row.Set(p("once_proof", proof))
		row.Set(p("once_outcome", outcome))
	}
	settings, err := planSettings(ctx, b.db, eui)
	if err != nil {
		return jsvalue.Value{}, err
	}
	pushes, err := planWeekdayStates(ctx, b.db, eui)
	if err != nil {
		return jsvalue.Value{}, err
	}
	plan := compileValvePlan(schedules)
	return jsvalue.Obj(p("schedules", jsvalue.Arr(schedules...)), p("compiled", plan.wire()),
		p("push_state", jsvalue.Arr(pushes...)), p("settings", settings)), nil
}

func planSettings(ctx context.Context, db scheduleQueryer, eui string) (jsvalue.Value, error) {
	rows, err := queryZones(ctx, db, "SELECT * FROM valve_settings WHERE device_eui=?", eui)
	if err != nil {
		return jsvalue.Value{}, err
	}
	p := jsvalue.Property
	result := jsvalue.Obj(p("strega_generation", jsvalue.Str("GEN1")), p("flow_rate_lpm", jsvalue.Nil()),
		p("flow_rate_source", jsvalue.Nil()), p("default_open_minutes", jsvalue.Nil()),
		p("scheduler_status", jsvalue.Str("ACTIVE")), p("skip_today_date", jsvalue.Nil()),
		p("last_clock_sync_queued_at", jsvalue.Nil()), p("last_clock_sync_acked_at", jsvalue.Nil()))
	if len(rows) != 0 {
		for _, field := range rows[0].Fields {
			result.Set(field)
		}
	}
	result.Set(p("device_eui", jsvalue.Str(eui)))
	return result, nil
}

func planWeekdayStates(ctx context.Context, db scheduleQueryer, eui string) ([]jsvalue.Value, error) {
	rows, err := queryZones(ctx, db, `SELECT purpose, weekday, payload_hex, state, queued_at, acked_at, error
		FROM valve_schedule_pushes WHERE UPPER(device_eui)=? AND purpose IN ('WEEKDAY_PLAN','DAYMASK_PLAN')
		AND state IN ('QUEUED','ACKED','FAILED') ORDER BY rowid DESC`, eui)
	for i := range rows {
		if valvePushLost(rows[i].Get("state").ToString(), rows[i].Get("error").ToString()) {
			rows[i].Set(jsvalue.Property("state", jsvalue.Str("LOST")))
		}
	}
	return rows, err
}
