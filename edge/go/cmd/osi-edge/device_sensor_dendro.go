package main

import (
	"database/sql"
	"errors"
	"math"
	"net/http"
	"slices"
	"strings"

	"osi-edge/internal/httpbody"
	"osi-edge/internal/jsvalue"
)

// PUT /api/devices/:deveui/dendro-config and POST
// /api/devices/:deveui/dendro-baseline/reset: put-dendro-config-auth-fn and
// post-dendro-baseline-reset-auth-fn behind scoped-device-config-guard. Both
// keep the owner filter with scoped access on, so a zone grant is not enough,
// and neither bumps sync_version.

func init() {
	register("PUT", "/api/devices/:deveui/dendro-config", (*backend).putDeviceSensorDendroConfig)
	register("POST", "/api/devices/:deveui/dendro-baseline/reset", (*backend).postDeviceSensorBaselineReset)
}

// deviceSensorClearBaseline is what a changed calibration and a reset write.
var deviceSensorClearBaseline = []string{
	"dendro_baseline_position_mm = NULL",
	"dendro_baseline_mode_used = NULL",
	"dendro_baseline_calibration_signature = NULL",
	"dendro_baseline_pending = 1",
}

// deviceSensorThrown is device-api-catch's answer to an error one of these
// nodes throws outside its try. The function node's error carries no status
// into the catch node, so a refused value answers 500, not the 400 the node
// sets on it.
func deviceSensorThrown(w http.ResponseWriter, err error) {
	var exception *jsvalue.JSError
	if errors.As(err, &exception) {
		deviceAPICoercionFailure(w)
		return
	}
	respond(w, 500, jsvalue.Property("error", jsvalue.Str("device-api failed")),
		jsvalue.Property("message", jsvalue.Str("Error: "+err.Error())))
}

// deviceSensorNumber is parseNullableNumber: undefined, null or a finite
// number, above zero when positive is set.
func deviceSensorNumber(label string, value jsvalue.Value, positive bool) (jsvalue.Value, error) {
	switch {
	case value.Kind == jsvalue.Undefined:
		return value, nil
	case value.Kind == jsvalue.Null, value.Kind == jsvalue.String && len(value.Text) == 0:
		return jsvalue.Nil(), nil
	}
	n, err := value.CoerceNumber()
	if err != nil {
		return value, err
	}
	if math.IsNaN(n) || math.IsInf(n, 0) {
		return value, errors.New(label + " must be a finite number or null")
	}
	if positive && !(n > 0) {
		return value, errors.New(label + " must be greater than 0")
	}
	return jsvalue.Num(n), nil
}

// deviceSensorFlagValue is parseNullableFlag: undefined, null, 1 or 0.
func deviceSensorFlagValue(label string, value jsvalue.Value) (jsvalue.Value, error) {
	var text string
	if value.Kind == jsvalue.String {
		text = value.MustString()
	}
	switch {
	case value.Kind == jsvalue.Undefined:
		return value, nil
	case value.Kind == jsvalue.Null, value.Kind == jsvalue.String && text == "":
		return jsvalue.Nil(), nil
	case value.Kind == jsvalue.Boolean && value.Bool, value.Kind == jsvalue.Number && value.Num == 1, text == "1":
		return jsvalue.Num(1), nil
	case value.Kind == jsvalue.Boolean, value.Kind == jsvalue.Number && value.Num == 0, text == "0":
		return jsvalue.Num(0), nil
	}
	return value, errors.New(label + " must be true, false, 1, 0, or null")
}

// deviceSensorCalibration is the parsed request. An Undefined member is not
// written.
type deviceSensorCalibration struct {
	forceLegacy, stroke, retracted, extended jsvalue.Value
}

// deviceSensorColumns names the values of deviceSensorCalibration.values and
// deviceSensorRow.values, in that order.
var deviceSensorColumns = []string{
	"dendro_force_legacy", "dendro_stroke_mm", "dendro_ratio_at_retracted", "dendro_ratio_at_extended",
}

func (c deviceSensorCalibration) values() []jsvalue.Value {
	return []jsvalue.Value{c.forceLegacy, c.stroke, c.retracted, c.extended}
}

