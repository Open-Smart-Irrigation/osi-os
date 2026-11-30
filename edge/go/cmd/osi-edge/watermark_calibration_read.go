package main

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"net/http"
	"regexp"
	"strings"
	"time"

	"modernc.org/sqlite"

	"osi-edge/internal/auth"
	"osi-edge/internal/httpbody"
	"osi-edge/internal/jsvalue"
)

var watermarkCalibrationEUI = regexp.MustCompile("^[0-9A-F]{16}$")

var watermarkCalibrationFields = []string{
	"pullup_1_ohm", "pulldown_1_ohm", "series_fwd_1_ohm", "series_rev_1_ohm",
	"pullup_2_ohm", "pulldown_2_ohm", "series_fwd_2_ohm", "series_rev_2_ohm",
	"measured_at", "method", "worst_residual_pct", "notes",
}

func init() {
	registerWithCatch("GET", "/api/devices/:deveui/watermark/calibration", (*backend).getWatermarkCalibration,
		func(w http.ResponseWriter, err *jsvalue.JSError) {
			watermarkCalibrationError(w, 500, err.Message, "")
		})
}

func watermarkCalibrationError(w http.ResponseWriter, status int, message, code string) {
	codeValue := jsvalue.Nil()
	if code != "" {
		codeValue = jsvalue.Str(code)
	}
	respond(w, status,
		jsvalue.Property("message", jsvalue.Str(message)),
		jsvalue.Property("code", codeValue),
		jsvalue.Property("field", jsvalue.Nil()),
		jsvalue.Property("current_sync_version", jsvalue.Nil()),
	)
}

func watermarkCalibrationDBError(w http.ResponseWriter, err error) {
	message := zoneDBMessage(err)
	var code string
	var dbError *sqlite.Error
	if errors.As(err, &dbError) && strings.HasPrefix(message, "SQLITE_") {
		code, _, _ = strings.Cut(message, ": ")
	}
	watermarkCalibrationError(w, 500, message, code)
}

func (b *backend) watermarkCalibrationPayload(w http.ResponseWriter, header string) (jsvalue.Value, bool) {
	// The inline verifier destructures the first two parts. Keep the raw
	// header bytes for the shared verifier's Latin-1 decoding.
	wire := jsvalue.Latin1(header)
	var part, signature string
	if strings.HasPrefix(wire, "Bearer ") {
		token := jsvalue.Trim(wire[7:])
		var rest string
		part, rest, _ = strings.Cut(token, ".")
		signature, _, _ = strings.Cut(rest, ".")
		first, rawRest, hasDot := strings.Cut(header, ".")
		if hasDot {
			rawSignature, _, hasSuffix := strings.Cut(rawRest, ".")
			if hasSuffix {
				// A space before the ignored dot is part of the signature.
				if signature != jsvalue.Trim(signature) {
					rawSignature += "!"
				}
				header = first + "." + rawSignature
			}
		}
	}
	payload, failure := auth.VerifyBearerPayload(header, b.authSecret)
	if failure == nil {
		return payload, true
	}
	switch {
	case signedNullPayload(failure):
		watermarkCalibrationError(w, 500, "Cannot read properties of null (reading 'exp')", "")
	case failure.SignedPayload != nil:
		watermarkCalibrationError(w, 500, legacyConfigTokenError(jsvalue.DecodeUTF8(*failure.SignedPayload)), "")
	default:
		// The source compares the string length before comparing the UTF-8
		// buffers. A 43-character Latin-1 signature can have more UTF-8 bytes.
		if failure.Status == 401 && part != "" && len([]rune(signature)) == 43 && len(signature) != 43 {
			watermarkCalibrationError(w, 500, "Input buffers must have the same byte length", "ERR_CRYPTO_TIMING_SAFE_EQUAL_LENGTH")
			return jsvalue.Value{}, false
		}
		watermarkCalibrationError(w, failure.Status, failure.Message, "")
	}
	return jsvalue.Value{}, false
}

func (b *backend) watermarkCalibrationAccount(w http.ResponseWriter, ctx context.Context, userID float64) bool {
	var uuid storedValue
	err := b.db.QueryRowContext(ctx, "SELECT user_uuid FROM users WHERE id = ?", userID).Scan(&uuid)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		watermarkCalibrationDBError(w, err)
		return false
	}
	scope, err := b.resolveScope(ctx, uuid)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		watermarkCalibrationError(w, 403, "unknown user", "")
	case err != nil:
		watermarkCalibrationDBError(w, err)
	case scope.disabled:
		watermarkCalibrationError(w, 403, "account disabled", "")
	default:
		return true
	}
	return false
}

