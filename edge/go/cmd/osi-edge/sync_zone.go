package main

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf16"

	"osi-edge/internal/jsvalue"
)

type zoneDelivery struct {
	env           jsvalue.Value
	terra, legacy bool
	target        int64
	hash          string
}

func zoneDigest(v jsvalue.Value) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(rainCanonicalJSON(v))))
}

// The ledger and zone module both omit command_id at every depth.
// Terra hashes the emitted event unchanged instead.
func zoneIntent(v jsvalue.Value) jsvalue.Value {
	switch v.Kind {
	case jsvalue.Object:
		fields := make([]jsvalue.Field, 0, len(v.Fields))
		for _, f := range v.Fields {
			if string(utf16.Decode(f.Key)) == "command_id" {
				continue
			}
			f.Value = zoneIntent(f.Value)
			fields = append(fields, f)
		}
		v.Fields = fields
	case jsvalue.Array:
		v.List = slices.Clone(v.List)
		for i := range v.List {
			v.List[i] = zoneIntent(v.List[i])
		}
	}
	return v
}

func zoneShape(v jsvalue.Value, field, required, optional string) string {
	if v.Kind != jsvalue.Object {
		return field + " must be an object"
	}
	keys := strings.Fields(required)
	var missing, extra []string
	for _, k := range keys {
		if v.Get(k).Kind == jsvalue.Undefined {
			missing = append(missing, k)
		}
	}
	allowed := append(keys, strings.Fields(optional)...)
	for _, f := range v.Fields {
		k := string(utf16.Decode(f.Key))
		if !slices.Contains(allowed, k) {
			extra = append(extra, k)
		}
	}
	if len(missing)+len(extra) == 0 {
		return ""
	}
	list := func(keys []string) string {
		if len(keys) == 0 {
			return "none"
		}
		return strings.Join(keys, ",")
	}
	return field + " shape mismatch; missing=" + list(missing) + ", extra=" + list(extra)
}

func zoneID(v jsvalue.Value) string { return jsvalue.Lower(dispatchText(v)) }

// Presence of even one exact-base discriminator prevents a malformed
// envelope from falling through to a less restrictive legacy UPDATE.
func (c *localDelivery) bindZone() bool {
	z, p := c.zone, c.payload
	if c.kind == "UPSERT_ZONE_CONFIG" {
		if p.Get("terraConfigurationOperation").Bool {
			z.terra = true
			return c.bindTerra()
		}
	} else {
		for _, k := range strings.Fields("command_id effect_key base_sync_version target_sync_version zone") {
			if p.Get(k).Kind != jsvalue.Undefined {
				return c.bindExactZone()
			}
		}
	}
	z.legacy = true
	c.key = commandFirst(p.Get("zoneUuid"), p.Get("zone_uuid")).OrEmpty().MustString()
	return c.key != ""
}

func (c *localDelivery) bindExactZone() bool {
	p := c.payload
	if zoneShape(p, "payload", "command_id command_type effect_key zone_uuid gateway_device_eui base_sync_version target_sync_version zone", "") != "" ||
		p.Get("command_type").Kind != jsvalue.String || p.Get("command_type").MustString() != c.kind || !dispatchUUID(jsvalue.Lower(p.Get("command_id").MustString())) || upperTrim(dispatchText(p.Get("gateway_device_eui"))) != c.gateway {
		return false
	}
	c.key = zoneID(p.Get("zone_uuid"))
	base, target := p.Get("base_sync_version"), p.Get("target_sync_version")
	r := p.Get("zone")
	if !dispatchUUID(c.key) || !deliveryInteger(base) || !deliveryInteger(target) || target.Num != base.Num+1 || zoneID(r.Get("zone_uuid")) != c.key || !deliveryInteger(r.Get("sync_version")) || r.Get("sync_version").Num != target.Num {
		return false
	}
	c.resource = r
	c.base, c.zone.target = int64(base.Num), int64(target.Num)
	prefix := "zone"
	if c.kind == "DELETE_ZONE" {
		prefix = "zone_delete"
	}
	c.effect = fmt.Sprintf("%s:%s:%d", prefix, c.key, c.base)
	c.zone.hash = zoneDigest(zoneIntent(p))
	return dispatchText(commandFirst(p.Get("effect_key"), c.zone.env.Get("effectKey"))) == c.effect
}

