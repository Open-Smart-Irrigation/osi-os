package main

// Read-only port of dendro-history-fn and osi-history-helper's legacy dendro
// history at 86d3e16c. Up to 24 hours the response lists the uplinks that carry
// a position, ADC voltage or ratio, with their validity and saturation
// (rawLegacyDendroHistory). Longer ranges merge seven sensor histories by
// instant, which carry no such metadata (aggregateLegacyDendroHistory).

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"time"

	"osi-edge/internal/httpbody"
	"osi-edge/internal/jsvalue"
)

func init() {
	registerWithCatch("GET", "/api/devices/:deveui/dendro-history", (*backend).readDendroHistory,
		func(w http.ResponseWriter, err *jsvalue.JSError) { message(w, 500, err.Message) })
}

// dendroHistoryFields is the reference's DENDRO_HISTORY_FIELDS, read in this
// order, so the first field to fail answers the request.
var dendroHistoryFields = []string{
	"dendro_position_raw_mm", "dendro_position_mm", "dendro_delta_mm", "dendro_stem_change_um",
	"adc_ch0v", "adc_ch1v", "dendro_ratio",
}

func (b *backend) readDendroHistory(w http.ResponseWriter, r *http.Request, path params, _ httpbody.Body) {
	session, deveui, ok := rainRouteDevice(w, r, path)
	if !ok {
		return
	}
	ctx := r.Context()
	owner, ok := b.rainRouteOwner(w, ctx, session)
	if !ok {
		return
	}

	hours, err := httpbody.ParseQuery(r.URL.RawQuery).Get("hours").CoerceNumber()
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
	eui := rainHistoryEUI(deveui)
	if eui == "" {
		respondValue(w, 200, jsvalue.Arr())
		return
	}
	points, err := b.dendroHistory(ctx, eui, hours, start, end, owner)
	switch {
	case errors.Is(err, errSensorHistoryLimit):
		message(w, 413, err.Error())
	case err != nil:
		message(w, 500, zoneDBMessage(err))
	default:
		respondValue(w, 200, points)
	}
}

// dendroHistory answers one normalized DevEUI over [start, end). hours comes
// from sensorHistoryHours and picks the resolution.
func (b *backend) dendroHistory(ctx context.Context, eui string, hours float64, start, end time.Time, owner []any) (jsvalue.Value, error) {
	if hours > 24 {
		return b.longDendroHistory(ctx, eui, hours, start, end, owner)
	}
	return b.rawDendroHistory(ctx, eui, start, end, owner)
}

// rawDendroHistory lists one point per instant. Only rows with a position, ADC
// voltage or ratio count toward the row limit and compete for an instant, so a
// newer row without any of them hides nothing.
func (b *backend) rawDendroHistory(ctx context.Context, eui string, start, end time.Time, owner []any) (jsvalue.Value, error) {
	within, bounds := rainRangeSQL("dd.recorded_at", start, end, false)
	args := append([]any{eui}, owner...)
	args = append(args, bounds...)
	rows, err := queryValues(ctx, b.db, `SELECT dd.id, dd.recorded_at, dd.dendro_position_raw_mm, dd.dendro_position_mm,
		dd.dendro_delta_mm, dd.dendro_stem_change_um, dd.adc_ch0v, dd.adc_ch1v, dd.dendro_ratio,
		dd.dendro_mode_used, dd.dendro_saturated, dd.dendro_saturation_side,
		COALESCE(dd.dendro_valid, 1) AS dendro_valid
		FROM device_data dd
		JOIN devices dv ON dv.deveui = dd.deveui
		WHERE dd.deveui = ?`+rainOwnerSQL("dv", owner)+`
		AND `+within+`
		AND (dd.dendro_position_mm IS NOT NULL OR dd.adc_ch0v IS NOT NULL OR dd.adc_ch1v IS NOT NULL OR dd.dendro_ratio IS NOT NULL)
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
		points = append(points, dendroHistoryRow(instant, latest[instant]))
	}
	return jsvalue.Arr(points...), nil
}

// longDendroHistory is the union of the seven fields' histories by instant. An
// instant that a field lacks stays null, and every point is valid.
func (b *backend) longDendroHistory(ctx context.Context, eui string, hours float64, start, end time.Time, owner []any) (jsvalue.Value, error) {
	merged := map[string][]jsvalue.Field{}
	var instants []string
	for _, field := range dendroHistoryFields {
		series, err := b.sensorHistory(ctx, eui, field, hours, start, end, owner)
		if err != nil {
			return jsvalue.Value{}, err
		}
		for _, point := range series.List {
			instant := point.Get("t").MustString()
			row, seen := merged[instant]
			if !seen {
				instants = append(instants, instant)
				row = []jsvalue.Field{jsvalue.Property("dendro_valid", jsvalue.Num(1))}
			}
			merged[instant] = append(row, jsvalue.Property(field, point.Get("value")))
		}
	}
	slices.Sort(instants)

	points := make([]jsvalue.Value, 0, len(instants))
	for _, instant := range instants {
		points = append(points, dendroHistoryRow(instant, jsvalue.Obj(merged[instant]...)))
	}
	return jsvalue.Arr(points...), nil
}

// dendroHistoryRow is the reference's dendroHistoryRow over a row keyed by
// device_data columns. Missing numbers are null, not zero, except valid.
func dendroHistoryRow(instant string, row jsvalue.Value) jsvalue.Value {
	number := func(column string) jsvalue.Value {
		if n, ok := sensorHistoryNumber(row.Get(column)); ok {
			return jsvalue.Num(n)
		}
		return jsvalue.Nil()
	}
	// row.dendro_mode_used || null
	mode := row.Get("dendro_mode_used")
	if !mode.Truthy() {
		mode = jsvalue.Nil()
	}
	// The side passes through as stored, an empty string included.
	side := row.Get("dendro_saturation_side")
	if side.Kind == jsvalue.Undefined {
		side = jsvalue.Nil()
	}
	valid, ok := sensorHistoryNumber(row.Get("dendro_valid"))
	if !ok {
		valid = 0
	}
	adc := number("adc_ch0v")
	return jsvalue.Obj(
		jsvalue.Property("t", jsvalue.Str(instant)),
		jsvalue.Property("position_raw_mm", number("dendro_position_raw_mm")),
		jsvalue.Property("position_mm", number("dendro_position_mm")),
		jsvalue.Property("delta_mm", number("dendro_delta_mm")),
		jsvalue.Property("stem_change_um", number("dendro_stem_change_um")),
		jsvalue.Property("adc_v", adc),
		jsvalue.Property("adc_ch0v", adc),
		jsvalue.Property("adc_ch1v", number("adc_ch1v")),
		jsvalue.Property("dendro_ratio", number("dendro_ratio")),
		jsvalue.Property("dendro_mode_used", mode),
		jsvalue.Property("saturated", number("dendro_saturated")),
		jsvalue.Property("saturation_side", side),
		jsvalue.Property("valid", jsvalue.Num(valid)),
	)
}