func (b *backend) getWatermarkCalibration(w http.ResponseWriter, r *http.Request, p params, _ httpbody.Body) {
	if r.Method != http.MethodGet {
		watermarkCalibrationError(w, 405, "Method not allowed", "method_not_allowed")
		return
	}
	payload, ok := b.watermarkCalibrationPayload(w, r.Header.Get("Authorization"))
	if !ok {
		return
	}
	if exp := payload.Get("exp"); exp.Truthy() && float64(time.Now().UnixMilli()) > exp.MustNumber() {
		watermarkCalibrationError(w, 401, "Token expired", "")
		return
	}
	userID := payload.Get("userId").MustNumber()
	ctx := r.Context()
	scoped := scopedAccess()
	if scoped && !b.watermarkCalibrationAccount(w, ctx, userID) {
		return
	}

	eui := jsvalue.Upper(jsvalue.Trim(p["deveui"]))
	if !watermarkCalibrationEUI.MatchString(eui) {
		watermarkCalibrationError(w, 400, "Invalid device EUI", "invalid_deveui")
		return
	}
	query := "SELECT deveui FROM devices WHERE UPPER(deveui) = ? AND type_id = 'DRAGINO_LSN50' AND deleted_at IS NULL"
	args := []any{eui}
	if !scoped {
		if math.IsNaN(userID) || math.IsInf(userID, 0) {
			watermarkCalibrationError(w, 401, "Unauthorized", "unauthorized")
			return
		}
		query += " AND user_id = ?"
		args = append(args, userID)
	}
	var key storedValue
	err := b.db.QueryRowContext(ctx, query, args...).Scan(&key)
	if errors.Is(err, sql.ErrNoRows) {
		watermarkCalibrationError(w, 404, "Device not found", "device_not_found")
		return
	}
	if err != nil {
		watermarkCalibrationDBError(w, err)
		return
	}

	version, calibration, err := b.readWatermarkCalibration(ctx, key)
	if err != nil {
		watermarkCalibrationDBError(w, err)
		return
	}
	respond(w, 200, jsvalue.Property("deveui", key.json()),
		jsvalue.Property("sync_version", version), jsvalue.Property("calibration", calibration))
}

func (b *backend) readWatermarkCalibration(ctx context.Context, key storedValue) (jsvalue.Value, jsvalue.Value, error) {
	rows, err := b.db.QueryContext(ctx, "SELECT * FROM watermark_calibrations WHERE deveui = ?", key.arg())
	if err != nil {
		return jsvalue.Value{}, jsvalue.Value{}, err
	}
	defer rows.Close()
	if !rows.Next() {
		return jsvalue.Num(0), jsvalue.Nil(), rows.Err()
	}
	columns, err := rows.Columns()
	if err != nil {
		return jsvalue.Value{}, jsvalue.Value{}, err
	}
	values := make([]storedValue, len(columns))
	dest := make([]any, len(columns))
	for i := range values {
		dest[i] = &values[i]
	}
	if err := rows.Scan(dest...); err != nil {
		return jsvalue.Value{}, jsvalue.Value{}, err
	}
	row := make(map[string]storedValue, len(columns))
	for i, column := range columns {
		row[column] = values[i]
	}
	// The source projects a fixed set of public fields and fills missing
	// coefficients and metadata with null, even on a legacy table.
	passthrough := func(column string) jsvalue.Value {
		if value, ok := row[column]; ok {
			return value.json()
		}
		return jsvalue.Value{} // JSON.stringify omits undefined.
	}
	version := passthrough("sync_version")
	if row["deleted_at"].truthy() {
		return version, jsvalue.Nil(), nil
	}
	fields := make([]jsvalue.Field, 0, len(watermarkCalibrationFields)+1)
	for _, name := range watermarkCalibrationFields {
		fields = append(fields, jsvalue.Property(name, row[name].json()))
	}
	fields = append(fields, jsvalue.Property("updated_at", passthrough("updated_at")))
	return version, jsvalue.Obj(fields...), nil
}
