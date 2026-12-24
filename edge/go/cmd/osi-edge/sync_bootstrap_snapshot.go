package main

import (
	"context"
	"errors"
	"math"
	"regexp"
	"slices"
	"time"
	"unicode/utf16"

	"osi-edge/internal/jsdate"
	"osi-edge/internal/jsvalue"
)

func bootstrapStamp(v jsvalue.Value) jsvalue.Value {
	field := jsvalue.Obj(jsvalue.Property("deleted_at", v))
	normalizeOutboxEvent("VALVE_SCHEDULE", field)
	return field.Get("deleted_at")
}

// time.Parse alone also takes a one-digit hour and the offsets 24:00 and 01:60.
var bootstrapEventStamp = regexp.MustCompile(`^(\d{4}-\d\d-\d\d)[ T](\d\d:\d\d:\d\d(?:\.\d+)?)(?:[Zz]|([+-](?:[01]\d|2[0-3])):?([0-5]\d))?$`)

// bootstrapEventTime is created_at as the outbox trigger writes an instant.
// SQLite's datetime('now') is UTC without a zone, so a time without an offset
// is UTC and never local.
func bootstrapEventTime(created jsvalue.Value) (string, bool) {
	if created.Kind != jsvalue.String {
		return "", false
	}
	m := bootstrapEventStamp.FindStringSubmatch(jsvalue.Trim(created.MustString()))
	if m == nil {
		return "", false
	}
	zone := "Z"
	if m[3] != "" {
		zone = m[3] + ":" + m[4]
	}
	at, err := time.Parse(time.RFC3339, m[1]+"T"+m[2]+zone)
	if err != nil {
		return "", false
	}
	// An offset can move the first or last day out of the four-digit years.
	if at = at.UTC(); at.Year() < 0 || at.Year() > 9999 {
		return "", false
	}
	return jsdate.ISOString(at), true
}

// bootstrapEvent replaces created_at with occurred_at. Without a readable time
// there is no occurred_at.
func bootstrapEvent(row jsvalue.Value) jsvalue.Value {
	event := jsvalue.Obj()
	for _, field := range row.Fields {
		if string(utf16.Decode(field.Key)) != "created_at" {
			event.Fields = append(event.Fields, field)
		} else if at, ok := bootstrapEventTime(field.Value); ok {
			event.Set(jsvalue.Property("occurred_at", jsvalue.Str(at)))
		}
	}
	return event
}

func bootstrapNumber(v jsvalue.Value) jsvalue.Value {
	if v.Kind == jsvalue.Null || v.Kind == jsvalue.String && len(v.Text) == 0 {
		return jsvalue.Nil()
	}
	n := v.MustNumber()
	if math.IsNaN(n) || math.IsInf(n, 0) {
		return jsvalue.Nil()
	}
	return jsvalue.Num(n)
}

func bootstrapZone(row jsvalue.Value) jsvalue.Value {
	zone := jsvalue.Obj()
	for _, field := range row.Fields {
		key := string(utf16.Decode(field.Key))
		switch key {
		case "user_uuid", "username":
			continue
		case "weather_source":
			if !field.Value.Truthy() || field.Value.MustString() == "auto" {
				continue
			}
		case "scheduling_mode":
			if !field.Value.Truthy() {
				field.Value = jsvalue.Str("local")
			}
		case "latitude", "longitude", "area_m2", "irrigation_efficiency_pct":
			field.Value = bootstrapNumber(field.Value)
		case "prediction_card_enabled":
			field.Value = jsvalue.Bool(bootstrapNumber(field.Value).Truthy())
		case "stage_started_on":
			if !field.Value.Truthy() {
				field.Value = jsvalue.Nil()
			}
		case "deleted_at":
			field.Value = bootstrapStamp(field.Value)
		}
		zone.Fields = append(zone.Fields, field)
	}
	zone.Set(jsvalue.Property("user", jsvalue.Obj(jsvalue.Property("user_uuid", row.Get("user_uuid")), jsvalue.Property("username", row.Get("username")))))
	return zone
}

