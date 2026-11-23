package main

import (
	"context"
	"database/sql"
	"errors"
	"log"
	"math"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"osi-edge/internal/auth"
	"osi-edge/internal/httpbody"
	"osi-edge/internal/jsdate"
	"osi-edge/internal/jsvalue"
)

const (
	valveOpen       = "OPEN_FOR_DURATION"
	valveClose      = "CLOSE"
	valveTimedClose = "CLOSE_FOR_DURATION"
	valveType       = "STREGA_VALVE"
)

var valveWriter sync.Mutex

func init() {
	register("POST", "/api/valve/:deveui", (*backend).commandValve)
}

type valveDevice struct {
	eui, kind      string
	user, zone     sql.NullInt64
	state, updated sql.NullString
}

func (b *backend) findValve(ctx context.Context, eui string, cancel bool) (valveDevice, error) {
	var valve valveDevice
	where := "deveui = ?"
	if cancel {
		where = "UPPER(deveui) = ? AND deleted_at IS NULL"
	}
	err := b.db.QueryRowContext(ctx, `SELECT deveui, type_id, user_id, irrigation_zone_id,
		current_state, updated_at FROM devices WHERE `+where, eui).
		Scan(&valve.eui, &valve.kind, &valve.user, &valve.zone, &valve.state, &valve.updated)
	return valve, err
}

func (b *backend) valveUser(w http.ResponseWriter, r *http.Request, cancel bool) (auth.Session, bool) {
	session, failure := auth.VerifyBearer(r.Header.Get("Authorization"), time.Now().UnixMilli(), b.authSecret)
	if failure != nil {
		if failure.Coercion && !cancel {
			deviceAPICoercionFailure(w)
			return session, false
		}
		label := "Unauthorized"
		if failure.Status == 500 {
			label = "device-api failed"
		}
		fields := []jsvalue.Field{
			jsvalue.Property("error", jsvalue.Str(label)),
			jsvalue.Property("message", jsvalue.Str(failure.Message)),
		}
		if cancel {
			sendJSON(w, failure.Status, jsvalue.Obj(jsvalue.Property("message", jsvalue.Str(failure.Message))))
		} else {
			respond(w, failure.Status, fields...)
		}
		return session, false
	}
	return session, true
}

func (b *backend) commandValve(w http.ResponseWriter, r *http.Request, p params, request httpbody.Body) {
	session, ok := b.valveUser(w, r, false)
	if !ok {
		return
	}
	eui := strings.ToUpper(jsvalue.Trim(p["deveui"]))
	if eui == "" {
		message(w, 400, "Missing valve deveui")
		return
	}
	ctx := r.Context()
	scoped := scopedAccess()
	if scoped {
		if status, detail := b.valveScope(ctx, session, eui, true); status != 0 {
			message(w, status, detail)
			return
		}
	}

	body := request.Value
	action, minutes, refusal := valveAction(body, r.URL.Query())
	if refusal == jsvalue.PrimitiveConversionError {
		deviceAPICoercionFailure(w)
		return
	}
	if refusal != "" {
		message(w, 400, refusal)
		return
	}
	b.writes.RLock()
	defer b.writes.RUnlock()
	valveWriter.Lock()
	defer valveWriter.Unlock()
	var actor sql.NullString
	err := b.db.QueryRowContext(ctx, "SELECT user_uuid FROM users WHERE id=? AND username=?",
		session.UserID, session.Username.ToString()).Scan(&actor)
	if errors.Is(err, sql.ErrNoRows) {
		message(w, 401, "User not found")
		return
	}
	if err != nil {
		valveServerError(w, err)
		return
	}
	valve, err := b.findValve(ctx, eui, false)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		message(w, 404, "Valve not found in devices table")
	case err != nil:
		valveServerError(w, err)
	case valve.kind != valveType:
		message(w, 409, "Device "+eui+" is not a STREGA_VALVE")
	case valve.user.Valid && float64(valve.user.Int64) != session.UserID:
		message(w, 403, "Valve is claimed by another user")
	default:
		if !scoped {
			actor = sql.NullString{}
		}
		b.sendValveCommand(w, r, valve, action, minutes, actor.String)
	}
}

