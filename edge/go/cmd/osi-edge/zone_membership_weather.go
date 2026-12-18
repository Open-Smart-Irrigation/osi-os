package main

// PUT /api/devices/:deveui/zone-assignments replaces a weather station's zone
// set. Legacy access runs s2120-zones-put-auth-fn over osi-device-commands
// replaceLocalWeatherStationZones; scoped access runs
// scoped-weather-zone-assign-router, which keeps out-of-scope assignments.

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"math"
	"net/http"
	"os"
	"slices"
	"strings"
	"time"

	"osi-edge/internal/auth"
	"osi-edge/internal/httpbody"
	"osi-edge/internal/jsvalue"
)

func init() {
	registerWithCatch("PUT", "/api/devices/:deveui/zone-assignments", (*backend).putDeviceZoneAssignments,
		func(w http.ResponseWriter, err *jsvalue.JSError) {
			deviceZoneAssignmentsError(w, http.StatusInternalServerError, err.Message)
		})
}

func (b *backend) putDeviceZoneAssignments(w http.ResponseWriter, r *http.Request, p params, request httpbody.Body) {
	b.writes.RLock()
	defer b.writes.RUnlock()
	deveui := upperTrim(p["deveui"])
	if scopedAccess() {
		b.putScopedZoneAssignments(w, r, deveui, request.Value)
		return
	}
	payload, failure := b.deviceZoneAssignmentsPayload(r.Header.Get("Authorization"))
	if failure != nil {
		status, text := failure.Status, failure.Message
		if failure.SignedPayload != nil {
			status = http.StatusInternalServerError
			if signedNullPayload(failure) {
				text = "Cannot read properties of null (reading 'exp')"
			} else {
				text = legacyConfigTokenError(jsvalue.DecodeUTF8(*failure.SignedPayload))
			}
		}
		deviceZoneAssignmentsError(w, status, text)
		return
	}
	if exp := payload.Get("exp"); exp.Truthy() && float64(time.Now().UnixMilli()) > exp.MustNumber() {
		deviceZoneAssignmentsError(w, http.StatusUnauthorized, "Token expired")
		return
	}
	userID := payload.Get("userId").MustNumber()
	raw := request.Value.Get("zone_ids")
	if raw.Kind != jsvalue.Array {
		deviceZoneAssignmentsError(w, 400, "zone_ids must be an array")
		return
	}
	ids := make([]float64, len(raw.List))
	for i, value := range raw.List {
		ids[i] = value.MustNumber()
	}
	if slices.ContainsFunc(ids, notZoneInteger) {
		deviceZoneAssignmentsError(w, 400, "zone_ids must contain only integers")
		return
	}

	ctx := r.Context()
	fail := func(err error) { deviceZoneAssignmentsError(w, 500, zoneDBMessage(err)) }
	err := b.db.QueryRowContext(ctx, "SELECT deveui FROM devices WHERE deveui=? AND user_id=? AND type_id=? AND deleted_at IS NULL",
		deveui, userID, membershipWeatherStation).Scan(new(storedValue))
	if errors.Is(err, sql.ErrNoRows) {
		deviceZoneAssignmentsError(w, 404, "Device not found")
		return
	}
	if err != nil {
		fail(err)
		return
	}
	var zones []jsvalue.Value
	if len(ids) != 0 {
		args := make([]any, 0, len(ids)+1)
		for _, id := range ids {
			args = append(args, id)
		}
		zones, err = queryZones(ctx, b.db, "SELECT zone_uuid FROM irrigation_zones WHERE id IN ("+
			membershipMarks(len(ids))+") AND user_id=? AND deleted_at IS NULL", append(args, userID)...)
		if err != nil {
			fail(err)
			return
		}
	}
	if len(zones) != len(ids) {
		deviceZoneAssignmentsError(w, 400, "One or more zones not found")
		return
	}
	runtime, uuids, problem := localWeatherRequest(deveui, zones)
	if problem != "" {
		deviceZoneAssignmentsError(w, 500, problem)
		return
	}
	var version float64
	err = b.db.withImmediateTx(ctx, func(tx *farmConn) (err error) {
		defer jsvalue.CatchConversion(&err)
		version, err = replaceWeatherZones(ctx, tx, deveui, runtime, uuids, nil)
		return err
	})
	if err != nil {
		fail(err)
		return
	}
	zoneIDs, names, err := b.weatherZoneLists(ctx, `SELECT wsz.zone_id, iz.name AS zone_name FROM weather_station_zones wsz
		JOIN irrigation_zones iz ON iz.id=wsz.zone_id WHERE wsz.deveui=? ORDER BY iz.zone_uuid`, deveui)
	if err != nil {
		fail(err)
		return
	}
	deviceZoneAssignmentsResponse(w, 200, jsvalue.Obj(jsvalue.Property("zone_ids", zoneIDs),
		jsvalue.Property("zone_names", names), jsvalue.Property("sync_version", jsvalue.Num(version))))
}

