package main

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"osi-edge/internal/auth"
	"osi-edge/internal/httpbody"
	"osi-edge/internal/jsnum"
	"osi-edge/internal/jsvalue"
	"osi-edge/internal/store"
)

func init() {
	register("PUT", "/api/irrigation-zones/:id/schedule", (*backend).saveDailySchedule)
}

func (b *backend) saveDailySchedule(w http.ResponseWriter, r *http.Request, p params, request httpbody.Body) {
	session, authFailure := b.zoneBearer(r)
	if authFailure != nil {
		zoneLegacyAuthFailure(w, authFailure)
		return
	}
	ctx := r.Context()
	scoped := scopedAccess()
	if scoped {
		if _, valid := zoneIntegerID(p["id"]); !valid {
			message(w, 400, "Invalid zone ID")
			return
		}
		if _, failure := b.scopedZoneOwner(ctx, session, p["id"]); failure != nil {
			text := failure.text
			if failure.status == 404 {
				text = "zone not found"
			}
			message(w, failure.status, text)
			return
		}
	}
	b.writes.RLock()
	defer b.writes.RUnlock()
	valveWriter.Lock()
	defer valveWriter.Unlock()
	result, err := b.writeDailySchedule(ctx, p["id"], session, scoped, request.Value)
	if err != nil {
		if err.Error() == jsvalue.PrimitiveConversionError {
			respond(w, 500, jsvalue.Property("message", jsvalue.Str("Schedule validation failed")),
				jsvalue.Property("error", jsvalue.Str(jsvalue.PrimitiveConversionError)))
			return
		}
		var refusal *scheduleError
		if !errors.As(err, &refusal) {
			refusal = scheduleRefusal(500, "lifecycle_error", err.Error())
		}
		if refusal.status == 400 || refusal.status == 401 || refusal.status == 404 {
			message(w, refusal.status, refusal.message)
		} else {
			respond(w, refusal.status, jsvalue.Property("message", jsvalue.Str(refusal.message)),
				jsvalue.Property("reason", jsvalue.Str(refusal.code)))
		}
		return
	}
	status := http.StatusOK
	if len(result.Get("clear_results").List) != 0 {
		status = http.StatusAccepted
	}
	respond(w, status, result.Fields...)
}

type dailySchedulePatch struct {
	metric, mode        string
	threshold, duration float64
	enabled             int
}

func parseDailySchedulePatch(body jsvalue.Value) (dailySchedulePatch, string) {
	if body.Kind == jsvalue.String {
		body, _ = jsvalue.Parse(body.UTF8(false))
	}
	get := func(names ...string) jsvalue.Value {
		for _, key := range names {
			v := body.Get(key)
			if v.Kind != jsvalue.Undefined && v.Kind != jsvalue.Null {
				return v
			}
		}
		return jsvalue.Value{}
	}
	rawMetric := get("trigger_metric", "triggerMetric", "metric", "metric_id")
	if rawMetric.StringThrows() {
		return dailySchedulePatch{}, jsvalue.PrimitiveConversionError
	}
	metric := strings.ToUpper(rawMetric.OrEmpty().ToString())
	allowed := []string{"SWT_WM1", "SWT_WM2", "SWT_AVG", "SWT_1", "SWT_2", "SWT_3", "DENDRO"}
	if !slices.Contains(allowed, metric) {
		return dailySchedulePatch{}, "Invalid trigger_metric. Allowed: " + strings.Join(allowed, ", ")
	}
	rawThreshold := get("threshold_kpa", "thresholdKpa", "threshold", "kpa")
	if rawThreshold.StringThrows() {
		return dailySchedulePatch{}, jsvalue.PrimitiveConversionError
	}
	threshold := rawThreshold.ToNumber()
	if metric == "DENDRO" {
		prefix := zoneIDPrefix.FindString(jsvalue.Trim(rawThreshold.ToString()))
		encoded, err := strconv.ParseFloat(prefix, 64)
		if err != nil || encoded != threshold || !valveWhole(jsvalue.Num(threshold), 1, 4) {
			return dailySchedulePatch{}, "Invalid DENDRO threshold_kpa (allowed encoded levels: 1=mild, 2=moderate, 3=significant, 4=severe)"
		}
	} else if math.IsNaN(threshold) || threshold <= 0 || threshold > 300 {
		return dailySchedulePatch{}, "Invalid threshold_kpa (0 < x ≤ 300)"
	}
	duration := 20.0
	if v := get("duration_minutes", "durationMinutes", "duration", "minutes"); v.Kind != jsvalue.Undefined {
		if v.StringThrows() {
			return dailySchedulePatch{}, jsvalue.PrimitiveConversionError
		}
		duration = v.ToNumber()
	}
	if math.IsNaN(duration) || duration <= 0 || duration > 240 {
		return dailySchedulePatch{}, "Invalid duration_minutes (0 < x ≤ 240)"
	}
	rawMode := zoneFallback(get("response_mode", "responseMode"), jsvalue.Str("proportional"))
	if rawMode.StringThrows() {
		return dailySchedulePatch{}, jsvalue.PrimitiveConversionError
	}
	mode := strings.ToLower(jsvalue.Trim(rawMode.ToString()))
	if !slices.Contains([]string{"proportional", "fixed", "aggressive"}, mode) {
		return dailySchedulePatch{}, "Invalid response_mode. Allowed: proportional, fixed, aggressive"
	}
	enabled := 1
	value := get("enabled", "is_enabled", "isEnabled")
	if value.Kind != jsvalue.Undefined {
		if value.StringThrows() {
			return dailySchedulePatch{}, jsvalue.PrimitiveConversionError
		}
		switch strings.ToLower(jsvalue.Trim(value.ToString())) {
		case "0", "false", "no", "off":
			enabled = 0
		case "1", "true", "yes", "on":
		default:
			if !value.Truthy() {
				enabled = 0
			}
		}
	}
	return dailySchedulePatch{metric, mode, threshold, jsnum.Round(duration), enabled}, ""
}