func (c *localDelivery) bindTerra() bool {
	p, e := c.payload, c.zone.env
	if zoneShape(p, "payload", "commandType zoneUuid gatewayDeviceEui ownerUserUuid baseSyncVersion syncVersion cropType variety phenologicalStage terraConfigurationOperation", "") != "" {
		return false
	}
	for _, k := range strings.Fields("commandType zoneUuid gatewayDeviceEui ownerUserUuid cropType variety phenologicalStage") {
		v := p.Get(k)
		if k == "variety" && v.Kind == jsvalue.Null {
			continue
		}
		if v.Kind != jsvalue.String || dispatchText(v) == "" || len(jsvalue.Str(dispatchText(v)).Text) > 128 {
			return false
		}
	}
	c.key = zoneID(p.Get("zoneUuid"))
	owner := p.Get("ownerUserUuid")
	if !membershipZoneUUID.MatchString(zoneID(owner)) && !dispatchHex.MatchString(owner.MustString()) {
		return false
	}
	base, target, outer := p.Get("baseSyncVersion"), p.Get("syncVersion"), e.Get("appliedSyncVersion")
	if !deliveryInteger(base) || !deliveryInteger(target) || !deliveryInteger(outer) || target.Num <= base.Num || target.Num != outer.Num {
		return false
	}
	c.base, c.zone.target = int64(base.Num), int64(target.Num)
	if effect := e.Get("effectKey"); effect.Kind != jsvalue.Null && effect.Kind != jsvalue.Undefined {
		c.effect = dispatchText(effect)
		if effect.Kind != jsvalue.String || c.effect == "" || len(jsvalue.Str(c.effect).Text) > 255 {
			return false
		}
	}
	return upperTrim(dispatchText(p.Get("commandType"))) == c.kind && hex16.MatchString(upperTrim(dispatchText(p.Get("gatewayDeviceEui")))) &&
		membershipZoneUUID.MatchString(c.key) && e.Get("aggregateType").Kind == jsvalue.String && upperTrim(dispatchText(e.Get("aggregateType"))) == "ZONE" &&
		e.Get("aggregateKey").Kind == jsvalue.String && zoneID(e.Get("aggregateKey")) == c.key && e.Get("eventUuid").Kind == jsvalue.String && membershipZoneUUID.MatchString(zoneID(e.Get("eventUuid")))
}

func (c localDelivery) zoneRow(ctx context.Context, tx *farmConn) (jsvalue.Value, error) {
	q := "SELECT * FROM irrigation_zones WHERE zone_uuid=?"
	if c.zone.terra {
		q = "SELECT z.*,u.user_uuid AS owner_user_uuid FROM irrigation_zones z JOIN users u ON u.id=z.user_id WHERE z.zone_uuid=?"
	}
	rows, err := queryZones(ctx, tx, q, c.key)
	if err != nil || len(rows) == 0 {
		return jsvalue.Value{}, err
	}
	return rows[0], nil
}

func (c *localDelivery) applyZone(ctx context.Context, tx *farmConn, held map[string]struct{}) (jsvalue.Value, error) {
	row, err := c.zoneRow(ctx, tx)
	if err != nil {
		return jsvalue.Value{}, err
	}
	if c.zone.legacy {
		return c.legacyZone(ctx, tx, row)
	}
	version := int64(0)
	if row.Kind == jsvalue.Object {
		version = int64(row.Get("sync_version").MustNumber())
	}
	var reason, code string
	if c.zone.terra {
		code, reason, err = c.applyTerra(ctx, tx, row, version)
	} else {
		reason, err = c.applyExactZone(ctx, tx, row, version, held)
	}
	if err != nil {
		return jsvalue.Value{}, err
	}
	result, status := "APPLIED", "ACKED"
	if reason == "" {
		version = c.zone.target
	} else {
		result, status = "REJECTED_PERMANENT", "NACKED"
		if c.zone.terra {
			result = "NACKED"
		} else if strings.HasPrefix(reason, "base_sync_version conflict:") {
			result = "CONFLICT"
		}
	}
	p, s := jsvalue.Property, jsvalue.Str
	ack := jsvalue.Obj(p("commandId", jsvalue.Num(float64(c.id))), p("commandType", s(c.kind)), p("effectKey", nullableText(sql.NullString{String: c.effect, Valid: c.effect != ""})),
		p("status", s(status)), p("result", s(result)), p("appliedSyncVersion", jsvalue.Num(float64(version))), p("duplicate", jsvalue.Bool(false)),
		p("gatewayDeviceEui", s(c.gateway)), p("appliedAt", s(c.stamp)), p("resourceUuid", s(c.key)), p("payloadHash", nullableText(sql.NullString{String: c.zone.hash, Valid: c.zone.hash != ""})))
	if reason != "" {
		ack.Set(p("reason", s(reason)))
	}
	if c.zone.terra {
		ack.Set(p("eventUuid", s(zoneID(c.zone.env.Get("eventUuid")))))
		ack.Set(p("aggregateType", s("ZONE")))
		ack.Set(p("aggregateKey", s(c.key)))
		if code != "" {
			ack.Set(p("reasonCode", s(code)))
		}
	}
	return ack, nil
}