func valveAction(body jsvalue.Value, query url.Values) (action string, minutes int, refusal string) {
	param := func(keys ...string) jsvalue.Value {
		for _, key := range keys {
			value := body.Get(key)
			if value.Kind != jsvalue.Null && value.Kind != jsvalue.Undefined {
				return value
			}
		}
		for _, key := range keys {
			values := query[key]
			if len(values) == 1 {
				return jsvalue.Str(values[0])
			}
			if len(values) > 1 {
				list := make([]jsvalue.Value, len(values))
				for i, value := range values {
					list[i] = jsvalue.Str(value)
				}
				return jsvalue.Arr(list...)
			}
		}
		return jsvalue.Value{}
	}
	present := func(v jsvalue.Value) bool {
		return v.Kind != jsvalue.Undefined && jsvalue.Trim(v.ToString()) != ""
	}
	rawAction := param("action")
	if rawAction.StringThrows() {
		return "", 0, jsvalue.PrimitiveConversionError
	}
	if present(rawAction) {
		action = strings.ToUpper(jsvalue.Trim(rawAction.ToString()))
	}
	rawMinutes := param("duration_minutes", "durationMinutes", "duration")
	rawSeconds := param("duration_seconds", "durationSeconds")
	switch action {
	case "":
		return "", 0, "Missing action (CLOSE or OPEN_FOR_DURATION)"
	case "OPEN", "OPENVALVE", "OPEN_VALVE":
		if rawSeconds.StringThrows() || !present(rawSeconds) && rawMinutes.StringThrows() {
			return "", 0, jsvalue.PrimitiveConversionError
		}
		if !present(rawSeconds) && !present(rawMinutes) {
			return "", 0, "Indefinite OPEN is not permitted; provide duration_seconds or use OPEN_FOR_DURATION"
		}
		action = valveOpen
	case valveOpen, "OPENFOR", "OPEN_FOR":
		action = valveOpen
	case valveClose, "CLOSEVALVE", "CLOSE_VALVE":
		return valveClose, 0, ""
	case valveTimedClose, "CLOSEFOR", "CLOSE_FOR":
		action = valveTimedClose
	default:
		return "", 0, "Invalid action: " + action
	}
	if rawSeconds.StringThrows() || !present(rawSeconds) && rawMinutes.StringThrows() {
		return "", 0, jsvalue.PrimitiveConversionError
	}
	var duration float64
	if present(rawSeconds) {
		seconds := rawSeconds.ToNumber()
		if seconds <= 0 || math.Mod(seconds, 60) != 0 {
			return "", 0, "duration_seconds must be a positive whole-minute duration"
		}
		duration = seconds / 60
	} else {
		duration = rawMinutes.ToNumber()
		if duration <= 0 || math.IsInf(duration, 0) || math.Trunc(duration) != duration {
			return "", 0, "duration_minutes must be a positive integer"
		}
	}
	if duration > 255 {
		return "", 0, "duration_minutes must be between 1 and 255"
	}
	return action, int(duration), ""
}

func (b *backend) sendValveCommand(w http.ResponseWriter, r *http.Request, valve valveDevice, action string, minutes int, actor string) {
	requestedAt := time.Now()
	// Once a radio attempt is in flight, retain its outcome even if the HTTP client goes away.
	ctx := context.WithoutCancel(r.Context())
	commandID := uuid.NewString()
	phase, queueID, err := b.dispatchValve(ctx, valve, commandID, action, minutes, valveDispatchOptions{actor: actor})
	if err != nil {
		log.Printf("STREGA command %s: %v", commandID, err)
	}
	if phase != "ACCEPTED" {
		status, detail := 503, "STREGA transport did not accept the command"
		switch phase {
		case "valve_busy":
			status, detail = 409, "A conditional irrigation run on this valve is not resolved yet"
		case "enqueue_rejected":
			status = 422
		}
		respond(w, status, jsvalue.Property("error", jsvalue.Str(phase)), jsvalue.Property("message", jsvalue.Str(detail)))
		return
	}
	result := []jsvalue.Field{
		jsvalue.Property("status", jsvalue.Str("queued")),
		jsvalue.Property("deveui", jsvalue.Str(valve.eui)),
		jsvalue.Property("action", jsvalue.Str(action)),
		jsvalue.Property("duration_minutes", valveMinutes(minutes)),
		jsvalue.Property("timestamp", jsvalue.Str(valveISO(requestedAt))),
		jsvalue.Property("command_id", jsvalue.Str(commandID)),
		jsvalue.Property("zone_id", valveInt(valve.zone)),
		jsvalue.Property("transportPhase", jsvalue.Str(phase)),
		jsvalue.Property("queue_id", jsvalue.Str(queueID)),
	}
	if action == valveOpen && strings.EqualFold(valve.state.String, "OPEN") {
		result = append(result,
			jsvalue.Property("warning", jsvalue.Str("valve_last_reported_open")),
			jsvalue.Property("valve_last_report", jsvalue.Obj(
				jsvalue.Property("state", jsvalue.Str("OPEN")),
				jsvalue.Property("since", valveText(valve.updated)),
			)),
		)
	}
	respond(w, 202, result...)
}

func valveServerError(w http.ResponseWriter, err error) {
	log.Printf("valve API: %v", err)
	message(w, 500, "Valve request failed")
}

func valveISO(t time.Time) string { return jsdate.ISOString(t) }

func valveMinutes(minutes int) jsvalue.Value {
	if minutes == 0 {
		return jsvalue.Nil()
	}
	return jsvalue.Num(float64(minutes))
}

func valveInt(n sql.NullInt64) jsvalue.Value {
	if !n.Valid {
		return jsvalue.Nil()
	}
	return jsvalue.Num(float64(n.Int64))
}

func valveFloat(n sql.NullFloat64) jsvalue.Value {
	if !n.Valid {
		return jsvalue.Nil()
	}
	return jsvalue.Num(n.Float64)
}

func valveText(s sql.NullString) jsvalue.Value {
	if s.String == "" {
		return jsvalue.Nil()
	}
	return nullableText(s)
}

func valveJSON(value jsvalue.Value) string {
	data, err := jsvalue.Stringify(value)
	if err != nil {
		panic(err)
	}
	return string(data)
}

func valveStoredJSON(s string) (jsvalue.Value, error) {
	if s == "" {
		return jsvalue.Obj(), nil
	}
	value, err := jsvalue.Parse([]byte(s))
	if err == nil && value.Kind != jsvalue.Object {
		err = errors.New("expected a valve JSON object")
	}
	return value, err
}
