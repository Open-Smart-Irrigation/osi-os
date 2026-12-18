package main

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"net/http"
	"strings"
	"time"

	"modernc.org/sqlite"

	"osi-edge/internal/auth"
	"osi-edge/internal/httpbody"
	"osi-edge/internal/jsvalue"
)

// PUT /api/devices/:deveui/{soil-moisture-depths,chameleon,chameleon/depth}:
// put-soil-depth-fn, put-chameleon-enabled-auth-fn and 8b93fa005d78e25f into
// bf93cd55db0eb57f, behind scoped-device-config-guard. None of them sends a
// downlink or contacts the cloud.

func init() {
	register("PUT", "/api/devices/:deveui/soil-moisture-depths", (*backend).putDeviceSoilDepths)
	register("PUT", "/api/devices/:deveui/chameleon", (*backend).putDeviceChameleonEnabled)
	register("PUT", "/api/devices/:deveui/chameleon/depth", (*backend).putDeviceChameleonDepths)
}

// deviceAccessCheck is a route's assertFreshDeviceAccess rule in the guard.
type deviceAccessCheck func(context.Context, storedValue, string) (scopeUser, *scopeProblem)

// assertSoilDepthAccess is assertFreshDeviceAccess with allowUnassignedOwner,
// which of these three routes only the soil depth route sets. A soil sensor in
// no zone stays open to an admin and to its owner; every other device follows
// the ordinary rule.
func (b *backend) assertSoilDepthAccess(ctx context.Context, userUUID storedValue, deveui string) (scopeUser, *scopeProblem) {
	var typeID, zoneID, owner storedValue
	err := b.db.QueryRowContext(ctx, `SELECT d.type_id, d.irrigation_zone_id, owner.user_uuid
		   FROM devices d LEFT JOIN users owner ON owner.id = d.user_id
		  WHERE d.deveui = ? AND d.deleted_at IS NULL`, deveui).Scan(&typeID, &zoneID, &owner)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return scopeUser{}, &scopeProblem{500, zoneDBMessage(err)}
	}
	soil := typeID.is("KIWI_SENSOR") || typeID.is("TEKTELIC_CLOVER") ||
		typeID.is("DRAGINO_LSN50") || typeID.is("DRAGINO_SDI12")
	if err != nil || zoneID.notNull() || !soil {
		return b.assertFreshDeviceAccess(ctx, userUUID, deveui)
	}
	user, problem := b.loadScopeUser(ctx, userUUID)
	if problem != nil {
		return user, problem
	}
	if user.disabled {
		return user, &scopeProblem{403, "account disabled"}
	}
	if user.role.is("admin") || scopeCanMutate(user.role) && owner.truthy() && storedStrictEqual(owner, userUUID) {
		return user, nil
	}
	return user, &scopeProblem{404, "device not found"}
}

// deviceSoilProblem is a refusal thrown inside put-soil-depth-fn's try. An
// empty code is answered as null.
type deviceSoilProblem struct {
	status     int
	text, code string
}

func (e *deviceSoilProblem) Error() string { return e.text }

func deviceSoilRespond(w http.ResponseWriter, status int, text, code string) {
	value := jsvalue.Nil()
	if code != "" {
		value = jsvalue.Str(code)
	}
	respond(w, status, jsvalue.Property("message", jsvalue.Str(text)), jsvalue.Property("code", value))
}

// deviceSoilFailure is put-soil-depth-fn's catch.
func deviceSoilFailure(w http.ResponseWriter, err error) {
	var problem *deviceSoilProblem
	if errors.As(err, &problem) {
		deviceSoilRespond(w, problem.status, problem.text, problem.code)
		return
	}
	text, code := zoneDBMessage(err), ""
	var dbError *sqlite.Error
	if errors.As(err, &dbError) && strings.HasPrefix(text, "SQLITE_") {
		code, _, _ = strings.Cut(text, ": ")
	}
	deviceSoilRespond(w, 500, text, code)
}

