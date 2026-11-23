package main

import (
	"context"
	"database/sql"
	"errors"
	"log"
	"math"
	"os"
	"strings"
	"time"

	"github.com/google/uuid"

	"osi-edge/internal/jsdate"
	"osi-edge/internal/jsnum"
	"osi-edge/internal/jsvalue"
)

func init() {
	registerCalendarTimer("daily-schedule-0600", nextDailySchedule, (*backend).dailyScheduleTick)
}

type dailyDecision struct {
	// aborted mirrors a throw inside decision.js: the zone gets no event,
	// no stamp and no dispatch.
	aborted        bool
	action, reason string
	aggregate      any
	minutes        float64
	payload        jsvalue.Value
}

func (b *backend) dailyScheduleTick(ctx context.Context) error {
	zones, err := queryZones(ctx, b.db, dailyZonesQuery)
	if err != nil {
		log.Printf("daily schedule zone query: %v", err)
		return nil
	}
	for _, zone := range zones {
		if err := b.evaluateDailyZone(ctx, zone, time.Now()); err != nil {
			log.Printf("daily schedule zone %g: %v", zone.Get("zone_id").Num, err)
		}
	}
	return nil
}

func (b *backend) evaluateDailyZone(ctx context.Context, zone jsvalue.Value, now time.Time) error {
	id := zone.Get("zone_id").ToNumber()
	user := zone.Get("user_id").ToNumber()
	if math.IsNaN(id) || math.IsNaN(user) || math.IsInf(id, 0) || math.IsInf(user, 0) {
		return nil
	}
	metric := strings.ToUpper(zone.Get("trigger_metric").OrEmpty().ToString())
	var rows []jsvalue.Value
	var err error
	if metric == "DENDRO" {
		rows, err = queryZones(ctx, b.db, `SELECT zone_stress_summary,irrigation_action,action_reasoning,
			date AS analytics_date,computed_at AS analytics_computed_at
			FROM zone_daily_recommendations WHERE zone_id=? ORDER BY date DESC,computed_at DESC LIMIT 1`, id)
	} else {
		rows, err = queryZones(ctx, b.db, dailySWTQuery(metric), id, valveISO(now.Add(-time.Hour)))
	}
	if err != nil {
		return err
	}
	if scopedAccess() && zone.Get("enabled_scope_holders").ToNumber() < 1 {
		log.Printf("daily schedule zone %g disabled after scope loss", id)
		_, err := b.db.ExecContext(ctx, `UPDATE irrigation_schedules SET enabled=0, sync_version=COALESCE(sync_version,0)+1,
			updated_at=strftime('%Y-%m-%dT%H:%M:%fZ','now') WHERE irrigation_zone_id=?`, id)
		return err
	}
	var measurement jsvalue.Value
	if len(rows) > 0 {
		measurement = rows[0]
	}
	d := decideDailyZone(zone, measurement, metric, now)
	if d.aborted {
		log.Printf("daily schedule zone %g: %s (decision aborted, as decision.js throws)", id, d.reason)
		return nil
	}
	valve := zoneFallback(zone.Get("valve_deveui"), jsvalue.Nil())
	threshold := zone.Get("threshold_kpa").ToNumber()
	// The flow interpolates NaN or Infinity as a bare SQL token, so the event
	// insert fails independently of the decision, stamp and dispatch paths.
	if math.IsNaN(threshold) || math.IsInf(threshold, 0) {
		log.Printf("daily schedule zone %g event: non-finite threshold", id)
	} else {
		_, insertErr := b.db.ExecContext(ctx, `INSERT INTO irrigation_events
			(user_id,irrigation_zone_id,action,reason,aggregate_kpa,threshold_kpa,duration_minutes,valve_deveui,payload_json)
			VALUES (?,?,?,?,?,?,?,?,?)`, user, id, d.action, d.reason, d.aggregate, threshold,
			d.minutes, scheduleSQLValue(valve), valveJSON(d.payload))
		if insertErr != nil {
			log.Printf("daily schedule zone %g event: %v", id, insertErr)
		}
	}
	if d.action != "IRRIGATE" {
		return nil
	}
	// The flow sends the decision and schedule stamp independently of dispatch.
	at := valveISO(now)
	if _, err := b.db.ExecContext(ctx, "UPDATE irrigation_schedules SET last_triggered_at=?,updated_at=? WHERE irrigation_zone_id=?",
		at, at, id); err != nil {
		log.Printf("daily schedule zone %g stamp: %v", id, err)
	}
	if jsvalue.Trim(os.Getenv("CHIRPSTACK_APP_ACTUATORS")) == "" {
		return errors.New("missing CHIRPSTACK_APP_ACTUATORS")
	}
	// A fractional legacy duration fails the encoder's frame/authorization comparison.
	if math.Trunc(d.minutes) != d.minutes {
		return errors.New("authorized STREGA duration no longer matches the encoded frame")
	}
	eui := strings.ToUpper(jsvalue.Trim(valve.ToString()))
	found, err := b.findValve(ctx, eui, false)
	if err != nil {
		return err
	}
	found.zone = sql.NullInt64{Int64: int64(id), Valid: true}
	valveWriter.Lock()
	defer valveWriter.Unlock()
	_, _, err = b.dispatchValve(ctx, found, uuid.NewString(), valveOpen, int(d.minutes),
		valveDispatchOptions{schedulerReason: d.reason})
	return err
}

