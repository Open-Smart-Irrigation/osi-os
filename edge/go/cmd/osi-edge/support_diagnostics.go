package main

import (
	"context"
	"math"
	"regexp"
	"time"
	"unicode/utf16"

	"osi-edge/internal/jsdate"
	"osi-edge/internal/jsvalue"
)

const supportSpace = `\t\n\v\f\r \x{a0}\x{1680}\x{2000}-\x{200a}\x{2028}\x{2029}\x{202f}\x{205f}\x{3000}\x{feff}`

var supportRedactions = []*regexp.Regexp{
	regexp.MustCompile(`(?i:bearer)[` + supportSpace + `]+[A-Za-z0-9._~+/=-]{8,}`),
	regexp.MustCompile(`eyJ[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}`),
	regexp.MustCompile(`(?i:password|passwd|pwd|secret|token|key)[` + supportSpace + `]*[=:][` + supportSpace + `]*[^` + supportSpace + `]+`),
	regexp.MustCompile(`\b[0-9A-Fa-f]{32}\b`),
	regexp.MustCompile(`[a-zA-Z0-9._%+-]+@[a-zA-Z0-9.-]+\.[a-zA-Z]{2,}`),
	regexp.MustCompile(`\b[0-9A-Fa-f]{16}\b`),
}

// JS bounds text before replacement, in UTF-16 units. A cut through a
// surrogate pair must leave a lone high surrogate for JSON.stringify.
func supportText(v jsvalue.Value, limit int, private bool) jsvalue.Value {
	input := v.TrimmedString().Text
	units := make([]uint16, 0, min(limit, len(input)))
	for i, u := range input {
		if len(units) == limit {
			break
		}
		if u == '\n' && i > 0 && input[i-1] == '\r' {
			continue
		}
		if u == '\r' {
			u = '\n'
		}
		units = append(units, u)
	}
	if private {
		return jsvalue.Value{Kind: jsvalue.String, Text: units}
	}
	// Map surrogate units outside the BMP while matching. Each unit then
	// occupies one rune and survives replacement without loss.
	chars := make([]rune, len(units))
	for i, u := range units {
		chars[i] = rune(u)
		if utf16.IsSurrogate(chars[i]) {
			chars[i] += 0x10000
		}
	}
	text := string(chars)
	for _, re := range supportRedactions {
		text = re.ReplaceAllString(text, "[REDACTED]")
	}
	out := make([]uint16, 0, len(text))
	for _, r := range text {
		out = append(out, uint16(r))
	}
	return jsvalue.Value{Kind: jsvalue.String, Text: out}
}

func supportSanitize(v jsvalue.Value, private bool) jsvalue.Value {
	switch v.Kind {
	case jsvalue.Null, jsvalue.Undefined:
		return jsvalue.Nil()
	case jsvalue.Boolean:
		return v
	case jsvalue.Number:
		return supportNumber(v)
	case jsvalue.Array:
		out := jsvalue.Arr()
		for _, entry := range v.List[:min(20, len(v.List))] {
			out.List = append(out.List, supportSanitize(entry, private))
		}
		return out
	case jsvalue.Object:
		out := jsvalue.Obj()
		for _, field := range v.Fields[:min(40, len(v.Fields))] {
			key := string(utf16.Decode(field.Key))
			field.Value = supportSanitize(field.Value, private || key == "gateway_device_eui" || key == "device_eui" || key == "deviceEui")
			out.Fields = append(out.Fields, field)
		}
		return out
	default:
		return supportText(v, 240, private)
	}
}

func supportNumber(v jsvalue.Value) jsvalue.Value {
	n := v.MustNumber()
	if math.IsNaN(n) || math.IsInf(n, 0) {
		return jsvalue.Nil()
	}
	return jsvalue.Num(n)
}

