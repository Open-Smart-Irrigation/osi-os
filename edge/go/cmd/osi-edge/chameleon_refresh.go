package main

import (
	"database/sql"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"

	"osi-edge/internal/auth"
	"osi-edge/internal/httpbody"
	"osi-edge/internal/jsvalue"
)

// Only disposable backends provide these dependencies.
type chameleonRefreshAdapter struct {
	transport http.RoundTripper
	now       func() time.Time
}

func (a *chameleonRefreshAdapter) enabled() bool {
	return a != nil && a.transport != nil && a.now != nil
}

const chameleonRefreshSuffix = "/chameleon/refresh-calibration"

var chameleonRefreshRoutes = []route{{
	method: "POST", segments: split("/api/devices/:deveui" + chameleonRefreshSuffix), handler: (*backend).refreshChameleon,
	catch: func(w http.ResponseWriter, _ *jsvalue.JSError) {
		chameleonRefreshError(w, 500, "Invalid calibration data")
	},
}}

func chameleonRefreshError(w http.ResponseWriter, status int, text string) {
	sendJSON(w, status, jsvalue.Obj(jsvalue.Property("error", jsvalue.Str(text))))
}

func (b *backend) refreshChameleon(w http.ResponseWriter, r *http.Request, p params, _ httpbody.Body) {
	a := b.chameleonRefresh
	if !a.enabled() {
		http.NotFound(w, r)
		return
	}
	if !b.deviceSensorGuard(w, r, p, chameleonRefreshSuffix) {
		return
	}
	session, failure := auth.VerifyBearer(r.Header.Get("Authorization"), time.Now().UnixMilli(), b.authSecret)
	if failure != nil {
		status, text := failure.Status, failure.Message
		if signedNullPayload(failure) {
			status, text = 401, nullPayloadMessage
		} else if failure.Coercion {
			status = 401
		}
		chameleonRefreshError(w, status, text)
		return
	}
	key := upperTrim(p["deveui"])
	if key == "" {
		chameleonRefreshError(w, 400, "missing deveui")
		return
	}

	// The manual query retains the owner check even after the scoped guard.
	// Cached calibrations and recent misses do not suppress an explicit refresh.
	ctx := r.Context()
	var array string
	err := b.db.QueryRowContext(ctx, `SELECT cr.array_id FROM chameleon_readings cr
JOIN devices d ON UPPER(d.deveui)=UPPER(cr.deveui)
WHERE UPPER(cr.deveui)=? AND d.user_id=? AND d.deleted_at IS NULL AND cr.array_id IS NOT NULL
ORDER BY cr.recorded_at DESC LIMIT 1`, key, session.UserID).Scan(&array)
	if errors.Is(err, sql.ErrNoRows) {
		chameleonRefreshError(w, 404, "no_array_id_seen")
		return
	}
	if err != nil {
		chameleonRefreshError(w, 500, zoneDBMessage(err))
		return
	}
	array = jsvalue.Upper(array)
	server, token, err := b.chameleonServer(ctx)
	if err != nil {
		chameleonRefreshError(w, 502, "fetch failed: configuration unavailable")
		return
	}
	if strings.TrimSuffix(server, "/") == "" || token == "" {
		chameleonRefreshError(w, 503, "sync not configured")
		return
	}

	// All DB reads have finished before entering the injected transport.
	encoded := strings.NewReplacer("+", "%20", "%21", "!", "%27", "'", "%28", "(", "%29", ")", "%2A", "*").Replace(url.QueryEscape(array))
	status, body, err := chameleonRequest(ctx, a.transport, http.MethodGet, server, "/api/v1/sync/chameleon/calibrations/"+encoded, token, nil)
	if err != nil {
		chameleonRefreshError(w, 502, "fetch failed: request failed")
		return
	}
	now := a.now()
	prop := jsvalue.Property
	var result jsvalue.Value
	switch {
	case status == 200 && body.Get("array_id").Truthy():
		if chameleonResponseArrayID(body.Get("array_id")) == "" {
			result = jsvalue.Obj(prop("status", jsvalue.Str("unknown")), prop("detail", jsvalue.Str("invalid array_id")))
			break
		}
		// Persist only. The automatic worker owns historical SWT backfill.
		_, err = b.persistChameleonCalibrations(ctx, jsvalue.Obj(prop("calibrations", jsvalue.Arr(body))), now)
		result = jsvalue.Obj(prop("status", jsvalue.Str("calibrated")), prop("source", body.Get("source")), prop("sensor_id", body.Get("sensor_id")))
	case status == 404:
		// Unlike a batch miss, a manual miss leaves diagnostic statuses alone.
		b.writes.RLock()
		defer b.writes.RUnlock()
		_, err = b.db.ExecContext(ctx, `INSERT OR REPLACE INTO chameleon_calibration_misses(array_id,last_tried,reason) VALUES(?,?,'not_found')`, array, rainISO(now.UnixMilli()))
		result = jsvalue.Obj(prop("status", jsvalue.Str("unknown")))
	default:
		result = jsvalue.Obj(prop("status", jsvalue.Str("pending")), prop("detail", jsvalue.Str("upstream unavailable")))
	}
	if err != nil {
		chameleonRefreshError(w, 500, zoneDBMessage(err))
		return
	}
	sendJSON(w, 200, result)
}
