package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"osi-edge/internal/jsvalue"
)

type zoneSnapshot struct {
	name, owner, weather string
	stage, start         jsvalue.Value
	fields               zoneConfigUpdate
}

func (c localDelivery) normalizeZone(z *zoneSnapshot) string {
	v := c.resource
	keys := "contract_version zone_uuid gateway_device_eui sync_version deleted_at"
	optional := ""
	if c.kind != "DELETE_ZONE" {
		keys += " name timezone latitude longitude phenological_stage calibration_key crop_type variety soil_type irrigation_method area_m2 irrigation_efficiency_pct scheduling_mode prediction_card_enabled notes user"
		optional = "weather_source"
		if c.kind == "UPSERT_ZONE" {
			optional += " stage_started_on"
		}
	}
	if reason := zoneShape(v, "zone", keys, optional); reason != "" {
		return reason
	}
	if v.Get("contract_version").Num != 1 {
		return "zone.contract_version must equal 1"
	}
	if c.kind == "DELETE_ZONE" {
		text := dispatchText(v.Get("deleted_at"))
		if text == "" {
			return "zone.deleted_at is required"
		}
		if len(text) > 64 {
			return "zone.deleted_at must not exceed 64 characters"
		}
		if _, err := time.Parse("2006-01-02T15:04:05.000Z", text); err != nil || len(text) != 24 {
			return "zone.deleted_at must be a canonical ISO timestamp"
		}
		return ""
	}
	var failure string
	text := func(k string, value jsvalue.Value, n int, required bool) string {
		s := dispatchText(value)
		if failure == "" {
			if required && s == "" {
				failure = "zone." + k + " is required"
			} else if len(jsvalue.Str(s).Text) > n {
				failure = fmt.Sprintf("zone.%s must not exceed %d characters", k, n)
			}
		}
		return s
	}
	number := func(k string, min, max float64) {
		x := v.Get(k)
		if x.Kind != jsvalue.Null && failure == "" {
			if x.Kind != jsvalue.Number || math.IsNaN(x.Num) || math.IsInf(x.Num, 0) {
				failure = "zone." + k + " must be finite or null"
			} else if x.Num < min || x.Num > max || (min == 0 && x.Num == 0) {
				failure = "zone." + k + " is outside its valid range"
			}
		}
		z.fields.set(k, rainArg(x))
	}
	if c.kind == "UPSERT_ZONE" {
		name, err := normalizeEntityName(v.Get("name"))
		if err != nil {
			return "zone.name is invalid: " + err.code
		}
		z.name = name
	} else {
		text("name", v.Get("name"), 128, true)
	}
	z.fields.set("timezone", text("timezone", v.Get("timezone"), 64, true))
	number("latitude", -90, 90)
	number("longitude", -180, 180)
	for _, k := range strings.Fields("phenological_stage calibration_key crop_type variety soil_type irrigation_method") {
		limit := 128
		if k == "phenological_stage" {
			limit = 64
		}
		val := text(k, v.Get(k), limit, false)
		if val == "" && (k == "phenological_stage" || k == "calibration_key") {
			val = "default"
		}
		if k == "phenological_stage" {
			z.stage = jsvalue.Str(val)
		}
		z.fields.set(k, rainTextArg(val))
	}
	number("area_m2", 0, math.MaxFloat64)
	number("irrigation_efficiency_pct", 0, 100)
	mode := jsvalue.Lower(text("scheduling_mode", v.Get("scheduling_mode"), 32, true))
	if failure != "" {
		return failure
	}
	if mode != "local" && mode != "server_preferred" {
		return "zone.scheduling_mode is invalid"
	}
	z.fields.set("scheduling_mode", mode)
	flag := v.Get("prediction_card_enabled")
	if flag.Kind != jsvalue.Boolean && !(flag.Kind == jsvalue.Number && (flag.Num == 0 || flag.Num == 1)) {
		return "zone.prediction_card_enabled must be boolean"
	}
	z.fields.set("prediction_card_enabled", flag.MustNumber())
	z.fields.set("notes", rainTextArg(text("notes", v.Get("notes"), 4096, false)))
	if failure != "" {
		return failure
	}
	z.weather = jsvalue.Lower(dispatchText(v.Get("weather_source")))
	if z.weather != "" && !zoneProvider.MatchString(z.weather) {
		return "zone.weather_source must be 1 to 20 lower-case letters or underscores"
	}
	start, ok := zoneStart(v.Get("stage_started_on"))
	if !ok {
		return "zone.stage_started_on must be YYYY-MM-DD or null"
	}
	z.start = start
	user := v.Get("user")
	if reason := zoneShape(user, "zone.user", "user_uuid", "username cloudUserId"); reason != "" {
		return reason
	}
	z.owner = zoneID(user.Get("user_uuid"))
	if z.owner == "" {
		return "zone.user.user_uuid is required"
	}
	if !dispatchUUID(z.owner) {
		return "zone.user.user_uuid must be a contract UUID"
	}
	text("user.username", user.Get("username"), 64, false)
	if failure != "" {
		return failure
	}
	if id := user.Get("cloudUserId"); id.Kind != jsvalue.Null && id.Kind != jsvalue.Undefined && (!deliveryInteger(id) || id.Num == 0) {
		return "zone.user.cloudUserId must be a positive integer or null"
	}
	if v.Get("deleted_at").Kind != jsvalue.Null {
		return "zone.deleted_at must be null for an upsert"
	}
	return ""
}