func supportSync(state jsvalue.Value) jsvalue.Value {
	p, get := jsvalue.Property, state.Get
	count := func(a, b, c string) jsvalue.Value {
		v := commandFirst(get(a), get(b))
		if !v.Truthy() {
			v = get(c)
		}
		return supportNumber(v)
	}
	last := jsvalue.Nil()
	if e := get("lastError"); e.Kind == jsvalue.Object || e.Kind == jsvalue.Array {
		last = jsvalue.Obj(p("at", commandFirst(e.Get("at"))), p("source", commandFirst(e.Get("source"))),
			p("message", commandFirst(e.Get("message"))), p("status_code", supportNumber(e.Get("statusCode"))))
	}
	return supportSanitize(jsvalue.Obj(
		p("linked", jsvalue.Bool(get("linked").Bool || get("syncLinked").Bool || get("sync_linked").Bool)),
		p("pending_command_count", count("pendingCommandCount", "pending_command_count", "lastPendingCommandCount")),
		p("pending_outbox_count", count("pendingOutboxCount", "pending_outbox_count", "lastOutboxBatchCount")),
		p("last_outbox_delivery_success_at", commandFirst(get("lastOutboxDeliverySuccessAt"))),
		p("last_pending_command_poll_success_at", commandFirst(get("lastPendingCommandPollSuccessAt"))),
		p("last_pending_command_count", supportNumber(get("lastPendingCommandCount"))),
		p("last_outbox_batch_count", supportNumber(get("lastOutboxBatchCount"))),
		p("last_outbox_rejected_count", supportNumber(get("lastOutboxRejectedCount"))),
		p("last_error", last), p("gateway_identity_confidence", commandFirst(get("gatewayIdentityConfidence"))),
		p("gateway_migration_paused", jsvalue.Bool(get("gatewayMigrationPaused").Bool)),
		p("gateway_migration_pending_bootstrap", jsvalue.Bool(get("gatewayMigrationPendingBootstrap").Bool))), false)
}

func (rt *supportRuntime) health(now time.Time) jsvalue.Value {
	p := jsvalue.Property
	source, health := "gateway_health", rt.flow.Get("gateway_health")
	if !health.Truthy() {
		source, health = "edge_health", rt.global("edge_health")
	}
	at := health.Get("at")
	fresh := at.Kind == jsvalue.Number && !math.IsInf(at.Num, 0) && float64(now.UnixMilli())-at.Num < 180000
	flag := func(key string) jsvalue.Value {
		if v := health.Get(key); v.Kind == jsvalue.Boolean {
			return v
		}
		return jsvalue.Nil()
	}
	summary := jsvalue.Obj(p("source", jsvalue.Str(source)), p("edge_health_fresh", jsvalue.Bool(fresh)), p("schema_sig", commandFirst(health.Get("schema_sig"))), p("sync_linked", flag("sync_linked")))
	for _, key := range []string{"sync_pending", "sync_oldest_age_s", "sync_rejected", "sync_dirty_pending", "disk_free_pct", "cpu_temp_c", "mem_percent"} {
		summary.Set(p(key, supportNumber(health.Get(key))))
	}
	summary.Set(p("fan_available", flag("fan_available")))
	counts := rt.global("error_counts")
	last := jsvalue.Nil()
	if e := counts.Get("last"); e.Truthy() {
		last = jsvalue.Obj(p("at", commandFirst(e.Get("at"))), p("src", commandFirst(e.Get("src"))), p("message", commandFirst(e.Get("message"))))
	}
	summary.Set(p("error_counts", jsvalue.Obj(p("total", supportNumber(counts.Get("total"))), p("last", last))))
	return supportSanitize(summary, false)
}

func (rt *supportRuntime) gatewayEUI() jsvalue.Value {
	return diagnosticEUI(commandFirst(rt.env.Get("DEVICE_EUI"), rt.env.Get("GATEWAY_DEVICE_EUI")).OrEmpty().MustString())
}

