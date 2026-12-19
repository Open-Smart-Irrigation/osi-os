package main

// The six LSN50 and Kiwi device-config routes behind scoped-device-config-guard
// on the Device Management tab (de8abaa0 flows): PUT .../lsn50/{mode,interval,
// interrupt-mode,5v-warmup}, PUT .../kiwi/interval and POST
// .../kiwi/temperature-humidity/enable. Each "Auth + Parse" node checks the
// bearer in both modes, parses the body and looks up the caller's own device
// (user_id = the token's user, scoped access included). Its "Authorize +
// Fanout" node checks the device type and sends the command through the shared
// "to LSN50 downlink" link to lsn50-mode-downlink-fn ("Build LSN50 mode
// downlink"), which publishes to the local ChirpStack broker. Only the mode
// route writes the device row (device_mode, which no sync trigger watches).
// The 202 answer says the downlink is pending; nothing waits for the device.
//
// buildSensorDownlink and sendSensorDownlink are lsn50-mode-downlink-fn. The
// node also serves the cloud commands that reach it through
// lsn50-mode-link-out-sync (sync_settings_dispatch.go); those carry a
// commandId and get an ACK built from sensorDownlinkResult. A local command
// has no commandId and no ACK.

import (
	"context"
	"encoding/base64"
	"errors"
	"log"
	"math"
	"net/http"
	"os"
	"regexp"
	"strconv"
	"strings"

	"osi-edge/internal/httpbody"
	"osi-edge/internal/jsnum"
	"osi-edge/internal/jsvalue"
)

func init() {
	register("PUT", "/api/devices/:deveui/lsn50/mode", (*backend).putLSN50Mode)
	register("PUT", "/api/devices/:deveui/lsn50/interval", (*backend).putLSN50Interval)
	register("PUT", "/api/devices/:deveui/lsn50/interrupt-mode", (*backend).putLSN50InterruptMode)
	register("PUT", "/api/devices/:deveui/lsn50/5v-warmup", (*backend).putLSN50Warmup)
	register("PUT", "/api/devices/:deveui/kiwi/interval", (*backend).putKiwiInterval)
	register("POST", "/api/devices/:deveui/kiwi/temperature-humidity/enable", (*backend).postKiwiTempHumidity)
}

// sensorCommand is one route's parsed request: the fields its authorize node
// puts into the downlink payload and its format node answers with.
type sensorCommand struct {
	commandType string
	payloadHex  string
	fPort       float64
	// fields are the downlink payload's command fields after deviceEui and
	// before payloadHex, in the authorize node's order.
	fields []jsvalue.Field
	// answer is the 202 body's fields after status and confirmation.
	answer       []jsvalue.Field
	confirmation string
	// modeCode is the mode route's device_mode; zero on the other routes.
	modeCode int64
}

// sensorRoute is one "Auth + Parse" node with its authorize node's type rule.
type sensorRoute struct {
	suffix string
	// parse returns ok=false for the node's 400 and an error for a thrown
	// conversion.
	parse    func(body jsvalue.Value) (sensorCommand, bool, error)
	invalid  string
	types    []string
	notFound string
	wrong    string
}

var (
	lsn50Types = []string{"DRAGINO_LSN50"}
	kiwiTypes  = []string{"KIWI_SENSOR", "TEKTELIC_CLOVER"}
)

const (
	lsn50NotFound = "LSN50 device not found"
	lsn50Wrong    = "Device is not a Dragino LSN50"
	kiwiNotFound  = "Kiwi device not found"
	kiwiWrong     = "Device is not a Tektelic Kiwi"
	// Math.floor(0xFFFFFF / 60): the longest LSN50 interval in minutes.
	lsn50MaxMinutes = 279620
)

var sensorModePattern = regexp.MustCompile(`^MOD([1-9])$`)

