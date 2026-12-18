package main

// The four SDI-12 commissioning routes: PUT .../sdi12/config and POST
// .../sdi12/identify behind scoped-device-config-guard, and POST
// .../sdi12/recipe/{apply,rollback}, which the 0.9 flow wires straight to
// sdi12-config-auth-fn without the guard (no bearer check in scoped mode).
// All of them work on an unlinked gateway: they touch only farming.db, the
// local ChirpStack API and the local broker.

import (
	"cmp"
	"context"
	"errors"
	"log"
	"math"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"osi-edge/internal/auth"
	"osi-edge/internal/httpbody"
	"osi-edge/internal/jsvalue"
)

func init() {
	register("PUT", "/api/devices/:deveui/sdi12/config", (*backend).putSDI12Config)
	register("POST", "/api/devices/:deveui/sdi12/recipe/apply", (*backend).postSDI12RecipeApply)
	register("POST", "/api/devices/:deveui/sdi12/recipe/rollback", (*backend).postSDI12RecipeRollback)
	register("POST", "/api/devices/:deveui/sdi12/identify", (*backend).postSDI12Identify)
}

const (
	sdi12AuthFailure     = "Unable to authorize SDI-12 request"
	sdi12IdentifyFailure = "Unable to start SDI-12 Identify"
	sdi12TriggerFailure  = "Unable to enqueue SDI-12 Identify"
	sdi12DeployFailure   = "SDI-12 recipe deployment failed"
)

// sdi12Send answers any payload the way device-response does.
func sdi12Send(w http.ResponseWriter, status int, value jsvalue.Value) {
	if value.Kind == jsvalue.Object {
		respond(w, status, value.Fields...)
		return
	}
	headers := w.Header()
	headers.Set("Access-Control-Allow-Origin", "*")
	headers.Set("Access-Control-Allow-Methods", "GET,POST,PUT,DELETE,OPTIONS")
	headers.Set("Access-Control-Allow-Headers", "Content-Type,Authorization")
	sendJSON(w, status, value)
}

func sdi12Coded(w http.ResponseWriter, status int, text, code string) {
	respond(w, status, jsvalue.Property("message", jsvalue.Str(text)), jsvalue.Property("code", jsvalue.Str(code)))
}

// sdi12Status keeps a handler's status when the flow lets it through.
func sdi12Status(status int, allowed ...int) int {
	if slices.Contains(allowed, status) {
		return status
	}
	return 500
}

func sdi12Code(code, fallback string) string {
	if sdi12BoundedCode.MatchString(code) {
		return code
	}
	return fallback
}

// sdi12Bearer is the verifyBearer of the SDI-12 function nodes: a 401 keeps
// its message, every other failure is the route's 500.
func (b *backend) sdi12Bearer(w http.ResponseWriter, r *http.Request, failureText string) (auth.Session, bool) {
	session, failure := auth.VerifyBearer(r.Header.Get("Authorization"), time.Now().UnixMilli(), b.authSecret)
	if failure == nil {
		return session, true
	}
	if failure.Status == http.StatusUnauthorized && !signedNullPayload(failure) {
		message(w, http.StatusUnauthorized, failure.Message)
	} else {
		message(w, http.StatusInternalServerError, failureText)
	}
	return session, false
}

// sdi12BodyShape is the auth node's view of req.body: a plain object
// (a Buffer counts) and an empty body (none, zero length or {}).
func sdi12BodyShape(body httpbody.Body) (plain, empty bool) {
	if body.Buffer != nil {
		return true, len(body.Buffer) == 0
	}
	switch body.Value.Kind {
	case jsvalue.Undefined, jsvalue.Null:
		return false, true
	case jsvalue.String:
		return false, len(body.Value.Text) == 0
	case jsvalue.Object:
		return true, len(body.Value.Fields) == 0
	}
	return false, false
}

