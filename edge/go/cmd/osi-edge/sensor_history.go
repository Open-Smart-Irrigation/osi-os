package main

// Read-only port of sensor-history-fn and osi-history-helper.legacySensorHistory
// at 86d3e16c. Up to 24 hours, for the interval fields, and for a field or
// device without a history card, the response lists the uplinks themselves
// (rawLegacySensorHistory). Longer ranges answer the latest value per bucket
// (sensor_history_long.go).

import (
	"context"
	"errors"
	"math"
	"net/http"
	"slices"
	"strings"
	"time"

	"osi-edge/internal/httpbody"
	"osi-edge/internal/jsdate"
	"osi-edge/internal/jsvalue"
)

func init() {
	registerWithCatch("GET", "/api/devices/:deveui/sensor-history", (*backend).readSensorHistory,
		func(w http.ResponseWriter, err *jsvalue.JSError) { message(w, 500, err.Message) })
}

// sensorHistoryMaxRows counts the rows read, before deduplication and before
// missing values are dropped.
const sensorHistoryMaxRows = 30000

var (
	errSensorHistoryLimit = errors.New("History raw row limit exceeded; select a shorter interval or fewer sources")
	errSensorHistoryField = errors.New("Invalid field")
)

// sensorHistoryFields is the reference's LEGACY_SENSOR_HISTORY_FIELDS, each a
// device_data column. No other request text reaches the SQL.
var sensorHistoryFields = strings.Fields(`
	swt_1 swt_2 swt_3 swt_wm1 swt_wm2
	vwc_1 vwc_2 vwc_3 vwc_4 vwc_5 vwc_6 vwc_7 vwc_8 vwc_9 vwc_10
	soil_vic_1 soil_vic_2 soil_vic_3 soil_vic_4 soil_vic_5
	soil_vic_6 soil_vic_7 soil_vic_8 soil_vic_9 soil_vic_10
	soil_temp_1 soil_temp_2 soil_temp_3 soil_temp_4 soil_temp_5 soil_temp_6 soil_temp_7 soil_temp_8
	soil_ec_1 soil_ec_2 soil_ec_3 soil_ec_4 soil_ec_5 soil_ec_6 soil_ec_7 soil_ec_8
	ambient_temperature relative_humidity ext_temperature_c light_lux
	rain_mm_per_hour rain_mm_per_10min rain_mm_today rain_mm_delta
	wind_speed_mps wind_gust_mps wind_direction_deg barometric_pressure_hpa uv_index
	bat_v bat_pct adc_ch0v adc_ch1v
	dendro_position_mm dendro_position_raw_mm dendro_delta_mm dendro_stem_change_um
	dendro_ratio dendro_valid dendro_mode_used dendro_saturated dendro_saturation_side
	lsn50_mode_code lsn50_mode_label lsn50_mode_observed_at
	rain_count_cumulative rain_tips_delta rain_gauge_cumulative_mm rain_delta_status
	flow_liters_per_min flow_liters_per_10min flow_liters_today flow_liters_delta
	flow_count_cumulative flow_pulses_delta flow_delta_status counter_interval_seconds
	valve_1_state valve_2_state valve_1_pulse valve_2_pulse pipe_pressure_kpa`)

func (b *backend) readSensorHistory(w http.ResponseWriter, r *http.Request, path params, _ httpbody.Body) {
	session, deveui, ok := rainRouteDevice(w, r, path)
	if !ok {
		return
	}
	query := httpbody.ParseQuery(r.URL.RawQuery)
	// String(req.query.field || '').trim(), checked before the account.
	field, err := query.Get("field").OrEmpty().CoerceTrimmedString()
	if err != nil {
		message(w, 500, err.Error())
		return
	}
	if !field.Truthy() {
		message(w, 400, "Missing field")
		return
	}
	ctx := r.Context()
	owner, ok := b.rainRouteOwner(w, ctx, session)
	if !ok {
		return
	}

	hours, err := query.Get("hours").CoerceNumber()
	if err != nil {
		message(w, 500, err.Error())
		return
	}
	hours = sensorHistoryHours(hours)
	start, end, ok := sensorHistoryWindow(hours, time.Now())
	if !ok {
		message(w, 500, "Invalid time value")
		return
	}
	// As the reference, a malformed device is empty before the field is judged.
	eui := rainHistoryEUI(deveui)
	if eui == "" {
		respondValue(w, 200, jsvalue.Arr())
		return
	}
	points, err := b.sensorHistory(ctx, eui, field.MustString(), hours, start, end, owner)
	switch {
	case errors.Is(err, errSensorHistoryField):
		message(w, 400, err.Error())
	case errors.Is(err, errSensorHistoryLimit):
		message(w, 413, err.Error())
	case err != nil:
		message(w, 500, zoneDBMessage(err))
	default:
		respondValue(w, 200, points)
	}
}