// notZoneInteger is !Number.isInteger.
func notZoneInteger(n float64) bool { return math.IsInf(n, 0) || n != math.Trunc(n) }

func membershipMarks(n int) string { return strings.TrimSuffix(strings.Repeat("?,", n), ",") }

// localWeatherRequest is the input checks of replaceLocalWeatherStationZones:
// the trusted gateway and the sorted, unique, canonical zone UUIDs.
func localWeatherRequest(deveui string, zones []jsvalue.Value) (string, []string, string) {
	if !hex16.MatchString(deveui) {
		return "", nil, "device_eui must be an EUI-64"
	}
	runtime := upperTrim(os.Getenv("DEVICE_EUI"))
	if !hex16.MatchString(runtime) {
		return "", nil, "runtime gateway must be an EUI-64"
	}
	// rows.map(zone_uuid).sort() orders by String(value), before any trim.
	values := make([]jsvalue.Value, len(zones))
	for i, zone := range zones {
		values[i] = zone.Get("zone_uuid")
	}
	slices.SortStableFunc(values, func(a, b jsvalue.Value) int { return cmp.Compare(a.MustString(), b.MustString()) })
	uuids := make([]string, len(values))
	for i, value := range values {
		uuids[i] = jsvalue.Lower(jsvalue.Trim(value.OrEmpty().MustString()))
		if !membershipZoneUUID.MatchString(uuids[i]) {
			return "", nil, "zone_uuids must contain canonical UUIDs"
		}
	}
	for i := range uuids {
		if slices.Contains(uuids[:i], uuids[i]) {
			return "", nil, "zone_uuids must be unique"
		}
	}
	if !slices.IsSorted(uuids) {
		return "", nil, "zone_uuids must be sorted"
	}
	return runtime, uuids, ""
}