func decideDailyZone(zone, reading jsvalue.Value, metric string, now time.Time) dailyDecision {
	raw := zone.Get("duration_minutes")
	minutes := 20.0
	if raw.Kind != jsvalue.Null && raw.Kind != jsvalue.Undefined {
		minutes = raw.ToNumber()
	}
	if minutes <= 0 || math.IsNaN(minutes) || math.IsInf(minutes, 0) {
		minutes = 10
	}
	minutes = min(240, minutes)
	last, valid := jsdate.Parse(zone.Get("last_triggered_at").OrEmpty().ToString(), dailyScheduleLocation())
	alreadyFired := valid && last.UTC().Format(time.DateOnly) == now.UTC().Format(time.DateOnly)
	if metric == "DENDRO" {
		return decideDailyDendro(zone, reading, minutes, alreadyFired, now)
	}
	return decideDailySWT(zone, reading, minutes, alreadyFired, now)
}

func dailyPayload(zone jsvalue.Value, action, reason string, tail ...jsvalue.Field) jsvalue.Value {
	p := jsvalue.Property
	fields := []jsvalue.Field{p("zone_id", zone.Get("zone_id")), p("action", jsvalue.Str(action)), p("reason", jsvalue.Str(reason))}
	return jsvalue.Obj(append(fields, tail...)...)
}

func decideDailySWT(zone, reading jsvalue.Value, minutes float64, alreadyFired bool, now time.Time) dailyDecision {
	p := jsvalue.Property
	mean, points := reading.Get("mean_kpa").ToNumber(), reading.Get("n_points").ToNumber()
	threshold := jsvalue.Num(zone.Get("threshold_kpa").ToNumber())
	valve := zoneFallback(zone.Get("valve_deveui"), jsvalue.Nil())
	window := jsvalue.Obj(
		p("min_recorded_at", zoneFallback(reading.Get("min_recorded_at"), jsvalue.Nil())),
		p("max_recorded_at", zoneFallback(reading.Get("max_recorded_at"), jsvalue.Nil())))
	timestamp := jsvalue.Str(valveISO(now))
	metric := zone.Get("trigger_metric")
	action, reason := "SKIP", "below_threshold"
	meanValue := jsvalue.Num(mean)
	var aggregate any = mean
	var fields []jsvalue.Field
	switch {
	case math.IsNaN(mean) || math.IsInf(mean, 0) || math.IsNaN(points) || math.IsInf(points, 0) || points <= 0:
		reason, meanValue, aggregate = "no_data_last_hour", jsvalue.Nil(), nil
		points = zoneFallback(jsvalue.Num(points), jsvalue.Num(0)).Num
	case !valve.Truthy():
		reason = "missing_valve"
	case mean >= threshold.Num && alreadyFired:
		reason = "clock_jump_backward_suppressed"
		fields = []jsvalue.Field{p("trigger_metric", metric), p("threshold_kpa", threshold),
			p("mean_kpa", meanValue), p("n_points", jsvalue.Num(points)), p("valve_deveui", valve)}
	case mean >= threshold.Num:
		action, reason = "IRRIGATE", "scheduler_threshold"
		fields = []jsvalue.Field{p("mean_kpa_last_hour", meanValue), p("threshold_kpa", threshold), p("trigger_metric", metric),
			p("n_points_last_hour", jsvalue.Num(points)), p("valve_deveui", valve), p("duration_minutes", jsvalue.Num(minutes)),
			p("window", window)}
	}
	if fields == nil {
		fields = []jsvalue.Field{p("mean_kpa", meanValue), p("threshold_kpa", threshold), p("n_points", jsvalue.Num(points)),
			p("valve_deveui", valve), p("window", window)}
	}
	payload := dailyPayload(zone, action, reason, append(fields, p("timestamp", timestamp))...)
	return dailyDecision{action: action, reason: reason, aggregate: aggregate, minutes: minutes, payload: payload}
}

