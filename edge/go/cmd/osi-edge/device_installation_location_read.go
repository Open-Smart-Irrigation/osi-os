package main

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"strings"

	"osi-edge/internal/httpbody"
	"osi-edge/internal/jsvalue"
)

func init() {
	registerWithCatch("GET", "/api/devices/:deveui/installation-location", (*backend).readDeviceInstallationLocation, deviceInstallationLocationCatch)
	registerWithCatch("GET", "/api/devices/:deveui/installation-location/revisions", (*backend).readDeviceInstallationLocation, deviceInstallationLocationCatch)
}

func deviceInstallationLocationError(w http.ResponseWriter, status int, message string) {
	sendJSON(w, status, jsvalue.Obj(jsvalue.Property("error", jsvalue.Str(message))))
}

func deviceInstallationLocationCatch(w http.ResponseWriter, err *jsvalue.JSError) {
	deviceInstallationLocationError(w, 500, err.Message)
}

const deviceInstallationLocationIdentitySQL = "SELECT installation_uuid FROM installation_identity WHERE singleton_id=1 AND recovery_state='ACTIVE'"

func (b *backend) readDeviceInstallationLocation(w http.ResponseWriter, r *http.Request, p params, _ httpbody.Body) {
	session, failure := b.zoneBearer(r)
	if failure != nil {
		deviceInstallationLocationError(w, failure.Status, failure.Message)
		return
	}

	// The Express route matches case-insensitively and with an optional
	// trailing slash, then the network-api helper matches req.path exactly.
	path, prefix := strings.CutPrefix(requestTargetPath(r), "/api/devices/")
	_, suffix, separator := strings.Cut(path, "/")
	revisions := suffix == "installation-location/revisions"
	if !prefix || !separator || (suffix != "installation-location" && !revisions) {
		deviceInstallationLocationError(w, 404, "network API route not found")
		return
	}
	eui := upperTrim(p["deveui"])
	if !hex16.MatchString(eui) {
		deviceInstallationLocationError(w, 400, "invalid device EUI")
		return
	}

	ctx := r.Context()
	var userUUID, disabled storedValue
	err := b.db.QueryRowContext(ctx, "SELECT user_uuid, disabled_at FROM users WHERE id=? AND username=? LIMIT 1",
		session.UserID, session.Username.MustString()).Scan(&userUUID, &disabled)
	switch {
	case errors.Is(err, sql.ErrNoRows) || (err == nil && disabled.truthy()):
		deviceInstallationLocationError(w, 403, "account disabled")
		return
	case err != nil:
		deviceInstallationLocationError(w, 500, zoneDBMessage(err))
		return
	}

	var installationUUID, gateway storedValue
	err = b.db.QueryRowContext(ctx,
		"SELECT installation_uuid,current_gateway_device_eui FROM installation_identity WHERE singleton_id=1 AND recovery_state='ACTIVE'").
		Scan(&installationUUID, &gateway)
	switch {
	case errors.Is(err, sql.ErrNoRows) || (err == nil && !gateway.truthy()):
		deviceInstallationLocationError(w, 503, "active installation unavailable")
		return
	case err != nil:
		deviceInstallationLocationError(w, 500, zoneDBMessage(err))
		return
	}

	var assignedGateway storedValue
	err = b.db.QueryRowContext(ctx, "SELECT gateway_device_eui FROM devices WHERE deveui=? AND deleted_at IS NULL", eui).
		Scan(&assignedGateway)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		deviceInstallationLocationError(w, 404, "device not found")
		return
	case err != nil:
		deviceInstallationLocationError(w, 500, zoneDBMessage(err))
		return
	}
	if assigned := jsvalue.Upper(assignedGateway.orString("")); assigned != "" && assigned != jsvalue.Upper(gateway.jsString()) {
		deviceInstallationLocationError(w, 403, "device belongs to another gateway")
		return
	}
	if scopedAccess() {
		if problem := b.deviceInstallationLocationScope(ctx, userUUID, eui); problem != nil {
			deviceInstallationLocationError(w, problem.status, problem.message)
			return
		}
	}
	if r.Method != http.MethodGet {
		deviceInstallationLocationError(w, 405, "method not allowed")
		return
	}

	if revisions {
		rows, err := b.deviceInstallationLocationRows(ctx, deviceInstallationLocationHistorySQL, eui, installationUUID.arg())
		if err != nil {
			deviceInstallationLocationError(w, 500, zoneDBMessage(err))
			return
		}
		sendJSON(w, 200, jsvalue.Arr(rows...))
		return
	}

	value, err := b.resolveDeviceInstallationLocation(ctx, eui)
	if err != nil {
		deviceInstallationLocationError(w, 500, zoneDBMessage(err))
		return
	}
	sendJSON(w, 200, value)
}

