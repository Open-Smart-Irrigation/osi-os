package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"net/http"
	"time"

	"osi-edge/internal/auth"
	"osi-edge/internal/httpbody"
	"osi-edge/internal/jsdate"
	"osi-edge/internal/jsvalue"
)

func init() {
	registerWithCatch("GET", "/api/dendrometer/:deveui/readings", (*backend).readDendrometerReadings,
		func(w http.ResponseWriter, err *jsvalue.JSError) {
			dendrometerError(w, 500, err.Message)
		})
}

// The pinned flow returns position readings and ADC-only samples in one
// chronological stream. Both sources are subject to the same owner and range.
const dendrometerReadingsSelect = `SELECT merged.id, merged.deveui, merged.position_um, merged.position_raw_um,
	merged.adc_v, merged.adc_ch0v, merged.adc_ch1v, merged.dendro_ratio,
	merged.dendro_mode_used, merged.bat_v, merged.is_valid, merged.is_outlier,
	merged.dendro_saturated, merged.dendro_saturation_side, merged.recorded_at
	FROM (
		SELECT dr.id, dr.deveui, dr.position_um, dr.position_raw_um, dr.adc_v,
			COALESCE(dr.adc_ch0v, dr.adc_v) AS adc_ch0v, dr.adc_ch1v,
			dr.dendro_ratio, dr.dendro_mode_used, dr.bat_v, dr.is_valid, dr.is_outlier,
			COALESCE(dr.dendro_saturated, 0) AS dendro_saturated, dr.dendro_saturation_side, dr.recorded_at
		FROM dendrometer_readings dr
		JOIN devices d ON d.deveui = dr.deveui
		WHERE dr.deveui = ?1%s AND dr.recorded_at >= ?2 AND dr.recorded_at < ?3
		UNION ALL
		SELECT NULL AS id, dd.deveui, NULL AS position_um,
			ROUND(dd.dendro_position_raw_mm * 1000) AS position_raw_um,
			dd.adc_ch0v AS adc_v, dd.adc_ch0v, dd.adc_ch1v, dd.dendro_ratio,
			dd.dendro_mode_used, dd.bat_v, COALESCE(dd.dendro_valid, 1) AS is_valid, 0 AS is_outlier,
			COALESCE(dd.dendro_saturated, 0) AS dendro_saturated, dd.dendro_saturation_side, dd.recorded_at
		FROM device_data dd
		JOIN devices d ON d.deveui = dd.deveui
		WHERE dd.deveui = ?1%s AND dd.recorded_at >= ?2 AND dd.recorded_at < ?3
			AND dd.dendro_position_mm IS NULL
			AND (dd.adc_ch0v IS NOT NULL OR dd.adc_ch1v IS NOT NULL OR dd.dendro_ratio IS NOT NULL)
	) merged ORDER BY merged.recorded_at ASC LIMIT 2000`

func (b *backend) readDendrometerReadings(w http.ResponseWriter, r *http.Request, p params, _ httpbody.Body) {
	session, ok := b.dendrometerReadSession(w, r)
	if !ok {
		return
	}

	deveui := jsvalue.Upper(p["deveui"])
	bounds := httpbody.ParseQuery(r.URL.RawQuery)
	from := dendrometerReadingBound(bounds.Get("from"), -24*time.Hour)
	to := dendrometerReadingBound(bounds.Get("to"), 0)

	ctx := r.Context()
	owner := ""
	args := []any{deveui, from, to}
	if scopedAccess() {
		if !b.allowScopedDendrometerRead(w, ctx, session) {
			return
		}
	} else {
		owner = " AND d.user_id = ?4"
		args = append(args, legacyUserLookupID(session))
	}

	// The flow uses escaped SQL literals, so an embedded NUL fails before
	// SQLite can run the query. Preserve that diagnostic with bound values.
	if err := splicedLiteralError(deveui, from, to); err != nil {
		dendrometerError(w, 500, err.Error())
		return
	}
	rows, err := queryZones(ctx, b.db, fmt.Sprintf(dendrometerReadingsSelect, owner, owner), args...)
	if err != nil {
		dendrometerError(w, 500, zoneDBMessage(err))
		return
	}
	dendrometerRespond(w, 200, jsvalue.Arr(rows...))
}

func dendrometerReadingBound(value jsvalue.Value, offset time.Duration) string {
	if value.Truthy() {
		return value.MustString()
	}
	return jsdate.ISOString(time.Now().Add(offset))
}

func (b *backend) dendrometerReadSession(w http.ResponseWriter, r *http.Request) (auth.Session, bool) {
	return dendrometerSession(w, r, b.authSecret)
}

// dendrometerSession is dendrometerReadSession with the caller's secret lookup.
func dendrometerSession(w http.ResponseWriter, r *http.Request, secret func() (string, error)) (auth.Session, bool) {
	payload, failure := auth.VerifyBearerPayload(r.Header.Get("Authorization"), secret)
	if failure != nil {
		switch {
		case signedNullPayload(failure):
			dendrometerError(w, 500, nullPayloadMessage)
		case failure.SignedPayload != nil:
			dendrometerError(w, 500, legacyConfigTokenError(jsvalue.DecodeUTF8(*failure.SignedPayload)))
		default:
			dendrometerError(w, failure.Status, failure.Message)
		}
		return auth.Session{}, false
	}

	userID := payload.Get("userId").MustNumber()
	username := payload.Get("username").OrEmpty().TrimmedString()
	exp := payload.Get("exp").OrEmpty().MustNumber()
	if exp != 0 && float64(time.Now().UnixMilli()) > exp {
		dendrometerError(w, 401, "Token expired")
		return auth.Session{}, false
	}
	if math.IsNaN(userID) || math.IsInf(userID, 0) || !username.Truthy() {
		dendrometerError(w, 401, "Invalid token")
		return auth.Session{}, false
	}
	return auth.Session{UserID: userID, Username: username, Expiration: exp}, true
}

func (b *backend) allowScopedDendrometerRead(w http.ResponseWriter, ctx context.Context, session auth.Session) bool {
	var uuid storedValue
	err := b.db.QueryRowContext(ctx, "SELECT user_uuid FROM users WHERE id = ? AND username = ?",
		session.UserID, session.Username.MustString()).Scan(&uuid)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		dendrometerError(w, 500, zoneDBMessage(err))
		return false
	}
	if !uuid.truthy() {
		dendrometerError(w, 403, "forbidden")
		return false
	}
	// Any enabled account can read device data in scoped mode.
	if problem := b.assertEnabledAccount(ctx, uuid); problem != nil {
		dendrometerError(w, problem.status, problem.message)
		return false
	}
	return true
}

func dendrometerRespond(w http.ResponseWriter, status int, value jsvalue.Value) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	sendJSON(w, status, value)
}

func dendrometerError(w http.ResponseWriter, status int, message string) {
	dendrometerRespond(w, status, jsvalue.Obj(jsvalue.Property("error", jsvalue.Str(message))))
}
