package main

import (
	"context"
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
			return &membershipDrift{required}
		}
	}
	at := c.stamp
	policy := state.policy.Get("policy_uuid")
	if policy.Truthy() {
		for _, q := range []string{
			"UPDATE irrigation_policies SET enabled=0,deleted_at=?,updated_at=?,sync_version=COALESCE(sync_version,0)+1 WHERE policy_uuid=? AND deleted_at IS NULL",
			"UPDATE valve_schedules SET enabled=0,deleted_at=?,updated_at=?,sync_version=COALESCE(sync_version,0)+1 WHERE condition_policy_uuid=? AND deleted_at IS NULL",
			"UPDATE irrigation_occurrences SET state='SKIPPED',decision='SKIPPED',decision_reason='zone_deleted',decision_at=?,updated_at=? WHERE policy_uuid=? AND state IN ('PENDING','CLAIMED')",
		} {
			if _, err = tx.ExecContext(ctx, q, at, at, policy.MustString()); err != nil {
				return err
			}
		}
	}
	for _, d := range state.devices {
		if upperTrim(d.Get("type_id").MustString()) == valveType {
			if err = supersedeMembershipClear(ctx, tx, d.Get("deveui").MustString(), at, "zone_deleted"); err != nil {
				return err
			}
		}
	}
	for _, op := range []struct {
		q    string
		args []any
	}{
		{"UPDATE devices SET irrigation_zone_id=NULL,updated_at=?,sync_version=COALESCE(sync_version,0)+1 WHERE irrigation_zone_id=? AND deleted_at IS NULL", []any{at, state.id}},
		{"UPDATE journal_plots SET zone_uuid=NULL,updated_at=?,sync_version=COALESCE(sync_version,0)+1 WHERE zone_uuid=? AND deleted_at IS NULL", []any{at, c.key}},
		{"UPDATE user_zone_assignments SET deleted_at=?,updated_at=?,sync_version=COALESCE(sync_version,0)+1 WHERE zone_uuid=? AND deleted_at IS NULL", []any{at, at, c.key}},
		{"UPDATE irrigation_schedules SET enabled=0,deleted_at=?,updated_at=?,sync_version=COALESCE(sync_version,0)+1 WHERE irrigation_zone_id=? AND deleted_at IS NULL", []any{at, at, state.id}},
		{"UPDATE irrigation_zones SET deleted_at=?,updated_at=?,sync_version=? WHERE id=? AND deleted_at IS NULL", []any{dispatchText(c.resource.Get("deleted_at")), at, c.zone.target, state.id}},
	} {
		if _, err = tx.ExecContext(ctx, op.q, op.args...); err != nil {
			return err
		}
	}
	retired := groupMembershipRetirements(state.schedules)
	for _, group := range retired {
		var live int
		if err = tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM devices WHERE UPPER(deveui)=? AND deleted_at IS NULL)", group.eui).Scan(&live); err != nil {
			return err
		}
		if live == 0 {
			continue
		}
		if _, err = prepareMembershipClears(ctx, tx, []membershipRetirement{group}, policy, c.zoneTime()); err != nil {
			return err
		}
	}
	return nil
}