func (b *backend) deviceInstallationLocationScope(ctx context.Context, userUUID storedValue, eui string) *scopeProblem {
	var typeID, zoneUUID storedValue
	err := b.db.QueryRowContext(ctx, `
		SELECT d.type_id, z.zone_uuid
		  FROM devices d LEFT JOIN irrigation_zones z
		    ON z.id=d.irrigation_zone_id AND z.deleted_at IS NULL
		 WHERE d.deveui=? AND d.deleted_at IS NULL`, eui).Scan(&typeID, &zoneUUID)
	if errors.Is(err, sql.ErrNoRows) {
		return &scopeProblem{403, "forbidden"}
	}
	if err != nil {
		return &scopeProblem{500, zoneDBMessage(err)}
	}

	// The pinned helper loads the full fresh scope even for a weather
	// station. Keep those reads before the weather-station exception.
	scope, err := b.loadScope(ctx, userUUID)
	if errors.Is(err, sql.ErrNoRows) {
		return &scopeProblem{403, "unknown user"}
	}
	if err != nil {
		return &scopeProblem{500, zoneDBMessage(err)}
	}
	if scope.disabled {
		return &scopeProblem{403, "account disabled"}
	}
	if typeID.is("SENSECAP_S2120") || typeID.is("AQUASCOPE_LORAIN") {
		return nil
	}
	if !zoneUUID.truthy() || !scopeKeyHas(scope.zoneKeys, zoneUUID) {
		return &scopeProblem{403, "forbidden"}
	}
	return nil
}

const deviceInstallationLocationHistorySQL = `
	SELECT * FROM device_installation_location_revisions
	 WHERE device_eui=? AND installation_uuid=?
	 ORDER BY effective_from DESC, revision_no DESC LIMIT 200`

const deviceInstallationLocationCurrentSQL = `
	SELECT * FROM device_installation_location_revisions
	 WHERE device_eui=? AND installation_uuid=? AND effective_from <= ?
	   AND revision_uuid NOT IN (
	     SELECT supersedes_revision_uuid FROM device_installation_location_revisions
	      WHERE supersedes_revision_uuid IS NOT NULL
	   )
	 ORDER BY effective_from DESC, revision_no DESC LIMIT 1`

func (b *backend) resolveDeviceInstallationLocation(ctx context.Context, eui string) (jsvalue.Value, error) {
	unknown := jsvalue.Obj(jsvalue.Property("device_eui", jsvalue.Str(eui)), jsvalue.Property("source", jsvalue.Str("unknown")))
	// resolveLocation reads the ACTIVE identity again. The HTTP flow passes
	// query through separately and leaves the helper's optional at unset.
	var installationUUID storedValue
	err := b.db.QueryRowContext(ctx, deviceInstallationLocationIdentitySQL).Scan(&installationUUID)
	if errors.Is(err, sql.ErrNoRows) {
		return unknown, nil
	}
	if err != nil {
		return jsvalue.Value{}, err
	}
	rows, err := b.deviceInstallationLocationRows(ctx, deviceInstallationLocationCurrentSQL, eui, installationUUID.arg(), timestamp())
	if err != nil {
		return jsvalue.Value{}, err
	}
	if len(rows) == 0 {
		return unknown, nil
	}
	row := rows[0]
	for _, alias := range []struct{ key, column string }{
		{"deviceEui", "device_eui"},
		{"installationUuid", "installation_uuid"},
		{"gatewayEui", "source_gateway_device_eui"},
		{"revisionUuid", "revision_uuid"},
		{"revisionNo", "revision_no"},
	} {
		row.Set(jsvalue.Property(alias.key, row.Get(alias.column)))
	}
	return row, nil
}

func (b *backend) deviceInstallationLocationRows(ctx context.Context, query string, args ...any) ([]jsvalue.Value, error) {
	rows, err := b.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	columns, err := rows.Columns()
	if err != nil {
		return nil, err
	}
	scans := make([]any, len(columns))
	values := make([]storedValue, len(columns))
	for i := range values {
		scans[i] = &values[i]
	}
	var result []jsvalue.Value
	for rows.Next() {
		if err := rows.Scan(scans...); err != nil {
			return nil, err
		}
		fields := make([]jsvalue.Field, len(columns))
		for i, column := range columns {
			fields[i] = jsvalue.Property(column, values[i].json())
		}
		result = append(result, jsvalue.Obj(fields...))
	}
	return result, rows.Err()
}
