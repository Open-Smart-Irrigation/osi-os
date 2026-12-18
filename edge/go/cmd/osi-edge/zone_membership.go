package main

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"net/http"
	"os"
	"strconv"

	"osi-edge/internal/auth"
	"osi-edge/internal/httpbody"
	"osi-edge/internal/jsvalue"
)

// PUT and DELETE /api/irrigation-zones/:id/devices/:deveui. Scoped access runs
// routes.js scopedDeviceAssign/scopedDeviceUnassign; otherwise the legacy
// chains run deviceAssign/deviceUnassign (osi-irrigation-policy). Both end in
// one lifecycle transaction. A valve clearing plan is stored for the valve
// tick; these routes never send it.
func init() {
	register("PUT", "/api/irrigation-zones/:id/devices/:deveui", (*backend).assignZoneDevice)
	register("DELETE", "/api/irrigation-zones/:id/devices/:deveui", (*backend).unassignZoneDevice)
}

const membershipWeatherStation = "SENSECAP_S2120"

func (b *backend) assignZoneDevice(w http.ResponseWriter, r *http.Request, p params, _ httpbody.Body) {
	b.writes.RLock()
	defer b.writes.RUnlock()
	if scopedAccess() {
		b.assignScopedZoneDevice(w, r, p)
		return
	}
	_, userID, ok := b.membershipLegacyUser(w, r)
	if !ok {
		return
	}
	zoneID, eui, ok := membershipPath(w, p)
	if !ok {
		return
	}
	ctx := r.Context()
	var zoneGateway storedValue
	err := b.db.QueryRowContext(ctx, `SELECT gateway_device_eui FROM irrigation_zones
		WHERE id=? AND user_id=? AND deleted_at IS NULL LIMIT 1`,
		sqliteNumberLiteral(zoneID), sqliteNumberLiteral(float64(userID))).Scan(&zoneGateway)
	if errors.Is(err, sql.ErrNoRows) {
		message(w, 404, "Zone not found or access denied")
		return
	}
	if err != nil {
		deviceAPISQLFailure(w, err)
		return
	}
	var found int64
	err = b.db.QueryRowContext(ctx, "SELECT 1 FROM devices WHERE deveui=? AND user_id=? LIMIT 1", eui, userID).Scan(&found)
	if errors.Is(err, sql.ErrNoRows) {
		message(w, 404, "Device not found or access denied")
		return
	}
	if err != nil {
		deviceAPISQLFailure(w, err)
		return
	}
	gateway := jsvalue.Upper(cmp.Or(os.Getenv("DEVICE_EUI"), "UNKNOWN"))
	if zoneGateway.truthy() {
		gateway = zoneGateway.jsString()
	}
	outcome, err := b.changeZoneMembership(ctx, zoneMembership{
		assign: true, eui: eui, zoneID: zoneID, gateway: upperTrim(gateway), owned: true, owner: userID,
	})
	if err != nil {
		membershipLegacyFailure(w, err)
		return
	}
	prop := jsvalue.Property
	respond(w, outcome.status(), prop("message", jsvalue.Str("Device assigned to zone successfully")),
		prop("deveui", jsvalue.Str(eui)), prop("irrigation_zone_id", jsvalue.Num(zoneID)),
		prop("gateway_device_eui", outcome.gateway.orNull()),
		prop("sync_version", zoneNumberOrZero(outcome.version.json())), prop("deleted_at", jsvalue.Nil()))
}

