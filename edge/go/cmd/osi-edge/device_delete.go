package main

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"net/http"
	"os"
	"sync"
	"time"

	"osi-edge/internal/httpbody"
	"osi-edge/internal/jsvalue"
)

// DELETE /api/devices/:deveui never deletes a row: it unclaims the device.
// Scoped access runs routes.js scopedDeviceDelete; otherwise
// delete-device-auth, the user lookup and deviceUnclaim. Both run the
// device_unclaim lifecycle (applyDeviceUnclaimTx, shared with the cloud
// UNCLAIM_DEVICE) and then, for a valve, the in-flight cancel and the clears
// (unclaimValveWork). device_data, readings, calibrations, quarantine rows
// and outbox history stay. The delete-device-db chain behind deviceUnclaim's
// first output is never taken, so its valve clearing MQTT node never runs.
//
// One difference: delete-device-auth hands the DevEUI to deviceUnclaim in
// flow context (delete_device_deveui), which a concurrent delete can
// overwrite in 0.9; Go keeps each request's own DevEUI.
func init() {
	register("DELETE", "/api/devices/:deveui", (*backend).deleteDevice)
}

func (b *backend) deleteDevice(w http.ResponseWriter, r *http.Request, p params, _ httpbody.Body) {
	if scopedAccess() {
		b.deleteScopedDevice(w, r, p)
		return
	}
	eui := upperTrim(p["deveui"])
	gateway := jsvalue.Upper(cmp.Or(os.Getenv("DEVICE_EUI"), "UNKNOWN"))
	ctx := r.Context()
	now := eventTraceNow()
	b.writes.RLock()
	_, userID, ok := b.membershipLegacyUser(w, r)
	if !ok {
		b.writes.RUnlock()
		return
	}
	prop := jsvalue.Property
	input := jsvalue.Obj(prop("deviceEui", jsvalue.Str(eui)), prop("gatewayDeviceEui", unclaimGateway(gateway)),
		prop("actor", jsvalue.Obj(prop("user_id", jsvalue.Num(float64(userID))))), prop("requireOwner", jsvalue.Bool(true)),
		prop("localUnclaim", jsvalue.Bool(true)))
	mutation, held, release, err := b.localUnclaim(ctx, input, nil, now)
	hold := b.unclaimHold(release)
	defer hold()
	if err != nil {
		hold()
		status, text, reason := membershipError(err)
		// F33: an unknown or foreign DevEUI keeps the route's not-found text.
		if status == http.StatusNotFound && reason == "device_not_found" {
			text = "Device not found or access denied"
		}
		respond(w, status, prop("message", jsvalue.Str(text)), prop("reason", jsvalue.Str(reason)))
		return
	}
	b.unclaimAnswer(w, eui, gateway, held, mutation, now, hold)
}

// unclaimHold is the route's release of a committed unclaim: the valve
// writers, then the write gate the handler took first. A second call does
// nothing.
func (b *backend) unclaimHold(release func()) func() {
	return sync.OnceFunc(func() {
		release()
		b.writes.RUnlock()
	})
}

