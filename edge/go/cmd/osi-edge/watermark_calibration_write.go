package main

import (
	"context"
	"encoding/binary"
	"math"
	"net/http"
	"strings"
	"time"

	"osi-edge/internal/httpbody"
	"osi-edge/internal/jsvalue"
)

const wmWritePath = "/api/devices/:deveui/watermark/calibration"

var watermarkWriteRoutes = []route{
	{method: "PUT", segments: split(wmWritePath), handler: (*backend).writeWatermarkCalibration, catch: wmWriteCatch},
	{method: "DELETE", segments: split(wmWritePath), handler: (*backend).writeWatermarkCalibration, catch: wmWriteCatch},
}

func wmWriteCatch(w http.ResponseWriter, e *jsvalue.JSError) {
	watermarkCalibrationError(w, 500, e.Message, "")
}

func wmInvalidField(w http.ResponseWriter, field string) {
	msg := field + " must be between 25000 and 65000 ohm"
	switch {
	case strings.HasPrefix(field, "series_"):
		msg = field + " must be between 0 and 500 ohm"
	case field == "measured_at":
		msg = "measured_at must be an ISO date"
	case field == "worst_residual_pct":
		msg = "worst_residual_pct must be between 0 and 100"
	}
	respond(w, 400, jsvalue.Property("message", jsvalue.Str(msg)), jsvalue.Property("code", jsvalue.Str("invalid_calibration")), jsvalue.Property("field", jsvalue.Str(field)), jsvalue.Property("current_sync_version", jsvalue.Nil()))
}

func wmPreview(ctx context.Context, tx *farmConn, key string, cal jsvalue.Value) (jsvalue.Value, error) {
	row, found, err := networkWriteRow(ctx, tx, `SELECT recorded_at,payload_hex FROM watermark_readings WHERE deveui=? AND frame_status='accepted' ORDER BY recorded_at DESC,id DESC LIMIT 1`, key)
	if err != nil || !found {
		return jsvalue.Nil(), err
	}
	frame := wmStoredFrame(row.Get("payload_hex").MustString())
	if frame == nil {
		return jsvalue.Nil(), nil
	}
	var channels []jsvalue.Value
	for i := 0; i < 2; i++ {
		raw := frame[9+9*i:]
		channel := jsvalue.Obj(jsvalue.Property("flags", jsvalue.Num(float64(raw[0]))))
		for j, name := range []string{"fwd_early", "fwd", "rev_early", "rev"} {
			channel.Set(jsvalue.Property(name, jsvalue.Num(float64(binary.BigEndian.Uint16(raw[1+2*j:])))))
		}
		for j, x := range wmChannel(frame, i, cal) {
			channel.Set(jsvalue.Property(wmChannelColumns[j], storedOf(x).json()))
		}
		channels = append(channels, channel)
	}
	return jsvalue.Obj(jsvalue.Property("recorded_at", row.Get("recorded_at")), jsvalue.Property("channels", jsvalue.Arr(channels...))), nil
}