func (c localDelivery) applyExactZone(ctx context.Context, tx *farmConn, row jsvalue.Value, version int64, held map[string]struct{}) (string, error) {
	var z zoneSnapshot
	if reason := c.normalizeZone(&z); reason != "" {
		return reason, nil
	}
	if upperTrim(dispatchText(c.resource.Get("gateway_device_eui"))) != c.gateway {
		return "Zone gateway does not match this gateway", nil
	}
	if version != c.base {
		return fmt.Sprintf("base_sync_version conflict: expected %d", version), nil
	}
	if g := row.Get("gateway_device_eui"); g.Truthy() && upperTrim(g.MustString()) != c.gateway {
		return "Existing zone belongs to another gateway", nil
	}
	exists := row.Kind == jsvalue.Object
	if !exists && c.kind != "UPSERT_ZONE" {
		return "Zone is not present locally", nil
	}
	if exists && row.Get("deleted_at").Kind != jsvalue.Null {
		if c.kind == "DELETE_ZONE" {
			return "Zone is already deleted", nil
		}
		return "Zone is deleted", nil
	}
	if c.kind == "DELETE_ZONE" {
		return "", c.deleteZoneSnapshot(ctx, tx, row, held)
	}
	var owner int64
	err := tx.QueryRowContext(ctx, "SELECT id FROM users WHERE user_uuid=? AND disabled_at IS NULL LIMIT 1", z.owner).Scan(&owner)
	if errors.Is(err, sql.ErrNoRows) {
		return "Zone owner is not present locally", nil
	}
	if err != nil {
		return "", err
	}
	if exists && row.Get("user_id").Num != float64(owner) {
		return "Zone owner cannot be changed", nil
	}
	if c.kind == "UPSERT_ZONE_LOCATION" {
		var u zoneConfigUpdate
		u.set("latitude", rainArg(c.resource.Get("latitude")))
		u.set("longitude", rainArg(c.resource.Get("longitude")))
		return "", c.updateZone(ctx, tx, u, c.zone.target)
	}
	z.fields.set("name", z.name)
	if z.weather != "" {
		z.fields.set("weather_source", z.weather)
	}
	if !exists {
		z.fields.set("gateway_device_eui", c.gateway)
		return "", c.insertZone(ctx, tx, z.fields, owner, c.zone.target, z.start)
	}
	z.fields.setStageStart(jsvalue.Nil(), dispatchText(row.Get("timezone")), z.stage, z.start, rainArg(z.start), c.zoneTime())
	return "", c.updateZone(ctx, tx, z.fields, c.zone.target)
}

// Only the fixed column assignments built above or by the legacy full
// snapshot enter this insert. Stage transitions are update-only expressions.
func (c localDelivery) insertZone(ctx context.Context, tx *farmConn, u zoneConfigUpdate, owner int64, version any, start jsvalue.Value) error {
	u.set("user_id", owner)
	u.set("zone_uuid", c.key)
	u.set("sync_version", version)
	u.set("created_at", c.stamp)
	u.set("updated_at", c.stamp)
	u.set("stage_started_on", rainArg(start))
	cols := make([]string, len(u.sets))
	for i, set := range u.sets {
		cols[i] = strings.TrimSuffix(set, "=?")
	}
	_, err := tx.ExecContext(ctx, "INSERT INTO irrigation_zones("+strings.Join(cols, ",")+") VALUES("+strings.Repeat("?,", len(cols)-1)+"?)", u.args...)
	return err
}
