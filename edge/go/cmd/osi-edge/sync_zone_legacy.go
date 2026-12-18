package main

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"osi-edge/internal/jsvalue"
)

func (c *localDelivery) legacyZone(ctx context.Context, tx *farmConn, row jsvalue.Value) (jsvalue.Value, error) {
	p, e := c.payload, c.zone.env
	version := commandFirst(e.Get("appliedSyncVersion"), p.Get("syncVersion"), jsvalue.Num(1)).MustNumber()
	if math.IsInf(version, 0) || math.IsNaN(version) || version == 0 {
		version = 1
	}
	current := row.Get("sync_version").Num
	reason := ""
	switch {
	case row.Get("deleted_at").Truthy() || row.Get("deleted_at").Kind == jsvalue.String:
		if c.kind != "DELETE_ZONE" || version != current || !p.Get("deletedAt").Truthy() || p.Get("deletedAt").MustString() != row.Get("deleted_at").MustString() {
			reason = "zone_deleted"
		}
	case row.Kind == jsvalue.Undefined || version > current:
		if err := c.writeLegacyZone(ctx, tx, row, version); err != nil {
			return jsvalue.Value{}, err
		}
	case version < current:
		reason = "stale_sync_version"
	default:
		// Compare SQLite's stored values, including affinity conversion. Discard
		// both the probe and the trigger-generated event before recording the ACK.
		if _, err := tx.ExecContext(ctx, "SAVEPOINT legacy_zone_replay"); err != nil {
			return jsvalue.Value{}, err
		}
		if err := c.writeLegacyZone(ctx, tx, row, version); err != nil {
			return jsvalue.Value{}, err
		}
		after, err := c.zoneRow(ctx, tx)
		if err != nil {
			return jsvalue.Value{}, err
		}
		if _, err = tx.ExecContext(ctx, "ROLLBACK TO legacy_zone_replay"); err != nil {
			return jsvalue.Value{}, err
		}
		if _, err = tx.ExecContext(ctx, "RELEASE legacy_zone_replay"); err != nil {
			return jsvalue.Value{}, err
		}
		after.Set(jsvalue.Property("updated_at", row.Get("updated_at")))
		if rainJSON(row) != rainJSON(after) {
			reason = "version_conflict"
		}
	}
	status, result := "ACKED", "APPLIED"
	v := jsvalue.Num(version)
	if !deliveryInteger(v) {
		v = jsvalue.Nil()
	}
	if reason != "" {
		status, result = "FAILED_RETRYABLE", "FAILED_RETRYABLE"
	} else {
		c.effect = dispatchText(commandFirst(p.Get("effect_key"), p.Get("effectKey"), e.Get("effectKey")))
	}
	prop, s := jsvalue.Property, jsvalue.Str
	detail := jsvalue.Nil()
	if reason != "" {
		detail = s(reason)
	}
	ack := jsvalue.Obj(prop("commandId", jsvalue.Num(float64(c.id))), prop("commandType", s(c.kind)), prop("status", s(status)), prop("result", s(result)), prop("appliedAt", s(c.stamp)), prop("requestedSyncVersion", v), prop("appliedSyncVersion", v), prop("duplicate", jsvalue.Bool(false)), prop("reason", detail), prop("detail", detail))
	for _, k := range []string{"eventUuid", "aggregateType", "aggregateKey"} {
		value := e.Get(k)
		if value.Kind == jsvalue.Undefined {
			value = jsvalue.Nil()
		}
		ack.Set(prop(k, value))
	}
	return ack, nil
}

