package main

import (
	"database/sql"
	"errors"
	"math"
	"net/http"
	"regexp"
	"strconv"

	"osi-edge/internal/httpbody"
	"osi-edge/internal/jsvalue"
)

func init() {
	registerWithCatch("POST", "/api/irrigation-zones/:id/calibration", (*backend).calibrateZone, calibrationCoercionCatch)
}

// scoped-zone-config-guard matches the path itself: case-sensitive, and with no
// trailing slash.
var zoneCalibrationPath = regexp.MustCompile(`^/api/irrigation-zones/[^/]+/calibration$`)

// zone-calibration-fn lists the CORS methods and headers in its own order.
func calibrationRespond(w http.ResponseWriter, status int, fields ...jsvalue.Field) {
	headers := w.Header()
	headers.Set("Access-Control-Allow-Origin", "*")
	headers.Set("Access-Control-Allow-Methods", "GET,PUT,POST,DELETE,OPTIONS")
	headers.Set("Access-Control-Allow-Headers", "Authorization,Content-Type")
	sendJSON(w, status, jsvalue.Obj(fields...))
}

func calibrationFailure(w http.ResponseWriter, status int, text string) {
	calibrationRespond(w, status, jsvalue.Property("error", jsvalue.Str(text)))
}

func calibrationCoercionCatch(w http.ResponseWriter, err *jsvalue.JSError) {
	calibrationFailure(w, 500, err.Message)
}

func (b *backend) calibrateZone(w http.ResponseWriter, r *http.Request, path params, request httpbody.Body) {
	const guard = false
	if !zoneCalibrationPath.MatchString(r.URL.EscapedPath()) {
		configResponseError(w, 404, "Zone config route not found", guard)
		return
	}
	scoped := scopedAccess()
	session, authFailure := b.zoneBearer(r)
	if authFailure != nil {
		switch {
		case scoped:
			configResponseError(w, authFailure.Status, authFailure.Message, guard)
		case signedNullPayload(authFailure):
			calibrationFailure(w, 500, nullPayloadMessage)
		default:
			calibrationFailure(w, authFailure.Status, authFailure.Message)
		}
		return
	}

	ctx, rawID := r.Context(), path["id"]
	owner := session.UserID
	if scoped {
		var failure *zoneFailure
		owner, failure = b.scopedZoneOwner(ctx, session, rawID)
		if failure != nil {
			configResponseError(w, failure.status, failure.text, guard)
			return
		}
	}
	// The parseInt result must match the zone authorized by the scoped guard.
	id, err := strconv.ParseFloat(zoneIDPrefix.FindString(jsvalue.Trim(rawID)), 64)
	if err != nil || (scoped && id != jsvalue.Str(rawID).MustNumber()) {
		calibrationFailure(w, 400, "Invalid zone ID")
		return
	}

	body := request.Value
	rawRate := configAlias(body, "measuredFlowRateLpm", "measured_flow_rate_lpm")
	if rawRate.Kind == jsvalue.Undefined {
		rawRate = configAlias(body, "flowRateLpm", "flow_rate_lpm")
	}
	if rawRate.Kind == jsvalue.Undefined || rawRate.Kind == jsvalue.Null ||
		(rawRate.Kind == jsvalue.String && len(rawRate.Text) == 0) {
		calibrationFailure(w, 400, "Flow rate (L/min) is required")
		return
	}
	rate := rawRate.MustNumber()
	if math.IsNaN(rate) || math.IsInf(rate, 0) || rate <= 0 {
		calibrationFailure(w, 400, "Flow rate (L/min) must be greater than 0")
		return
	}
	// math.Round equals Math.round for positive numbers.
	rate = math.Round(rate*1000) / 1000
	method := configAlias(body, "measurementMethod", "measurement_method")
	if method.Kind == jsvalue.Undefined || method.Kind == jsvalue.Null {
		method = jsvalue.Str("")
	}
	// TrimmedString keeps UTF-16 code units, which String.length counts.
	method = method.TrimmedString()
	if len(method.Text) > 200 {
		calibrationFailure(w, 400, "Measurement method must be 200 characters or fewer")
		return
	}

	now := timestamp()
	var version int64
	// Ownership and the version bump are one statement. A first save inserts
	// version 0, which the defaults trigger raises to 1; that UPDATE is what
	// writes the outbox event. RETURNING still reads 0 there.
	err = b.db.withImmediateTx(ctx, func(conn *farmConn) error {
		return conn.QueryRowContext(ctx, `INSERT INTO zone_irrigation_calibration(zone_id, measured_flow_rate_lpm,
			measurement_method, measured_at, created_at, updated_at, sync_version, deleted_at, last_applied_at)
			SELECT id, ?, ?, ?, ?, ?, 0, NULL, NULL FROM irrigation_zones
			WHERE id=? AND user_id=? AND deleted_at IS NULL
			ON CONFLICT(zone_id) DO UPDATE SET measured_flow_rate_lpm=excluded.measured_flow_rate_lpm,
			measurement_method=excluded.measurement_method, measured_at=excluded.measured_at,
			updated_at=excluded.updated_at, sync_version=COALESCE(zone_irrigation_calibration.sync_version,0)+1,
			deleted_at=NULL, last_applied_at=NULL
			RETURNING sync_version`, rate, method.MustString(), now, now, now, id, owner).Scan(&version)
	})
	if errors.Is(err, sql.ErrNoRows) {
		calibrationFailure(w, 404, "Zone not found or access denied")
		return
	}
	if err != nil {
		calibrationFailure(w, 500, zoneDBMessage(err))
		return
	}
	if version == 0 {
		version = 1
	}

	p, flow := jsvalue.Property, jsvalue.Num(rate)
	calibrationRespond(w, 200, p("zone_id", jsvalue.Num(id)), p("measured_flow_rate_lpm", flow),
		p("measurement_method", method), p("sync_version", jsvalue.Num(float64(version))),
		p("updated_at", jsvalue.Str(now)), p("measuredFlowRateLpm", flow), p("measurementMethod", method))
}
