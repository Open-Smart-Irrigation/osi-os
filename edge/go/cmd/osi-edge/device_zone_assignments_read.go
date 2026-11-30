package main

import (
	"database/sql"
	"errors"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"osi-edge/internal/auth"
	"osi-edge/internal/httpbody"
	"osi-edge/internal/jsvalue"
)

func init() {
	registerWithCatch("GET", "/api/devices/:deveui/zone-assignments", (*backend).getDeviceZoneAssignments,
		func(w http.ResponseWriter, err *jsvalue.JSError) {
			deviceZoneAssignmentsError(w, http.StatusInternalServerError, err.Message)
		})
}

func deviceZoneAssignmentsResponse(w http.ResponseWriter, status int, value jsvalue.Value) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	sendJSON(w, status, value)
}

func deviceZoneAssignmentsError(w http.ResponseWriter, status int, message string) {
	deviceZoneAssignmentsResponse(w, status, jsvalue.Obj(jsvalue.Property("error", jsvalue.Str(message))))
}

// The inline verifier consumes the first two dot-separated parts. Adapt its
// token shape before sharing the signature and payload decoding machinery.
func (b *backend) deviceZoneAssignmentsPayload(header string) (jsvalue.Value, *auth.AuthError) {
	if !strings.HasPrefix(header, "Bearer ") {
		return auth.VerifyBearerPayload(header, b.authSecret)
	}
	parts := strings.SplitN(header[7:], ".", 3)
	if len(parts) == 1 {
		return auth.VerifyBearerPayload(header, b.authSecret)
	}
	signature := jsvalue.Latin1(parts[1])
	if len(parts) == 3 {
		header = "Bearer " + parts[0] + "." + parts[1]
		// Whitespace before the second dot stays part of the signature.
		if jsvalue.Trim("x"+signature) != "x"+signature {
			header += "!"
		}
	} else {
		signature = strings.TrimPrefix(jsvalue.Trim("x"+signature), "x")
	}
	payload, failure := auth.VerifyBearerPayload(header, b.authSecret)
	// V8 first compares UTF-16 lengths, then timingSafeEqual compares the
	// buffers, throwing if a non-ASCII signature made the byte lengths differ.
	const signatureLength = 43 // unpadded base64url for a SHA-256 digest
	if failure != nil && failure.Status == 401 && failure.SignedPayload == nil &&
		utf8.RuneCountInString(signature) == signatureLength && len(signature) != signatureLength &&
		jsvalue.Trim(jsvalue.Latin1(parts[0])) != "" {
		return jsvalue.Value{}, &auth.AuthError{Status: 500, Message: "Input buffers must have the same byte length"}
	}
	return payload, failure
}

func (b *backend) getDeviceZoneAssignments(w http.ResponseWriter, r *http.Request, p params, _ httpbody.Body) {
	payload, failure := b.deviceZoneAssignmentsPayload(r.Header.Get("Authorization"))
	if failure != nil {
		status, message := failure.Status, failure.Message
		if failure.SignedPayload != nil {
			status = http.StatusInternalServerError
			if signedNullPayload(failure) {
				message = "Cannot read properties of null (reading 'exp')"
			} else {
				message = legacyConfigTokenError(jsvalue.DecodeUTF8(*failure.SignedPayload))
			}
		}
		deviceZoneAssignmentsError(w, status, message)
		return
	}
	if exp := payload.Get("exp"); exp.Truthy() && float64(time.Now().UnixMilli()) > exp.MustNumber() {
		deviceZoneAssignmentsError(w, http.StatusUnauthorized, "Token expired")
		return
	}
	userID := payload.Get("userId").MustNumber()
	deveui := upperTrim(p["deveui"])
	ctx := r.Context()

	deviceQuery := "SELECT deveui FROM devices WHERE deveui = ? AND user_id = ? AND deleted_at IS NULL"
	deviceArgs := []any{deveui, userID}
	if scopedAccess() {
		var uuid storedValue
		err := b.db.QueryRowContext(ctx, "SELECT user_uuid FROM users WHERE id = ?", userID).Scan(&uuid)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			deviceZoneAssignmentsError(w, http.StatusInternalServerError, zoneDBMessage(err))
			return
		}
		// Scoped reads are account-wide after the enabled-account check.
		if problem := b.assertEnabledAccount(ctx, uuid); problem != nil {
			deviceZoneAssignmentsError(w, problem.status, problem.message)
			return
		}
		deviceQuery = "SELECT deveui FROM devices WHERE deveui = ? AND deleted_at IS NULL"
		deviceArgs = []any{deveui}
	}
	err := b.db.QueryRowContext(ctx, deviceQuery, deviceArgs...).Scan(new(storedValue))
	if errors.Is(err, sql.ErrNoRows) {
		deviceZoneAssignmentsError(w, http.StatusNotFound, "Device not found")
		return
	}
	if err != nil {
		deviceZoneAssignmentsError(w, http.StatusInternalServerError, zoneDBMessage(err))
		return
	}

	// Preserve SQLite's result sequence and the storage class of each
	// column, including NULL names from orphaned assignments.
	rows, err := b.db.QueryContext(ctx,
		"SELECT wsz.zone_id, iz.name AS zone_name FROM weather_station_zones wsz LEFT JOIN irrigation_zones iz ON iz.id = wsz.zone_id WHERE wsz.deveui = ?",
		deveui)
	if err != nil {
		deviceZoneAssignmentsError(w, http.StatusInternalServerError, zoneDBMessage(err))
		return
	}
	defer rows.Close()
	var assignments []jsvalue.Value
	for rows.Next() {
		var zoneID, zoneName storedValue
		if err := rows.Scan(&zoneID, &zoneName); err != nil {
			deviceZoneAssignmentsError(w, http.StatusInternalServerError, zoneDBMessage(err))
			return
		}
		assignments = append(assignments, jsvalue.Obj(
			jsvalue.Property("zone_id", zoneID.json()),
			jsvalue.Property("zone_name", zoneName.json()),
		))
	}
	if err := rows.Err(); err != nil {
		deviceZoneAssignmentsError(w, http.StatusInternalServerError, zoneDBMessage(err))
		return
	}
	deviceZoneAssignmentsResponse(w, http.StatusOK, jsvalue.Arr(assignments...))
}
