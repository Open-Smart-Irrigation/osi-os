package main

// The six STREGA settings routes of the 0.9 flow (de8abaa0), all behind
// scoped-device-config-guard with the ordinary device rule:
//
//	PUT /api/devices/:deveui/strega/interval         put-strega-interval-*
//	PUT /api/devices/:deveui/strega/model            put-strega-model-auth-fn
//	PUT /api/devices/:deveui/strega/timed-action     put-strega-timed-auth-fn
//	PUT /api/devices/:deveui/strega/magnet           put-strega-magnet-auth-fn
//	PUT /api/devices/:deveui/strega/partial-opening  put-strega-partial-auth-fn
//	PUT /api/devices/:deveui/strega/flushing         put-strega-flush-auth-fn
//
// Each auth node (osi-command-ingress service-*-ingress.js) verifies the
// bearer in both modes, parses the body and looks the device up by the token
// user's own user_id, also with scoped access on. The interval route then runs
// liveIntervalAuthorize, the other five liveAdvancedAuthorize
// (osi-valve-control live-authorize.js). The model is stored locally and sends
// nothing. The other five send one frame through "To Actuator": the
// write-strega-expectation wrapper, which acts only on a TIMED_ACTION OPEN,
// then the live encoder (live-transport.js liveEncoder). A TIMED_ACTION OPEN
// takes executeValveAttempt (dispatchValve here); every other frame
// enqueueValveCommand with an opaque owner (dispatchValveOpaque). An accepted
// frame is then logged (actuator_log) and reported (cloud status), as the
// encoder's second output does.
//
// The cloud SET_STREGA_* settings (sync_settings_dispatch.go) share
// encodeStregaCommand, sendStregaSetting with the cloud command id as owner,
// and insertStregaLog. They add the command_ack (encoder output 3 and "Build
// Status + ACK"), which the local routes never send: they carry no commandId.

import (
	"context"
	"database/sql"
	"encoding/hex"
	"errors"
	"log"
	"math"
	"math/rand/v2"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"osi-edge/internal/auth"
	"osi-edge/internal/httpbody"
	"osi-edge/internal/jsvalue"
)

func init() {
	register("PUT", "/api/devices/:deveui/strega/interval", (*backend).putStregaInterval)
	register("PUT", "/api/devices/:deveui/strega/model", (*backend).putStregaModel)
	register("PUT", "/api/devices/:deveui/strega/timed-action", (*backend).putStregaTimedAction)
	register("PUT", "/api/devices/:deveui/strega/magnet", (*backend).putStregaMagnet)
	register("PUT", "/api/devices/:deveui/strega/partial-opening", (*backend).putStregaPartialOpening)
	register("PUT", "/api/devices/:deveui/strega/flushing", (*backend).putStregaFlushing)
}

// The encoder's actions (actuator_command data.action).
const (
	stregaSetInterval     = "SET_INTERVAL"
	stregaTimedAction     = "TIMED_ACTION"
	stregaSetMagnetMode   = "SET_MAGNET_MODE"
	stregaPartialOpening  = "SET_PARTIAL_OPENING"
	stregaSetFlushing     = "SET_FLUSHING"
	stregaTransportRefuse = "STREGA transport did not accept the command"
)

// stregaCommand is the actuator_command data the live encoder reads for the
// five settings actions. The local routes fill it from their parsed body; a
// cloud command (8e) fills it as command-ingress.js routeCommand does.
type stregaCommand struct {
	action         string
	closedMinutes  float64 // SET_INTERVAL closed_interval_minutes
	openMinutes    float64 // SET_INTERVAL open_interval_minutes (default 2)
	tamperDisabled bool
	valveAction    string // TIMED_ACTION, SET_PARTIAL_OPENING: OPEN or CLOSE
	unit           string // TIMED_ACTION: SECONDS, MINUTES or HOURS
	amount         float64
	enabled        bool
	percentage     float64
	returnPosition string // SET_FLUSHING: OPEN or CLOSE
	fPort          uint32 // data.fPort; 0 takes the action's default port
	reason         string
}

// stregaRefusal is a refusal of the encoder's own checks: completeFailure
// answers 422 with this code and message before any write or radio call.
type stregaRefusal struct{ code, message string }

func stregaPort(port, fallback uint32) uint32 {
	if port == 0 {
		return fallback
	}
	return port
}