func decideDailyDendro(zone, rec jsvalue.Value, minutes float64, alreadyFired bool, now time.Time) dailyDecision {
	p := jsvalue.Property
	text := func(v jsvalue.Value) string { return jsvalue.Trim(v.OrEmpty().ToString()) }
	threshold := jsvalue.Num(zone.Get("threshold_kpa").ToNumber())
	valve := zoneFallback(zone.Get("valve_deveui"), jsvalue.Nil())
	mode := "local"
	if strings.EqualFold(text(zone.Get("scheduling_mode")), "server_preferred") {
		mode = "server_preferred"
	}
	source := "local_dendro"
	action := text(rec.Get("irrigation_action"))
	reasoning := text(rec.Get("action_reasoning"))
	stress := strings.ToLower(text(zoneFallback(rec.Get("zone_stress_summary"), jsvalue.Str("unknown"))))
	date := zoneFallback(rec.Get("analytics_date"), jsvalue.Nil())
	computed := zoneFallback(rec.Get("analytics_computed_at"), jsvalue.Nil())
	// decision.js:131 runs String(water.action.code || '') whenever the bundle
	// has an action, in every mode; String() throws on an own toString.
	throws := func(v jsvalue.Value) bool { return v.OrEmpty().StringThrows() }
	abort := dailyDecision{aborted: true, reason: "Cannot convert object to primitive value"}
	if shared, err := jsvalue.Parse([]byte(zone.Get("shared_environment_json").OrEmpty().ToString())); err == nil {
		if wa := shared.Get("water").Get("action"); wa.Truthy() && throws(wa.Get("code")) {
			return abort
		}
	}
	if mode == "server_preferred" {
		bundle, _ := jsvalue.Parse([]byte(zone.Get("shared_environment_json").OrEmpty().ToString()))
		display := bundle.Get("display")
		water := bundle.Get("water").Get("action")
		received := zoneFallback(zone.Get("shared_environment_received_at"),
			zoneFallback(display.Get("lastReceivedAt"), bundle.Get("generatedAt")))
		// decision.js:82 isFreshServerBundle runs new Date(receivedAt) once the
		// bundle parsed; ToPrimitive throws on an own non-callable toString.
		if bundle.Truthy() && received.Truthy() && received.StringThrows() {
			return abort
		}
		receivedAt := dailyDateValue(received)
		age := now.Sub(receivedAt)
		fresh := !receivedAt.IsZero() && age >= 0 && age <= 6*time.Hour && serverDendroAction(text(water.Get("code")))
		if fresh && throws(water.Get("source")) {
			return abort // decision.js:138 String(source || '')
		}
		if fresh && strings.EqualFold(text(water.Get("source")), "dendro") {
			if throws(water.Get("reasoning")) {
				return abort // decision.js:143 String(reasoning || '')
			}
			source, action, reasoning = "server_shared_bundle", text(water.Get("code")), text(water.Get("reasoning"))
			if bundle.Get("drift").Get("serverActionCode").Truthy() {
				stress = "server_preferred"
			}
			date = zoneFallback(water.Get("recommendationDate"), zoneFallback(water.Get("date"), jsvalue.Nil()))
			computed = zoneFallback(display.Get("sharedGeneratedAt"), zoneFallback(zone.Get("shared_environment_received_at"), jsvalue.Nil()))
		}
	}
	metric := jsvalue.Str("DENDRO")
	timestamp := jsvalue.Str(valveISO(now))
	base := []jsvalue.Field{p("trigger_metric", metric), p("threshold_kpa", threshold), p("scheduling_mode", jsvalue.Str(mode))}
	recommendation := []jsvalue.Field{p("recommendation_source", jsvalue.Str(source)), p("recommendation_action", jsvalue.Str(action))}
	recommendation = append(recommendation, p("zone_stress", jsvalue.Str(stress)), p("analytics_date", date))
	result := func(decisionAction, reason string, duration float64, fields ...jsvalue.Field) dailyDecision {
		return dailyDecision{action: decisionAction, reason: reason, minutes: duration,
			payload: dailyPayload(zone, decisionAction, reason, fields...)}
	}
	if action == "" {
		return result("SKIP", "no_dendro_recommendation", minutes, append(base, p("valve_deveui", valve), p("timestamp", timestamp))...)
	}
	if computed.Truthy() && computed.StringThrows() {
		return abort // decision.js:177 new Date(analyticsComputedAt)
	}
	computedAt := dailyDateValue(computed)
	age := float64(now.UnixMilli()-computedAt.UnixMilli()) / 3600000
	if computedAt.IsZero() || age > 36 {
		ageHours := jsvalue.Nil()
		if !computedAt.IsZero() {
			ageHours = jsvalue.Num(jsnum.Round(age*10) / 10)
		}
		fields := append(base, recommendation...)
		fields = append(fields, p("analytics_computed_at", computed), p("analytics_age_hours", ageHours),
			p("valve_deveui", valve), p("timestamp", timestamp))
		return result("SKIP", "stale_dendro_recommendation", minutes, fields...)
	}
	if !valve.Truthy() {
		fields := append(base, recommendation...)
		return result("SKIP", "missing_valve", minutes, append(fields, p("timestamp", timestamp))...)
	}
	if alreadyFired {
		return result("SKIP", "clock_jump_backward_suppressed", minutes, base[:2]...)
	}
	factor := 1.0
	switch action {
	case "decrease_20":
		factor = 0.8
	case "decrease_10":
		factor = 0.9
	case "increase_10":
		factor = 1.1
	case "increase_20":
		factor = 1.2
	case "emergency_irrigate":
		factor = 1.5
	}
	scaled := jsnum.Round(minutes * factor)
	if scaled <= 0 {
		scaled = 10
	}
	scaled = min(240, scaled)
	return result("IRRIGATE", "scheduler_dendro", scaled,
		p("scheduling_mode", jsvalue.Str(mode)), p("recommendation_source", jsvalue.Str(source)),
		p("trigger_metric", metric), p("threshold_kpa", threshold), p("recommendation_action", jsvalue.Str(action)),
		p("effective_action", jsvalue.Str(action)), p("recommendation_reasoning", jsvalue.Str(reasoning)),
		p("effective_reasoning", zoneFallback(jsvalue.Str(reasoning), jsvalue.Str("Dendrometer recommendation"))),
		p("zone_stress_summary", jsvalue.Str(stress)), p("analytics_date", date), p("analytics_computed_at", computed),
		p("valve_deveui", valve), p("base_duration_minutes", jsvalue.Num(minutes)),
		p("duration_minutes", jsvalue.Num(scaled)), p("timestamp", timestamp))
}

