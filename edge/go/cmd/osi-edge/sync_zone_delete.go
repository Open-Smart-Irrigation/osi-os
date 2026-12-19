package main

import (
	"context"
	"time"

	"osi-edge/internal/jsvalue"
)

// Exact-base deletion retires local authority in the same transaction as
// the receipt. Clear plans remain pending. This path has no radio transport.
func (c localDelivery) deleteZoneSnapshot(ctx context.Context, tx *farmConn, row jsvalue.Value, held map[string]struct{}) error {
	if err := membershipLinkFence(ctx, tx); err != nil {
		return err
	}
	state, err := readMembershipZone(ctx, tx, row.Get("id").Num, true)
	if err != nil {
		return err
	}
	if state == nil {
		return &membershipDrift{}
	}
	_, err = deleteZoneTx(ctx, tx, state, zoneDeletion{key: c.key, at: c.stamp,
		deletedAt: dispatchText(c.resource.Get("deleted_at")), version: c.zone.target, clock: c.zoneTime()}, held)
	return err
}

// zoneDeletion is what a caller of applyZoneDeleteTx (lifecycle.js) passes:
// the zone_uuid as bound, the instant, deleted_at, the zone's new
// sync_version and the clock of the clear plans.
type zoneDeletion struct {
	key           any
	at, deletedAt string
	version       any
	clock         time.Time
}

// deleteZoneTx is applyZoneDeleteTx for a live zone: the tombstone and its
// retirements in the caller's transaction, under every valve writer of the
// zone (held), and the valve clear plans it prepared. The cloud DELETE_ZONE
// command and DELETE /api/irrigation-zones/:id both call it.
func deleteZoneTx(ctx context.Context, tx *farmConn, state *membershipZone, z zoneDeletion, held map[string]struct{}) ([]jsvalue.Value, error) {
	required := make(map[string]struct{})
	note := func(eui string) {
		if key, ok := normalizeValveDispatchEUI(eui); ok {
			required[key] = struct{}{}
		}
	}
	for _, d := range state.devices {
		if upperTrim(d.Get("type_id").MustString()) == valveType {
			note(d.Get("deveui").MustString())
		}
	}
	for _, s := range state.schedules {
		note(s.Get("device_eui").MustString())
	}
	for key := range required {
		if _, ok := held[key]; !ok {
			return nil, &membershipDrift{required}
		}
	}
	at := z.at
	policy := state.policy.Get("policy_uuid")
	if policy.Truthy() {
		for _, q := range []string{
			"UPDATE irrigation_policies SET enabled=0,deleted_at=?,updated_at=?,sync_version=COALESCE(sync_version,0)+1 WHERE policy_uuid=? AND deleted_at IS NULL",
			"UPDATE valve_schedules SET enabled=0,deleted_at=?,updated_at=?,sync_version=COALESCE(sync_version,0)+1 WHERE condition_policy_uuid=? AND deleted_at IS NULL",
			"UPDATE irrigation_occurrences SET state='SKIPPED',decision='SKIPPED',decision_reason='zone_deleted',decision_at=?,updated_at=? WHERE policy_uuid=? AND state IN ('PENDING','CLAIMED')",
		} {
			if _, err := tx.ExecContext(ctx, q, at, at, policy.MustString()); err != nil {
				return nil, err
			}
		}
	}
	for _, d := range state.devices {
		if upperTrim(d.Get("type_id").MustString()) == valveType {
			if err := supersedeMembershipClear(ctx, tx, d.Get("deveui").MustString(), at, "zone_deleted"); err != nil {
				return nil, err
			}
		}
	}
	for _, op := range []struct {
		q    string
		args []any
	}{
		{"UPDATE devices SET irrigation_zone_id=NULL,updated_at=?,sync_version=COALESCE(sync_version,0)+1 WHERE irrigation_zone_id=? AND deleted_at IS NULL", []any{at, state.id}},
		{"UPDATE journal_plots SET zone_uuid=NULL,updated_at=?,sync_version=COALESCE(sync_version,0)+1 WHERE zone_uuid=? AND deleted_at IS NULL", []any{at, z.key}},
		{"UPDATE user_zone_assignments SET deleted_at=?,updated_at=?,sync_version=COALESCE(sync_version,0)+1 WHERE zone_uuid=? AND deleted_at IS NULL", []any{at, at, z.key}},
		{"UPDATE irrigation_schedules SET enabled=0,deleted_at=?,updated_at=?,sync_version=COALESCE(sync_version,0)+1 WHERE irrigation_zone_id=? AND deleted_at IS NULL", []any{at, at, state.id}},
		{"UPDATE irrigation_zones SET deleted_at=?,updated_at=?,sync_version=? WHERE id=? AND deleted_at IS NULL", []any{z.deletedAt, at, z.version, state.id}},
	} {
		if _, err := tx.ExecContext(ctx, op.q, op.args...); err != nil {
			return nil, err
		}
	}
	var clears []jsvalue.Value
	for _, group := range groupMembershipRetirements(state.schedules) {
		var live int
		if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM devices WHERE UPPER(deveui)=? AND deleted_at IS NULL)", group.eui).Scan(&live); err != nil {
			return nil, err
		}
		if live == 0 {
			continue
		}
		pending, err := prepareMembershipClears(ctx, tx, []membershipRetirement{group}, policy, z.clock)
		if err != nil {
			return nil, err
		}
		clears = append(clears, pending...)
	}
	return clears, nil
}