func (b *backend) unassignZoneDevice(w http.ResponseWriter, r *http.Request, p params, _ httpbody.Body) {
	b.writes.RLock()
	defer b.writes.RUnlock()
	if scopedAccess() {
		b.unassignScopedZoneDevice(w, r, p)
		return
	}
	session, userID, ok := b.membershipLegacyUser(w, r)
	if !ok {
		return
	}
	zoneID, eui, ok := membershipPath(w, p)
	if !ok {
		return
	}
	ctx := r.Context()
	pair, err := b.membershipIsWeatherStation(ctx, eui)
	if err != nil {
		membershipLegacyFailure(w, err)
		return
	}
	change := zoneMembership{eui: eui, zoneID: zoneID, owned: true, owner: userID, weatherPair: pair}
	if pair {
		username := session.Username.OrEmpty().MustString()
		change.authorize = func(ctx context.Context, tx *farmConn) error {
			var id, disabled storedValue
			err := tx.QueryRowContext(ctx, "SELECT id, CAST(disabled_at AS TEXT) FROM users WHERE id=? AND username=? LIMIT 1",
				userID, username).Scan(&id, &disabled)
			if errors.Is(err, sql.ErrNoRows) || (err == nil && disabled.truthy()) {
				return scheduleRefusal(401, "", "Unauthorized")
			}
			return err
		}
	}
	outcome, err := b.changeZoneMembership(ctx, change)
	if err != nil {
		membershipLegacyFailure(w, err)
		return
	}
	membershipRemoved(w, eui, pair, outcome)
}

// membershipLegacyUser is assign-device-auth/unassign-device-auth and the
// user lookup behind it.
func (b *backend) membershipLegacyUser(w http.ResponseWriter, r *http.Request) (auth.Session, int64, bool) {
	session, failure := b.zoneBearer(r)
	if failure != nil {
		zoneLegacyAuthFailure(w, failure)
		return session, 0, false
	}
	if err := legacyUserLookupError(session); err != nil {
		deviceAPISQLFailure(w, err)
		return session, 0, false
	}
	var id int64
	err := b.db.QueryRowContext(r.Context(), "SELECT id FROM users WHERE id=? AND username=?",
		legacyUserLookupID(session), session.Username.MustString()).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		message(w, 401, "User not found")
		return session, 0, false
	}
	if err != nil {
		deviceAPISQLFailure(w, err)
		return session, 0, false
	}
	return session, id, true
}

// membershipPath is parseInt(params.id, 10) and the upper-cased DevEUI.
func membershipPath(w http.ResponseWriter, p params) (float64, string, bool) {
	zoneID, err := strconv.ParseFloat(zoneIDPrefix.FindString(jsvalue.Trim(p["id"])), 64)
	if err != nil {
		message(w, 400, "Invalid zone ID")
		return 0, "", false
	}
	eui := upperTrim(p["deveui"])
	if eui == "" {
		message(w, 400, "Device EUI is required")
		return 0, "", false
	}
	return zoneID, eui, true
}