func (rt *supportRuntime) diagnostics(ctx context.Context, db farmReadQueries, now time.Time, route jsvalue.Value) (jsvalue.Value, error) {
	rows, err := queryValues(ctx, db, "SELECT type_id, COUNT(*) AS count FROM devices WHERE deleted_at IS NULL GROUP BY type_id ORDER BY type_id LIMIT 32")
	if err != nil {
		return jsvalue.Value{}, err
	}
	p, str, env := jsvalue.Property, jsvalue.Str, rt.env.Get
	counts := jsvalue.Obj()
	for _, row := range rows {
		key := supportText(row.Get("type_id").OrEmpty(), 64, true)
		counts.Set(p(commandFirst(key, str("UNKNOWN")).MustString(), row.Get("count")))
	}

	if route.Truthy() {
		route = supportText(route, 160, false)
	}
	fallback := str(defaultFirmwareVersion)
	version := commandFirst(env("FIRMWARE_VERSION"), env("BUILD_VERSION"), env("EDGE_BUILD_VERSION"), fallback).TrimmedString()
	meta := func(key string) jsvalue.Value { return commandFirst(env(key).OrEmpty().TrimmedString()) }
	eui := rt.gatewayEUI()
	stamp := str(jsdate.ISOString(now))
	data := supportSanitize(jsvalue.Obj(
		p("schema_version", jsvalue.Num(1)), p("generated_at", stamp),
		p("build", jsvalue.Obj(p("firmware_version", commandFirst(version, fallback)), p("fallback_version", fallback))),
		p("gui", jsvalue.Obj(p("version", commandFirst(rt.flow.Get("guiVersion"))), p("current_route", route))),
		p("sync", supportSync(rt.flow.Get("sync_state"))),
		p("gateway_identity", jsvalue.Obj(p("gateway_device_eui", eui), p("source", meta("DEVICE_EUI_SOURCE")), p("confidence", meta("DEVICE_EUI_CONFIDENCE")), p("last_verified_at", meta("DEVICE_EUI_LAST_VERIFIED_AT")))),
		p("devices", jsvalue.Obj(p("counts_by_type_id", counts))), p("health", rt.health(now))), false)
	return data, nil
}

func (rt *supportRuntime) preview(ctx context.Context, db farmReadQueries, now time.Time, q jsvalue.Value) (jsvalue.Value, error) {
	route := commandFirst(q.Get("route"), q.Get("current_route"), q.Get("currentRoute"))
	data, err := rt.diagnostics(ctx, db, now, route)
	if err != nil {
		return jsvalue.Value{}, err
	}
	p, str := jsvalue.Property, jsvalue.Str
	stamp := data.Get("generated_at")
	size, err := supportBytes(data)
	if err != nil {
		return jsvalue.Value{}, err
	}
	preview := supportSanitize(data, false)
	identity := preview.Get("gateway_identity")
	if identity.Get("gateway_device_eui").Truthy() {
		identity.Set(p("gateway_device_eui", str("[REDACTED]")))
	}
	preview.Set(p("gateway_identity", identity))
	return jsvalue.Obj(p("generated_at", stamp), p("diagnostics", preview), p("diagnostics_json_bytes", jsvalue.Num(float64(size)))), nil
}

// The cap applies to the pre-mask serialized diagnostics, not the preview.
func supportBytes(data jsvalue.Value) (int, error) {
	raw, err := supportCappedJSON(data)
	return len(raw), err
}

func supportCappedJSON(data jsvalue.Value) ([]byte, error) {
	raw, err := jsvalue.Stringify(data)
	if err != nil || len(raw) < 32768 {
		return raw, err
	}
	p := jsvalue.Property
	capped, err := jsvalue.Stringify(jsvalue.Obj(p("schema_version", jsvalue.Num(1)), p("generated_at", data.Get("generated_at")), p("truncated", jsvalue.Bool(true)), p("original_bytes", jsvalue.Num(float64(len(raw)))), p("message", jsvalue.Str("diagnostics exceeded 32768 byte cap"))))
	if len(capped) >= 32768 {
		return []byte(`{"truncated":true}`), err
	}
	return capped, err
}