// encodeStregaCommand is the liveEncoder switch for the five settings
// actions: the frame, its FPort, or the encoder's refusal.
func encodeStregaCommand(c stregaCommand) (uint32, []byte, *stregaRefusal) {
	inRange := func(n, high float64) bool { return jsInteger(n) && n >= 1 && n <= high }
	switch c.action {
	case stregaSetInterval:
		if !inRange(c.closedMinutes, 255) {
			return 0, nil, &stregaRefusal{"invalid_interval", "Invalid STREGA closed interval"}
		}
		if !inRange(c.openMinutes, 255) {
			return 0, nil, &stregaRefusal{"invalid_interval", "Invalid STREGA open interval"}
		}
		var base byte
		if c.tamperDisabled {
			base = 0x01
		}
		return stregaPort(c.fPort, 11), []byte{base, byte(c.closedMinutes), 0x00, byte(c.openMinutes)}, nil
	case stregaTimedAction:
		if c.valveAction != "OPEN" && c.valveAction != "CLOSE" || c.unit != "SECONDS" && c.unit != "MINUTES" && c.unit != "HOURS" ||
			!inRange(c.amount, 255) {
			return 0, nil, &stregaRefusal{"invalid_timed_action", "Invalid STREGA timed action"}
		}
		opcode := map[string]byte{"SECONDS": 0x20, "MINUTES": 0x40, "HOURS": 0x80}[c.unit]
		if c.valveAction == "OPEN" {
			opcode++
		}
		return stregaPort(c.fPort, 2), []byte{opcode, byte(c.amount)}, nil
	case stregaSetMagnetMode:
		frame := []byte{0x30}
		if c.enabled {
			frame[0] = 0x31
		}
		return stregaPort(c.fPort, 22), frame, nil
	case stregaPartialOpening:
		if c.valveAction != "OPEN" && c.valveAction != "CLOSE" || !inRange(c.percentage, 100) {
			return 0, nil, &stregaRefusal{"invalid_partial_opening", "Invalid STREGA partial opening"}
		}
		return stregaPort(c.fPort, 27), []byte{stregaOpenByte(c.valveAction), byte(c.percentage)}, nil
	case stregaSetFlushing:
		if c.returnPosition != "OPEN" && c.returnPosition != "CLOSE" || !inRange(c.percentage, 100) {
			return 0, nil, &stregaRefusal{"invalid_flushing", "Invalid STREGA flushing"}
		}
		return stregaPort(c.fPort, 28), []byte{stregaOpenByte(c.returnPosition), byte(c.percentage)}, nil
	}
	return 0, nil, &stregaRefusal{"unsupported_action", "Unsupported STREGA action"}
}

func stregaOpenByte(position string) byte {
	if position == "OPEN" {
		return 0x31
	}
	return 0x30
}

// timedSeconds is write-strega-expectation's duration of a TIMED_ACTION.
func (c stregaCommand) timedSeconds() int {
	factor := map[string]float64{"SECONDS": 1, "MINUTES": 60, "HOURS": 3600}[c.unit]
	return int(c.amount * factor)
}

// physical reports a TIMED_ACTION OPEN, the one action the encoder sends
// through executeValveAttempt.
func (c stregaCommand) physical() bool {
	return c.action == stregaTimedAction && c.valveAction == "OPEN"
}

// logAction is buildActuatorLog's action text: the action, then for a partial
// opening or flushing the percentage and the flushing's return position.
func (c stregaCommand) logAction() string {
	text := c.action
	if (c.action == stregaPartialOpening || c.action == stregaSetFlushing) && c.percentage > 0 {
		text += " " + jsvalue.Num(c.percentage).MustString() + "%"
		if c.action == stregaSetFlushing && c.returnPosition != "" {
			text += " -> " + c.returnPosition
		}
	}
	return text
}

// stregaConfigOwner is the encoder's opaque owner id for a command without a
// commandId: 'strega-config:' + Date.now() + ':' + Math.random().
func stregaConfigOwner(now time.Time) string {
	return "strega-config:" + strconv.FormatInt(now.UnixMilli(), 10) + ":" + jsvalue.Num(rand.Float64()).MustString()
}

