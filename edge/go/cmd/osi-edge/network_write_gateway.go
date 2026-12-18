package main

import (
	"context"
	"math"
	"net/http"
	"time"

	"osi-edge/internal/auth"
	"osi-edge/internal/httpbody"
	"osi-edge/internal/jsdate"
	"osi-edge/internal/jsvalue"
)

const networkWriteGatewayUpsert = "INSERT INTO gateway_locations (gateway_device_eui,latitude,longitude,altitude_m,accuracy_m,status,source,last_fix_at,last_good_fix_at,sync_version,updated_at) " +
	"VALUES (?,?,?,?,?,'static','static',?,?,1,?) ON CONFLICT(gateway_device_eui) DO UPDATE SET " +
	"latitude=excluded.latitude,longitude=excluded.longitude," +
	"altitude_m=COALESCE(excluded.altitude_m,gateway_locations.altitude_m)," +
	"accuracy_m=COALESCE(excluded.accuracy_m,gateway_locations.accuracy_m)," +
	"status='static',source='static',last_fix_at=excluded.last_fix_at," +
	"last_good_fix_at=excluded.last_good_fix_at,sync_version=COALESCE(gateway_locations.sync_version,0)+1,updated_at=excluded.updated_at"

func (b *backend) putNetworkGatewayLocation(w http.ResponseWriter, r *http.Request, _ params, body httpbody.Body) {
	session, ok := b.networkWriteSession(w, r)
	if !ok {
		return
	}
	if requestTargetPath(r) != "/api/gateway/location" {
		networkWriteRespond(w, 404, "network API route not found")
		return
	}
	ctx := r.Context()
	var saved jsvalue.Value
	err := b.db.withImmediateTx(ctx, func(tx *farmConn) (err error) {
		saved, err = networkWriteGatewayLocation(ctx, tx, session, body.Value)
		return err
	})
	if err != nil {
		networkWriteFail(w, err)
		return
	}
	sendJSON(w, http.StatusOK, saved)
}

// networkWriteGatewayLocation stores an operator-asserted position for the
// current gateway. A live gpsd fix keeps precedence.
func networkWriteGatewayLocation(ctx context.Context, tx *farmConn, session auth.Session, input jsvalue.Value) (jsvalue.Value, error) {
	// A gateway-wide fact: a researcher's write access is not enough.
	_, role, err := networkWriteActor(ctx, tx, session)
	if err != nil {
		return jsvalue.Value{}, err
	}
	if !role.is("admin") {
		return jsvalue.Value{}, networkWriteRefuse(403, "insufficient role")
	}
	_, gateway, err := networkWriteInstallation(ctx, tx)
	if err != nil {
		return jsvalue.Value{}, err
	}
	// Number(): null and '' are 0, an absent field is NaN.
	lat, err := input.Get("latitude").CoerceNumber()
	if err != nil {
		return jsvalue.Value{}, err
	}
	lon, err := input.Get("longitude").CoerceNumber()
	if err != nil {
		return jsvalue.Value{}, err
	}
	finite := func(n float64) bool { return !math.IsNaN(n) && !math.IsInf(n, 0) }
	if !finite(lat) || !finite(lon) || math.Abs(lat) > 90 || math.Abs(lon) > 180 {
		return jsvalue.Value{}, networkWriteRefuse(400, "invalid coordinate")
	}
	optional := func(key, refusal string, minimum float64) (any, error) {
		value := input.Get(key)
		if value.Kind == jsvalue.Undefined || value.Kind == jsvalue.Null {
			return nil, nil
		}
		n, err := value.CoerceNumber()
		if err != nil {
			return nil, err
		}
		if !finite(n) || n < minimum {
			return nil, networkWriteRefuse(400, refusal)
		}
		return n, nil
	}
	altitude, err := optional("altitude_m", "invalid altitude", math.Inf(-1))
	if err != nil {
		return jsvalue.Value{}, err
	}
	accuracy, err := optional("accuracy_m", "invalid accuracy", 0)
	if err != nil {
		return jsvalue.Value{}, err
	}

	at := time.Now()
	now := jsdate.ISOString(at)
	existing, found, err := networkWriteRow(ctx, tx,
		"SELECT source,last_fix_at,last_good_fix_at FROM gateway_locations WHERE gateway_device_eui=?", gateway.arg())
	if err != nil {
		return jsvalue.Value{}, err
	}
	if found && networkWriteSame(existing.Get("source"), jsvalue.Str("gpsd")) {
		// Fresh by the receiver's own window, so read and write agree.
		text, err := networkWriteOr(existing.Get("last_good_fix_at"), existing.Get("last_fix_at")).CoerceString()
		if err != nil {
			return jsvalue.Value{}, err
		}
		if fix, ok := jsdate.Parse(text, nil); ok {
			if delta := at.UnixMilli() - fix.UnixMilli(); delta >= 0 && delta <= 300000 {
				return jsvalue.Value{}, networkWriteRefuse(409, "a live gpsd fix is current; static position refused")
			}
		}
	}
	// An omitted altitude or accuracy keeps the stored one.
	if _, err := tx.ExecContext(ctx, networkWriteGatewayUpsert,
		gateway.arg(), lat, lon, altitude, accuracy, now, now, now); err != nil {
		return jsvalue.Value{}, err
	}
	return jsvalue.Obj(
		jsvalue.Property("gateway_device_eui", gateway.json()),
		jsvalue.Property("latitude", jsvalue.Num(lat)),
		jsvalue.Property("longitude", jsvalue.Num(lon)),
		jsvalue.Property("source", jsvalue.Str("static")),
	), nil
}