func (c localDelivery) applyTerra(ctx context.Context, tx *farmConn, row jsvalue.Value, version int64) (string, string, error) {
	p := c.payload
	switch {
	case row.Kind != jsvalue.Object:
		return "missing_resource", "zone is not present locally", nil
	case upperTrim(dispatchText(p.Get("gatewayDeviceEui"))) != c.gateway:
		return "gateway_mismatch", "command gateway differs from runtime", nil
	case upperTrim(dispatchText(row.Get("gateway_device_eui"))) != c.gateway:
		return "gateway_mismatch", "zone belongs to another gateway", nil
	case zoneID(row.Get("owner_user_uuid")) != zoneID(p.Get("ownerUserUuid")):
		return "owner_mismatch", "zone belongs to another owner", nil
	case row.Get("deleted_at").Kind != jsvalue.Null:
		return "missing_resource", "zone is deleted", nil
	case version != c.base:
		return "base_version_conflict", fmt.Sprintf("base version %d does not match current version %d", c.base, version), nil
	}
	var u zoneConfigUpdate
	stage := jsvalue.Str(dispatchText(p.Get("phenologicalStage")))
	u.set("crop_type", dispatchText(p.Get("cropType")))
	u.set("variety", rainTextArg(dispatchText(p.Get("variety"))))
	u.set("phenological_stage", stage.MustString())
	u.setStageStart(jsvalue.Nil(), dispatchText(row.Get("timezone")), stage, jsvalue.Value{}, nil, c.zoneTime())
	if err := c.updateZone(ctx, tx, u, c.zone.target); err != nil {
		return "", "", err
	}
	// Terra acknowledges the canonical event emitted by the trigger.
	var raw string
	err := tx.QueryRowContext(ctx, `SELECT payload_json FROM sync_outbox WHERE aggregate_type='ZONE' AND aggregate_key=? AND sync_version=? ORDER BY rowid DESC LIMIT 1`, c.key, c.zone.target).Scan(&raw)
	if err != nil {
		return "", "", err
	}
	event, err := jsvalue.Parse([]byte(raw))
	if err != nil || event.Kind != jsvalue.Object {
		return "", "", errors.New("invalid canonical zone event")
	}
	c.zone.hash = zoneDigest(event)
	return "", "", nil
}

func (c localDelivery) zoneTime() time.Time { t, _ := time.Parse(time.RFC3339Nano, c.stamp); return t }
func (c localDelivery) updateZone(ctx context.Context, tx *farmConn, u zoneConfigUpdate, version any) error {
	u.set("sync_version", version)
	u.set("updated_at", c.stamp)
	_, err := tx.ExecContext(ctx, "UPDATE irrigation_zones SET "+strings.Join(u.sets, ",")+" WHERE zone_uuid=?", append(u.args, c.key)...)
	return err
}

var zoneProvider = regexp.MustCompile("^[a-z_]{1,20}$")

func zoneStart(v jsvalue.Value) (jsvalue.Value, bool) {
	if v.Kind == jsvalue.Undefined {
		return v, true
	}
	text := dispatchText(v)
	if text == "" {
		return jsvalue.Nil(), true
	}
	t, err := time.Parse(time.DateOnly, text)
	if err != nil || t.Year() < 100 {
		return jsvalue.Value{}, false
	}
	return jsvalue.Str(text), true
}