// sendStregaSetting is the encoder's enqueueValveCommand branch: the client
// constructor first (a throw is phase 'UNKNOWN'), then normalizeDevice
// ('invalid_device_eui'), then the opaque owner's attempt and the one enqueue.
// The caller holds the valve's writer.
func (b *backend) sendStregaSetting(ctx context.Context, eui, owner string, port float64, frame []byte,
	claim func(context.Context, *farmTx) error) (phase, queueID string, replayed bool, err error) {
	if err := chirpstackClientConfigError(); err != nil {
		return "UNKNOWN", "", false, err
	}
	eui, valid := normalizeValveDispatchEUI(eui)
	if !valid {
		return "invalid_device_eui", "", false, errInvalidValveEUI
	}
	radio, err := openValveRadioLazy()
	if err != nil {
		return "UNKNOWN", "", false, err
	}
	defer radio.conn.Close()
	return b.dispatchValveOpaque(ctx, radio, eui, owner, port, frame, claim)
}

// logStregaSetting is the encoder's second output for an accepted frame. Its
// _log_ctx has no zone (the command carries none), so "Zone id known?" sends
// it through "DB: lookup device zone"; buildActuatorLog inserts the row with
// no duration, and only after that insert "Build Status + ACK" publishes the
// status. The status says CLOSED: the action is never OPEN or
// OPEN_FOR_DURATION. A failed lookup or insert stops the path there.
func (b *backend) logStregaSetting(ctx context.Context, eui string, c stregaCommand, at time.Time) {
	if b.insertStregaLog(ctx, eui, c, at) {
		b.publishStregaStatus(eui)
	}
}

// insertStregaLog is the zone lookup and the actuator_log insert of
// logStregaSetting. It reports whether the row was inserted.
func (b *backend) insertStregaLog(ctx context.Context, eui string, c stregaCommand, at time.Time) bool {
	var zone storedValue
	err := b.db.QueryRowContext(ctx, "SELECT irrigation_zone_id FROM devices WHERE deveui = ? LIMIT 1", eui).Scan(&zone)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		log.Printf("STREGA %s zone lookup: %v", eui, err)
		return false
	}
	var zoneArg any
	if text, isText := zone.text(); zone.notNull() && !(isText && text == "") {
		if n := zone.number(); !math.IsNaN(n) && !math.IsInf(n, 0) && n > 0 {
			zoneArg = sqliteNumberLiteral(n)
		}
	}
	var reason any
	if c.reason != "" {
		reason = c.reason
	}
	_, err = b.db.ExecContext(ctx, `INSERT INTO actuator_log (deveui, irrigation_zone_id, action, duration_minutes, reason, created_at)
		VALUES (?, ?, ?, NULL, ?, ?)`, eui, zoneArg, c.logAction(), reason, valveISO(at))
	if err != nil {
		log.Printf("STREGA %s actuator_log: %v", eui, err)
		return false
	}
	return true
}

// publishStregaStatus is "Build Status + ACK" without a command id: the
// status message alone, through the account-recovery gate.
func (b *backend) publishStregaStatus(eui string) {
	if b.cloud == nil {
		return
	}
	gateway := valveGatewayTopicEUI()
	payload := stregaStatusMessage(eui, gateway, eventTraceNow())
	b.cloudSequences.Add(1)
	go func() {
		defer b.cloudSequences.Done()
		if !b.cloudLinked() {
			return
		}
		sendCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := b.cloud.PublishAwait(sendCtx, "devices/"+gateway+"/status", payload); err != nil {
			log.Printf("STREGA %s cloud status: %v", eui, err)
		}
	}()
}

// stregaStatusMessage is the status "Build Status + ACK" builds for a
// settings command: state is OPEN only for OPEN and OPEN_FOR_DURATION.
func stregaStatusMessage(eui, gateway string, at time.Time) []byte {
	p := jsvalue.Property
	return []byte(valveJSON(jsvalue.Obj(p("deviceEui", jsvalue.Str(eui)), p("gatewayDeviceEui", jsvalue.Str(gateway)),
		p("state", jsvalue.Str("CLOSED")), p("timestamp", jsvalue.Str(valveISO(at))))))
}

// stregaBody is `msg.payload && typeof msg.payload === 'object' ? msg.payload
// : {}`. A Buffer is an object whose named properties are all undefined.
func stregaBody(body httpbody.Body) jsvalue.Value {
	if body.Buffer == nil && (body.Value.Kind == jsvalue.Object || body.Value.Kind == jsvalue.Array) {
		return body.Value
	}
	return jsvalue.Obj()
}

func jsNullish(v jsvalue.Value) bool { return v.Kind == jsvalue.Undefined || v.Kind == jsvalue.Null }

// jsOrEmpty is String(value || ""); a conversion that throws panics into the
// route's device-api-catch answer, as the auth node's throw does.
func jsOrEmpty(v jsvalue.Value) string {
	if !v.Truthy() {
		return ""
	}
	return v.MustString()
}