// sdi12Authorize is sdi12-config-auth-fn: it answers a refusal and returns the
// device EUI otherwise.
func (b *backend) sdi12Authorize(w http.ResponseWriter, r *http.Request, p params, body httpbody.Body, suffix string) (string, bool) {
	query := "SELECT deveui, type_id FROM devices WHERE deveui = ? AND deleted_at IS NULL LIMIT 1"
	var userID []any
	var session auth.Session
	if !scopedAccess() {
		var ok bool
		session, ok = b.sdi12Bearer(w, r, sdi12AuthFailure)
		if !ok {
			return "", false
		}
		query = "SELECT deveui, type_id FROM devices WHERE deveui = ? AND user_id = ? AND deleted_at IS NULL LIMIT 1"
		userID = []any{session.UserID}
	}
	eui := upperTrim(p["deveui"])
	if !hex16.MatchString(eui) {
		message(w, 400, "Invalid deveui")
		return "", false
	}
	path, prefix := requestTargetPath(r), "/api/devices/"+p["deveui"]
	actual := ""
	if strings.HasPrefix(path, prefix) {
		actual = path[len(prefix):]
	}
	if actual != suffix {
		message(w, 404, "SDI-12 config route not found")
		return "", false
	}
	plain, empty := sdi12BodyShape(body)
	if suffix == "/sdi12/config" && (!plain || empty) {
		message(w, 400, "SDI-12 config body is required")
		return "", false
	}
	if suffix != "/sdi12/config" && !empty {
		message(w, 400, "Apply and Rollback require an empty body")
		return "", false
	}
	// Legacy mode: apply and rollback also need an enabled admin or
	// researcher account behind the token.
	if userID != nil && suffix != "/sdi12/config" {
		actors, err := queryValues(r.Context(), b.db, "SELECT user_uuid, role, disabled_at FROM users WHERE id = ? AND username = ?",
			session.UserID, session.Username.MustString())
		if err != nil {
			message(w, 500, sdi12AuthFailure)
			return "", false
		}
		if len(actors) == 0 || !actors[0].Get("user_uuid").Truthy() {
			message(w, 401, "Unauthorized")
			return "", false
		}
		role, disabled := actors[0].Get("role"), actors[0].Get("disabled_at")
		if !zoneEnvNullish(disabled) || !sdi12Is(role, "admin") && !sdi12Is(role, "researcher") {
			message(w, 403, "Forbidden")
			return "", false
		}
	}
	rows, err := queryValues(r.Context(), b.db, query, append([]any{eui}, userID...)...)
	if err != nil {
		message(w, 500, sdi12AuthFailure)
		return "", false
	}
	if len(rows) == 0 {
		message(w, 404, "Device not found")
		return "", false
	}
	if !sdi12Is(rows[0].Get("type_id"), "DRAGINO_SDI12") {
		message(w, 409, "Device is not a DRAGINO_SDI12 soil node")
		return "", false
	}
	return jsvalue.Upper(rows[0].Get("deveui").OrEmpty().MustString()), true
}

func (b *backend) putSDI12Config(w http.ResponseWriter, r *http.Request, p params, body httpbody.Body) {
	b.writes.RLock()
	defer b.writes.RUnlock()
	if !b.deviceConfigGuard(w, r, p, "/sdi12/config", b.assertSoilDepthAccess) {
		return
	}
	eui, ok := b.sdi12Authorize(w, r, p, body, "/sdi12/config")
	if !ok {
		return
	}
	input := body.Value
	if body.Buffer != nil {
		input = jsvalue.Obj()
	}
	b.sdi12SaveConfig(w, context.WithoutCancel(r.Context()), eui, input)
}

// sdi12OwnKeys is the order of a for-in loop over a parsed object: array-index
// keys ascending, then the others in creation order.
func sdi12OwnKeys(value jsvalue.Value) []jsvalue.Field {
	fields := slices.Clone(value.Fields)
	slices.SortStableFunc(fields, func(a, b jsvalue.Field) int {
		left, isLeft := sdi12ArrayIndex(a.Key)
		right, isRight := sdi12ArrayIndex(b.Key)
		switch {
		case isLeft && isRight:
			return cmp.Compare(left, right)
		case isLeft:
			return -1
		case isRight:
			return 1
		}
		return 0
	})
	return fields
}

