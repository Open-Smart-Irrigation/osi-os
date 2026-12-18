package main

// Read-only port of dendro-zone-rec-fn at 86d3e16c: the stored daily
// recommendations of one zone, newest first.

import (
	"net/http"
	"unicode/utf16"

	"osi-edge/internal/httpbody"
	"osi-edge/internal/jsvalue"
)

func init() {
	registerWithCatch("GET", "/api/irrigation-zones/:zone_id/recommendations", (*backend).readDendroRecommendations,
		func(w http.ResponseWriter, err *jsvalue.JSError) {
			dendrometerError(w, 500, err.Message)
		})
}

// The column order is the response's key order.
const dendroRecommendationsSelect = `SELECT zdr.id,zdr.zone_id,zdr.date,zdr.zone_stress_summary,zdr.rainfall_mm,
	zdr.water_delivered_liters,zdr.irrigation_action,zdr.action_reasoning,zdr.recommendation_json,
	zdr.rain_suppression_active,zdr.recovery_verification_active,zdr.vpd_max_kpa,zdr.vpd_source,
	zdr.usable_tree_count,zdr.low_confidence_tree_count,zdr.outlier_filtered_tree_count,
	zdr.zone_confidence_score,zdr.computed_at
	FROM zone_daily_recommendations zdr
	JOIN irrigation_zones iz ON iz.id = zdr.zone_id
	WHERE zdr.zone_id = ?`

// The reference's `||` and `??` defaults. A column listed in neither passes
// through as stored, recommendation_json as its JSON text.
var (
	dendroRecommendationIfFalsy = map[string]jsvalue.Value{
		"zone_stress_summary": jsvalue.Str("none"),
		"irrigation_action":   jsvalue.Str("maintain"),
		"action_reasoning":    jsvalue.Str(""),
	}
	dendroRecommendationIfNull = map[string]jsvalue.Value{
		"water_delivered_liters":       jsvalue.Num(0),
		"rain_suppression_active":      jsvalue.Num(0),
		"recovery_verification_active": jsvalue.Num(0),
		"usable_tree_count":            jsvalue.Num(0),
		"low_confidence_tree_count":    jsvalue.Num(0),
		"outlier_filtered_tree_count":  jsvalue.Num(0),
	}
)

func (b *backend) readDendroRecommendations(w http.ResponseWriter, r *http.Request, path params, _ httpbody.Body) {
	// The reference generates a missing secret. This route only reads it.
	session, ok := dendrometerSession(w, r, recentActuationsSecret)
	if !ok {
		return
	}
	zoneID, valid := zoneEnvID(path["zone_id"])
	days := dendrometerDaysLimit(httpbody.ParseQuery(r.URL.RawQuery).Get("days"), 30, 365)
	if !valid {
		dendrometerError(w, 400, "Invalid zone ID")
		return
	}

	ctx := r.Context()
	query := dendroRecommendationsSelect
	args := []any{sqliteNumberLiteral(zoneID)}
	// Scoped reads are account-wide. Otherwise the caller must own the zone,
	// and a missing or foreign zone is an empty list.
	if scopedAccess() {
		if problem := b.zoneEnvAccess(ctx, session, zoneID); problem != nil {
			dendrometerError(w, problem.status, problem.text)
			return
		}
	} else {
		query += " AND iz.user_id = ?"
		args = append(args, legacyUserLookupID(session))
	}

	rows, err := queryZones(ctx, b.db, query+" ORDER BY zdr.date DESC LIMIT ?", append(args, days)...)
	if err != nil {
		dendrometerError(w, 500, zoneDBMessage(err))
		return
	}
	for _, row := range rows {
		for i, field := range row.Fields {
			key := string(utf16.Decode(field.Key))
			if fallback, listed := dendroRecommendationIfFalsy[key]; listed {
				row.Fields[i].Value = zoneFallback(field.Value, fallback)
			}
			if fallback, listed := dendroRecommendationIfNull[key]; listed && zoneEnvNullish(field.Value) {
				row.Fields[i].Value = fallback
			}
		}
	}
	dendrometerRespond(w, 200, jsvalue.Arr(rows...))
}