// deviceSoilDepthMap is the node's normalized object: the positive depths under
// their trimmed, lower-cased keys. A non-empty refusal is answered with 400;
// err is a conversion the node throws outside its try.
func deviceSoilDepthMap(raw jsvalue.Value) (normalized jsvalue.Value, refusal string, err error) {
	normalized = jsvalue.Obj()
	for _, field := range raw.Fields {
		value := field.Value
		if value.Kind == jsvalue.Undefined || value.Kind == jsvalue.Null ||
			value.Kind == jsvalue.String && len(value.Text) == 0 {
			continue
		}
		depth, err := value.CoerceNumber()
		if err != nil {
			return normalized, "", err
		}
		if depth == 0 {
			continue
		}
		if depth != math.Trunc(depth) || depth < 0 || depth > 1000 {
			return normalized, "Depths must be 0 or whole centimeters between 1 and 1000", nil
		}
		key := jsvalue.Value{Kind: jsvalue.String, Text: field.Key}.TrimmedString().LowerCase()
		// Assigning a number to "__proto__" stores nothing.
		if key.MustString() == "__proto__" {
			continue
		}
		normalized.Set(jsvalue.Field{Key: key.Text, Value: jsvalue.Num(depth)})
	}
	return normalized, "", nil
}

// deviceSoilRow is what the save branch reads from the device.
type deviceSoilRow struct {
	id, typeID, profile, layout, version storedValue
}

// deviceSoilTensiomark is the node's choice of the SDI-12 helper.
func (row deviceSoilRow) tensiomark() bool {
	if !row.typeID.is("DRAGINO_SDI12") {
		return false
	}
	if row.profile.is("TENSIOMARK") {
		return true
	}
	layout, ok := sdi12Parsed(row.layout.json())
	return ok && sdi12Is(layout.Get("kind"), "tensiomark")
}

func (b *backend) putDeviceSoilDepths(w http.ResponseWriter, r *http.Request, p params, body httpbody.Body) {
	if !b.deviceConfigGuard(w, r, p, "/soil-moisture-depths", b.assertSoilDepthAccess) {
		return
	}
	// Behind the scoped guard the node neither verifies the token again nor
	// filters by owner, so an assigned non-owner may save.
	guarded := scopedAccess()
	var session auth.Session
	if !guarded {
		var ok bool
		if session, ok = b.deviceSensorSession(w, r); !ok {
			return
		}
	}
	deveui := upperTrim(p["deveui"])
	if deveui == "" {
		message(w, 400, "Device EUI is required")
		return
	}
	depths := body.Value.Get("soilMoistureProbeDepths")
	rawDepths := jsvalue.Obj()
	if depths.Kind == jsvalue.Object {
		rawDepths = depths
	}
	normalized, refusal, err := deviceSoilDepthMap(rawDepths)
	if err != nil {
		deviceAPICoercionFailure(w)
		return
	}
	if refusal != "" {
		message(w, 400, refusal)
		return
	}

	where, args := "d.deveui = ?", []any{deveui}
	if !guarded {
		owner, ownerArgs := sqliteNumberText(session.UserID)
		where, args = where+" AND d.user_id = "+owner, append(args, ownerArgs...)
	}
	ctx := r.Context()
	var eui, name, typeID, zoneID, zoneUUID, gateway, version, deleted, profile, layout storedValue
	// One transaction, so the returned row is the one this request wrote and a
	// failure leaves nothing behind.
	err = b.db.withImmediateTx(ctx, func(conn *farmConn) error {
		var row deviceSoilRow
		err := conn.QueryRowContext(ctx, "SELECT d.id, d.type_id, d.sdi12_probe_profile, d.sdi12_channel_layout_json, "+
			"d.sync_version FROM devices d WHERE "+where+" AND d.deleted_at IS NULL LIMIT 1", args...).
			Scan(&row.id, &row.typeID, &row.profile, &row.layout, &row.version)
		if err != nil {
			return err
		}
		if row.tensiomark() {
			if depths.Kind != jsvalue.Object {
				return &deviceSoilProblem{400, "Soil depths must be an object", ""}
			}
			if err := deviceSoilSaveTensiomark(ctx, conn, deveui, row, rawDepths); err != nil {
				return err
			}
		} else {
			text, err := jsvalue.Stringify(normalized)
			if err != nil {
				return err
			}
			if _, err := conn.ExecContext(ctx, "UPDATE devices SET soil_moisture_probe_depths_json = ?, "+
				"soil_moisture_probe_depths_configured = 1, updated_at = ?, "+
				"sync_version = COALESCE(sync_version, 0) + 1 WHERE id = ?",
				string(text), timestamp(), row.id.arg()); err != nil {
				return err
			}
		}
		return conn.QueryRowContext(ctx, "SELECT d.deveui, d.name, d.type_id, d.irrigation_zone_id, iz.zone_uuid, "+
			"d.gateway_device_eui, d.sync_version, d.deleted_at, d.sdi12_probe_profile, d.sdi12_channel_layout_json "+
			"FROM devices d LEFT JOIN irrigation_zones iz ON iz.id = d.irrigation_zone_id WHERE d.id = ? LIMIT 1",
			row.id.arg()).Scan(&eui, &name, &typeID, &zoneID, &zoneUUID, &gateway, &version, &deleted, &profile, &layout)
	})
	if errors.Is(err, sql.ErrNoRows) {
		message(w, 404, "Device not found")
		return
	}
	if err != nil {
		deviceSoilFailure(w, err)
		return
	}

	number := 0.0
	if version.truthy() {
		number = version.number()
	}
	f := jsvalue.Property
	fields := []jsvalue.Field{
		f("deveui", eui.json()),
		f("name", name.json()),
		f("type_id", typeID.json()),
		f("irrigation_zone_id", zoneID.orNull()),
		f("irrigation_zone_uuid", zoneUUID.orNull()),
		f("gateway_device_eui", gateway.orNull()),
		f("sync_version", jsvalue.Num(number)),
		f("deleted_at", deleted.orNull()),
		// The request's normalized map, also where the Tensiomark branch stored
		// its own projection.
		f("soil_moisture_probe_depths_json", normalized),
		f("soil_moisture_probe_depths_configured", jsvalue.Num(1)),
	}
	if profile.is("TENSIOMARK") {
		parsed, err := jsvalue.Parse([]byte(layout.jsString()))
		if err != nil {
			deviceSoilFailure(w, err)
			return
		}
		fields = append(fields, f("sdi12_channel_layout_json", parsed))
	}
	respond(w, 200, fields...)
}