func sdi12ArrayIndex(key []uint16) (uint64, bool) {
	if len(key) == 0 || len(key) > 10 || len(key) > 1 && key[0] == '0' {
		return 0, false
	}
	var n uint64
	for _, unit := range key {
		if unit < '0' || unit > '9' {
			return 0, false
		}
		n = n*10 + uint64(unit-'0')
	}
	return n, n < 4294967295
}

// sdi12ChannelSlot is a profile value's depthSlot: the channel's number.
func sdi12ChannelSlot(channel string) float64 {
	_, number, _ := strings.Cut(channel[strings.LastIndex(channel, "_"):], "_")
	slot, _ := strconv.Atoi(number)
	return float64(slot)
}

func sdi12Has(value jsvalue.Value, key string) bool { return value.Get(key).Kind != jsvalue.Undefined }

// sdi12SaveConfig is handleConfig.
func (b *backend) sdi12SaveConfig(w http.ResponseWriter, ctx context.Context, eui string, body jsvalue.Value) {
	profileID := ""
	if value := body.Get("probe_profile"); value.Truthy() {
		profileID = jsvalue.Trim(value.MustString())
	}
	profile, known := sdi12Profiles[profileID]
	if !known {
		message(w, 400, "Unknown probe_profile")
		return
	}
	if sdi12Has(body, "tensiomark_layout") {
		for _, field := range body.Fields {
			key := (jsvalue.Value{Kind: jsvalue.String, Text: field.Key}).MustString()
			if profileID != "TENSIOMARK" || key != "probe_profile" && key != "tensiomark_layout" {
				sdi12Coded(w, 400, "Tensiomark layout cannot be combined with other configuration fields", "invalid_tensiomark_config")
				return
			}
		}
		b.sdi12SaveTensiomarkConfig(w, ctx, eui, body.Get("tensiomark_layout"))
		return
	}
	if profileID == "TENSIOMARK" {
		sdi12Coded(w, 400, "Tensiomark configuration requires tensiomark_layout", "tensiomark_layout_required")
		return
	}
	hasSensors, hasAddress := sdi12Has(body, "sensors"), sdi12Has(body, "address")
	hasDepths, hasCount := sdi12Has(body, "depths"), sdi12Has(body, "value_count")
	layoutGiven := hasSensors || hasAddress
	if layoutGiven && (hasDepths || hasCount) {
		message(w, 400, "sensors/address cannot be combined with depths/value_count")
		return
	}
	if layoutGiven && profileID != "SENTEK_ENVIROSCAN" {
		message(w, 400, "channel layout is only supported for SENTEK_ENVIROSCAN")
		return
	}
	if layoutGiven {
		if !hasSensors || !hasAddress {
			message(w, 400, "address and sensors are required together")
			return
		}
		p := jsvalue.Property
		input := jsvalue.Obj(p("version", jsvalue.Num(1)), p("address", body.Get("address")), p("sensors", body.Get("sensors")))
		if _, failure := sdi12SentekLayout(input); failure != "" {
			message(w, 400, "invalid Sentek layout: "+failure)
			return
		}
		saved, err := b.sdi12SaveSentekLayout(ctx, eui, input)
		if err != nil {
			status, code := sdi12ProblemOf(err)
			sdi12Coded(w, sdi12Status(status, 400, 404, 409, 500), "Unable to save SDI-12 layout", sdi12Code(code, "layout_save_failed"))
			return
		}
		respond(w, 200, p("probe_profile", jsvalue.Str("SENTEK_ENVIROSCAN")), p("status", jsvalue.Str("manual")),
			p("layout", saved.layout), p("depths", saved.depths), p("value_count", jsvalue.Nil()),
			p("layout_status", jsvalue.Str("configured")), p("deployment_status", jsvalue.Str("not_applied")),
			p("message", jsvalue.Str("Layout saved; acquisition configuration not applied.")))
		return
	}
	var depths *jsvalue.Value
	if hasDepths {
		slotDepths := body.Get("depths")
		if slotDepths.Kind != jsvalue.Object {
			message(w, 400, "depths must be an object of depthSlot->cm")
			return
		}
		byChannel := jsvalue.Obj()
		for _, field := range sdi12OwnKeys(slotDepths) {
			key := jsvalue.Value{Kind: jsvalue.String, Text: field.Key}
			slot := key.MustNumber()
			valid := false
			for _, entry := range profile.values {
				valid = valid || sdi12ChannelSlot(entry.channel) == slot
			}
			cm := field.Value
			if !valid || cm.Kind != jsvalue.Number || math.IsNaN(cm.Num) || math.IsInf(cm.Num, 0) || cm.Num < 0 || cm.Num > 500 {
				message(w, 400, "invalid depth entry for slot "+key.MustString())
				return
			}
			for _, entry := range profile.values {
				if sdi12ChannelSlot(entry.channel) == slot {
					byChannel.Set(jsvalue.Property(entry.channel, cm))
				}
			}
		}
		depths = &byChannel
	}
	count := body.Get("value_count")
	if hasCount && count.Kind != jsvalue.Null && !sdi12Range(count, 1, 8) {
		message(w, 400, "value_count must be an integer between 1 and 8, or null")
		return
	}
	resolved := jsvalue.Nil()
	err := b.db.withImmediateTx(ctx, func(tx *farmConn) error {
		device, found, err := sdi12Row(ctx, tx, "SELECT sdi12_value_count, soil_moisture_probe_depths_json FROM devices WHERE deveui=?", eui)
		if err != nil {
			return err
		}
		switch {
		case profile.expected != 0:
		case hasCount:
			resolved = count
		case found:
			resolved = device.Get("sdi12_value_count")
		}
		if depths == nil {
			existing := jsvalue.Obj()
			if stored := device.Get("soil_moisture_probe_depths_json"); found && stored.Truthy() {
				parsed, err := jsvalue.Parse([]byte(stored.MustString()))
				if err != nil {
					log.Printf("sdi12 config: invalid stored depth map: %v", err)
				} else if parsed.Kind == jsvalue.Object {
					existing = parsed
				}
			}
			byChannel := jsvalue.Obj()
			for _, entry := range profile.values {
				if value := existing.Get(entry.channel); value.Kind != jsvalue.Undefined {
					byChannel.Set(jsvalue.Property(entry.channel, value))
				}
			}
			depths = &byChannel
		}
		configured := 0
		if len(depths.Fields) > 0 {
			configured = 1
		}
		_, err = tx.ExecContext(ctx, "UPDATE devices SET sdi12_probe_profile=?, sdi12_probe_status='manual', sdi12_channel_layout_json=NULL, "+
			"soil_moisture_probe_depths_json=?, soil_moisture_probe_depths_configured=?, sdi12_value_count=?, "+
			"sync_version=COALESCE(sync_version,0)+1, updated_at=strftime('%Y-%m-%dT%H:%M:%fZ','now') WHERE deveui=?",
			profileID, sdi12JSON(*depths), configured, sdi12Arg(resolved), eui)
		return err
	})
	if err != nil {
		message(w, 500, "Unable to save SDI-12 config")
		return
	}
	status := jsvalue.Nil()
	if profileID == "SENTEK_ENVIROSCAN" {
		status = jsvalue.Str("legacy_count")
	}
	p := jsvalue.Property
	respond(w, 200, p("probe_profile", jsvalue.Str(profileID)), p("status", jsvalue.Str("manual")),
		p("depths", *depths), p("value_count", resolved), p("layout_status", status))
}