// putLSN50Mode is the one route that writes the device: "Update LSN50 Mode"
// runs beside the downlink, and the answer waits for it alone. A failed
// update still leaves the downlink sent.
func (b *backend) putLSN50Mode(w http.ResponseWriter, r *http.Request, p params, body httpbody.Body) {
	b.writes.RLock()
	defer b.writes.RUnlock()
	cmd, deveui, ok := b.sensorAuthorize(w, r, p, body, sensorRoute{suffix: "/lsn50/mode", parse: parseLSN50Mode,
		invalid: "Mode must be one of MOD1..MOD9", types: lsn50Types, notFound: lsn50NotFound, wrong: lsn50Wrong})
	if !ok {
		return
	}
	_, err := b.db.ExecContext(context.WithoutCancel(r.Context()), "UPDATE devices SET device_mode = ? WHERE deveui = ?", cmd.modeCode, deveui)
	b.sensorDownlinkAnswer(w, cmd, deveui, err)
}

func (b *backend) putLSN50Interval(w http.ResponseWriter, r *http.Request, p params, body httpbody.Body) {
	b.sensorDownlinkRoute(w, r, p, body, sensorRoute{suffix: "/lsn50/interval", parse: parseLSN50Interval,
		invalid: "Minutes must be a whole number between 1 and " + strconv.Itoa(lsn50MaxMinutes), types: lsn50Types, notFound: lsn50NotFound, wrong: lsn50Wrong})
}

func (b *backend) putLSN50InterruptMode(w http.ResponseWriter, r *http.Request, p params, body httpbody.Body) {
	b.sensorDownlinkRoute(w, r, p, body, sensorRoute{suffix: "/lsn50/interrupt-mode", parse: parseLSN50Interrupt,
		invalid: "Interrupt mode must be between 0 and 3", types: lsn50Types, notFound: lsn50NotFound, wrong: lsn50Wrong})
}

func (b *backend) putLSN50Warmup(w http.ResponseWriter, r *http.Request, p params, body httpbody.Body) {
	b.sensorDownlinkRoute(w, r, p, body, sensorRoute{suffix: "/lsn50/5v-warmup", parse: parseLSN50Warmup,
		invalid: "Warm-up milliseconds must be between 0 and 65535", types: lsn50Types, notFound: lsn50NotFound, wrong: lsn50Wrong})
}

func (b *backend) putKiwiInterval(w http.ResponseWriter, r *http.Request, p params, body httpbody.Body) {
	b.sensorDownlinkRoute(w, r, p, body, sensorRoute{suffix: "/kiwi/interval", parse: parseKiwiInterval,
		invalid: "Minutes must be a whole number between 1 and 1440", types: kiwiTypes, notFound: kiwiNotFound, wrong: kiwiWrong})
}

func (b *backend) postKiwiTempHumidity(w http.ResponseWriter, r *http.Request, p params, body httpbody.Body) {
	b.sensorDownlinkRoute(w, r, p, body, sensorRoute{suffix: "/kiwi/temperature-humidity/enable", parse: parseKiwiEnable,
		invalid: "Minutes must be a whole number between 1 and 1440", types: kiwiTypes, notFound: kiwiNotFound, wrong: kiwiWrong})
}

// sensorDownlinkRoute is a route without a device write: its authorize node
// sends the downlink, and the format node answers.
func (b *backend) sensorDownlinkRoute(w http.ResponseWriter, r *http.Request, p params, body httpbody.Body, route sensorRoute) {
	b.writes.RLock()
	defer b.writes.RUnlock()
	if cmd, deveui, ok := b.sensorAuthorize(w, r, p, body, route); ok {
		b.sensorDownlinkAnswer(w, cmd, deveui, nil)
	}
}