func (b *backend) deleteScopedDevice(w http.ResponseWriter, r *http.Request, p params) {
	ctx := r.Context()
	now := eventTraceNow()
	b.writes.RLock()
	actor, eui, ok := b.scopedDeviceDeleteGuard(w, r, p)
	if !ok {
		b.writes.RUnlock()
		return
	}
	gateway := upperTrim(cmp.Or(os.Getenv("DEVICE_EUI"), "UNKNOWN"))
	prop := jsvalue.Property
	input := jsvalue.Obj(prop("deviceEui", jsvalue.Str(eui)), prop("gatewayDeviceEui", unclaimGateway(gateway)),
		prop("localUnclaim", jsvalue.Bool(true)))
	// authorizeAfterWriters: the role and, for a device in a zone, its
	// access again, on fresh rows inside the transaction.
	recheck := func(ctx context.Context, tx *farmConn) error {
		var uuid, role storedValue
		err := tx.QueryRowContext(ctx, "SELECT user_uuid, role FROM users WHERE id=? AND username=? LIMIT 1",
			actor.id, actor.username).Scan(&uuid, &role)
		if errors.Is(err, sql.ErrNoRows) || (err == nil && !uuid.truthy()) {
			return scheduleRefusal(401, "", "Unauthorized")
		}
		if err != nil {
			return err
		}
		fresh, problem := assertFreshRole(ctx, tx, uuid, role)
		if problem != nil {
			return scheduleRefusal(problem.status, "", problem.message)
		}
		if !scopeCanMutate(fresh.role) {
			return scheduleRefusal(403, "", "insufficient role")
		}
		var zone storedValue
		err = tx.QueryRowContext(ctx, "SELECT irrigation_zone_id FROM devices WHERE UPPER(deveui)=UPPER(?) AND deleted_at IS NULL", eui).Scan(&zone)
		if errors.Is(err, sql.ErrNoRows) || (err == nil && !zone.notNull()) {
			return nil
		}
		if err != nil {
			return err
		}
		if _, problem := assertFreshDeviceAccess(ctx, tx, uuid, eui); problem != nil {
			return scheduleRefusal(problem.status, "", problem.message)
		}
		return nil
	}
	mutation, held, release, err := b.localUnclaim(ctx, input, recheck, now)
	hold := b.unclaimHold(release)
	defer hold()
	if err != nil {
		hold()
		membershipScopedFailure(w, err)
		return
	}
	b.unclaimAnswer(w, eui, gateway, held, mutation, now, hold)
}

// scopedDeviceDeleteGuard is the router's checks before the lifecycle: a
// fresh writing role, the DevEUI, and access to the device when it is in a
// zone. W10: any writing role may delete a device that is in no zone.
func (b *backend) scopedDeviceDeleteGuard(w http.ResponseWriter, r *http.Request, p params) (membershipActor, string, bool) {
	var none membershipActor
	session, failure := b.zoneBearer(r)
	if failure != nil {
		message(w, cmp.Or(failure.Status, 500), failure.Message)
		return none, "", false
	}
	ctx := r.Context()
	found, err := b.zoneAccount(ctx, session, session.UserID)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && !found.uuid.truthy()) {
		message(w, 401, "Unauthorized")
		return none, "", false
	}
	if err != nil {
		membershipScopedFailure(w, err)
		return none, "", false
	}
	refuse := func(problem *scopeProblem) (membershipActor, string, bool) {
		scopeRespond(w, problem)
		return none, "", false
	}
	user, problem := assertFreshRole(ctx, b.db, found.uuid, found.role)
	if problem != nil {
		return refuse(problem)
	}
	if !scopeCanMutate(user.role) {
		return refuse(&scopeProblem{403, "insufficient role"})
	}
	eui := upperTrim(p["deveui"])
	if eui == "" {
		return refuse(&scopeProblem{400, "Device EUI is required"})
	}
	var zoneUUID storedValue
	err = b.db.QueryRowContext(ctx, `SELECT iz.zone_uuid FROM devices d
		LEFT JOIN irrigation_zones iz ON iz.id = d.irrigation_zone_id AND iz.deleted_at IS NULL
		WHERE d.deveui = ? AND d.deleted_at IS NULL`, eui).Scan(&zoneUUID)
	if errors.Is(err, sql.ErrNoRows) {
		return refuse(&scopeProblem{404, "device not found"})
	}
	if err != nil {
		return refuse(&scopeProblem{500, zoneDBMessage(err)})
	}
	if zoneUUID.truthy() {
		if _, problem := assertFreshDeviceAccess(ctx, b.db, found.uuid, eui); problem != nil {
			return refuse(problem)
		}
	}
	return membershipActor{id: found.id, username: session.Username.MustString(), uuid: found.uuid}, eui, true
}

// unclaimGateway is `input.gatewayDeviceEui || null` as the unclaim binds it.
func unclaimGateway(gateway string) jsvalue.Value {
	if gateway == "" {
		return jsvalue.Nil()
	}
	return jsvalue.Str(gateway)
}

