package main

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"log"
	"net/http"
	"time"

	"osi-edge/internal/httpbody"
	"osi-edge/internal/jsvalue"
)

// DELETE /api/irrigation-zones/:id is routes.js scopedZoneDelete in both
// modes: its first output, the legacy delete-zone-auth chain, is never taken.
// The tombstone is deleteZoneTx, shared with the cloud DELETE_ZONE command.
// The route passes no radio transport, so every valve clear it prepares is
// answered pending (transport_unavailable) and the answer is then 202, as
// applyLifecycleMutation reports it. Every answer also pings the outbox
// flush (F128).
func init() {
	register("DELETE", "/api/irrigation-zones/:id", (*backend).deleteZone)
}

const zoneHoldersConflict = "zone has other scope holders; admin required"

func (b *backend) deleteZone(w http.ResponseWriter, r *http.Request, p params, _ httpbody.Body) {
	defer b.pingOutboxFlush()
	b.writes.RLock()
	defer b.writes.RUnlock()
	status, fields := b.zoneDeleteAnswer(r, p)
	respond(w, status, fields...)
}

// zoneDeleteAnswer is the router's try block; fail is its catch, which hides
// the detail of a 404 and a 403.
func (b *backend) zoneDeleteAnswer(r *http.Request, p params) (int, []jsvalue.Field) {
	fail := func(status int, text string) (int, []jsvalue.Field) {
		switch status {
		case http.StatusNotFound:
			text = "zone not found"
		case http.StatusForbidden:
			text = "Forbidden"
		}
		return status, []jsvalue.Field{jsvalue.Property("message", jsvalue.Str(text))}
	}
	scoped := scopedAccess()
	session, failure := b.zoneBearer(r)
	if failure != nil {
		return fail(cmp.Or(failure.Status, 500), failure.Message)
	}
	ctx := r.Context()
	actor, err := b.zoneAccount(ctx, session, session.UserID)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && !actor.uuid.truthy()) {
		return fail(401, "Unauthorized")
	}
	if err != nil {
		return fail(500, zoneDBMessage(err))
	}
	user, problem := assertFreshRole(ctx, b.db, actor.uuid, actor.role)
	if problem != nil {
		return fail(problem.status, problem.message)
	}
	if scoped && !scopeCanMutate(user.role) {
		return fail(403, "insufficient role")
	}
	zoneID, ok := zoneIntegerID(p["id"])
	if !ok {
		return fail(400, "Invalid zone ID")
	}
	var zoneUUID, owner storedValue
	err = b.db.QueryRowContext(ctx, "SELECT zone_uuid, user_id FROM irrigation_zones WHERE id = ? AND deleted_at IS NULL",
		zoneID).Scan(&zoneUUID, &owner)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && !zoneUUID.truthy()) {
		return fail(404, "zone not found")
	}
	if err != nil {
		return fail(500, zoneDBMessage(err))
	}
	if problem := zoneDeleteHolder(ctx, b.db, scoped, actor.id, actor.uuid, user.role, zoneUUID, owner); problem != nil {
		return fail(problem.status, problem.message)
	}
	// authorizeAfterWriters: the same checks on fresh rows, under the
	// writers and inside the transaction.
	username := session.Username.MustString()
	recheck := func(ctx context.Context, tx *farmConn) error {
		var id int64
		var uuid, role storedValue
		err := tx.QueryRowContext(ctx, "SELECT id, user_uuid, role FROM users WHERE id=? AND username=? LIMIT 1",
			actor.id, username).Scan(&id, &uuid, &role)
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
		if scoped && !scopeCanMutate(fresh.role) {
			return scheduleRefusal(403, "", "insufficient role")
		}
		var freshUUID, freshOwner storedValue
		err = tx.QueryRowContext(ctx, "SELECT zone_uuid, user_id FROM irrigation_zones WHERE id=? AND deleted_at IS NULL",
			zoneID).Scan(&freshUUID, &freshOwner)
		if errors.Is(err, sql.ErrNoRows) {
			return scheduleRefusal(404, "", "zone not found")
		}
		if err != nil {
			return err
		}
		if problem := zoneDeleteHolder(ctx, tx, scoped, id, uuid, fresh.role, freshUUID, freshOwner); problem != nil {
			return scheduleRefusal(problem.status, "", problem.message)
		}
		return nil
	}
	now := eventTraceNow()
	clears, err := b.tombstoneZone(ctx, zoneID, now, recheck)
	if err != nil {
		status, text, _ := membershipError(err)
		return fail(status, text)
	}
	status := 200
	if len(clears) != 0 {
		status = 202
	}
	prop := jsvalue.Property
	return status, []jsvalue.Field{prop("message", jsvalue.Str("Zone removed successfully")), prop("zone_uuid", zoneUUID.json()),
		prop("disabledSchedules", jsvalue.Num(0)), prop("clear_results", jsvalue.Arr(clears...))}
}