// parseDeviceSensorCalibration reads the body in the node's order. A refusal
// text is one the node answers itself with 400; err is one it throws.
func parseDeviceSensorCalibration(body jsvalue.Value) (parsed deviceSensorCalibration, refusal string, err error) {
	// readBody: the snake_case key wins whenever it is present.
	read := func(snake, camel string) jsvalue.Value {
		if value := body.Get(snake); value.Kind != jsvalue.Undefined {
			return value
		}
		return body.Get(camel)
	}
	flag := func(snake, camel string) (value jsvalue.Value) {
		if err == nil {
			value, err = deviceSensorFlagValue(snake, read(snake, camel))
		}
		return value
	}
	number := func(snake, camel string, positive bool) (value jsvalue.Value) {
		if err == nil {
			value, err = deviceSensorNumber(snake, read(snake, camel), positive)
		}
		return value
	}
	parsed.forceLegacy = flag("dendro_force_legacy", "dendroForceLegacy")
	parsed.stroke = number("dendro_stroke_mm", "dendroStrokeMm", true)
	retracted := number("dendro_ratio_at_retracted", "dendroRatioAtRetracted", false)
	extended := number("dendro_ratio_at_extended", "dendroRatioAtExtended", false)
	zero := number("dendro_ratio_zero", "dendroRatioZero", false)
	span := number("dendro_ratio_span", "dendroRatioSpan", false)
	invert := flag("dendro_invert_direction", "dendroInvertDirection")
	if err != nil {
		return parsed, "", err
	}

	// The legacy pair fills in whichever new ratio is absent. Sending only one
	// of the pair therefore stores NULL for the other endpoint.
	low, high := zero, span
	if invert.Kind == jsvalue.Number && invert.Num == 1 {
		low, high = span, zero
	}
	legacy := zero.Kind != jsvalue.Undefined || span.Kind != jsvalue.Undefined
	resolve := func(value, fallback jsvalue.Value) jsvalue.Value {
		if value.Kind != jsvalue.Undefined || !legacy {
			return value
		}
		if fallback.Kind == jsvalue.Undefined {
			return jsvalue.Nil()
		}
		return fallback
	}
	parsed.retracted, parsed.extended = resolve(retracted, low), resolve(extended, high)

	supplied := false
	for _, value := range []jsvalue.Value{parsed.forceLegacy, parsed.stroke, retracted, extended, zero, span, invert} {
		supplied = supplied || value.Kind != jsvalue.Undefined
	}
	switch {
	case !supplied:
		return parsed, "No dendrometer config fields supplied", nil
	case parsed.retracted.Kind == jsvalue.Number && parsed.extended.Kind == jsvalue.Number &&
		parsed.retracted.Num == parsed.extended.Num:
		return parsed, "Retracted and extended ratios must differ", nil
	}
	return parsed, "", nil
}

// deviceSensorBind is the value the node spells into its SQL text.
func deviceSensorBind(value jsvalue.Value) any {
	if value.Kind != jsvalue.Number {
		return nil
	}
	return sqliteNumberLiteral(value.Num)
}

// deviceSensorOwned is the two nodes' `deveui = '...' AND user_id = N AND
// deleted_at IS NULL`, with the owner spelled into the SQL text.
func deviceSensorOwned(deveui string, userID float64) (string, []any) {
	owner, args := sqliteNumberText(userID)
	return "deveui = ? AND user_id = " + owner + " AND deleted_at IS NULL", append([]any{deveui}, args...)
}

// deviceSensorFailure is the answer of the two nodes' own catch.
func deviceSensorFailure(w http.ResponseWriter, err error) {
	if errors.Is(err, sql.ErrNoRows) {
		message(w, 404, "Device not found")
		return
	}
	message(w, 500, zoneDBMessage(err))
}

// deviceSensorRow is the calibration columns as stored.
type deviceSensorRow struct {
	id, deveui, forceLegacy, stroke, retracted, extended, zero, span, invert storedValue
}

const deviceSensorRowSelect = "SELECT id, deveui, dendro_force_legacy, dendro_stroke_mm, dendro_ratio_at_retracted, " +
	"dendro_ratio_at_extended, dendro_ratio_zero, dendro_ratio_span, dendro_invert_direction FROM devices WHERE "

func (row *deviceSensorRow) scan(from *farmRow) error {
	return from.Scan(&row.id, &row.deveui, &row.forceLegacy, &row.stroke, &row.retracted,
		&row.extended, &row.zero, &row.span, &row.invert)
}

// values are the four stored values a request can compare and replace.
func (row deviceSensorRow) values() []storedValue {
	return []storedValue{row.forceLegacy, row.stroke, row.retracted, row.extended}
}

// json is put-dendro-config-format: each ratio falls back to its other name.
func (row deviceSensorRow) json() []jsvalue.Field {
	either := func(a, b storedValue) jsvalue.Value {
		if a.notNull() {
			return a.json()
		}
		return b.json()
	}
	p := jsvalue.Property
	return []jsvalue.Field{
		p("deveui", row.deveui.orNull()),
		p("dendro_force_legacy", row.forceLegacy.json()),
		p("dendro_stroke_mm", row.stroke.json()),
		p("dendro_ratio_at_retracted", either(row.retracted, row.zero)),
		p("dendro_ratio_at_extended", either(row.extended, row.span)),
		p("dendro_ratio_zero", either(row.zero, row.retracted)),
		p("dendro_ratio_span", either(row.span, row.extended)),
		p("dendro_invert_direction", row.invert.json()),
	}
}