// sensorAuthorize is the guard, the "Auth + Parse" node, the device lookup
// and the authorize node's checks, in the flow's order. It has answered the
// request when ok is false.
func (b *backend) sensorAuthorize(w http.ResponseWriter, r *http.Request, p params, body httpbody.Body, route sensorRoute) (cmd sensorCommand, deveui string, ok bool) {
	if !b.deviceConfigGuard(w, r, p, route.suffix, b.assertFreshDeviceAccess) {
		return
	}
	session, ok := b.deviceSensorSession(w, r)
	if !ok {
		return
	}
	deveui = upperTrim(p["deveui"])
	if deveui == "" {
		message(w, 400, "Missing deveui")
		return cmd, deveui, false
	}
	cmd, valid, err := route.parse(body.Value)
	if err != nil {
		// A thrown conversion reaches device-api-catch.
		thrown := &jsvalue.JSError{Name: "Error", Message: err.Error()}
		errors.As(err, &thrown)
		deviceCoercionCatch(w, thrown)
		return cmd, deveui, false
	}
	if !valid {
		message(w, 400, route.invalid)
		return cmd, deveui, false
	}
	if sensorsApp() == "" {
		message(w, 503, "Missing ChirpStack sensors application configuration")
		return cmd, deveui, false
	}
	// The lookup filters by the token's user in both modes: the guard has
	// already checked scoped access, and a device the caller does not own is
	// not found here.
	ctx := context.WithoutCancel(r.Context())
	owner, ownerArgs := sqliteNumberText(session.UserID)
	rows, err := queryValues(ctx, b.db, "SELECT deveui, type_id FROM devices WHERE deveui = ? AND user_id = "+owner+
		" AND deleted_at IS NULL LIMIT 1", append([]any{deveui}, ownerArgs...)...)
	if err != nil {
		deviceAPISQLFailure(w, err)
		return cmd, deveui, false
	}
	if len(rows) == 0 {
		message(w, 404, route.notFound)
		return cmd, deveui, false
	}
	// String(row.type_id || '').
	typeID := rows[0].Get("type_id").OrEmpty().MustString()
	known := false
	for _, want := range route.types {
		known = known || typeID == want
	}
	if !known {
		message(w, 409, route.wrong)
		return cmd, deveui, false
	}
	return cmd, deveui, true
}

// sensorDownlinkAnswer sends the authorize node's downlink and answers with
// the format node, or with device-api-catch for a failed device write.
func (b *backend) sensorDownlinkAnswer(w http.ResponseWriter, cmd sensorCommand, deveui string, updateErr error) {
	b.sendSensorDownlink(cmd.downlink(deveui))
	if updateErr != nil {
		deviceAPISQLFailure(w, updateErr)
		return
	}
	answer := append([]jsvalue.Field{
		jsvalue.Property("status", jsvalue.Str("PENDING")),
		jsvalue.Property("confirmation", jsvalue.Str(cmd.confirmation)),
	}, cmd.answer...)
	answer = append(answer,
		jsvalue.Property("payload_hex", jsvalue.Str(cmd.payloadHex)),
		jsvalue.Property("f_port", sensorNumberOrNull(cmd.fPort)))
	respond(w, 202, answer...)
}

// downlink is the authorize node's downlinkMsg.payload.
func (c sensorCommand) downlink(deveui string) jsvalue.Value {
	fields := []jsvalue.Field{
		jsvalue.Property("commandType", jsvalue.Str(c.commandType)),
		jsvalue.Property("deviceEui", jsvalue.Str(deveui)),
	}
	fields = append(fields, c.fields...)
	fields = append(fields,
		jsvalue.Property("payloadHex", jsvalue.Str(c.payloadHex)),
		jsvalue.Property("fPort", sensorNumberOrNull(c.fPort)))
	return jsvalue.Obj(fields...)
}

// sensorNumberOrNull is Number(x || 0) || null for a number x.
func sensorNumberOrNull(n float64) jsvalue.Value {
	if n == 0 || math.IsNaN(n) {
		return jsvalue.Nil()
	}
	return jsvalue.Num(n)
}

// sensorsApp is String(env.get("CHIRPSTACK_APP_SENSORS") || "").trim().
func sensorsApp() string {
	return jsvalue.Trim(os.Getenv("CHIRPSTACK_APP_SENSORS"))
}