// stregaPosition is normalizeAction / normalizeReturnPosition: OPEN or CLOSE.
func stregaPosition(v jsvalue.Value) string {
	switch position := jsvalue.Upper(jsvalue.Trim(jsOrEmpty(v))); position {
	case "OPEN", "CLOSE":
		return position
	}
	return ""
}

// stregaFlag is `value === true || String(value || "").toLowerCase() === "true"`.
func stregaFlag(v jsvalue.Value) bool {
	if v.Kind == jsvalue.Boolean && v.Bool {
		return true
	}
	return jsvalue.Lower(jsOrEmpty(v)) == "true"
}

// stregaHex is the auth nodes' payloadHex: the frame in upper-case hex.
func stregaHex(frame []byte) string {
	return jsvalue.Upper(hex.EncodeToString(frame))
}

// stregaRequest is what an auth node hands on: the token, the request's
// DevEUI (trimmed, upper case) and, from the timed-action node with scoped
// access on, the actor (msg.actor_user_uuid).
type stregaRequest struct {
	session auth.Session
	eui     string
	actor   storedValue
}

// stregaAuth is the auth node's common part after the guard: verifyBearer in
// both modes (a throw reaches device-api-catch), then a non-empty DevEUI.
func (b *backend) stregaAuth(w http.ResponseWriter, r *http.Request, p params, suffix string) (stregaRequest, bool) {
	if !b.deviceSensorGuard(w, r, p, suffix) {
		return stregaRequest{}, false
	}
	session, ok := b.deviceSensorSession(w, r)
	if !ok {
		return stregaRequest{}, false
	}
	eui := upperTrim(p["deveui"])
	if eui == "" {
		message(w, 400, "Missing deveui")
		return stregaRequest{}, false
	}
	return stregaRequest{session: session, eui: eui}, true
}

// stregaDevice is the auth node's lookup: the token user's own, undeleted
// device, by user_id in both modes. It answers a failed query as
// device-api-catch does and returns false.
func (b *backend) stregaDevice(w http.ResponseWriter, ctx context.Context, req stregaRequest, columns string) (jsvalue.Value, bool, bool) {
	owner, args := sqliteNumberText(req.session.UserID)
	rows, err := queryValues(ctx, b.db, "SELECT "+columns+" FROM devices WHERE deveui = ? AND user_id = "+owner+
		" AND deleted_at IS NULL LIMIT 1", append([]any{req.eui}, args...)...)
	if err != nil {
		deviceAPISQLFailure(w, err)
		return jsvalue.Value{}, false, false
	}
	if len(rows) == 0 {
		return jsvalue.Value{}, false, true
	}
	return rows[0], true, true
}

// stregaValveRow is the authorize nodes' first two checks: a missing row is
// 404, a row of another type 409.
func stregaValveRow(w http.ResponseWriter, row jsvalue.Value, found bool) bool {
	if !found {
		message(w, 404, "Strega valve not found")
		return false
	}
	if jsOrEmpty(row.Get("type_id")) != valveType {
		message(w, 409, "Device is not a Strega valve")
		return false
	}
	return true
}

// stregaRecognizedModel is liveAdvancedAuthorize recognizedModel.
func stregaRecognizedModel(row jsvalue.Value) string {
	switch model := jsvalue.Upper(jsvalue.Trim(jsOrEmpty(row.Get("strega_model")))); model {
	case "STANDARD", "MOTORIZED":
		return model
	}
	name := jsvalue.Lower(jsOrEmpty(row.Get("name")))
	switch {
	case strings.Contains(name, "motor"):
		return "MOTORIZED"
	case strings.Contains(name, "solenoid") || strings.Contains(name, "lite") || strings.Contains(name, "standard"):
		return "STANDARD"
	}
	return "UNKNOWN"
}

const stregaAdvancedColumns = "deveui, type_id, name, strega_model"