func (b *backend) writeWatermarkCalibration(w http.ResponseWriter, r *http.Request, p params, body httpbody.Body) {
	if !b.watermarkWrites {
		http.NotFound(w, r)
		return
	}
	b.writes.RLock()
	defer b.writes.RUnlock()
	if !b.deviceConfigGuard(w, r, p, "/watermark/calibration", b.assertSoilDepthAccess) {
		return
	}
	scoped := scopedAccess()
	var userID float64
	if !scoped {
		payload, ok := b.watermarkCalibrationPayload(w, r.Header.Get("Authorization"))
		if !ok {
			return
		}
		if exp := payload.Get("exp"); exp.Truthy() && float64(time.Now().UnixMilli()) > exp.MustNumber() {
			watermarkCalibrationError(w, 401, "Token expired", "")
			return
		}
		userID = payload.Get("userId").MustNumber()
	}
	key := upperTrim(p["deveui"])
	if !watermarkCalibrationEUI.MatchString(key) {
		watermarkCalibrationError(w, 400, "Invalid device EUI", "invalid_deveui")
		return
	}
	deleting := r.Method == "DELETE"
	var intent, version, preview jsvalue.Value
	dry := false
	if deleting {
		version = httpbody.ParseQuery(r.URL.RawQuery).Get("expected_sync_version")
	} else {
		if body.Value.Kind != jsvalue.Object {
			watermarkCalibrationError(w, 400, "Request body must be a JSON object", "invalid_body")
			return
		}
		var field string
		intent, field = wmCalibrationFields(body.Value)
		if field != "" {
			wmInvalidField(w, field)
			return
		}
		dry = body.Value.Get("dry_run").Bool
		version = body.Value.Get("expected_sync_version")
	}
	var expected float64
	if !dry {
		expected = math.NaN()
		if version.Kind == jsvalue.Number || version.Kind == jsvalue.String && jsvalue.Trim(version.MustString()) != "" {
			expected = version.MustNumber()
		}
		if expected < 0 || math.IsInf(expected, 0) || math.Trunc(expected) != expected {
			watermarkCalibrationError(w, 400, "expected_sync_version must be a non-negative integer", "invalid_expected_sync_version")
			return
		}
	}
	query := "SELECT deveui FROM devices WHERE UPPER(deveui)=? AND type_id='DRAGINO_LSN50' AND deleted_at IS NULL"
	args := []any{key}
	if !scoped {
		if math.IsNaN(userID) || math.IsInf(userID, 0) {
			watermarkCalibrationError(w, 401, "Unauthorized", "unauthorized")
			return
		}
		query += " AND user_id=?"
		args = append(args, userID)
	}
	ctx := r.Context()
	var job wmBackfill
	var refusal string
	err := b.db.withImmediateTx(ctx, func(tx *farmConn) error {
		_, ok, e := networkWriteRow(ctx, tx, query, args...)
		if e != nil {
			return e
		}
		if !ok {
			refusal = "device_not_found"
			return nil
		}
		if dry {
			preview, e = wmPreview(ctx, tx, key, intent)
		} else {
			refusal, e = job.save(ctx, tx, key, expected, intent, deleting)
		}
		return e
	})
	if err != nil {
		watermarkCalibrationDBError(w, err)
		return
	}
	switch refusal {
	case "device_not_found":
		watermarkCalibrationError(w, 404, "Device not found", refusal)
		return
	case "calibration_not_found":
		watermarkCalibrationError(w, 404, "No calibration to delete", refusal)
		return
	case "stale_sync_version":
		respond(w, 409, jsvalue.Property("message", jsvalue.Str("Calibration changed since it was loaded")), jsvalue.Property("code", jsvalue.Str(refusal)), jsvalue.Property("field", jsvalue.Nil()), jsvalue.Property("current_sync_version", jsvalue.Num(float64(job.version))))
		return
	}
	if dry {
		respond(w, 200, jsvalue.Property("deveui", jsvalue.Str(key)), jsvalue.Property("dry_run", jsvalue.Bool(true)), jsvalue.Property("preview", preview))
		return
	}
	result := jsvalue.Obj(jsvalue.Property("deveui", jsvalue.Str(key)), jsvalue.Property("sync_version", jsvalue.Num(float64(job.version))), jsvalue.Property("calibration", jsvalue.Nil()))
	if !deleting {
		public := jsvalue.Obj()
		for _, name := range watermarkCalibrationFields {
			public.Set(jsvalue.Property(name, job.calibration.Get(name)))
		}
		public.Set(jsvalue.Property("updated_at", job.calibration.Get("updated_at")))
		result.Set(jsvalue.Property("calibration", public))
		// A failed later transaction may have processed rows before rollback.
		committed := job.converted
		for job.more {
			if err := b.db.withImmediateTx(ctx, func(tx *farmConn) error { return job.batch(ctx, tx, key) }); err != nil {
				result.Set(jsvalue.Property("backfill_incomplete", jsvalue.Bool(true)))
				break
			}
			committed = job.converted
		}
		result.Set(jsvalue.Property("backfilled", jsvalue.Num(float64(committed))))
	}
	respond(w, 200, result.Fields...)
}