// sensorHistory is legacySensorHistory for one normalized DevEUI over
// [start, end). hours comes from sensorHistoryHours and picks the resolution.
func (b *backend) sensorHistory(ctx context.Context, eui, field string, hours float64, start, end time.Time, owner []any) (jsvalue.Value, error) {
	column, ok := sensorHistoryColumn(field)
	if !ok {
		return jsvalue.Value{}, errSensorHistoryField
	}
	// Rollups keep no bucket sum, and their latest value is one uplink's
	// interval, so interval fields stay on raw rows at every range.
	switch field {
	case "rain_mm_delta", "rain_tips_delta", "flow_liters_delta", "flow_pulses_delta":
	default:
		if hours > 24 {
			key, found, err := b.sensorHistoryKey(ctx, eui, field, owner)
			if err != nil {
				return jsvalue.Value{}, err
			}
			if found {
				return b.longSensorHistory(ctx, eui, key, hours, start, end)
			}
		}
	}
	return b.rawSensorHistory(ctx, eui, column, start, end, owner)
}

// sensorHistoryColumn is the fixed device_data expression of a permitted field.
func sensorHistoryColumn(field string) (column string, ok bool) {
	switch field {
	case "swt_1", "swt_wm1":
		return "COALESCE(dd.swt_1, dd.swt_wm1)", true
	case "swt_2", "swt_wm2":
		return "COALESCE(dd.swt_2, dd.swt_wm2)", true
	}
	if !slices.Contains(sensorHistoryFields, field) {
		return "", false
	}
	return "dd." + field, true
}

// sensorHistoryHours is 24 when hours is not a positive finite number.
func sensorHistoryHours(hours float64) float64 {
	if !(hours > 0) || math.IsInf(hours, 0) {
		return 24
	}
	return hours
}

// sensorHistoryWindow is legacySensorHistory's last sensorHistoryHours(hours)
// before now. ok is false where the reference's start is an invalid Date.
func sensorHistoryWindow(hours float64, now time.Time) (start, end time.Time, ok bool) {
	hours = sensorHistoryHours(hours)
	end = time.UnixMilli(now.UnixMilli()).UTC()
	// The conversion keeps arm64 from fusing the multiply into the subtraction.
	start, ok = jsdate.FromMilliseconds(float64(end.UnixMilli()) - float64(hours*60*60*1000))
	return start, end, ok
}

// rawSensorHistory lists one device's column in [start, end), one point per
// instant in time order. column must come from sensorHistoryColumn. The highest
// row id wins an instant, and only then is a missing value dropped, so a newer
// null hides an older value. Soft-deleted devices keep their rows, as in the
// reference.
func (b *backend) rawSensorHistory(ctx context.Context, eui, column string, start, end time.Time, owner []any) (jsvalue.Value, error) {
	within, bounds := rainRangeSQL("dd.recorded_at", start, end, false)
	args := append([]any{eui}, owner...)
	args = append(args, bounds...)
	rows, err := queryValues(ctx, b.db, `SELECT dd.id, dd.recorded_at, `+column+` AS value
		FROM device_data dd
		JOIN devices dv ON dv.deveui = dd.deveui
		WHERE dd.deveui = ?`+rainOwnerSQL("dv", owner)+`
		AND `+within+`
		ORDER BY dd.recorded_at ASC, dd.id ASC
		LIMIT ?`, append(args, sensorHistoryMaxRows+1)...)
	if err != nil {
		return jsvalue.Value{}, err
	}
	if len(rows) > sensorHistoryMaxRows {
		return jsvalue.Value{}, errSensorHistoryLimit
	}

	instants, latest := latestPerInstant(rows, start, end)
	points := make([]jsvalue.Value, 0, len(instants))
	for _, instant := range instants {
		// toFiniteNumber: null and '' are missing, not zero.
		value := latest[instant].Get("value")
		if value.Kind == jsvalue.Null || (value.Kind == jsvalue.String && len(value.Text) == 0) {
			continue
		}
		number := value.MustNumber()
		if math.IsNaN(number) || math.IsInf(number, 0) {
			continue
		}
		points = append(points, jsvalue.Obj(
			jsvalue.Property("t", jsvalue.Str(instant)),
			jsvalue.Property("value", jsvalue.Num(number)),
		))
	}
	return jsvalue.Arr(points...), nil
}

// latestPerInstant keeps the rows whose recorded_at lies in [start, end), one
// per instant: the highest id. instants are the kept instants in time order.
func latestPerInstant(rows []jsvalue.Value, start, end time.Time) (instants []string, latest map[string]jsvalue.Value) {
	latest = make(map[string]jsvalue.Value, len(rows))
	for _, row := range rows {
		at, ok := parseRecordedAtMs(row.Get("recorded_at"))
		if !ok || at.Before(start) || !at.Before(end) {
			continue
		}
		instant := jsdate.ISOString(at)
		previous, seen := latest[instant]
		if !seen {
			instants = append(instants, instant)
		}
		if !seen || row.Get("id").MustNumber() >= previous.Get("id").MustNumber() {
			latest[instant] = row
		}
	}
	slices.Sort(instants)
	return instants, latest
}