// deviceChameleonFlag is parseChameleonEnabled.
func deviceChameleonFlag(value jsvalue.Value) (int, bool) {
	switch value.Kind {
	case jsvalue.Boolean:
		if value.Bool {
			return 1, true
		}
		return 0, true
	case jsvalue.Number:
		if value.Num == 1 {
			return 1, true
		}
		return 0, value.Num == 0
	case jsvalue.String:
		switch jsvalue.Lower(jsvalue.Trim(value.MustString())) {
		case "true", "1":
			return 1, true
		case "false", "0":
			return 0, true
		}
	}
	return 0, false
}

func (b *backend) putDeviceChameleonEnabled(w http.ResponseWriter, r *http.Request, p params, body httpbody.Body) {
	if !b.deviceSensorGuard(w, r, p, "/chameleon") {
		return
	}
	// The node verifies the token in both modes, inside its own try.
	session, failure := auth.VerifyBearer(r.Header.Get("Authorization"), time.Now().UnixMilli(), b.authSecret)
	if failure != nil {
		status, text := failure.Status, failure.Message
		if signedNullPayload(failure) {
			status, text = 500, nullPayloadMessage
		}
		message(w, status, text)
		return
	}
	deveui := upperTrim(p["deveui"])
	if deveui == "" {
		message(w, 400, "Missing deveui")
		return
	}
	// parseBody also reads a text body that holds a JSON object.
	value := body.Value
	if value.Kind == jsvalue.String {
		if parsed, err := jsvalue.Parse([]byte(value.MustString())); err == nil {
			value = parsed
		}
	}
	enabled, ok := deviceChameleonFlag(value.Get("enabled"))
	if !ok {
		message(w, 400, "enabled must be a boolean, 1, 0, 'true', 'false', '1', or '0'")
		return
	}
	// The owner filter stays with scoped access on: a zone grant is not enough.
	owner, ownerArgs := sqliteNumberText(session.UserID)
	result, err := b.db.ExecContext(r.Context(), "UPDATE devices SET chameleon_enabled = ?, "+
		"updated_at = strftime('%Y-%m-%dT%H:%M:%fZ','now'), sync_version = COALESCE(sync_version, 0) + 1 "+
		"WHERE deveui = ? AND user_id = "+owner+" AND type_id = 'DRAGINO_LSN50' AND deleted_at IS NULL",
		append([]any{enabled, deveui}, ownerArgs...)...)
	var changed int64
	if err == nil {
		changed, err = result.RowsAffected()
	}
	switch {
	case err != nil:
		message(w, 500, zoneDBMessage(err))
	case changed == 0:
		message(w, 404, "Device not found")
	default:
		respond(w, 200, jsvalue.Property("deveui", jsvalue.Str(deveui)),
			jsvalue.Property("chameleon_enabled", jsvalue.Num(float64(enabled))))
	}
}