// sdi12SaveTensiomarkConfig is the tensiomark_layout branch over
// saveTensiomarkLayout.
func (b *backend) sdi12SaveTensiomarkConfig(w http.ResponseWriter, ctx context.Context, eui string, input jsvalue.Value) {
	refuse := func(err error) {
		status, code := sdi12ProblemOf(err)
		sdi12Coded(w, sdi12Status(status, 400, 404, 409), "Unable to save Tensiomark layout", sdi12Code(code, "layout_save_failed"))
	}
	layout, ok := sdi12TensiomarkLayout(input)
	if !ok {
		refuse(sdi12Fail(400, "invalid_tensiomark_layout"))
		return
	}
	depths := jsvalue.Obj()
	for i, sensor := range layout.layout.Get("sensors").List {
		if depth := sensor.Get("depth_cm"); depth.Kind != jsvalue.Null {
			depths.Set(jsvalue.Property("swt_"+layout.channels[i], depth))
			depths.Set(jsvalue.Property("soil_temp_"+layout.channels[i], depth))
		}
	}
	layoutJSON, depthsJSON := sdi12JSON(layout.layout), sdi12JSON(depths)
	changed := false
	err := b.db.withImmediateTx(ctx, func(tx *farmConn) error {
		row, found, err := sdi12Row(ctx, tx, "SELECT * FROM devices WHERE deveui = ?", eui)
		if err != nil {
			return err
		}
		if !found {
			return sdi12Fail(404, "device_not_found")
		}
		if !sdi12Is(row.Get("type_id"), "DRAGINO_SDI12") {
			return sdi12Fail(409, "wrong_device_type")
		}
		deployment, exists, err := sdi12Row(ctx, tx, "SELECT status FROM sdi12_recipe_deployments WHERE deveui = ?", eui)
		if err != nil {
			return err
		}
		if exists && sdi12Active(deployment.Get("status")) {
			return sdi12Fail(409, "deployment_in_progress")
		}
		old, oldOK := sdi12TensiomarkLayout(row.Get("sdi12_channel_layout_json"))
		changed = !sdi12Is(row.Get("sdi12_probe_profile"), "TENSIOMARK") || !oldOK || old.hash != layout.hash ||
			!sdi12Is(row.Get("soil_moisture_probe_depths_json"), depthsJSON) ||
			row.Get("sdi12_value_count").Kind != jsvalue.Null || !sdi12Is(row.Get("sdi12_probe_status"), "manual")
		if changed {
			configured := 0
			if len(depths.Fields) > 0 {
				configured = 1
			}
			if _, err := tx.ExecContext(ctx, "UPDATE devices SET sdi12_probe_profile=?, sdi12_probe_status=?, sdi12_channel_layout_json=?, "+
				"soil_moisture_probe_depths_json=?, soil_moisture_probe_depths_configured=?, sdi12_value_count=NULL, "+
				"sync_version=COALESCE(sync_version,0)+1, updated_at=? WHERE deveui=?",
				"TENSIOMARK", "manual", layoutJSON, depthsJSON, configured, sdi12ISO(eventTraceNow()), eui); err != nil {
				return err
			}
		}
		_, err = tx.ExecContext(ctx, "DELETE FROM sdi12_identify_attempts WHERE deveui=?", eui)
		return err
	})
	if err != nil {
		refuse(err)
		return
	}
	p := jsvalue.Property
	respond(w, 200, p("probe_profile", jsvalue.Str("TENSIOMARK")), p("status", jsvalue.Str("manual")),
		p("layout", layout.layout), p("depths", depths), p("value_count", jsvalue.Nil()),
		p("layout_status", jsvalue.Str("configured")), p("changed", jsvalue.Bool(changed)))
}