func (b *backend) putStregaInterval(w http.ResponseWriter, r *http.Request, p params, body httpbody.Body) {
	b.writes.RLock()
	defer b.writes.RUnlock()
	req, ok := b.stregaAuth(w, r, p, "/strega/interval")
	if !ok {
		return
	}
	// parseInterval: every conversion runs before the first range check.
	v := stregaBody(body)
	rawClosed := v.Get("closedMinutes")
	if jsNullish(rawClosed) {
		rawClosed = v.Get("minutes")
	}
	open := 2.0
	closed := rawClosed.MustNumber()
	if rawOpened := v.Get("openedMinutes"); !jsNullish(rawOpened) {
		open = rawOpened.MustNumber()
	}
	cmd := stregaCommand{action: stregaSetInterval, closedMinutes: closed, openMinutes: open,
		tamperDisabled: stregaFlag(v.Get("tamperDisabled")), reason: "local_interval_config"}
	if !jsInteger(closed) || closed < 1 || closed > 255 {
		message(w, 400, "Minutes must be a whole number between 1 and 255")
		return
	}
	if !jsInteger(open) || open < 1 || open > 255 {
		message(w, 400, "Opened minutes must be a whole number between 1 and 255")
		return
	}
	row, found, ok := b.stregaDevice(w, r.Context(), req, "deveui, type_id")
	if !ok || !stregaValveRow(w, row, found) {
		return
	}
	port, frame, _ := encodeStregaCommand(cmd)
	p2 := jsvalue.Property
	b.sendStregaOpaqueRoute(w, r, req, cmd, []jsvalue.Field{
		p2("status", jsvalue.Str("PENDING")),
		p2("confirmation", jsvalue.Str("downlink_queued")),
		p2("minutes", jsvalue.Num(closed)),
		p2("open_interval_minutes", jsvalue.Num(open)),
		p2("tamper_disabled", jsvalue.Bool(cmd.tamperDisabled)),
		p2("payload_hex", jsvalue.Str(stregaHex(frame))),
		p2("f_port", jsvalue.Num(float64(port))),
	})
}

func (b *backend) putStregaModel(w http.ResponseWriter, r *http.Request, p params, body httpbody.Body) {
	b.writes.RLock()
	defer b.writes.RUnlock()
	req, ok := b.stregaAuth(w, r, p, "/strega/model")
	if !ok {
		return
	}
	model := jsvalue.Upper(jsvalue.Trim(jsOrEmpty(stregaBody(body).Get("model"))))
	if model != "STANDARD" && model != "MOTORIZED" {
		message(w, 400, "Model must be STANDARD or MOTORIZED")
		return
	}
	ctx := r.Context()
	row, found, ok := b.stregaDevice(w, ctx, req, stregaAdvancedColumns)
	if !ok || !stregaValveRow(w, row, found) {
		return
	}
	// "Update STREGA Advanced State": no deleted_at filter and no
	// sync_version change; trg_sync_devices_outbox_au reports a changed
	// model when the gateway is linked.
	if _, err := b.db.ExecContext(ctx, "UPDATE devices SET strega_model = ? WHERE deveui = ?", model, req.eui); err != nil {
		deviceAPISQLFailure(w, err)
		return
	}
	respond(w, 200,
		jsvalue.Property("status", jsvalue.Str("APPLIED")),
		jsvalue.Property("confirmation", jsvalue.Str("stored_locally")),
		jsvalue.Property("strega_model", jsvalue.Str(model)),
		jsvalue.Property("motorized", jsvalue.Bool(model == "MOTORIZED")),
	)
}

func (b *backend) putStregaTimedAction(w http.ResponseWriter, r *http.Request, p params, body httpbody.Body) {
	b.writes.RLock()
	defer b.writes.RUnlock()
	req, ok := b.stregaAuth(w, r, p, "/strega/timed-action")
	if !ok {
		return
	}
	v := stregaBody(body)
	action := stregaPosition(v.Get("action"))
	unit := ""
	switch jsvalue.Lower(jsvalue.Trim(jsOrEmpty(v.Get("unit")))) {
	case "second", "seconds":
		unit = "SECONDS"
	case "minute", "minutes":
		unit = "MINUTES"
	case "hour", "hours":
		unit = "HOURS"
	}
	amount := v.Get("amount").MustNumber()
	if action == "" || unit == "" || !jsInteger(amount) || amount < 1 || amount > 255 {
		message(w, 400, "Timed action requires OPEN or CLOSE, seconds/minutes/hours, and an amount between 1 and 255")
		return
	}
	ctx := r.Context()
	// Customer review X2: with scoped access the auth node checks the actor's
	// fresh device access and role itself, after the body.
	if scopedAccess() {
		if problem := b.valveScope(ctx, req.session, req.eui); problem != nil {
			detail := problem.message
			switch problem.status {
			case 404:
				detail = "device not found"
			case 403:
				detail = "Forbidden"
			}
			message(w, problem.status, detail)
			return
		}
		// msg.actor_user_uuid = actor.user_uuid, from the same lookup.
		err := b.db.QueryRowContext(ctx, "SELECT user_uuid FROM users WHERE id = ? AND username = ? LIMIT 1",
			req.session.UserID, req.session.Username.MustString()).Scan(&req.actor)
		if err != nil {
			status, text := 500, err.Error()
			if errors.Is(err, sql.ErrNoRows) {
				status, text = 401, "Unauthorized"
			}
			message(w, status, text)
			return
		}
	}
	if action == "CLOSE" {
		respond(w, 400,
			jsvalue.Property("code", jsvalue.Str("timed_close_not_allowed")),
			jsvalue.Property("message", jsvalue.Str("A timed close can reopen the valve. Use plain CLOSE instead.")),
		)
		return
	}
	cmd := stregaCommand{action: stregaTimedAction, valveAction: action, unit: unit, amount: amount, reason: "local_timed_action"}
	if reply, ok := b.putStregaAdvanced(w, r, req, cmd, []jsvalue.Field{
		jsvalue.Property("action", jsvalue.Str(action)),
		jsvalue.Property("unit", jsvalue.Str(unit)),
		jsvalue.Property("amount", jsvalue.Num(amount)),
	}); ok {
		b.sendStregaTimedRoute(w, r, req, cmd, reply)
	}
}