func bootstrapValve(row jsvalue.Value) jsvalue.Value {
	status := "OPEN_TIMEOUT"
	archived := row.Get("commanded_at")
	if closeAt := row.Get("observed_close_at"); closeAt.Truthy() {
		archived = closeAt
	}
	result := row.Get("command_result")
	switch {
	case row.Get("reconciliation_state").MustString() == "CANCELLED":
		status = "CANCELLED"
	case result.Truthy() && jsvalue.Upper(result.MustString()) != "APPLIED":
		status = "COMMAND_FAILED"
	case row.Get("observed_open_at").Truthy() && row.Get("observed_close_at").Truthy():
		status = "COMPLETED"
	case row.Get("observed_open_at").Truthy():
		status = "CLOSE_TIMEOUT"
	}
	v := jsvalue.Obj(jsvalue.Property("contract_version", jsvalue.Num(1)), jsvalue.Property("expectation_id", row.Get("expectation_id")), jsvalue.Property("device_eui", jsvalue.Str(jsvalue.Upper(row.Get("device_eui").MustString()))))
	for _, key := range []string{"zone_uuid", "status", "trigger", "commanded_at", "observed_open_at", "observed_close_at", "expected_close_at", "duration_seconds", "estimated_gross_liters", "volume_source", "cancel_reason", "command_result_detail", "archived_at"} {
		val := row.Get(key)
		switch key {
		case "status":
			val = jsvalue.Str(status)
		case "duration_seconds":
			val = bootstrapNumber(row.Get("commanded_duration_seconds"))
		case "estimated_gross_liters":
			val = bootstrapNumber(val)
		case "archived_at":
			val = archived
		default:
			if !val.Truthy() {
				val = jsvalue.Nil()
			}
		}
		v.Set(jsvalue.Property(key, val))
	}
	normalizeOutboxEvent("VALVE_ACTUATION", v)
	return v
}

func bootstrapEnvironment(row jsvalue.Value) {
	if row.Get("rain_policy_version").Kind == jsvalue.Null {
		for _, key := range []string{"rain_coverage", "rain_selected_deveui", "rain_quality_reasons", "rain_received_mm"} {
			row.Set(jsvalue.Property(key, jsvalue.Nil()))
		}
	} else if raw := row.Get("rain_quality_reasons"); raw.Kind != jsvalue.Null {
		reasons, err := jsvalue.Parse([]byte(raw.MustString()))
		if err != nil || reasons.Kind != jsvalue.Array {
			reasons = jsvalue.Nil()
		}
		row.Set(jsvalue.Property("rain_quality_reasons", reasons))
	}
}

func bootstrapObject(raw jsvalue.Value) (jsvalue.Value, error) {
	v, err := jsvalue.Parse([]byte(raw.MustString()))
	if err != nil || v.Kind != jsvalue.Object {
		return jsvalue.Value{}, errors.New("invalid bootstrap policy object")
	}
	return v, nil
}

func bootstrapPolicies(ctx context.Context, db farmReadQueries, body *jsvalue.Value) error {
	policies, err := queryValues(ctx, db, bootstrapPoliciesSQL)
	if err != nil {
		return err
	}
	for i, row := range policies {
		policy := jsvalue.Obj()
		for _, key := range []string{"policy_uuid", "zone_uuid", "timezone", "enabled", "observation_window_minutes", "min_interval_minutes", "max_daily_minutes", "effective_from", "sync_version", "updated_at", "deleted_at"} {
			v := row.Get(key)
			if key == "updated_at" || key == "deleted_at" || key == "effective_from" {
				v = bootstrapStamp(v)
			}
			policy.Set(jsvalue.Property(key, v))
		}
		policy.Set(jsvalue.Property("contract_version", jsvalue.Num(1)))
		for _, key := range []string{"condition", "delivery_settings"} {
			v, err := bootstrapObject(row.Get(key + "_json"))
			if err != nil {
				return err
			}
			policy.Set(jsvalue.Property(key, v))
		}
		policies[i] = policy
	}
	body.Set(jsvalue.Property("irrigationPolicies", jsvalue.Arr(policies...)))
	projections, err := queryValues(ctx, db, bootstrapProjectionsSQL)
	if err != nil {
		return err
	}
	for _, group := range [][2]string{{"POLICY_RUNTIME", "irrigation_policy_runtime"}, {"VALVE_RUNTIME", "irrigation_policy_valve_runtime"}, {"DECISION", "irrigation_policy_decisions"}} {
		values := jsvalue.Arr()
		for _, row := range projections {
			if row.Get("projection_kind").MustString() != group[0] {
				continue
			}
			v, err := bootstrapObject(row.Get("payload_json"))
			if err != nil {
				return err
			}
			values.List = append(values.List, v)
		}
		body.Set(jsvalue.Property(group[1], values))
	}
	return nil
}