func (b *backend) writeDailySchedule(ctx context.Context, rawID string, session auth.Session, scoped bool, body jsvalue.Value) (jsvalue.Value, error) {
	var result jsvalue.Value
	err := store.WithImmediateTx(ctx, b.db, func(tx *sql.Conn) error {
		var actorUUID, role, disabled sql.NullString
		err := tx.QueryRowContext(ctx, "SELECT user_uuid,role,disabled_at FROM users WHERE id=? AND username=?",
			session.UserID, session.Username.ToString()).Scan(&actorUUID, &role, &disabled)
		if errors.Is(err, sql.ErrNoRows) {
			return scheduleRefusal(401, "unauthorized", "User not found")
		}
		if err != nil {
			return err
		}
		if actorUUID.String == "" {
			return scheduleRefusal(401, "unauthorized", "Unauthorized")
		}
		if scoped && (disabled.String != "" || (role.String != "admin" && role.String != "researcher")) {
			return scheduleRefusal(403, "lifecycle_error", "Forbidden")
		}
		id, err := strconv.ParseFloat(zoneIDPrefix.FindString(jsvalue.Trim(rawID)), 64)
		if err != nil {
			return scheduleRefusal(400, "", "Invalid zone ID")
		}
		patch, problem := parseDailySchedulePatch(body)
		if problem == jsvalue.PrimitiveConversionError {
			return errors.New(problem)
		}
		if problem != "" {
			return scheduleRefusal(400, "", problem)
		}
		var zone, gateway, lastApplied, policy sql.NullString
		err = tx.QueryRowContext(ctx, `SELECT z.zone_uuid,z.gateway_device_eui,CAST(s.last_applied_at AS TEXT),
			(SELECT p.policy_uuid FROM irrigation_policies p WHERE p.zone_uuid=z.zone_uuid AND p.deleted_at IS NULL)
			FROM irrigation_zones z LEFT JOIN irrigation_schedules s ON s.irrigation_zone_id=z.id
			WHERE z.id=? AND z.deleted_at IS NULL AND (z.user_id=? OR (? AND
				EXISTS(SELECT 1 FROM user_zone_assignments a WHERE a.zone_uuid=z.zone_uuid AND a.user_uuid=? AND a.deleted_at IS NULL)))`,
			id, session.UserID, scoped, actorUUID.String).Scan(&zone, &gateway, &lastApplied, &policy)
		if errors.Is(err, sql.ErrNoRows) {
			return scheduleRefusal(404, "not_found", "Zone not found or access denied")
		}
		if err != nil {
			return err
		}
		var linkAttempt sql.NullString
		err = tx.QueryRowContext(ctx, "SELECT link_attempt_json FROM sync_link_state WHERE peer_node='cloud'").Scan(&linkAttempt)
		if err != nil && !errors.Is(err, sql.ErrNoRows) && !strings.Contains(err.Error(), "no such column") {
			return err
		}
		if jsvalue.Trim(linkAttempt.String) != "" {
			return scheduleRefusal(409, "link_in_progress", "gateway account linking is in progress")
		}
		now := time.Now()
		if policy.Valid {
			if patch.enabled != 0 {
				return scheduleRefusal(409, "managed_schedule_conflict", "legacy schedule writes are disabled while a conditional policy exists")
			}
			result, err = pauseManagedDailySchedule(ctx, tx, id, policy.String, now)
			return err
		}

		at := valveISO(now)
		var version int64
		err = tx.QueryRowContext(ctx, `INSERT INTO irrigation_schedules(irrigation_zone_id,trigger_metric,threshold_kpa,
			duration_minutes,enabled,response_mode,sync_version,created_at,updated_at) VALUES (?,?,?,?,?,?,1,?,?)
			ON CONFLICT(irrigation_zone_id) DO UPDATE SET trigger_metric=excluded.trigger_metric,threshold_kpa=excluded.threshold_kpa,
			duration_minutes=excluded.duration_minutes,enabled=excluded.enabled,response_mode=excluded.response_mode,
			deleted_at=NULL,sync_version=COALESCE(irrigation_schedules.sync_version,0)+1,updated_at=excluded.updated_at
			RETURNING sync_version`, id, patch.metric, patch.threshold, patch.duration, patch.enabled, patch.mode, at, at).Scan(&version)
		if err != nil {
			return err
		}
		if gateway.String == "" {
			gateway.String = os.Getenv("DEVICE_EUI")
			if gateway.String == "" {
				gateway.String = "UNKNOWN"
			}
			gateway = sql.NullString{String: strings.ToUpper(gateway.String), Valid: true}
		}
		p := jsvalue.Property
		result = jsvalue.Obj(p("irrigation_zone_id", jsvalue.Num(id)), p("zone_uuid", nullableText(zone)),
			p("gateway_device_eui", nullableText(gateway)), p("trigger_metric", jsvalue.Str(patch.metric)),
			p("threshold_kpa", jsvalue.Num(patch.threshold)), p("duration_minutes", jsvalue.Num(patch.duration)),
			p("enabled", jsvalue.Bool(patch.enabled != 0)), p("response_mode", jsvalue.Str(patch.mode)),
			p("sync_version", jsvalue.Num(float64(version))), p("deleted_at", jsvalue.Nil()),
			p("last_applied_at", zoneFallback(nullableText(lastApplied), jsvalue.Nil())))
		return nil
	})
	return result, err
}