func (b *backend) postSDI12RecipeApply(w http.ResponseWriter, r *http.Request, p params, body httpbody.Body) {
	b.sdi12Deploy(w, r, p, body, "/sdi12/recipe/apply", (*backend).sdi12ApplyDesired)
}

func (b *backend) postSDI12RecipeRollback(w http.ResponseWriter, r *http.Request, p params, body httpbody.Body) {
	b.sdi12Deploy(w, r, p, body, "/sdi12/recipe/rollback", (*backend).sdi12RollbackCompatible)
}

// sdi12Deploy is sdi12-recipe-{apply,rollback}-action-fn after the auth node.
func (b *backend) sdi12Deploy(w http.ResponseWriter, r *http.Request, p params, body httpbody.Body, suffix string,
	action func(*backend, context.Context, *valveRadio, string, time.Time) (jsvalue.Value, error)) {
	b.writes.RLock()
	defer b.writes.RUnlock()
	// The device-config scope guard (Fresh Device Config Scope with the
	// unassigned-owner rule, as for the config route), before any deployment
	// or queue activity. Legacy mode passes.
	if !b.deviceConfigGuard(w, r, p, suffix, b.assertSoilDepthAccess) {
		return
	}
	eui, ok := b.sdi12Authorize(w, r, p, body, suffix)
	if !ok {
		return
	}
	radio, err := openValveRadio()
	if err == nil {
		defer radio.conn.Close()
		var deployment jsvalue.Value
		deployment, err = action(b, context.WithoutCancel(r.Context()), radio, eui, eventTraceNow())
		if err == nil {
			sdi12Send(w, 202, deployment)
			return
		}
	}
	status, code := sdi12ProblemOf(err)
	sdi12Coded(w, sdi12Status(status, 400, 401, 403, 404, 409, 500), sdi12DeployFailure, sdi12Code(code, "deployment_failed"))
}