// lsn50CommandPort is Number(env.get('LSN50_COMMAND_FPORT') || 2).
func lsn50CommandPort() float64 {
	if text := os.Getenv("LSN50_COMMAND_FPORT"); text != "" {
		return jsvalue.Str(text).MustNumber() // Number() of a string never throws
	}
	return 2
}

// sensorInteger is Number(body[key]) and Number.isInteger of it.
func sensorInteger(body jsvalue.Value, key string) (float64, bool, error) {
	n, err := body.Get(key).CoerceNumber()
	return n, err == nil && !math.IsInf(n, 0) && math.Trunc(n) == n, err
}

// sensorMinutes is the interval nodes' check: a whole number of minutes from
// 1 to max.
func sensorMinutes(body jsvalue.Value, max float64) (float64, bool, error) {
	minutes, integer, err := sensorInteger(body, "minutes")
	return minutes, err == nil && integer && minutes >= 1 && minutes <= max, err
}

func sensorHex(n float64, width int) string {
	text := jsvalue.Upper(strconv.FormatInt(int64(n), 16))
	return strings.Repeat("0", max(0, width-len(text))) + text
}

func parseLSN50Mode(body jsvalue.Value) (sensorCommand, bool, error) {
	text, err := body.Get("mode").OrEmpty().CoerceString()
	if err != nil {
		return sensorCommand{}, false, err
	}
	raw := jsvalue.Upper(jsvalue.Trim(text))
	match := sensorModePattern.FindStringSubmatch(raw)
	if match == nil {
		return sensorCommand{}, false, nil
	}
	code := float64(match[1][0] - '0')
	port := lsn50CommandPort()
	return sensorCommand{
		commandType: "SET_LSN50_MODE",
		payloadHex:  "0A0" + match[1],
		fPort:       port,
		fields: []jsvalue.Field{
			jsvalue.Property("mode", jsvalue.Str(raw)),
			jsvalue.Property("modeCode", jsvalue.Num(code)),
		},
		confirmation: "waiting_for_next_uplink",
		answer: []jsvalue.Field{
			jsvalue.Property("mode", jsvalue.Str(raw)),
			jsvalue.Property("mode_code", jsvalue.Num(code)),
		},
		modeCode: int64(code),
	}, true, nil
}

// sensorIntervalCommand is the interval form shared by the LSN50 and Kiwi
// interval routes and the Kiwi temperature/humidity route.
func sensorIntervalCommand(commandType, payloadHex string, port, minutes float64) sensorCommand {
	seconds := minutes * 60
	return sensorCommand{
		commandType: commandType,
		payloadHex:  payloadHex,
		fPort:       port,
		fields: []jsvalue.Field{
			jsvalue.Property("intervalMinutes", jsvalue.Num(minutes)),
			jsvalue.Property("intervalSeconds", jsvalue.Num(seconds)),
		},
		confirmation: "downlink_queued",
		answer: []jsvalue.Field{
			jsvalue.Property("minutes", jsvalue.Num(minutes)),
			jsvalue.Property("seconds", jsvalue.Num(seconds)),
		},
	}
}

func parseLSN50Interval(body jsvalue.Value) (sensorCommand, bool, error) {
	minutes, valid, err := sensorMinutes(body, lsn50MaxMinutes)
	if !valid {
		return sensorCommand{}, false, err
	}
	return sensorIntervalCommand("SET_LSN50_INTERVAL", "01"+sensorHex(minutes*60, 6), lsn50CommandPort(), minutes), true, nil
}

func parseKiwiInterval(body jsvalue.Value) (sensorCommand, bool, error) {
	minutes, valid, err := sensorMinutes(body, 1440)
	if !valid {
		return sensorCommand{}, false, err
	}
	return sensorIntervalCommand("SET_KIWI_INTERVAL", "A0"+sensorHex(minutes*60, 8), 100, minutes), true, nil
}

