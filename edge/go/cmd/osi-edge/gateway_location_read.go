package main

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"os"
	"time"

	"osi-edge/internal/auth"
	"osi-edge/internal/httpbody"
	"osi-edge/internal/jsvalue"
)

func init() {
	register("GET", "/api/gateway/location", (*backend).getGatewayLocation)
	register("GET", "/api/gateways/:gatewayEui/location", (*backend).getGatewayLocation)
}

// gatewayLocationAdmin checks the fresh account row used by authorizeAdminRead.
// A grant or an admin role alone cannot satisfy the location query below.
func (b *backend) gatewayLocationAdmin(ctx context.Context, session auth.Session) *scopeProblem {
	var role, disabledAt, uuid storedValue
	err := b.db.QueryRowContext(ctx,
		"SELECT role, disabled_at, user_uuid FROM users WHERE id = ? AND username = ? LIMIT 1",
		session.UserID, session.Username.MustString()).Scan(&role, &disabledAt, &uuid)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && !uuid.truthy()) {
		return &scopeProblem{401, "Unauthorized"}
	}
	if err != nil {
		return &scopeProblem{500, "authorization database read failed"}
	}
	if disabledAt.truthy() || !role.is("admin") {
		return &scopeProblem{403, "Forbidden"}
	}
	return nil
}

const gatewayLocationQuery = `
SELECT gl.latitude, gl.longitude, gl.altitude_m, gl.accuracy_m, gl.hdop,
       gl.satellites, gl.fix_mode, gl.status, gl.source, gl.native_concentratord_status,
       gl.chirpstack_mirror_status, gl.last_fix_at, gl.last_good_fix_at,
       gl.sync_version, gl.updated_at
FROM (SELECT 1) seed
LEFT JOIN gateway_locations gl ON gl.gateway_device_eui = ?1
WHERE EXISTS (SELECT 1 FROM devices d WHERE d.deveui = ?1 AND d.user_id = ?2 AND d.deleted_at IS NULL)
   OR EXISTS (SELECT 1 FROM irrigation_zones iz WHERE iz.gateway_device_eui = ?1 AND iz.user_id = ?2 AND iz.deleted_at IS NULL)
LIMIT 1`

func (b *backend) getGatewayLocation(w http.ResponseWriter, r *http.Request, p params, _ httpbody.Body) {
	ctx := r.Context()
	header := r.Header.Get("Authorization")
	if scopedAccess() {
		session, failure := auth.VerifyBearer(header, time.Now().UnixMilli(), b.authSecret)
		if failure != nil {
			message(w, failure.Status, failure.Message)
			return
		}
		if problem := b.gatewayLocationAdmin(ctx, session); problem != nil {
			scopeRespond(w, problem)
			return
		}
	}
	// The flow runs its inline verifier after the optional scope precheck.
	session, failure := auth.VerifyBearer(header, time.Now().UnixMilli(), b.authSecret)
	if failure != nil {
		if failure.Status == 500 && !failure.Coercion {
			deviceCoercionCatch(w, &jsvalue.JSError{Name: "Error", Message: failure.Message})
		} else {
			deviceAPIFailure(w, failure)
		}
		return
	}

	gateway := p["gatewayEui"]
	if gateway == "" {
		gateway = os.Getenv("DEVICE_EUI")
	}
	gateway = upperTrim(gateway)
	if gateway == "" {
		message(w, 400, "Gateway device EUI is required")
		return
	}
	if err := splicedLiteralError(gateway); err != nil {
		deviceAPISQLFailure(w, err)
		return
	}

	// The seed row distinguishes an owned gateway without a fix from a
	// gateway that has no active device or zone owned by this token's user.
	var lat, lon, altitude, accuracy, hdop, sats, mode, status, source storedValue
	var nativeStatus, mirrorStatus, lastFix, lastGoodFix, version, updated storedValue
	err := b.db.QueryRowContext(ctx, gatewayLocationQuery, gateway, sqliteNumberLiteral(session.UserID)).Scan(
		&lat, &lon, &altitude, &accuracy, &hdop, &sats, &mode, &status, &source,
		&nativeStatus, &mirrorStatus, &lastFix, &lastGoodFix, &version, &updated,
	)
	if errors.Is(err, sql.ErrNoRows) {
		message(w, 404, "Gateway location not found")
		return
	}
	if err != nil {
		deviceAPISQLFailure(w, err)
		return
	}

	syncVersion := 0.0
	if version.truthy() {
		syncVersion = version.number()
	}
	respond(w, 200,
		jsvalue.Property("gateway_device_eui", jsvalue.Str(gateway)),
		jsvalue.Property("latitude", lat.json()),
		jsvalue.Property("longitude", lon.json()),
		jsvalue.Property("altitude_m", altitude.json()),
		jsvalue.Property("accuracy_m", accuracy.json()),
		jsvalue.Property("hdop", hdop.json()),
		jsvalue.Property("sats", sats.json()),
		jsvalue.Property("fix_mode", mode.json()),
		jsvalue.Property("status", zoneFallback(status.json(), jsvalue.Str("no_fix"))),
		jsvalue.Property("source", zoneFallback(source.json(), jsvalue.Str("gpsd"))),
		jsvalue.Property("native_concentratord_status", nativeStatus.json()),
		jsvalue.Property("chirpstack_mirror_status", mirrorStatus.json()),
		jsvalue.Property("last_fix_at", lastFix.json()),
		jsvalue.Property("last_good_fix_at", lastGoodFix.json()),
		jsvalue.Property("sync_version", jsvalue.Num(syncVersion)),
		jsvalue.Property("updated_at", updated.json()),
	)
}
