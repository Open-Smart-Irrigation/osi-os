package main

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"strings"
	"time"

	"osi-edge/internal/auth"
	"osi-edge/internal/httpbody"
	"osi-edge/internal/jsvalue"
)

func init() {
	register("GET", "/api/devices/:deveui/radio-configuration", (*backend).readRadioConfiguration)
	// After the GET, as in the flows: OPTIONS lists methods in this order.
	registerWithCatch("PUT", "/api/devices/:deveui/radio-configuration", (*backend).putNetworkRadioConfiguration, networkWriteCatch)
	register("GET", "/api/devices/:deveui/radio-configuration/revisions", (*backend).readRadioConfiguration)
}

func radioConfigurationError(w http.ResponseWriter, status int, message string) {
	sendJSON(w, status, jsvalue.Obj(jsvalue.Property("error", jsvalue.Str(message))))
}

func (b *backend) readRadioConfiguration(w http.ResponseWriter, r *http.Request, p params, _ httpbody.Body) {
	session, failure := auth.VerifyBearer(r.Header.Get("Authorization"), time.Now().UnixMilli(), b.authSecret)
	if failure != nil {
		radioConfigurationError(w, failure.Status, failure.Message)
		return
	}

	// Express dispatch is permissive, but the network module tests the
	// original path with a case-sensitive pattern and no trailing slash.
	path := requestTargetPath(r)
	parts := split(path)
	if strings.HasSuffix(path, "/") || parts[0] != "api" || parts[1] != "devices" ||
		parts[3] != "radio-configuration" || (len(parts) == 5 && parts[4] != "revisions") {
		radioConfigurationError(w, 404, "network API route not found")
		return
	}
	eui := upperTrim(p["deveui"])
	if !hex16.MatchString(eui) {
		radioConfigurationError(w, 400, "invalid device EUI")
		return
	}

	ctx := r.Context()
	installation, problem := b.authorizeRadioConfigurationRead(ctx, session, eui)
	if problem != nil {
		radioConfigurationError(w, problem.status, problem.message)
		return
	}
	if r.Method != http.MethodGet {
		radioConfigurationError(w, 405, "method not allowed")
		return
	}

	revisions := len(parts) == 5
	rows, err := b.radioConfigurationRows(ctx, eui, installation, revisions)
	if err != nil {
		radioConfigurationError(w, 500, zoneDBMessage(err))
		return
	}
	if revisions {
		sendJSON(w, 200, jsvalue.Arr(rows...))
		return
	}
	if len(rows) == 0 {
		sendJSON(w, 200, jsvalue.Obj(
			jsvalue.Property("device_eui", jsvalue.Str(eui)),
			jsvalue.Property("source", jsvalue.Str("unknown")),
		))
		return
	}
	row := rows[0]
	row.Set(jsvalue.Property("deviceEui", row.Get("device_eui")))
	row.Set(jsvalue.Property("installationUuid", row.Get("installation_uuid")))
	row.Set(jsvalue.Property("revisionUuid", row.Get("revision_uuid")))
	row.Set(jsvalue.Property("revisionNo", row.Get("revision_no")))
	sendJSON(w, 200, row)
}

func (b *backend) authorizeRadioConfigurationRead(ctx context.Context, session auth.Session, eui string) (storedValue, *scopeProblem) {
	var userUUID, disabled storedValue
	err := b.db.QueryRowContext(ctx, "SELECT user_uuid, role, disabled_at FROM users WHERE id=? AND username=? LIMIT 1",
		session.UserID, session.Username.MustString()).Scan(&userUUID, new(storedValue), &disabled)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && disabled.truthy()) {
		return storedValue{}, &scopeProblem{403, "account disabled"}
	}
	if err != nil {
		return storedValue{}, &scopeProblem{500, zoneDBMessage(err)}
	}

	var installation, currentGateway storedValue
	err = b.db.QueryRowContext(ctx, "SELECT installation_uuid,current_gateway_device_eui FROM installation_identity WHERE singleton_id=1 AND recovery_state='ACTIVE'").
		Scan(&installation, &currentGateway)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && !currentGateway.truthy()) {
		return storedValue{}, &scopeProblem{503, "active installation unavailable"}
	}
	if err != nil {
		return storedValue{}, &scopeProblem{500, zoneDBMessage(err)}
	}

	var gateway storedValue
	err = b.db.QueryRowContext(ctx, "SELECT gateway_device_eui FROM devices WHERE deveui=? AND deleted_at IS NULL", eui).Scan(&gateway)
	if errors.Is(err, sql.ErrNoRows) {
		return storedValue{}, &scopeProblem{404, "device not found"}
	}
	if err != nil {
		return storedValue{}, &scopeProblem{500, zoneDBMessage(err)}
	}
	if deviceGateway := jsvalue.Upper(gateway.orString("")); deviceGateway != "" &&
		deviceGateway != jsvalue.Upper(currentGateway.jsString()) {
		return storedValue{}, &scopeProblem{403, "device belongs to another gateway"}
	}
	if scopedAccess() {
		if problem := b.radioConfigurationScope(ctx, userUUID, eui); problem != nil {
			return storedValue{}, problem
		}
	}
	return installation, nil
}

func (b *backend) radioConfigurationScope(ctx context.Context, userUUID storedValue, eui string) *scopeProblem {
	var typeID, zoneUUID storedValue
	err := b.db.QueryRowContext(ctx, `
		SELECT d.type_id, iz.zone_uuid
		  FROM devices d LEFT JOIN irrigation_zones iz
		    ON iz.id = d.irrigation_zone_id AND iz.deleted_at IS NULL
		 WHERE d.deveui = ? AND d.deleted_at IS NULL`, eui).Scan(&typeID, &zoneUUID)
	if errors.Is(err, sql.ErrNoRows) {
		return &scopeProblem{403, "forbidden"}
	}
	if err != nil {
		return &scopeProblem{500, zoneDBMessage(err)}
	}
	// The network API uses a fresh scope, including for weather stations.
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

func (b *backend) radioConfigurationRows(ctx context.Context, eui string, installation storedValue, revisions bool) ([]jsvalue.Value, error) {
	query := "SELECT * FROM device_radio_configuration_revisions WHERE device_eui=? AND installation_uuid=?"
	var args []any
	if revisions {
		query += " ORDER BY effective_from DESC, revision_no DESC LIMIT 200"
		args = []any{eui, installation.arg()}
	} else {
		// The current resolver checks the active identity after authorization.
		err := b.db.QueryRowContext(ctx, activeInstallationUUIDSQL).Scan(&installation)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		// The HTTP flow passes query parameters separately and never sets at.
		query += ` AND effective_from <= ?
			AND revision_uuid NOT IN (SELECT supersedes_revision_uuid
				FROM device_radio_configuration_revisions WHERE supersedes_revision_uuid IS NOT NULL)
			ORDER BY effective_from DESC, revision_no DESC LIMIT 1`
		args = []any{eui, installation.arg(), timestamp()}
	}

	rows, err := b.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	columns, err := rows.Columns()
	if err != nil {
		return nil, err
	}

	values := make([]storedValue, len(columns))
	scans := make([]any, len(columns))
	for i := range values {
		scans[i] = &values[i]
	}
	var result []jsvalue.Value
	for rows.Next() {
		if err := rows.Scan(scans...); err != nil {
			return nil, err
		}
		fields := make([]jsvalue.Field, len(columns))
		for i, name := range columns {
			fields[i] = jsvalue.Property(name, values[i].json())
		}
		result = append(result, jsvalue.Obj(fields...))
	}
	return result, rows.Err()
}
