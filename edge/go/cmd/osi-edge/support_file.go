package main

import (
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"regexp"
	"slices"
	"time"

	"osi-edge/internal/httpbody"
	"osi-edge/internal/jsdate"
	"osi-edge/internal/jsvalue"
)

var supportFileRoutes = []route{{method: "POST", segments: split(supportPath), handler: (*backend).supportHTTP, catch: supportCatch}}

func (rt *supportRuntime) canFile() bool {
	return rt != nil && rt.now != nil && rt.requestID != nil && rt.entropy != nil
}

const supportEmailPart = `[^` + supportSpace + `@]+`

var supportEmail = regexp.MustCompile("^" + supportEmailPart + "@" + supportEmailPart + `\.` + supportEmailPart + "$")

func supportConsent(v jsvalue.Value) bool {
	// boolValue(value,true) defaults to consent for unrecognized inputs.
	switch v.Kind {
	case jsvalue.Boolean:
		return v.Bool
	case jsvalue.Number:
		return v.Num != 0
	case jsvalue.String:
		return v.MustString() != "false" && v.MustString() != "0"
	}
	return true
}

func supportBounded(v jsvalue.Value, limit int) jsvalue.Value {
	if v.Kind == jsvalue.Null || v.Kind == jsvalue.Undefined {
		return jsvalue.Str("")
	}
	return supportText(v, limit, true)
}

func supportOptional(v jsvalue.Value) any {
	if v.Kind == jsvalue.Null || v.Kind == jsvalue.Undefined {
		return nil
	}
	if text := supportText(v, 2000, false); text.Truthy() {
		return text.MustString()
	}
	return nil
}

func supportEnum(w http.ResponseWriter, body jsvalue.Value, key string, allowed ...string) string {
	v := jsvalue.Lower(body.Get(key).OrEmpty().TrimmedString().MustString())
	if slices.Contains(allowed, v) {
		return v
	}
	values := make([]jsvalue.Value, len(allowed))
	for i, s := range allowed {
		values[i] = jsvalue.Str(s)
	}
	p := jsvalue.Property
	sendJSON(w, 400, jsvalue.Obj(p("error", jsvalue.Str("Invalid "+key)), p("detail", jsvalue.Obj(p("allowed", jsvalue.Arr(values...))))))
	return ""
}

func (b *backend) fileSupport(w http.ResponseWriter, r *http.Request, input httpbody.Body, id int64, now time.Time) {
	body := commandFirst(input.Value, jsvalue.Obj())
	const limit = 65536
	// A raw Buffer's JSON array uses at least two bytes per element.
	if input.Buffer != nil && len(input.Buffer) < limit/2 {
		body = storedOf(input.Buffer).json()
	}
	encoded, err := jsvalue.Stringify(body)
	if err != nil {
		supportError(w, 500, "Unexpected error")
		return
	}
	if len(input.Buffer) >= limit/2 || len(encoded) >= limit {
		supportError(w, 413, "Request body must be less than 65536 bytes")
		return
	}
	title := supportBounded(body.Get("title"), 500)
	description := supportBounded(body.Get("description"), 5000)
	if len(title.Text) < 3 || len(title.Text) > 80 {
		supportError(w, 400, "Title must be 3-80 characters")
		return
	}
	if len(description.Text) < 10 || len(description.Text) > 4000 {
		supportError(w, 400, "Description must be 10-4000 characters")
		return
	}
	if !body.Get("consent_public").Bool {
		supportError(w, 400, "consent_public must be true")
		return
	}
	kind := supportEnum(w, body, "type", "bug", "improvement", "feedback")
	if kind == "" {
		return
	}
	severity := supportEnum(w, body, "severity", "cant_work", "workaround", "annoying", "idea")
	if severity == "" {
		return
	}
	area := supportEnum(w, body, "area", "dashboard", "history", "analysis", "copy", "watering", "sync", "devices", "system", "other")
	if area == "" {
		return
	}

	rt := b.supportReads
	requestID := rt.requestID()
	entropy := rt.entropy()
	secret := hex.EncodeToString(entropy[:])
	digest := sha256.Sum256([]byte(secret))
	stamp := jsdate.ISOString(now)
	var gateway any
	if eui := rt.gatewayEUI(); eui.Truthy() {
		gateway = eui.MustString()
	}
	consent := supportConsent(body.Get("consent_diagnostics"))
	diagnostics := "{}"
	if consent {
		route := commandFirst(httpbody.ParseQuery(r.URL.RawQuery).Get("route"), body.Get("current_route"), body.Get("currentRoute"), body.Get("route"))
		data, err := rt.diagnostics(r.Context(), b.db, now, route)
		if err != nil {
			supportError(w, 500, "Unexpected error")
			return
		}
		raw, err := supportCappedJSON(data)
		if err != nil {
			supportError(w, 500, "Unexpected error")
			return
		}
		diagnostics = string(raw)
	}
	expected, actual, steps := supportOptional(body.Get("expected")), supportOptional(body.Get("actual")), supportOptional(body.Get("steps"))
	var contact any
	if email := supportBounded(body.Get("contact_email"), 255); email.Truthy() {
		if len(email.Text) > 254 || !supportEmail.MatchString(email.MustString()) {
			supportError(w, 400, "Invalid contact_email")
			return
		}
		contact = email.MustString()
	}

	// trg_improvement_requests_outbox_ai queues the event in this statement.
	_, err = b.db.ExecContext(r.Context(), `INSERT INTO improvement_requests(
 request_uuid,user_id,type,title,description,expected,actual,steps,area,severity,
 consent_public,consent_diagnostics,diagnostics_json,gateway_device_eui,local_status,
 submitted_at,created_at,updated_at,sync_version,status_secret_hash,contact_email)
 VALUES(?,?,?,?,?,?,?,?,?,?,1,?,?,?,'QUEUED',?,?,?,1,?,?)`,
		requestID, id, kind, supportText(title, 80, false).MustString(), supportText(description, 4000, false).MustString(),
		expected, actual, steps, area, severity, consent, diagnostics, gateway, stamp, stamp, stamp, hex.EncodeToString(digest[:]), contact)
	if err != nil {
		supportError(w, 500, "Unexpected error")
		return
	}
	p := jsvalue.Property
	sendJSON(w, 201, jsvalue.Obj(p("request_id", jsvalue.Str(requestID)), p("local_status", jsvalue.Str("QUEUED")), p("status_secret", jsvalue.Str(secret))))
}