func (b *backend) putStregaMagnet(w http.ResponseWriter, r *http.Request, p params, body httpbody.Body) {
	b.writes.RLock()
	defer b.writes.RUnlock()
	req, ok := b.stregaAuth(w, r, p, "/strega/magnet")
	if !ok {
		return
	}
	raw := stregaBody(body).Get("enabled")
	if jsNullish(raw) {
		message(w, 400, "enabled is required")
		return
	}
	cmd := stregaCommand{action: stregaSetMagnetMode, enabled: stregaFlag(raw), reason: "local_magnet_config"}
	if reply, ok := b.putStregaAdvanced(w, r, req, cmd, []jsvalue.Field{jsvalue.Property("enabled", jsvalue.Bool(cmd.enabled))}); ok {
		b.sendStregaOpaqueRoute(w, r, req, cmd, reply)
	}
}

func (b *backend) putStregaPartialOpening(w http.ResponseWriter, r *http.Request, p params, body httpbody.Body) {
	b.writes.RLock()
	defer b.writes.RUnlock()
	req, ok := b.stregaAuth(w, r, p, "/strega/partial-opening")
	if !ok {
		return
	}
	v := stregaBody(body)
	action := stregaPosition(v.Get("action"))
	percentage := v.Get("percentage").MustNumber()
	if action == "" || !jsInteger(percentage) || percentage < 1 || percentage > 100 {
		message(w, 400, "Partial opening requires OPEN or CLOSE and a percentage between 1 and 100")
		return
	}
	cmd := stregaCommand{action: stregaPartialOpening, valveAction: action, percentage: percentage, reason: "local_partial_opening"}
	if reply, ok := b.putStregaAdvanced(w, r, req, cmd, []jsvalue.Field{
		jsvalue.Property("action", jsvalue.Str(action)),
		jsvalue.Property("percentage", jsvalue.Num(percentage)),
	}); ok {
		b.sendStregaOpaqueRoute(w, r, req, cmd, reply)
	}
}

func (b *backend) putStregaFlushing(w http.ResponseWriter, r *http.Request, p params, body httpbody.Body) {
	b.writes.RLock()
	defer b.writes.RUnlock()
	req, ok := b.stregaAuth(w, r, p, "/strega/flushing")
	if !ok {
		return
	}
	v := stregaBody(body)
	position := stregaPosition(v.Get("returnPosition"))
	percentage := v.Get("percentage").MustNumber()
	if position == "" || !jsInteger(percentage) || percentage < 1 || percentage > 100 {
		message(w, 400, "Flushing requires OPEN or CLOSE and a percentage between 1 and 100")
		return
	}
	cmd := stregaCommand{action: stregaSetFlushing, returnPosition: position, percentage: percentage, reason: "local_flushing"}
	if reply, ok := b.putStregaAdvanced(w, r, req, cmd, []jsvalue.Field{
		jsvalue.Property("return_position", jsvalue.Str(position)),
		jsvalue.Property("percentage", jsvalue.Num(percentage)),
	}); ok {
		b.sendStregaOpaqueRoute(w, r, req, cmd, reply)
	}
}