// replaceWeatherZones validates the station and zones, replaces the set
// and versions it in one transaction, which emits
// WEATHER_STATION_ZONES_REPLACED on a linked gateway.
func replaceWeatherZones(ctx context.Context, tx *farmConn, deveui, gateway string, uuids []string, command *localDelivery) (float64, error) {
	var typeID, owner, bound, deleted, version storedValue
	err := tx.QueryRowContext(ctx, `SELECT d.type_id,d.user_id,d.gateway_device_eui,CAST(d.deleted_at AS TEXT),
		COALESCE(s.sync_version,0) FROM devices d LEFT JOIN weather_station_zone_state s ON s.deveui=d.deveui
		WHERE d.deveui=? LIMIT 1`, deveui).Scan(&typeID, &owner, &bound, &deleted, &version)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && deleted.truthy()) {
		return 0, weatherMembershipRefusal("Weather station does not exist")
	}
	if err != nil {
		return 0, err
	}
	if !typeID.is(membershipWeatherStation) {
		return 0, weatherMembershipRefusal("Device is not a SENSECAP_S2120")
	}
	if jsvalue.Upper(bound.orString("")) != gateway {
		return 0, weatherMembershipRefusal("Weather station belongs to another gateway")
	}
	var rows []jsvalue.Value
	if len(uuids) != 0 {
		args := make([]any, 0, len(uuids)+1)
		for _, uuid := range uuids {
			args = append(args, uuid)
		}
		rows, err = queryZones(ctx, tx, "SELECT id,zone_uuid,user_id FROM irrigation_zones WHERE zone_uuid IN ("+
			membershipMarks(len(uuids))+") AND gateway_device_eui=? AND deleted_at IS NULL", append(args, gateway)...)
		if err != nil {
			return 0, err
		}
	}
	if len(rows) != len(uuids) || slices.ContainsFunc(rows, func(row jsvalue.Value) bool {
		return row.Get("user_id").MustNumber() != owner.number()
	}) {
		return 0, weatherMembershipRefusal("One or more zones are inaccessible")
	}
	if command != nil && version.number() != float64(command.base) {
		return 0, weatherMembershipRefusal("Assignment version changed")
	}
	ids := make(map[string]int64, len(rows))
	for _, row := range rows {
		ids[row.Get("zone_uuid").MustString()] = int64(row.Get("id").MustNumber())
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM weather_station_zones WHERE deveui=?", deveui); err != nil {
		return 0, err
	}
	for _, uuid := range uuids {
		if _, err := tx.ExecContext(ctx, "INSERT INTO weather_station_zones(deveui,zone_id) VALUES (?,?)", deveui, ids[uuid]); err != nil {
			return 0, err
		}
	}
	base := version.number()
	at := valveISO(eventTraceNow())
	if command != nil {
		at = command.stamp
	}
	if base == 0 {
		// The insert trigger advances 0 to 1.
		_, err = tx.ExecContext(ctx, `INSERT INTO weather_station_zone_state(deveui,sync_version,last_applied_at,updated_at)
			VALUES (?,0,?,?)`, deveui, at, at)
	} else {
		_, err = tx.ExecContext(ctx, "UPDATE weather_station_zone_state SET sync_version=?,last_applied_at=?,updated_at=? WHERE deveui=?",
			base+1, at, at, deveui)
	}
	return base + 1, err
}

func (b *backend) weatherZoneLists(ctx context.Context, query, deveui string) (jsvalue.Value, jsvalue.Value, error) {
	rows, err := queryZones(ctx, b.db, query, deveui)
	if err != nil {
		return jsvalue.Value{}, jsvalue.Value{}, err
	}
	ids := make([]jsvalue.Value, len(rows))
	names := make([]jsvalue.Value, len(rows))
	for i, row := range rows {
		ids[i], names[i] = row.Get("zone_id"), row.Get("zone_name")
	}
	return jsvalue.Arr(ids...), jsvalue.Arr(names...), nil
}

func (b *backend) putScopedZoneAssignments(w http.ResponseWriter, r *http.Request, deveui string, body jsvalue.Value) {
	refuse := func(status int, text string) {
		switch {
		case status == 404 && text == "zone not found":
			text = "Zone not found"
		case status == 404:
			text = "Device not found"
		case status == 403:
			text = "Forbidden"
		}
		respond(w, status, jsvalue.Property("error", jsvalue.Str(text)))
	}
	session, failure := b.zoneBearer(r)
	if failure != nil {
		refuse(cmp.Or(failure.Status, 500), failure.Message)
		return
	}
	ctx := r.Context()
	err := b.db.withImmediateTx(ctx, func(tx *farmConn) (err error) {
		defer jsvalue.CatchConversion(&err)
		return replaceScopedWeatherZones(ctx, tx, session, deveui, body)
	})
	var zoneIDs, names jsvalue.Value
	if err == nil {
		zoneIDs, names, err = b.weatherZoneLists(ctx, `SELECT wsz.zone_id, iz.name AS zone_name FROM weather_station_zones wsz
			LEFT JOIN irrigation_zones iz ON iz.id=wsz.zone_id WHERE wsz.deveui=? ORDER BY wsz.zone_id`, deveui)
	}
	if err != nil {
		status, text, _ := membershipError(err)
		refuse(status, text)
		return
	}
	respond(w, 200, jsvalue.Property("zone_ids", zoneIDs), jsvalue.Property("zone_names", names))
}