func parseKiwiEnable(body jsvalue.Value) (sensorCommand, bool, error) {
	minutes, valid, err := sensorMinutes(body, 1440)
	if !valid {
		return sensorCommand{}, false, err
	}
	return sensorIntervalCommand("ENABLE_KIWI_TEMP_HUMIDITY", "A0"+sensorHex(minutes*60, 8)+"A20001A30001", 100, minutes), true, nil
}

func parseLSN50Interrupt(body jsvalue.Value) (sensorCommand, bool, error) {
	mode, integer, err := sensorInteger(body, "mode")
	if err != nil || !integer || mode < 0 || mode > 3 {
		return sensorCommand{}, false, err
	}
	// Number(-0) is a valid mode; the node answers it as 0.
	mode = math.Abs(mode)
	return sensorCommand{
		commandType:  "SET_LSN50_INTERRUPT_MODE",
		payloadHex:   "060000" + sensorHex(mode, 2),
		fPort:        lsn50CommandPort(),
		fields:       []jsvalue.Field{jsvalue.Property("interruptMode", jsvalue.Num(mode))},
		confirmation: "downlink_queued",
		answer:       []jsvalue.Field{jsvalue.Property("interrupt_mode", jsvalue.Num(mode))},
	}, true, nil
}

func parseLSN50Warmup(body jsvalue.Value) (sensorCommand, bool, error) {
	milliseconds, integer, err := sensorInteger(body, "milliseconds")
	if err != nil || !integer || milliseconds < 0 || milliseconds > 65535 {
		return sensorCommand{}, false, err
	}
	milliseconds = math.Abs(milliseconds)
	return sensorCommand{
		commandType:  "SET_LSN50_5V_WARMUP",
		payloadHex:   "07" + sensorHex(milliseconds, 4),
		fPort:        lsn50CommandPort(),
		fields:       []jsvalue.Field{jsvalue.Property("milliseconds", jsvalue.Num(milliseconds))},
		confirmation: "downlink_queued",
		answer:       []jsvalue.Field{jsvalue.Property("milliseconds", jsvalue.Num(milliseconds))},
	}, true, nil
}

// sensorDownlinkResult is what lsn50-mode-downlink-fn makes of one command:
// the local publish (empty topic when it sends none) and the ACK it would
// send for a command with a commandId (result, error and the command's extra
// fields).
type sensorDownlinkResult struct {
	commandType    string
	topic          string
	payload        []byte
	result, reason string
	extra          []jsvalue.Field
}

func sensorDownlinkFailure(commandType, reason string) sensorDownlinkResult {
	return sensorDownlinkResult{commandType: commandType, result: "FAILED", reason: reason}
}

