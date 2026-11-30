package main

import (
	"database/sql"
	"errors"
	"net/http"
	"time"

	"osi-edge/internal/auth"
	"osi-edge/internal/httpbody"
	"osi-edge/internal/jsdate"
	"osi-edge/internal/jsvalue"
)

const recentActuationsPath = "/api/irrigation/recent-actuations"
const recentActuationsLimit = 50
const recentActuationGrace = 30 * time.Minute

func init() {
	register("GET", "/api/irrigation/recent-actuations", (*backend).recentActuations)
}

func recentActuationsSecret() (string, error) {
	if secret := configuredAuthSecret(); secret != "" {
		return secret, nil
	}
	if _, secret := existingAuthSecret(authSecretPaths()); secret != "" {
		return secret, nil
	}
	return "", errors.New("AUTH_TOKEN_SECRET or JWT_SECRET must be configured")
}

func (b *backend) recentActuations(w http.ResponseWriter, r *http.Request, _ params, _ httpbody.Body) {
	session, failure := auth.VerifyBearer(r.Header.Get("Authorization"), time.Now().UnixMilli(), recentActuationsSecret)
	if failure != nil {
		if signedNullPayload(failure) {
			message(w, 500, nullPayloadMessage)
		} else {
			message(w, failure.Status, failure.Message)
		}
		return
	}

	// The first lookup is the SQLite node's literal SQL in both modes.
	if err := legacyUserLookupError(session); err != nil {
		deviceAPISQLFailure(w, err)
		return
	}
	ctx := r.Context()
	username := session.Username.MustString()
	var userID storedValue
	err := b.db.QueryRowContext(ctx, "SELECT id FROM users WHERE id = ? AND username = ?",
		legacyUserLookupID(session), username).Scan(&userID)
	if errors.Is(err, sql.ErrNoRows) {
		message(w, 401, "User not found")
		return
	}
	if err != nil {
		deviceAPISQLFailure(w, err)
		return
	}

	where := "WHERE d.user_id = ?"
	args := []any{userID.number()}
	if scopedAccess() {
		var uuid storedValue
		err := b.db.QueryRowContext(ctx, "SELECT user_uuid FROM users WHERE id = ? AND username = ? LIMIT 1",
			userID.number(), username).Scan(&uuid)
		if errors.Is(err, sql.ErrNoRows) || (err == nil && !uuid.truthy()) {
			message(w, 401, "Unauthorized")
			return
		}
		if err != nil {
			message(w, 500, zoneDBMessage(err))
			return
		}
		if problem := b.assertEnabledAccount(ctx, uuid); problem != nil {
			scopeRespond(w, problem)
			return
		}
		// The enabled-account check is the entire scoped read policy.
		where, args = "WHERE 1 = 1", nil
	}

	// Ordered migrations own the table. Every statement on this route is a read.
	rows, err := b.db.QueryContext(ctx, recentActuationsSelect+where+" ORDER BY vae.commanded_at DESC", args...)
	if err != nil {
		message(w, 500, zoneDBMessage(err))
		return
	}
	defer rows.Close()
	var selected []recentActuationRow
	for len(selected) < recentActuationsLimit && rows.Next() {
		var row recentActuationRow
		if err := rows.Scan(&row.expectation, &row.device, &row.zone, &row.command,
			&row.commanded, &row.duration, &row.expectedClose, &row.flow, &row.liters,
			&row.opened, &row.closed, &row.state, &row.cancelReason, &row.trigger,
			&row.transport, &row.deviceName, &row.zoneName, &row.result,
			&row.resultDetail, &row.applied); err != nil {
			message(w, 500, zoneDBMessage(err))
			return
		}
		if !row.reportOnly() {
			selected = append(selected, row)
		}
	}
	if err := rows.Err(); err != nil {
		message(w, 500, zoneDBMessage(err))
		return
	}
	if err := rows.Close(); err != nil {
		message(w, 500, zoneDBMessage(err))
		return
	}

	now := time.Now()
	generatedAt := timestamp()
	loc := dailyScheduleLocation()
	result := make([]jsvalue.Value, 0, len(selected))
	for _, row := range selected {
		result = append(result, row.wire(now, loc))
	}
	respond(w, 200, jsvalue.Property("generatedAt", jsvalue.Str(generatedAt)),
		jsvalue.Property("actuations", jsvalue.Arr(result...)))
}