func bootstrapSnapshot(ctx context.Context, db farmReadQueries, p outboxPeer, conditional bool, at time.Time) (data []byte, err error) {
	return buildBootstrapSnapshot(ctx, db, p, conditional, at, false)
}

// Manual force includes the installation recovery state and omits zoneAgronomy.
func buildBootstrapSnapshot(ctx context.Context, db farmReadQueries, p outboxPeer, conditional bool, at time.Time, manual bool) (data []byte, err error) {
	defer jsvalue.CatchConversion(&err)
	identity, err := bootstrapIdentity(ctx, db, p, manual)
	if err != nil {
		return nil, err
	}
	body := jsvalue.Obj(jsvalue.Property("sourceNode", jsvalue.Str(p.gateway)), jsvalue.Property("gatewayDeviceEui", jsvalue.Str(p.gateway)), jsvalue.Property("gatewayIdentity", identity))
	users, err := queryValues(ctx, db, bootstrapUsersSQL)
	if err != nil {
		return nil, err
	}
	for i, u := range users {
		name := u.Get("server_username")
		if !name.Truthy() {
			name = u.Get("username")
		}
		users[i] = jsvalue.Obj(jsvalue.Property("user_uuid", u.Get("user_uuid")), jsvalue.Property("username", name), jsvalue.Property("cloudUserId", u.Get("cloud_user_id")))
	}
	body.Set(jsvalue.Property("users", jsvalue.Arr(users...)))
	schedules := bootstrapLegacySchedulesSQL
	if conditional {
		schedules = bootstrapConditionalSchedulesSQL
		if err := bootstrapPolicies(ctx, db, &body); err != nil {
			return nil, err
		}
	}
	var lower int64
	if err := db.QueryRowContext(ctx, "SELECT max(0,coalesce(max(id)-200,0)) FROM irrigation_events").Scan(&lower); err != nil {
		return nil, err
	}
	day := []any{jsdate.ISOString(at)}
	month := []any{jsdate.ISOString(at.Add(-30 * 24 * time.Hour))}
	// Keep device parents before their valve schedules. The three sample
	// streams take the newest 500, then transmit them in ascending order.
	for _, part := range []struct {
		key, sql string
		args     []any
	}{
		{"devices", bootstrapDevicesSQL, nil}, {"watermark_calibrations", bootstrapWatermarkSQL, nil},
		{"zones", bootstrapZonesSQL, nil}, {"schedules", bootstrapSchedulesSQL, nil},
		{"valve_schedules", schedules, nil}, {"valve_settings", bootstrapValveSettingsSQL, nil}, {"valve_actuations", bootstrapActuationsSQL, nil},
		{"sensorData", bootstrapSensorSQL, []any{jsdate.ISOString(at.Add(-72 * time.Hour))}},
		{"dendroReadings", bootstrapDendroSQL, month}, {"chameleonReadings", bootstrapChameleonSQL, month},
		{"dendroDaily", bootstrapDailySQL, day}, {"zoneRecommendations", bootstrapRecommendationsSQL, day},
		{"zoneEnvironments", bootstrapEnvironmentsSQL, day}, {"zoneAgronomy", bootstrapAgronomySQL, day},
		{"gatewayLocations", bootstrapLocationsSQL, nil}, {"irrigationEvents", bootstrapEventsSQL, []any{lower}},
	} {
		if manual && part.key == "zoneAgronomy" {
			continue
		}
		rows, err := queryValues(ctx, db, part.sql, part.args...)
		if err != nil {
			return nil, err
		}
		switch part.key {
		case "sensorData", "dendroReadings", "chameleonReadings":
			slices.Reverse(rows)
		case "zones":
			for i, v := range rows {
				rows[i] = bootstrapZone(v)
			}
		case "valve_actuations":
			for i, v := range rows {
				rows[i] = bootstrapValve(v)
			}
		case "irrigationEvents":
			for i, v := range rows {
				rows[i] = bootstrapEvent(v)
			}
		case "zoneEnvironments":
			for _, v := range rows {
				bootstrapEnvironment(v)
			}
		case "devices", "watermark_calibrations", "schedules", "valve_schedules", "valve_settings":
			for _, v := range rows {
				for _, k := range []string{"deleted_at", "last_applied_at", "updated_at"} {
					if field := v.Get(k); field.Kind != jsvalue.Undefined {
						v.Set(jsvalue.Property(k, bootstrapStamp(field)))
					}
				}
			}
		}
		body.Set(jsvalue.Property(part.key, jsvalue.Arr(rows...)))
	}
	return jsvalue.Stringify(body)
}