// deviceChameleonDepth is parseDepthCm: null, or a number of centimetres above
// zero and at most 1000, rounded to two decimals. The refusal is the node's.
func deviceChameleonDepth(label string, value jsvalue.Value) (any, string) {
	var depth float64
	trimmed := ""
	if value.Kind == jsvalue.String {
		trimmed = jsvalue.Trim(value.MustString())
	}
	switch {
	case value.Kind == jsvalue.Null:
		return nil, ""
	case value.Kind == jsvalue.Number:
		depth = value.Num
	case trimmed != "":
		depth = jsvalue.Str(trimmed).MustNumber()
	default:
		return nil, label + " must be a finite number or null"
	}
	if math.IsNaN(depth) || math.IsInf(depth, 0) {
		return nil, label + " must be a finite number or null"
	}
	if depth <= 0 || depth > 1000 {
		return nil, label + " must be greater than 0 and no more than 1000 cm, or null"
	}
	return math.Round(depth*100) / 100, ""
}

func (b *backend) putDeviceChameleonDepths(w http.ResponseWriter, r *http.Request, p params, body httpbody.Body) {
	if !b.deviceSensorGuard(w, r, p, "/chameleon/depth") {
		return
	}
	// Neither node's response node adds headers, as dendro-ref-tree-fn's.
	session, failure := auth.VerifyBearer(r.Header.Get("Authorization"), time.Now().UnixMilli(), b.authSecret)
	if failure != nil {
		status, text := failure.Status, failure.Message
		// A thrown TypeError carries no statusCode, and this node's default is 401.
		switch {
		case signedNullPayload(failure):
			status, text = 401, nullPayloadMessage
		case failure.Coercion:
			status = 401
		}
		deviceSensorTreeError(w, status, text)
		return
	}
	deveui := upperTrim(p["deveui"])
	if deveui == "" {
		deviceSensorTreeError(w, 400, "missing deveui")
		return
	}
	var sets []string
	var args []any
	for _, probe := range []struct{ key, label, column string }{
		{"chameleonSwt1DepthCm", "SWT1 depth", "chameleon_swt1_depth_cm"},
		{"chameleonSwt2DepthCm", "SWT2 depth", "chameleon_swt2_depth_cm"},
		{"chameleonSwt3DepthCm", "SWT3 depth", "chameleon_swt3_depth_cm"},
	} {
		value := body.Value.Get(probe.key)
		if value.Kind == jsvalue.Undefined {
			continue
		}
		depth, refusal := deviceChameleonDepth(probe.label, value)
		if refusal != "" {
			deviceSensorTreeError(w, 400, refusal)
			return
		}
		sets, args = append(sets, probe.column+" = ?"), append(args, depth)
	}
	if len(sets) == 0 {
		deviceSensorTreeError(w, 400, "No depth fields supplied")
		return
	}
	sets = append(sets, "sync_version = COALESCE(sync_version, 0) + 1",
		"updated_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')")
	result, err := b.db.ExecContext(r.Context(), "UPDATE devices SET "+strings.Join(sets, ", ")+
		" WHERE UPPER(deveui) = ? AND user_id = ? AND deleted_at IS NULL", append(args, deveui, session.UserID)...)
	var changed int64
	if err == nil {
		changed, err = result.RowsAffected()
	}
	switch {
	case err != nil:
		deviceSensorTreeError(w, 500, zoneDBMessage(err))
	case changed == 0:
		deviceSensorTreeError(w, 404, "Device not found")
	default:
		deviceSensorTreeRespond(w, 200, jsvalue.Property("ok", jsvalue.Bool(true)))
	}
}