// putStregaAdvanced is the shared lookup and liveAdvancedAuthorize of the
// timed-action, magnet, partial-opening and flushing routes. fields are the
// route's own response fields, between confirmation and payload_hex. It
// returns the authorize node's 202 body for the route's own sender, or false
// once it has answered. It sends nothing itself.
func (b *backend) putStregaAdvanced(w http.ResponseWriter, r *http.Request, req stregaRequest, cmd stregaCommand, fields []jsvalue.Field) ([]jsvalue.Field, bool) {
	row, found, ok := b.stregaDevice(w, r.Context(), req, stregaAdvancedColumns)
	if !ok || !stregaValveRow(w, row, found) {
		return nil, false
	}
	switch cmd.action {
	case stregaPartialOpening, stregaSetFlushing:
		if stregaRecognizedModel(row) != "MOTORIZED" {
			text := "Flushing is only supported for motorized Strega valves"
			if cmd.action == stregaPartialOpening {
				text = "Partial opening is only supported for motorized Strega valves"
			}
			message(w, 409, text)
			return nil, false
		}
	}
	port, frame, _ := encodeStregaCommand(cmd)
	reply := append([]jsvalue.Field{
		jsvalue.Property("status", jsvalue.Str("PENDING")),
		jsvalue.Property("confirmation", jsvalue.Str("downlink_queued")),
	}, fields...)
	reply = append(reply,
		jsvalue.Property("payload_hex", jsvalue.Str(stregaHex(frame))),
		jsvalue.Property("f_port", jsvalue.Num(float64(port))))
	return reply, true
}

// sendStregaOpaqueRoute is "To Actuator" for a local interval, magnet,
// partial-opening or flushing command: write-strega-expectation passes it
// through unchanged, and the encoder sends it with an opaque owner. It never
// reaches dispatchValve. reply is the authorize node's 202 body, which the
// encoder completes or replaces.
func (b *backend) sendStregaOpaqueRoute(w http.ResponseWriter, r *http.Request, req stregaRequest, cmd stregaCommand, reply []jsvalue.Field) {
	eui := req.eui
	// The radio attempt keeps its outcome when the HTTP client goes away.
	ctx := context.WithoutCancel(r.Context())
	port, frame, unlock, ok := b.stregaRouteFrame(ctx, w, r, eui, cmd)
	if !ok {
		return
	}
	// The writer covers the radio attempt only, and is released when the
	// attempt returns or panics; the answer is written without it.
	phase, queueID, err := func() (string, string, error) {
		defer unlock()
		phase, queueID, _, err := b.sendStregaSetting(ctx, eui, stregaConfigOwner(time.Now()), float64(port), frame, nil)
		return phase, queueID, err
	}()
	b.answerStregaRoute(ctx, w, eui, cmd, reply, phase, queueID, err)
}

// sendStregaTimedRoute is "To Actuator" for a local TIMED_ACTION: an OPEN
// takes write-strega-expectation and executeValveAttempt (dispatchValve); a
// CLOSE passes through to the encoder's opaque owner, as the settings do.
func (b *backend) sendStregaTimedRoute(w http.ResponseWriter, r *http.Request, req stregaRequest, cmd stregaCommand, reply []jsvalue.Field) {
	eui := req.eui
	// The radio attempt keeps its outcome when the HTTP client goes away.
	ctx := context.WithoutCancel(r.Context())
	if cmd.physical() && scopedAccess() {
		// write-strega-expectation checks the actor (String(actor).trim())
		// again; a refusal waits for the encoder, whose first check is the
		// actuators application. A local command has no commandId, so no
		// REJECTED_PERMANENT ACK is queued.
		if refusal := b.valveDispatchScopeProblem(ctx, eui, jsvalue.Trim(req.actor.orString(""))); refusal != nil {
			if refuseMissingActuators(w) {
				return
			}
			respond(w, refusal.status, jsvalue.Property("error", jsvalue.Str(refusal.code)), jsvalue.Property("message", jsvalue.Str(refusal.message)))
			return
		}
	}
	port, frame, unlock, ok := b.stregaRouteFrame(ctx, w, r, eui, cmd)
	if !ok {
		return
	}
	// The writer covers the radio attempt only, and is released when the
	// attempt returns or panics; the answer is written without it.
	phase, queueID, err := func() (string, string, error) {
		defer unlock()
		if cmd.physical() {
			// write-strega-expectation: the command has no zone, so no
			// calibration is read (flow_rate_source 'none'), and a fresh command
			// id that is also the expectation id; no actor is passed on, because
			// a local command carries no ledger.
			seconds := cmd.timedSeconds()
			valve := valveDevice{eui: eui}
			flow := &valveFlow{source: sql.NullString{String: "none", Valid: true}}
			return b.dispatchValve(ctx, valve, uuid.NewString(), valveOpen, (seconds+59)/60,
				valveDispatchOptions{flow: flow, timed: &stregaTimedOpen{port: port, frame: frame, seconds: seconds}})
		}
		phase, queueID, _, err := b.sendStregaSetting(ctx, eui, stregaConfigOwner(time.Now()), float64(port), frame, nil)
		return phase, queueID, err
	}()
	b.answerStregaRoute(ctx, w, eui, cmd, reply, phase, queueID, err)
}