func (b *backend) putDeviceSensorDendroConfig(w http.ResponseWriter, r *http.Request, p params, body httpbody.Body) {
	if !b.deviceSensorGuard(w, r, p, "/dendro-config") {
		return
	}
	session, ok := b.deviceSensorSession(w, r)
	if !ok {
		return
	}
	deveui := upperTrim(p["deveui"])
	if deveui == "" {
		message(w, 400, "Missing deveui")
		return
	}
	calibration, refusal, err := parseDeviceSensorCalibration(body.Value)
	if err != nil {
		deviceSensorThrown(w, err)
		return
	}
	if refusal != "" {
		message(w, 400, refusal)
		return
	}
	where, args := deviceSensorOwned(deveui, session.UserID)
	ctx := r.Context()
	var row deviceSensorRow
	// One transaction, so the returned row is the one this request wrote.
	err = b.db.withImmediateTx(ctx, func(conn *farmConn) error {
		if err := row.scan(conn.QueryRowContext(ctx, deviceSensorRowSelect+where+" LIMIT 1", args...)); err != nil {
			return err
		}
		var set []string
		var values []any
		changed := false
		stored := row.values()
		for i, next := range calibration.values() {
			if next.Kind == jsvalue.Undefined {
				continue
			}
			if current := stored[i]; !current.notNull() || next.Kind == jsvalue.Null {
				changed = changed || current.notNull() || next.Kind != jsvalue.Null
			} else {
				changed = changed || current.number() != next.Num
			}
			set, values = append(set, deviceSensorColumns[i]+" = ?"), append(values, deviceSensorBind(next))
		}
		// Only dendro_invert_direction was sent: nothing is written.
		if len(set) == 0 {
			return nil
		}
		retracted, extended := calibration.retracted, calibration.extended
		if retracted.Kind != jsvalue.Undefined {
			set, values = append(set, "dendro_ratio_zero = ?"), append(values, deviceSensorBind(retracted))
		}
		if extended.Kind != jsvalue.Undefined {
			set, values = append(set, "dendro_ratio_span = ?"), append(values, deviceSensorBind(extended))
		}
		if retracted.Kind != jsvalue.Undefined || extended.Kind != jsvalue.Undefined {
			set = append(set, "dendro_invert_direction = 0")
		}
		set, values = append(set, "updated_at = ?"), append(values, timestamp())
		if changed {
			set = append(set, deviceSensorClearBaseline...)
		}
		id := row.id.arg()
		if _, err := conn.ExecContext(ctx, "UPDATE devices SET "+strings.Join(set, ", ")+" WHERE id = ?",
			append(values, id)...); err != nil {
			return err
		}
		return row.scan(conn.QueryRowContext(ctx, deviceSensorRowSelect+"id = ? LIMIT 1", id))
	})
	if err != nil {
		deviceSensorFailure(w, err)
		return
	}
	respond(w, 200, row.json()...)
}

func (b *backend) postDeviceSensorBaselineReset(w http.ResponseWriter, r *http.Request, p params, _ httpbody.Body) {
	if !b.deviceSensorGuard(w, r, p, "/dendro-baseline/reset") {
		return
	}
	session, ok := b.deviceSensorSession(w, r)
	if !ok {
		return
	}
	deveui := upperTrim(p["deveui"])
	if deveui == "" {
		message(w, 400, "Missing deveui")
		return
	}
	where, args := deviceSensorOwned(deveui, session.UserID)
	ctx := r.Context()
	var id, stored storedValue
	err := b.db.withImmediateTx(ctx, func(conn *farmConn) error {
		if err := conn.QueryRowContext(ctx, "SELECT id, deveui FROM devices WHERE "+where+" LIMIT 1",
			args...).Scan(&id, &stored); err != nil {
			return err
		}
		set := slices.Concat(deviceSensorClearBaseline, []string{"updated_at = ?"})
		_, err := conn.ExecContext(ctx, "UPDATE devices SET "+strings.Join(set, ", ")+" WHERE id = ?",
			timestamp(), id.arg())
		return err
	})
	if err != nil {
		deviceSensorFailure(w, err)
		return
	}
	respond(w, 200,
		jsvalue.Property("deveui", jsvalue.Str(stored.orString(deveui))),
		jsvalue.Property("dendro_baseline_position_mm", jsvalue.Nil()),
		jsvalue.Property("dendro_baseline_mode_used", jsvalue.Nil()),
		jsvalue.Property("dendro_baseline_calibration_signature", jsvalue.Nil()),
		jsvalue.Property("reset", jsvalue.Bool(true)))
}