// zoneDeleteHolder is who may delete the zone: its owner when scoped access
// is off; otherwise an admin, or a writer whose access to the zone is its
// only grant, or who owns it with no grant on it at all.
func zoneDeleteHolder(ctx context.Context, db scopeQuerier, scoped bool, actorID int64, actorUUID, role, zoneUUID, owner storedValue) *scopeProblem {
	owns := owner.number() == float64(actorID)
	if !scoped {
		if !owns {
			return &scopeProblem{404, "zone not found"}
		}
		return nil
	}
	if role.is("admin") {
		return nil
	}
	var grantees []storedValue
	rows, err := db.QueryContext(ctx, "SELECT user_uuid FROM user_zone_assignments WHERE zone_uuid = ? AND deleted_at IS NULL ORDER BY user_uuid",
		zoneUUID.bindJS())
	if err != nil {
		return &scopeProblem{500, zoneDBMessage(err)}
	}
	defer rows.Close()
	for rows.Next() {
		var grantee storedValue
		if err := rows.Scan(&grantee); err != nil {
			return &scopeProblem{500, zoneDBMessage(err)}
		}
		grantees = append(grantees, grantee)
	}
	if err := rows.Err(); err != nil {
		return &scopeProblem{500, zoneDBMessage(err)}
	}
	if _, problem := assertFreshZoneAccess(ctx, db, actorUUID, zoneUUID); problem != nil {
		return problem
	}
	soleGrant := len(grantees) == 1 && storedStrictEqual(grantees[0], actorUUID)
	if !soleGrant && !(owns && len(grantees) == 0) {
		return &scopeProblem{409, zoneHoldersConflict}
	}
	return nil
}

// tombstoneZone is applyLifecycleMutation's zone_delete: each attempt holds
// the valve writers the previous one asked for.
func (b *backend) tombstoneZone(ctx context.Context, zoneID float64, now time.Time, authorize func(context.Context, *farmConn) error) ([]jsvalue.Value, error) {
	var held map[string]struct{}
	for attempt := 0; attempt <= valvePolicyAttempts; attempt++ {
		clears, err := b.tryTombstoneZone(ctx, zoneID, now, authorize, held)
		var drift *membershipDrift
		if !errors.As(err, &drift) {
			return clears, err
		}
		held = drift.required
	}
	return nil, scheduleRefusal(409, "membership_drift", "affected valve membership kept changing; retry lifecycle operation")
}

func (b *backend) tryTombstoneZone(ctx context.Context, zoneID float64, now time.Time, authorize func(context.Context, *farmConn) error, held map[string]struct{}) ([]jsvalue.Value, error) {
	if len(held) != 0 {
		unlock, err := b.valves.lockPolicy(ctx, held)
		if errors.Is(err, errValvePolicyBusy) {
			err = scheduleRefusal(409, "valves_busy", err.Error())
		}
		if err != nil {
			return nil, err
		}
		defer unlock()
	}
	var clears []jsvalue.Value
	err := b.db.withImmediateTx(ctx, func(tx *farmConn) (err error) {
		defer jsvalue.CatchConversion(&err)
		if err := authorize(ctx, tx); err != nil {
			return err
		}
		if err := membershipLinkFence(ctx, tx); err != nil {
			return err
		}
		var deleted, version storedValue
		err = tx.QueryRowContext(ctx, "SELECT deleted_at, sync_version FROM irrigation_zones WHERE id=? LIMIT 1", zoneID).Scan(&deleted, &version)
		if errors.Is(err, sql.ErrNoRows) {
			return scheduleRefusal(404, "zone_not_found", "zone does not exist")
		}
		if err != nil || deleted.notNull() {
			// A zone already deleted is answered as applyZoneDeleteTx answers
			// it: nothing changes and no clear is prepared.
			return err
		}
		state, err := readMembershipZone(ctx, tx, zoneID, true)
		if err != nil {
			return err
		}
		next := 1.0
		if version.truthy() {
			next = version.number() + 1
		}
		at := valveISO(now)
		clears, err = deleteZoneTx(ctx, tx, state, zoneDeletion{key: state.uuid.bindJS(), at: at, deletedAt: at, version: next, clock: now}, held)
		return err
	})
	return clears, err
}

// pingOutboxFlush is the F128 link from the zone create and delete answers
// to Coalesce Outbox Flush: one outbox flush after the debounce, through the
// gate the outbox follow-ups share. Only a backend whose timers run sends it.
func (b *backend) pingOutboxFlush() {
	j := b.cloudJobs
	if j == nil || j.timers == nil {
		return
	}
	_, epoch := j.begin()
	go func() {
		if !b.followUpWait(j.timers, epoch) {
			return
		}
		if err := b.tick(j.timers, "sync-outbox-flush"); err != nil {
			log.Printf("timer sync-outbox-flush: %v", err)
		}
	}()
}