// postSDI12Identify is sdi12-identify-action-fn and the trigger it links to.
func (b *backend) postSDI12Identify(w http.ResponseWriter, r *http.Request, p params, _ httpbody.Body) {
	b.writes.RLock()
	defer b.writes.RUnlock()
	if !b.deviceConfigGuard(w, r, p, "/sdi12/identify", b.assertFreshDeviceAccess) {
		return
	}
	ctx := context.WithoutCancel(r.Context())
	query := "SELECT deveui, type_id, chirpstack_app_id, sdi12_channel_layout_json FROM devices WHERE deveui = ? AND deleted_at IS NULL LIMIT 1"
	var userID []any
	if !scopedAccess() {
		session, ok := b.sdi12Bearer(w, r, sdi12IdentifyFailure)
		if !ok {
			return
		}
		query = "SELECT deveui, type_id, chirpstack_app_id, sdi12_channel_layout_json FROM devices WHERE deveui = ? AND user_id = ? AND deleted_at IS NULL LIMIT 1"
		userID = []any{session.UserID}
	}
	eui := upperTrim(p["deveui"])
	if !hex16.MatchString(eui) {
		message(w, 400, "Invalid deveui")
		return
	}
	rows, err := queryValues(ctx, b.db, query, append([]any{eui}, userID...)...)
	if err != nil {
		message(w, 500, sdi12IdentifyFailure)
		return
	}
	if len(rows) == 0 {
		message(w, 404, "Device not found")
		return
	}
	row := rows[0]
	if !sdi12Is(row.Get("type_id"), "DRAGINO_SDI12") {
		message(w, 409, "Device is not a DRAGINO_SDI12 soil node")
		return
	}
	if sdi12HasTensiomarkLayout(row.Get("sdi12_channel_layout_json")) {
		sdi12Coded(w, 409, errSDI12Tensiomark.message, errSDI12Tensiomark.code)
		return
	}
	app := ""
	if value := row.Get("chirpstack_app_id"); value.Truthy() {
		app = jsvalue.Trim(value.MustString())
	}
	if app == "" {
		if fallback := jsvalue.Trim(os.Getenv("CHIRPSTACK_APP_SENSORS")); fallback != "" {
			if _, err := b.db.ExecContext(ctx, "UPDATE devices SET chirpstack_app_id = ? WHERE deveui = ?", fallback, eui); err != nil {
				message(w, 500, sdi12IdentifyFailure)
				return
			}
			app = fallback
		}
	}
	plan, ok := sdi12PlanFor(sdi12RawLayout(row.Get("sdi12_channel_layout_json")))
	if !ok {
		message(w, 409, "Saved SDI-12 layout is malformed")
		return
	}
	err = b.sdi12TriggerIdentify(ctx, jsvalue.Upper(row.Get("deveui").OrEmpty().MustString()), app, plan)
	var refusal *sdi12IdentifyRefusal
	switch {
	case err == nil:
		respond(w, 202, jsvalue.Property("status", jsvalue.Str("pending_identify")))
	case errors.As(err, &refusal) && refusal.code != "":
		sdi12Coded(w, refusal.status, refusal.message, refusal.code)
	case errors.As(err, &refusal):
		message(w, refusal.status, refusal.message)
	default:
		message(w, 500, sdi12TriggerFailure)
	}
}