func (b *backend) membershipIsWeatherStation(ctx context.Context, eui string) (bool, error) {
	var typeID storedValue
	err := b.db.QueryRowContext(ctx, "SELECT type_id FROM devices WHERE UPPER(deveui)=UPPER(?) AND deleted_at IS NULL", eui).Scan(&typeID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	return jsvalue.Upper(typeID.orString("")) == membershipWeatherStation, nil
}

// membershipRemoved answers both unassign routes. Only a weather station can
// keep a primary zone after leaving the selected one.
func membershipRemoved(w http.ResponseWriter, eui string, pair bool, outcome membershipOutcome) {
	zone := jsvalue.Nil()
	if pair && outcome.zone.notNull() {
		zone = jsvalue.Num(outcome.zone.number())
	}
	prop := jsvalue.Property
	respond(w, outcome.status(), prop("message", jsvalue.Str("Device removed from zone successfully")),
		prop("deveui", jsvalue.Str(eui)), prop("irrigation_zone_id", zone),
		prop("gateway_device_eui", outcome.gateway.orNull()),
		prop("sync_version", zoneNumberOrZero(outcome.version.json())), prop("deleted_at", jsvalue.Nil()),
		prop("clear_results", jsvalue.Arr(outcome.clears...)))
}

// membershipError is the status, message and reason the lifecycle routes read
// from a thrown error.
func membershipError(err error) (int, string, string) {
	var refusal *scheduleError
	if errors.As(err, &refusal) {
		return refusal.status, refusal.message, cmp.Or(refusal.code, "lifecycle_error")
	}
	var exception *jsvalue.JSError
	if errors.As(err, &exception) {
		return 500, exception.Message, "lifecycle_error"
	}
	if errors.Is(err, errPlanControlMalformed) {
		return 500, err.Error(), "conditional_control_malformed"
	}
	text := zoneDBMessage(err)
	reason := jsErrorCode(text)
	if reason == "write_failed" {
		reason = "lifecycle_error"
	}
	return 500, text, reason
}

func membershipLegacyFailure(w http.ResponseWriter, err error) {
	status, text, reason := membershipError(err)
	respond(w, status, jsvalue.Property("message", jsvalue.Str(text)), jsvalue.Property("reason", jsvalue.Str(reason)))
}

// membershipScopedFailure hides not-found and forbidden detail and has no
// reason field.
func membershipScopedFailure(w http.ResponseWriter, err error) {
	status, text, _ := membershipError(err)
	message(w, status, (&scopeProblem{status, text}).publicMessage())
}

type membershipActor struct {
	id       int64
	username string
	uuid     storedValue
	zoneUUID storedValue
}

// scopedMembershipGuard is what both scoped routers check before their own
// work: a fresh writing role, the request shape and access to the zone.
func (b *backend) scopedMembershipGuard(w http.ResponseWriter, r *http.Request, p params) (membershipActor, float64, string, bool) {
	var none membershipActor
	session, failure := b.zoneBearer(r)
	if failure != nil {
		message(w, cmp.Or(failure.Status, 500), failure.Message)
		return none, 0, "", false
	}
	ctx := r.Context()
	found, err := b.zoneAccount(ctx, session, session.UserID)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && !found.uuid.truthy()) {
		message(w, 401, "Unauthorized")
		return none, 0, "", false
	}
	if err != nil {
		membershipScopedFailure(w, err)
		return none, 0, "", false
	}
	refuse := func(problem *scopeProblem) (membershipActor, float64, string, bool) {
		message(w, problem.status, problem.publicMessage())
		return none, 0, "", false
	}
	user, problem := assertFreshRole(ctx, b.db, found.uuid, found.role)
	if problem != nil {
		return refuse(problem)
	}
	if !scopeCanMutate(user.role) {
		return refuse(&scopeProblem{403, "insufficient role"})
	}
	zoneID, valid := zoneIntegerID(p["id"])
	eui := upperTrim(p["deveui"])
	if !valid || eui == "" {
		return refuse(&scopeProblem{400, "Invalid assignment request"})
	}
	zoneUUID, ok := b.resolveZoneUUIDByID(ctx, zoneID)
	if !ok {
		return refuse(&scopeProblem{404, "zone not found"})
	}
	if _, problem := assertFreshZoneAccess(ctx, b.db, found.uuid, zoneUUID); problem != nil {
		return refuse(problem)
	}
	return membershipActor{found.id, session.Username.MustString(), found.uuid, zoneUUID}, zoneID, eui, true
}

// scopedMembershipGrants repeats the guard's grants inside the write
// transaction, so a role, account or zone grant change refuses the write.
// device is empty for an assignment, which only needs the device to be free.
func scopedMembershipGrants(actor membershipActor, device string) func(context.Context, *farmConn) error {
	return func(ctx context.Context, tx *farmConn) error {
		var uuid, role storedValue
		err := tx.QueryRowContext(ctx, "SELECT user_uuid, role FROM users WHERE id=? AND username=? LIMIT 1",
			actor.id, actor.username).Scan(&uuid, &role)
		if errors.Is(err, sql.ErrNoRows) || (err == nil && !uuid.truthy()) {
			return scheduleRefusal(401, "", "Unauthorized")
		}
		if err != nil {
			return err
		}
		user, problem := assertFreshRole(ctx, tx, uuid, role)
		if problem != nil {
			return scheduleRefusal(problem.status, "", problem.message)
		}
		if !scopeCanMutate(user.role) {
			return scheduleRefusal(403, "", "insufficient role")
		}
		if _, problem := assertFreshZoneAccess(ctx, tx, uuid, actor.zoneUUID); problem != nil {
			return scheduleRefusal(problem.status, "", problem.message)
		}
		if device != "" {
			if _, problem := assertFreshDeviceAccess(ctx, tx, uuid, device); problem != nil {
				return scheduleRefusal(problem.status, "", problem.message)
			}
		}
		return nil
	}
}