func serverDendroAction(action string) bool {
	switch action {
	case "decrease_20", "decrease_10", "maintain", "maintain_rain_suppression", "maintain_recovery_hold",
		"increase_10", "increase_20", "emergency_irrigate":
		return true
	default:
		return false
	}
}

func (b *backend) recordDailyValveAcceptance(ctx context.Context, valve valveDevice, minutes int, reason string) error {
	_, targetErr := b.db.ExecContext(ctx, "UPDATE devices SET target_state='OPEN' WHERE UPPER(deveui)=?", valve.eui)
	_, auditErr := b.db.ExecContext(ctx, `INSERT INTO actuator_log(deveui,action,duration_minutes,reason,created_at,irrigation_zone_id)
		VALUES (?,'OPEN_FOR_DURATION',?,?,?,?)`, valve.eui, minutes, reason, valveISO(time.Now()), valve.zone)
	if auditErr != nil {
		return errors.Join(targetErr, auditErr)
	}
	gateway := strings.ToUpper(jsvalue.Trim(os.Getenv("DEVICE_EUI")))
	if gateway == "" {
		gateway = "UNKNOWN"
	}
	p := jsvalue.Property
	payload := jsvalue.Obj(p("deviceEui", jsvalue.Str(valve.eui)), p("gatewayDeviceEui", jsvalue.Str(gateway)),
		p("state", jsvalue.Str("OPEN")), p("timestamp", jsvalue.Str(valveISO(time.Now()))))
	publishErr := b.cloud.Publish("devices/"+gateway+"/status", []byte(valveJSON(payload)))
	return errors.Join(targetErr, publishErr)
}

func dailyDateValue(v jsvalue.Value) time.Time {
	if v.Kind == jsvalue.Number && math.Abs(v.Num) <= 8.64e15 {
		return time.UnixMilli(int64(v.Num))
	}
	at, _ := jsdate.Parse(v.OrEmpty().ToString(), dailyScheduleLocation())
	return at
}