func replaceScopedWeatherZones(ctx context.Context, tx *farmConn, session auth.Session, deveui string, body jsvalue.Value) error {
	var actor, role storedValue
	err := tx.QueryRowContext(ctx, "SELECT user_uuid, role FROM users WHERE id=? AND username=? LIMIT 1",
		session.UserID, session.Username.MustString()).Scan(&actor, &role)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && !actor.truthy()) {
		return scheduleRefusal(401, "", "Unauthorized")
	}
	if err != nil {
		return err
	}
	refusal := func(problem *scopeProblem) error { return scheduleRefusal(problem.status, "", problem.message) }
	user, problem := assertFreshRole(ctx, tx, actor, role)
	if problem != nil {
		return refusal(problem)
	}
	if !scopeCanMutate(user.role) {
		return scheduleRefusal(403, "", "insufficient role")
	}
	raw := body.Get("zone_ids")
	if raw.Kind != jsvalue.Array {
		return scheduleRefusal(400, "", "zone_ids must be an array")
	}
	var requested []float64
	for _, value := range raw.List {
		if id := value.MustNumber(); !slices.Contains(requested, id) {
			requested = append(requested, id)
		}
	}
	if slices.ContainsFunc(requested, notZoneInteger) {
		return scheduleRefusal(400, "", "zone_ids must contain only integers")
	}
	if _, problem := assertFreshDeviceAccess(ctx, tx, actor, deveui); problem != nil {
		return refusal(problem)
	}
	scope, problem := zoneScopeKeys(ctx, tx, user, actor)
	if problem != nil {
		return refusal(problem)
	}
	rows, err := queryZones(ctx, tx, "SELECT zone_id FROM weather_station_zones WHERE deveui=?", deveui)
	if err != nil {
		return err
	}
	assigned := make(map[float64]bool, len(rows))
	for _, row := range rows {
		assigned[row.Get("zone_id").MustNumber()] = true
	}
	var add []float64
	for _, id := range requested {
		var zoneUUID storedValue
		err := tx.QueryRowContext(ctx, "SELECT zone_uuid FROM irrigation_zones WHERE id=? AND deleted_at IS NULL", id).Scan(&zoneUUID)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		found := err == nil && zoneUUID.truthy()
		// A full picker list may name assignments outside this account's scope.
		if assigned[id] && (!found || !scopeKeyHas(scope, zoneUUID)) {
			continue
		}
		if !found {
			return scheduleRefusal(404, "", "zone not found")
		}
		if _, problem := assertFreshZoneAccess(ctx, tx, actor, zoneUUID); problem != nil {
			return refusal(problem)
		}
		add = append(add, id)
	}
	var prior storedValue
	err = tx.QueryRowContext(ctx, "SELECT sync_version FROM weather_station_zone_state WHERE deveui=?", deveui).Scan(&prior)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	first := err != nil
	if _, err := tx.ExecContext(ctx, `DELETE FROM weather_station_zones WHERE deveui=? AND zone_id IN
		(SELECT id FROM irrigation_zones WHERE zone_uuid IN (
			SELECT zone_uuid FROM irrigation_zones WHERE user_id=? AND deleted_at IS NULL AND zone_uuid IS NOT NULL
			UNION SELECT zone_uuid FROM user_zone_assignments WHERE user_uuid=? AND deleted_at IS NULL))`,
		deveui, user.id, actor.arg()); err != nil {
		return err
	}
	for _, id := range add {
		if _, err := tx.ExecContext(ctx, "INSERT OR IGNORE INTO weather_station_zones(deveui, zone_id) VALUES(?, ?)", deveui, id); err != nil {
			return err
		}
	}
	at := valveISO(eventTraceNow())
	if first {
		_, err = tx.ExecContext(ctx, `INSERT INTO weather_station_zone_state(deveui, sync_version, last_applied_at, updated_at)
			VALUES(?, 0, NULL, ?)`, deveui, at)
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE weather_station_zone_state SET sync_version = sync_version + 1,
		last_applied_at = NULL, updated_at = ? WHERE deveui = ?`, at, deveui)
	return err
}
