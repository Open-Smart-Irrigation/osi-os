package main

import (
	"crypto/sha256"
	"fmt"
	"math"
	"osi-edge/internal/jsdate"
	"osi-edge/internal/jsvalue"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

var wmInstant = regexp.MustCompile(`^\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d(?:\.\d+)?(Z|[+-]\d\d:?\d\d)$`)

func wmISO(s string, calibration bool) string {
	m := wmInstant.FindStringSubmatch(s)
	if m == nil {
		return ""
	}
	if _, err := time.Parse("2006-01-02", s[:10]); err != nil {
		return ""
	}
	if calibration {
		if s[:4] < "0100" || len(m[1]) == 5 {
			return ""
		}
	} else {
		if s[11:13] > "23" {
			return ""
		}
		if m[1] != "Z" {
			offset := strings.ReplaceAll(m[1], ":", "")
			h, _ := strconv.Atoi(offset[:3])
			mins, _ := strconv.Atoi(offset[3:])
			// Match the signed hours and unsigned minutes of the pinned validator.
			if math.Abs(float64(h*60+mins)) > 840 {
				return ""
			}
		}
	}
	t, ok := jsdate.Parse(s, time.UTC)
	if !ok {
		return ""
	}
	return jsdate.ISOString(t)
}

// WATERMARK normalizes typed fields only. Text resembling an identifier
// in e.g. a calibration note must hash verbatim. Empty output means invalid.
func wmCanonical(v jsvalue.Value, field string) string {
	switch v.Kind {
	case jsvalue.Object:
		fields := slices.Clone(v.Fields)
		slices.SortFunc(fields, func(a, b jsvalue.Field) int { return slices.Compare(a.Key, b.Key) })
		parts := make([]string, len(fields))
		for i, f := range fields {
			key := jsvalue.Value{Kind: jsvalue.String, Text: f.Key}
			val := wmCanonical(f.Value, key.MustString())
			if val == "" {
				return ""
			}
			parts[i] = rainJSON(key) + ":" + val
		}
		return "{" + strings.Join(parts, ",") + "}"
	case jsvalue.Array:
		parts := make([]string, len(v.List))
		for i, item := range v.List {
			parts[i] = wmCanonical(item, "")
			if parts[i] == "" {
				return ""
			}
		}
		return "[" + strings.Join(parts, ",") + "]"
	case jsvalue.String:
		switch field {
		case "gateway_device_eui", "device_eui":
			s := jsvalue.Upper(v.MustString())
			if !hex16.MatchString(s) {
				return ""
			}
			v = jsvalue.Str(s)
		case "command_id", "user_uuid", "actor_user_uuid":
			if field == "actor_user_uuid" && dispatchHex.MatchString(v.MustString()) {
				break
			}
			s := jsvalue.Lower(v.MustString())
			if !membershipZoneUUID.MatchString(s) {
				return ""
			}
			v = jsvalue.Str(s)
		case "created_at", "deleted_at", "measured_at", "recorded_at", "requested_at", "updated_at":
			s := wmISO(v.MustString(), false)
			if s == "" {
				return ""
			}
			v = jsvalue.Str(s)
		}
	case jsvalue.Number:
		if math.IsNaN(v.Num) || math.IsInf(v.Num, 0) {
			return ""
		}
		if v.Num == 0 {
			return "0"
		}
		return strconv.FormatFloat(v.Num, 'f', -1, 64)
	case jsvalue.Undefined:
		return ""
	}
	return rainJSON(v)
}

func wmHash(s string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(s))) }

const (
	wmSet       = "SET_WATERMARK_CALIBRATION"
	wmDelete    = "DELETE_WATERMARK_CALIBRATION"
	wmDepths    = "UPSERT_DEVICE_SOIL_DEPTHS"
	wmChameleon = "SET_CHAMELEON_CONFIG"
)

type watermarkCommand struct {
	env, intent                                          jsvalue.Value
	device, actor, resource, op, bindingHash, intentHash string
	wmBackfill
}

func (c *localDelivery) wmIdentity() string {
	p, w := c.payload, c.wm
	w.device = p.Get("device_eui").MustString()
	w.actor = p.Get("actor_user_uuid").MustString()
	if p.Get("command_type").MustString() != c.kind || !membershipZoneUUID.MatchString(p.Get("command_id").MustString()) || !dispatchUUID(w.actor) {
		return "malformed_command"
	}
	if !hex16.MatchString(w.device) || !hex16.MatchString(c.gateway) || p.Get("gateway_device_eui").MustString() != c.gateway {
		return "binding_mismatch"
	}
	base := p.Get("base_sync_version")
	if !deliveryInteger(base) {
		return "malformed_command"
	}
	c.base = int64(base.Num)
	prefix := "watermark_calibration"
	w.resource, w.op = "WATERMARK_CALIBRATION", "set"
	switch c.kind {
	case wmDelete:
		w.op = "delete"
	case wmChameleon:
		prefix, w.resource = "chameleon_config", "DEVICE"
	case wmDepths:
		prefix, w.resource = "device_soil_depths", "DEVICE"
	}
	c.effect = fmt.Sprintf("%s:%s:%s:%s:%d", prefix, w.op, c.gateway, w.device, c.base)
	op := p.Get("operation")
	if op.Kind != jsvalue.String || op.MustString() != w.op || commandFirst(p.Get("effect_key"), p.Get("effectKey")).MustString() != c.effect {
		return "binding_mismatch"
	}
	return ""
}

func (c localDelivery) wmBind() bool {
	w := c.wm
	intent := wmCanonical(w.intent, "")
	claim := c.payload.Get("normalized_intent")
	if intent == "" || claim.Kind == jsvalue.Object && wmCanonical(claim, "") != intent {
		return false
	}
	binding := jsvalue.Obj(
		jsvalue.Property("command_type", jsvalue.Str(c.kind)), jsvalue.Property("resource", jsvalue.Str(w.resource)),
		jsvalue.Property("device_eui", jsvalue.Str(w.device)), jsvalue.Property("gateway_device_eui", jsvalue.Str(c.gateway)),
		jsvalue.Property("actor_user_uuid", jsvalue.Str(w.actor)), jsvalue.Property("base_sync_version", jsvalue.Num(float64(c.base))),
		jsvalue.Property("operation", jsvalue.Str(w.op)), jsvalue.Property("normalized_intent", w.intent))
	w.bindingHash, w.intentHash = wmHash(wmCanonical(binding, "")), wmHash(intent)
	return true
}