const recentActuationsSelect = `
	SELECT vae.expectation_id, vae.device_eui, vae.zone_id, vae.command_id,
		vae.commanded_at, vae.commanded_duration_seconds, vae.expected_close_at,
		vae.flow_rate_lpm, vae.estimated_gross_liters, vae.observed_open_at,
		vae.observed_close_at, vae.reconciliation_state, vae.cancel_reason,
		vae.trigger, vae.transport_json, d.name, iz.name,
		ac.result, ac.result_detail, ac.applied_at
	FROM valve_actuation_expectations vae
	JOIN devices d ON d.deveui = vae.device_eui
	LEFT JOIN irrigation_zones iz ON iz.id = vae.zone_id
	LEFT JOIN applied_commands ac ON ac.command_id = vae.command_id
	`

type recentActuationRow struct {
	expectation, device, zone, command, commanded, duration, expectedClose storedValue
	flow, liters, opened, closed, state, cancelReason, trigger, transport  storedValue
	deviceName, zoneName, result, resultDetail, applied                    storedValue
}

// isReportOnlyExpectation keeps any non-null command ID. With a null ID,
// malformed transport or a non-null physical_run marker hides the row.
// A SQLite BLOB reaches the oracle as a Buffer with no physical_run property.
func (row recentActuationRow) reportOnly() bool {
	if row.command.notNull() || !row.transport.notNull() || row.transport.is("") {
		return false
	}
	if _, isBlob := row.transport.raw.([]byte); isBlob {
		return false
	}
	transport, err := jsvalue.Parse([]byte(row.transport.jsString()))
	if err != nil || transport.Kind != jsvalue.Object {
		return true
	}
	marker := transport.Get("physical_run")
	return marker.Kind != jsvalue.Undefined && marker.Kind != jsvalue.Null
}

func (row recentActuationRow) status(now time.Time, loc *time.Location) string {
	if row.state.is("CANCELLED") {
		return "CANCELLED"
	}
	if row.result.truthy() && jsvalue.Upper(row.result.jsString()) != "APPLIED" {
		return "COMMAND_FAILED"
	}
	if row.opened.truthy() && row.closed.truthy() {
		return "COMPLETED"
	}
	closeAt, valid := jsdate.Parse(row.expectedClose.jsString(), loc)
	timedOut := valid && now.UnixMilli() > closeAt.Add(recentActuationGrace).UnixMilli()
	if row.opened.truthy() {
		if timedOut {
			return "CLOSE_TIMEOUT"
		}
		return "RUNNING"
	}
	if timedOut {
		return "OPEN_TIMEOUT"
	}
	return "PENDING_OPEN"
}

func (row recentActuationRow) wire(now time.Time, loc *time.Location) jsvalue.Value {
	p := jsvalue.Property
	duration := 0.0
	if row.duration.truthy() {
		duration = row.duration.number()
	}
	numberOrNull := func(value storedValue) jsvalue.Value {
		if !value.notNull() {
			return jsvalue.Nil()
		}
		return jsvalue.Num(value.number())
	}
	return jsvalue.Obj(
		p("expectationId", row.expectation.json()),
		p("deviceEui", row.device.json()),
		p("deviceName", row.deviceName.orNull()),
		p("zoneId", row.zone.json()),
		p("zoneName", row.zoneName.orNull()),
		p("commandId", row.command.orNull()),
		p("commandedAt", row.commanded.json()),
		p("commandedDurationSeconds", jsvalue.Num(duration)),
		p("expectedCloseAt", row.expectedClose.json()),
		p("observedOpenAt", row.opened.orNull()),
		p("observedCloseAt", row.closed.orNull()),
		p("estimatedGrossLiters", numberOrNull(row.liters)),
		p("flowRateLpm", numberOrNull(row.flow)),
		p("reconciliationState", row.state.json()),
		p("cancelReason", row.cancelReason.orNull()),
		p("trigger", row.trigger.orNull()),
		p("commandResult", row.result.orNull()),
		p("commandResultDetail", row.resultDetail.orNull()),
		p("commandAppliedAt", row.applied.orNull()),
		p("status", jsvalue.Str(row.status(now, loc))),
	)
}