// stregaRouteFrame is the encoder's checks before a send: the actuators
// application, then the frame; then the valve's writer, which the caller
// releases after its radio attempt. It answers and returns false on a
// refusal.
func (b *backend) stregaRouteFrame(ctx context.Context, w http.ResponseWriter, r *http.Request, eui string, cmd stregaCommand) (uint32, []byte, func(), bool) {
	if refuseMissingActuators(w) {
		return 0, nil, nil, false
	}
	port, frame, refusal := encodeStregaCommand(cmd)
	if refusal != nil {
		respond(w, 422, jsvalue.Property("error", jsvalue.Str(refusal.code)), jsvalue.Property("message", jsvalue.Str(refusal.message)))
		return 0, nil, nil, false
	}
	unlock, err := b.valves.lock(ctx, eui, r.Header.Get("X-OSI-Trace-Stimulus"))
	if err != nil {
		return 0, nil, nil, false
	}
	return port, frame, unlock, true
}

// answerStregaRoute is the encoder's answer to a local route's radio attempt:
// a refusal, or the log, the status and the completed 202 body.
func (b *backend) answerStregaRoute(ctx context.Context, w http.ResponseWriter, eui string, cmd stregaCommand, reply []jsvalue.Field, phase, queueID string, err error) {
	if err != nil {
		log.Printf("STREGA %s %s: %v", eui, cmd.action, err)
	}
	if phase == "write_failed" {
		phase, _ = valveEncoderFault(err)
	}
	if phase != "ACCEPTED" {
		status := 503
		switch phase {
		case "valve_busy":
			respond(w, 409, jsvalue.Property("error", jsvalue.Str("valve_busy")),
				jsvalue.Property("message", jsvalue.Str("A conditional irrigation run on this valve is not resolved yet")))
			return
		case "enqueue_rejected":
			status = 422
		}
		respond(w, status, jsvalue.Property("error", jsvalue.Str(phase)), jsvalue.Property("message", jsvalue.Str(stregaTransportRefuse)))
		return
	}
	b.logStregaSetting(ctx, eui, cmd, eventTraceNow())
	// Object.assign({}, payload, { status: 'queued', transportPhase, queue_id }).
	reply[0] = jsvalue.Property("status", jsvalue.Str("queued"))
	reply = append(reply,
		jsvalue.Property("transportPhase", jsvalue.Str(phase)),
		jsvalue.Property("queue_id", jsvalue.Str(queueID)))
	if cmd.physical() {
		reply = append(reply, b.stregaLastReport(ctx, eui)...)
	}
	respond(w, 202, reply...)
}

// stregaLastReport is the encoder's note on an accepted timed open for a valve
// whose stored state, read after the acceptance, says OPEN.
func (b *backend) stregaLastReport(ctx context.Context, eui string) []jsvalue.Field {
	rows, err := queryValues(ctx, b.db, "SELECT current_state, updated_at FROM devices WHERE UPPER(deveui)=UPPER(?)", eui)
	if err != nil {
		log.Printf("STREGA last-report lookup failed for %s: %v", eui, err)
		return nil
	}
	if len(rows) == 0 || jsvalue.Upper(jsOrEmpty(rows[0].Get("current_state"))) != "OPEN" {
		return nil
	}
	since := rows[0].Get("updated_at")
	if !since.Truthy() {
		since = jsvalue.Nil()
	}
	return []jsvalue.Field{
		jsvalue.Property("warning", jsvalue.Str("valve_last_reported_open")),
		jsvalue.Property("valve_last_report", jsvalue.Obj(
			jsvalue.Property("state", jsvalue.Str("OPEN")),
			jsvalue.Property("since", since),
		)),
	}
}