func (b *backend) assignScopedZoneDevice(w http.ResponseWriter, r *http.Request, p params) {
	actor, zoneID, eui, ok := b.scopedMembershipGuard(w, r, p)
	if !ok {
		return
	}
	ctx := r.Context()
	prop := jsvalue.Property
	var current storedValue
	err := b.db.QueryRowContext(ctx, "SELECT irrigation_zone_id FROM devices WHERE UPPER(deveui)=UPPER(?) AND deleted_at IS NULL",
		eui).Scan(&current)
	if errors.Is(err, sql.ErrNoRows) {
		message(w, 404, "Device not found")
		return
	}
	if err != nil {
		membershipScopedFailure(w, err)
		return
	}
	if current.number() == zoneID {
		var gateway, version storedValue
		err := b.db.QueryRowContext(ctx, "SELECT gateway_device_eui, sync_version FROM devices WHERE UPPER(deveui)=UPPER(?)",
			eui).Scan(&gateway, &version)
		if err != nil {
			membershipScopedFailure(w, err)
			return
		}
		respond(w, 202, prop("message", jsvalue.Str("Device is already assigned to this zone")),
			prop("deveui", jsvalue.Str(eui)), prop("irrigation_zone_id", jsvalue.Num(zoneID)),
			prop("irrigation_zone_uuid", actor.zoneUUID.json()), prop("gateway_device_eui", gateway.orNull()),
			prop("sync_version", zoneNumberOrZero(version.json())), prop("deleted_at", jsvalue.Nil()))
		return
	}
	if current.notNull() {
		var name, deleted storedValue
		err := b.db.QueryRowContext(ctx, "SELECT name, (deleted_at IS NOT NULL) FROM irrigation_zones WHERE id=?",
			current.arg()).Scan(&name, &deleted)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			membershipScopedFailure(w, err)
			return
		}
		respond(w, 409, prop("message", jsvalue.Str("Device is already assigned to a zone")),
			prop("current_zone_id", jsvalue.Num(current.number())), prop("current_zone_name", name.orNull()),
			prop("current_zone_deleted", jsvalue.Bool(deleted.truthy())))
		return
	}
	outcome, err := b.changeZoneMembership(ctx, zoneMembership{
		assign: true, requireUnassigned: true, eui: eui, zoneID: zoneID,
		authorize: scopedMembershipGrants(actor, ""),
	})
	if err != nil {
		membershipScopedFailure(w, err)
		return
	}
	respond(w, outcome.status(), prop("message", jsvalue.Str("Device assigned to zone successfully")),
		prop("deveui", jsvalue.Str(eui)), prop("irrigation_zone_id", jsvalue.Num(zoneID)),
		prop("irrigation_zone_uuid", actor.zoneUUID.json()), prop("gateway_device_eui", outcome.gateway.orNull()),
		prop("sync_version", zoneNumberOrZero(outcome.version.json())), prop("deleted_at", jsvalue.Nil()))
}

func (b *backend) unassignScopedZoneDevice(w http.ResponseWriter, r *http.Request, p params) {
	actor, zoneID, eui, ok := b.scopedMembershipGuard(w, r, p)
	if !ok {
		return
	}
	ctx := r.Context()
	if _, problem := assertFreshDeviceAccess(ctx, b.db, actor.uuid, eui); problem != nil {
		message(w, problem.status, problem.publicMessage())
		return
	}
	pair, err := b.membershipIsWeatherStation(ctx, eui)
	if err != nil {
		membershipScopedFailure(w, err)
		return
	}
	outcome, err := b.changeZoneMembership(ctx, zoneMembership{
		eui: eui, zoneID: zoneID, weatherPair: pair, authorize: scopedMembershipGrants(actor, eui),
	})
	if err != nil {
		membershipScopedFailure(w, err)
		return
	}
	membershipRemoved(w, eui, pair, outcome)
}