func (c localDelivery) writeLegacyZone(ctx context.Context, tx *farmConn, row jsvalue.Value, version float64) error {
	p := c.payload
	full := c.kind == "UPSERT_ZONE"
	var u zoneConfigUpdate
	var owner int64
	var badNumber bool
	number := func(k string, v jsvalue.Value) {
		if v.Kind == jsvalue.Undefined || v.Kind == jsvalue.Null {
			u.set(k, nil)
			return
		}
		n := v.MustNumber()
		if math.IsNaN(n) || math.IsInf(n, 0) {
			badNumber = true
			return
		}
		// sqlite344Real parses unsigned decimal digits. Apply the sign
		// separately, as SQLite does for negative SQL literals.
		magnitude := sqlite344Real(jsvalue.Num(math.Abs(n)).MustString())
		u.set(k, math.Copysign(magnitude, n))
	}
	if c.kind == "DELETE_ZONE" {
		u.set("deleted_at", commandFirst(p.Get("deletedAt"), jsvalue.Str(c.stamp)).MustString())
		return c.updateZone(ctx, tx, u, version)
	}
	if full || c.kind == "UPSERT_ZONE_LOCATION" {
		number("latitude", p.Get("latitude"))
		number("longitude", p.Get("longitude"))
		if badNumber {
			return errors.New("invalid legacy coordinates")
		}
		if !full {
			return c.updateZone(ctx, tx, u, version)
		}
	}
	if full {
		user := commandFirst(p.Get("user"), p)
		var cloud any
		if n := user.Get("cloudUserId").MustNumber(); !math.IsNaN(n) && !math.IsInf(n, 0) {
			cloud = n
		}
		name := rainArg(commandFirst(user.Get("username")))
		err := tx.QueryRowContext(ctx, `SELECT id FROM users WHERE user_uuid=? OR username=? OR server_username=? OR cloud_user_id=? LIMIT 1`, rainArg(commandFirst(user.Get("userUuid"))), name, name, cloud).Scan(&owner)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if normalized, invalid := normalizeEntityName(p.Get("name")); invalid == nil {
			u.set("name", normalized)
		} else if row.Kind == jsvalue.Undefined {
			u.set("name", "Zone")
		}
		u.set("gateway_device_eui", commandFirst(p.Get("gatewayDeviceEui"), p.Get("gateway_device_eui"), jsvalue.Str(c.gateway)).MustString())
		u.set("deleted_at", rainArg(commandFirst(p.Get("deletedAt"), p.Get("deleted_at"))))
	}
	first := func(a, b string) jsvalue.Value {
		v := p.Get(a)
		if v.Kind == jsvalue.Undefined {
			return p.Get(b)
		}
		return v
	}
	var stage jsvalue.Value
	for _, pair := range [][2]string{{"cropType", "crop_type"}, {"variety", "variety"}, {"soilType", "soil_type"}, {"irrigationMethod", "irrigation_method"}, {"notes", "notes"}, {"timezone", "timezone"}, {"phenologicalStage", "phenological_stage"}, {"calibrationKey", "calibration_key"}} {
		camel, k := pair[0], pair[1]
		val := first(k, camel)
		if full {
			val = p.Get(camel)
			if !val.Truthy() {
				val = p.Get(k)
			}
			if !val.Truthy() {
				switch k {
				case "phenological_stage", "calibration_key":
					val = jsvalue.Str("default")
				case "timezone":
					val = jsvalue.Str("UTC")
				}
			}
		}
		if !full && val.Kind == jsvalue.Undefined {
			continue
		}
		if k == "phenological_stage" {
			stage = val
			if !full {
				stage = first(camel, k)
			}
		}
		if val.Kind == jsvalue.Null || val.Kind == jsvalue.Undefined {
			u.set(k, nil)
		} else {
			u.set(k, val.MustString())
		}
	}
	for _, pair := range [][2]string{{"areaM2", "area_m2"}, {"irrigationEfficiencyPct", "irrigation_efficiency_pct"}} {
		v := first(pair[0], pair[1])
		if full && v.Kind == jsvalue.Null {
			v = p.Get(pair[1])
		}
		if full || v.Kind != jsvalue.Undefined {
			number(pair[1], v)
		}
	}
	if badNumber {
		return errors.New("invalid legacy zone number")
	}
	if m := first("schedulingMode", "scheduling_mode"); full || m.Kind != jsvalue.Undefined {
		mode := "local"
		if full {
			m = commandFirst(p.Get("schedulingMode"), p.Get("scheduling_mode"))
		}
		if jsvalue.Lower(dispatchText(m)) == "server_preferred" {
			mode = "server_preferred"
		}
		u.set("scheduling_mode", mode)
	}
	if flag := first("predictionCardEnabled", "prediction_card_enabled"); full || flag.Kind != jsvalue.Undefined {
		u.set("prediction_card_enabled", jsvalue.Bool(flag.Truthy()).MustNumber())
	}
	if raw := first("weatherSource", "weather_source"); raw.Kind != jsvalue.Undefined {
		w := jsvalue.Lower(dispatchText(raw))
		if w == "" && !full {
			w = "auto"
		}
		if zoneProvider.MatchString(w) {
			u.set("weather_source", w)
		}
	}
	start, _ := zoneStart(first("stageStartedOn", "stage_started_on"))
	if full && row.Kind == jsvalue.Undefined {
		return c.insertZone(ctx, tx, u, owner, version, start)
	}
	if stage.Kind != jsvalue.Undefined {
		u.setStageStart(p.Get("timezone"), "UTC", stage, start, rainArg(start), c.zoneTime())
	} else if start.Kind != jsvalue.Undefined {
		u.set("stage_started_on", rainArg(start))
	}
	return c.updateZone(ctx, tx, u, version)
}