// localUnclaim is applyLifecycleMutation's device_unclaim for the route: each
// attempt holds the valve writers the previous one asked for. It returns the
// committed mutation, the writers it held, and their release: they stay held
// after a commit for the cancel and the clears (unclaimValveWork). release
// is never nil and may be called more than once.
func (b *backend) localUnclaim(ctx context.Context, input jsvalue.Value, authorize func(context.Context, *farmConn) error, now time.Time) (jsvalue.Value, map[string]struct{}, func(), error) {
	none := func() {}
	eui := input.Get("deviceEui").MustString()
	// deviceKey runs during discovery, before any transaction.
	if n := len(jsvalue.Str(eui).Text); n == 0 || n > 64 {
		return jsvalue.Value{}, nil, none, scheduleRefusal(422, "invalid_device_eui", "device_eui is required")
	}
	var held map[string]struct{}
	for attempt := 0; attempt <= valvePolicyAttempts; attempt++ {
		mutation, release, err := b.tryLocalUnclaim(ctx, input, authorize, now, held)
		var drift *membershipDrift
		if !errors.As(err, &drift) {
			return mutation, held, release, err
		}
		held = drift.required
	}
	return jsvalue.Value{}, nil, none, scheduleRefusal(409, "membership_drift", "affected valve membership kept changing; retry lifecycle operation")
}

// tryLocalUnclaim keeps the valve writers after a commit and returns their
// release; on an error it has released them.
func (b *backend) tryLocalUnclaim(ctx context.Context, input jsvalue.Value, authorize func(context.Context, *farmConn) error, now time.Time, held map[string]struct{}) (_ jsvalue.Value, release func(), _ error) {
	release = func() {}
	if len(held) != 0 {
		unlock, err := b.valves.lockPolicy(ctx, held)
		if errors.Is(err, errValvePolicyBusy) {
			err = scheduleRefusal(409, "valves_busy", err.Error())
		}
		if err != nil {
			return jsvalue.Value{}, release, err
		}
		release = sync.OnceFunc(unlock)
	}
	kept := false
	defer func() {
		if !kept {
			release()
		}
	}()
	var mutation jsvalue.Value
	err := b.db.withImmediateTx(ctx, func(tx *farmConn) (err error) {
		defer jsvalue.CatchConversion(&err)
		if _, err := discoverMembership(ctx, tx, zoneMembership{eui: input.Get("deviceEui").MustString()}, held); err != nil {
			return err
		}
		if authorize != nil {
			if err := authorize(ctx, tx); err != nil {
				return err
			}
		}
		mutation, err = applyDeviceUnclaimTx(ctx, tx, input, now, held)
		return err
	})
	kept = err == nil
	return mutation, release, err
}

// unclaimAnswer runs the post-commit work under the write gate and the valve
// writers the commit held, releases them, and answers 200 whatever the work
// did (S6); valve_cleanup says what that was (unclaimValveCleanup). The work
// goes on when the client leaves, as the flow's does.
func (b *backend) unclaimAnswer(w http.ResponseWriter, eui, gateway string, held map[string]struct{}, mutation jsvalue.Value, now time.Time, release func()) {
	adapter := b.unclaimCleanup(scheduleCommandAdapter{now: func() time.Time { return now }})
	cleanup := unclaimCommand{eui: eui}.cleanup(mutation, "")
	valve, flight, results := b.unclaimValveWork(held, mutation, adapter, release)
	if valve {
		cleanup = finalUnclaimAck(jsvalue.Obj(jsvalue.Property("valveCleanup", cleanup)), flight, results).Get("valveCleanup")
	}
	text := "Device removed successfully"
	switch cleanup.Get("outcome").MustString() {
	case "failed":
		text = "Device removed, but clearing the valve plan failed; the valve may keep its program."
	case "clearing_scheduled":
		text = "Device removed. Clearing the valve plan is scheduled; the valve may keep its program until it confirms the clear."
	}
	p := jsvalue.Property
	respond(w, 200, p("message", jsvalue.Str(text)), p("device_eui", jsvalue.Str(eui)), p("gateway_device_eui", jsvalue.Str(gateway)),
		p("valve_cleanup", cleanup), p("clear_results", jsvalue.Arr(results...)))
}