// buildSensorDownlink is lsn50-mode-downlink-fn for msg.payload cmd. Its
// coercions run in the node's order; err is a conversion the node would
// throw.
func buildSensorDownlink(cmd jsvalue.Value) (result sensorDownlinkResult, err error) {
	defer jsvalue.CatchConversion(&err)
	text := func(v jsvalue.Value) string { return v.OrEmpty().MustString() }
	// v1 || v2 || ...: the first truthy operand, else the last.
	or := func(values ...jsvalue.Value) jsvalue.Value {
		for _, v := range values[:len(values)-1] {
			if v.Truthy() {
				return v
			}
		}
		return values[len(values)-1]
	}
	if !cmd.Truthy() {
		cmd = jsvalue.Obj()
	}
	app := sensorsApp()
	devEUI := jsvalue.Upper(jsvalue.Trim(text(or(cmd.Get("deviceEui"), cmd.Get("devEui"), jsvalue.Str("")))))
	commandType := jsvalue.Upper(jsvalue.Trim(text(or(cmd.Get("commandType"), jsvalue.Str("SET_LSN50_MODE")))))
	// cmd.modeCode || ((String(cmd.mode || '').toUpperCase().match(...) || [])[1]) || 0:
	// cmd.mode is read only when modeCode is falsy.
	modeSource := cmd.Get("modeCode")
	if !modeSource.Truthy() {
		modeSource = jsvalue.Num(0)
		if match := sensorDigitsPattern.FindStringSubmatch(jsvalue.Upper(text(cmd.Get("mode")))); match != nil {
			modeSource = jsvalue.Str(match[1])
		}
	}
	modeCode := modeSource.MustNumber()
	modeFallback := jsvalue.Str("")
	if modeCode != 0 && !math.IsNaN(modeCode) {
		modeFallback = jsvalue.Str("MOD" + jsnum.String(modeCode))
	}
	mode := jsvalue.Upper(jsvalue.Trim(or(cmd.Get("mode"), modeFallback).MustString()))
	intervalMinutes := or(cmd.Get("intervalMinutes"), cmd.Get("minutes"), jsvalue.Num(0)).MustNumber()
	roundedSeconds := 0.0
	if !math.IsNaN(intervalMinutes) && !math.IsInf(intervalMinutes, 0) {
		roundedSeconds = jsnum.Round(intervalMinutes * 60)
	}
	intervalSeconds := or(cmd.Get("intervalSeconds"), jsvalue.Num(roundedSeconds)).MustNumber()
	interruptMode := or(cmd.Get("interruptMode"), cmd.Get("mode"), jsvalue.Num(0)).MustNumber()
	milliseconds := or(cmd.Get("milliseconds"), jsvalue.Num(0)).MustNumber()
	// kiwi ? 100 : (env.get('LSN50_COMMAND_FPORT') || 2)
	portDefault := jsvalue.Num(2)
	if commandType == "SET_KIWI_INTERVAL" || commandType == "ENABLE_KIWI_TEMP_HUMIDITY" {
		portDefault = jsvalue.Num(100)
	} else if raw := os.Getenv("LSN50_COMMAND_FPORT"); raw != "" {
		portDefault = jsvalue.Str(raw)
	}
	fPort := or(cmd.Get("fPort"), portDefault).MustNumber()

	if devEUI == "" {
		return sensorDownlinkFailure(commandType, "Missing sensor devEui"), nil
	}
	if app == "" {
		return sensorDownlinkFailure(commandType, "Missing ChirpStack sensors application configuration"), nil
	}
	integer := func(n float64) bool { return !math.IsNaN(n) && !math.IsInf(n, 0) && math.Trunc(n) == n }
	byteOf := func(n float64) byte { return byte(jsvalue.Num(n).MustInt32()) }
	shifted := func(n float64, shift uint) byte { return byte(jsvalue.Num(n).MustInt32() >> shift) }
	interval := []jsvalue.Field{
		jsvalue.Property("intervalMinutes", jsvalue.Num(intervalMinutes)),
		jsvalue.Property("intervalSeconds", jsvalue.Num(intervalSeconds)),
	}
	var raw []byte
	var extra []jsvalue.Field
	switch commandType {
	case "SET_LSN50_MODE":
		if !(modeCode >= 1 && modeCode <= 9) {
			return sensorDownlinkFailure(commandType, "Invalid LSN50 mode"), nil
		}
		raw = []byte{0x0A, byteOf(modeCode)}
		modeValue := jsvalue.Nil()
		if mode != "" {
			modeValue = jsvalue.Str(mode)
		}
		extra = []jsvalue.Field{jsvalue.Property("mode", modeValue), jsvalue.Property("modeCode", jsvalue.Num(modeCode))}
	case "SET_LSN50_INTERVAL":
		if !(integer(intervalMinutes) && intervalMinutes >= 1 && intervalSeconds > 0 && intervalSeconds <= 0xFFFFFF) {
			return sensorDownlinkFailure(commandType, "Invalid LSN50 interval"), nil
		}
		raw = []byte{0x01, shifted(intervalSeconds, 16), shifted(intervalSeconds, 8), byteOf(intervalSeconds)}
		extra = interval
	case "SET_LSN50_INTERRUPT_MODE":
		if !(integer(interruptMode) && interruptMode >= 0 && interruptMode <= 3) {
			return sensorDownlinkFailure(commandType, "Invalid LSN50 interrupt mode"), nil
		}
		raw = []byte{0x06, 0x00, 0x00, byteOf(interruptMode)}
		extra = []jsvalue.Field{jsvalue.Property("interruptMode", jsvalue.Num(interruptMode))}
	case "SET_LSN50_5V_WARMUP":
		if !(integer(milliseconds) && milliseconds >= 0 && milliseconds <= 0xFFFF) {
			return sensorDownlinkFailure(commandType, "Invalid LSN50 5V warm-up milliseconds"), nil
		}
		raw = []byte{0x07, shifted(milliseconds, 8), byteOf(milliseconds)}
		extra = []jsvalue.Field{jsvalue.Property("milliseconds", jsvalue.Num(milliseconds))}
	case "SET_KIWI_INTERVAL", "ENABLE_KIWI_TEMP_HUMIDITY":
		if !(integer(intervalMinutes) && intervalMinutes >= 1 && intervalMinutes <= 1440 && intervalSeconds >= 60 && intervalSeconds <= 86400) {
			if commandType == "SET_KIWI_INTERVAL" {
				return sensorDownlinkFailure(commandType, "Invalid Kiwi interval"), nil
			}
			return sensorDownlinkFailure(commandType, "Invalid Kiwi temperature/humidity interval"), nil
		}
		raw = []byte{0xA0, shifted(intervalSeconds, 24), shifted(intervalSeconds, 16), shifted(intervalSeconds, 8), byteOf(intervalSeconds)}
		extra = interval
		if commandType == "ENABLE_KIWI_TEMP_HUMIDITY" {
			raw = append(raw, 0xA2, 0x00, 0x01, 0xA3, 0x00, 0x01)
			extra = append(extra, jsvalue.Property("enabledSensors",
				jsvalue.Arr(jsvalue.Str("ambient_temperature"), jsvalue.Str("relative_humidity"))))
		}
	default:
		return sensorDownlinkFailure(commandType, "Unsupported sensor command type"), nil
	}
	p := jsvalue.Property
	payload, err := jsvalue.Stringify(jsvalue.Obj(p("devEui", jsvalue.Str(devEUI)), p("confirmed", jsvalue.Bool(false)),
		p("fPort", jsvalue.Num(fPort)), p("data", jsvalue.Str(base64.StdEncoding.EncodeToString(raw)))))
	if err != nil {
		return sensorDownlinkResult{}, err
	}
	return sensorDownlinkResult{
		commandType: commandType,
		topic:       "application/" + app + "/device/" + devEUI + "/command/down",
		payload:     payload,
		result:      "SUCCESS",
		extra:       extra,
	}, nil
}

// sensorDigitsPattern is /^MOD(\d+)$/ (ASCII digits without the u flag).
var sensorDigitsPattern = regexp.MustCompile(`^MOD([0-9]+)$`)

// sendSensorDownlink builds cmd and publishes its frame on the local broker
// at QoS 0, not retained, as the node's mqtt out "MQTT to ChirpStack" does. A
// refused command or a failed publish is logged; nothing is kept for later.
func (b *backend) sendSensorDownlink(cmd jsvalue.Value) sensorDownlinkResult {
	result, err := buildSensorDownlink(cmd)
	if err != nil {
		log.Printf("LSN50 downlink not built: %v", err)
		return sensorDownlinkFailure("", err.Error())
	}
	b.publishSensorDownlink(result)
	return result
}

// publishSensorDownlink is the node's mqtt out for a built result.
func (b *backend) publishSensorDownlink(result sensorDownlinkResult) {
	if result.topic == "" {
		log.Printf("LSN50 downlink not sent: %s", result.reason)
		return
	}
	if b.ingest == nil {
		log.Printf("LSN50 downlink not sent: no local MQTT client")
		return
	}
	if err := b.ingest.Publish(result.topic, result.payload); err != nil {
		log.Printf("LSN50 downlink not sent: %v", err)
	}
}
