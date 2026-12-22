package main

import (
	"context"
	"maps"
	"slices"
	"time"

	"osi-edge/internal/jsvalue"
)

// applyDeviceUnclaimTx is the ordinary device_unclaim branch of lifecycle.js.
// The disposable caller owns the writers and transaction. On the cloud path
// S2120 requires a separate identity check and ordered weather-link
// mutation; the local DELETE (input localUnclaim) unclaims it as any other
// device and keeps its weather links, as lifecycle.js does without
// CLOUD_S2120_UNCLAIM.
func applyDeviceUnclaimTx(ctx context.Context, tx *farmConn, input jsvalue.Value, now time.Time, held map[string]struct{}) (jsvalue.Value, error) {
	var zero jsvalue.Value
	if err := membershipLinkFence(ctx, tx); err != nil {
		return zero, err
	}
	raw := input.Get("syncVersion")
	if nullish(raw).Kind == jsvalue.Null {
		raw = input.Get("appliedSyncVersion")
	}
	named := nullish(raw).Kind != jsvalue.Null
	var next float64
	if named {
		next = raw.MustNumber()
		if !deliveryInteger(jsvalue.Num(next)) {
			return zero, scheduleRefusal(422, "invalid_sync_version", "syncVersion must be a non-negative safe integer")
		}
	}
	eui := upperTrim(dispatchText(commandFirst(input.Get("deviceEui"), input.Get("device_eui"), input.Get("deveui"))))
	if n := len(jsvalue.Str(eui).Text); n == 0 || n > 64 {
		return zero, scheduleRefusal(422, "invalid_device_eui", "device_eui is required")
	}
	device, err := liveUnclaimDevice(ctx, tx, eui)
	if err != nil {
		return zero, err
	}
	missing := func() error { return scheduleRefusal(404, "device_not_found", "device does not exist") }
	if !device.Truthy() {
		return zero, missing()
	}
	kind := jsvalue.Upper(device.Get("type_id").MustString())
	local := input.Get("localUnclaim").Truthy()
	if kind == membershipWeatherStation && !local {
		return zero, scheduleRefusal(409, "device_type_changed", "weather station requires its own unclaim transaction")
	}
	gateway := commandFirst(input.Get("gatewayDeviceEui"), input.Get("gateway_device_eui"))
	current := device.Get("sync_version").OrEmpty().MustNumber()
	p := jsvalue.Property
	// Versioned replay precedes the optional owner check because the first
	// successful unclaim has already cleared ownership.
	if !named {
		next = current + 1
	} else if next <= current {
		if next == current && device.Get("user_id").Kind == jsvalue.Null && device.Get("irrigation_zone_id").Kind == jsvalue.Null &&
			jsvalue.Upper(device.Get("gateway_device_eui").OrEmpty().MustString()) == jsvalue.Upper(gateway.OrEmpty().MustString()) {
			var replayKeys []string
			if key, ok := normalizeValveDispatchEUI(eui); ok {
				replayKeys = append(replayKeys, key)
			}
			preserved, err := pendingRemovalTx(ctx, tx, device)
			if err != nil {
				return zero, err
			}
			return jsvalue.Obj(p("replayed", jsvalue.Bool(true)), p("device", device), p("changed_policies", jsvalue.Arr()), p("clears", jsvalue.Arr()), p("valve_euis", historyStrings(replayKeys)),
				p("preservedRemoval", jsvalue.Bool(preserved))), nil
		}
		refusal := scheduleRefusal(409, "version_conflict", "device version conflicts with current state")
		if next < current {
			refusal = scheduleRefusal(409, "stale_sync_version", "device version is stale")
		}
		refusal.details = jsvalue.Obj(p("current_sync_version", jsvalue.Num(current)), p("requested_sync_version", jsvalue.Num(next)))
		return zero, refusal
	}
	if input.Get("requireOwner").Truthy() && device.Get("user_id").MustNumber() != input.Get("actor").Get("user_id").MustNumber() {
		return zero, missing()
	}
	return mutateUnclaimTx(ctx, tx, device, gateway, next, now, held, !local)
}

// pendingRemovalTx is lifecycle.js pendingRemovalTx (#877): the valve is
// already detached and its removal clear is still pending. A duplicate can
// replay a version or advance it; either keeps the pending revision out of
// the send list and out of a second cancellation flush.
func pendingRemovalTx(ctx context.Context, tx *farmConn, device jsvalue.Value) (bool, error) {
	if device.Get("type_id").MustString() != valveType || nullish(device.Get("user_id")).Kind != jsvalue.Null ||
		nullish(device.Get("irrigation_zone_id")).Kind != jsvalue.Null {
		return false, nil
	}
	control, err := loadValveControl(ctx, tx, jsvalue.Upper(device.Get("deveui").MustString()))
	if err != nil {
		return false, err
	}
	// store.js conditionalControl parses before the check: a malformed
	// control fails the unclaim, it is never a pending removal to keep.
	if err := validatePlanControl(control); err != nil {
		return false, err
	}
	clear := control.Get("lifecycle_clear")
	bound := clear.Get("device")
	readiness := control.Get("readiness").Get("state")
	return control.Get("mode").MustString() == "LIFECYCLE_CLEAR" && clear.Kind == jsvalue.Object &&
		clear.Get("state").Kind == jsvalue.String && clear.Get("state").MustString() == "PENDING" &&
		bound.Kind == jsvalue.Object && nullish(bound.Get("user_id")).Kind == jsvalue.Null &&
		nullish(bound.Get("irrigation_zone_id")).Kind == jsvalue.Null &&
		!(readiness.Kind == jsvalue.String && (readiness.MustString() == "READY" || readiness.MustString() == "INVALID")), nil
}

func liveUnclaimDevice(ctx context.Context, tx *farmConn, eui string) (jsvalue.Value, error) {
	return readPlanBindingRow(ctx, tx, "SELECT * FROM devices WHERE UPPER(deveui)=? AND deleted_at IS NULL", jsvalue.Str(eui))
}

// Both callers check identity and version before entering this shared write
// phase. stationLinks clears a weather station's links (the cloud unclaim).
func mutateUnclaimTx(ctx context.Context, tx *farmConn, device, gateway jsvalue.Value, next float64, now time.Time, held map[string]struct{}, stationLinks bool) (jsvalue.Value, error) {
	var zero jsvalue.Value
	p := jsvalue.Property
	kind := jsvalue.Upper(device.Get("type_id").MustString())
	eui := jsvalue.Upper(device.Get("deveui").MustString())
	keys := map[string]struct{}{}
	note := func(value string) {
		if key, ok := normalizeValveDispatchEUI(value); ok {
			keys[key] = struct{}{}
		}
	}
	note(eui)
	change := zoneMembership{eui: eui}
	states, err := discoverMembership(ctx, tx, change, held)
	if err != nil {
		return zero, err
	}
	state := states[int64(device.Get("irrigation_zone_id").MustNumber())]
	if state != nil {
		state.noteWriters(note)
	}
	at := valveISO(now)
	var changed []jsvalue.Value
	var rows []jsvalue.Value
	const retireSQL = `UPDATE valve_schedules SET enabled=0,deleted_at=?,updated_at=?,sync_version=COALESCE(sync_version,0)+1 WHERE UPPER(device_eui)=? AND deleted_at IS NULL`
	valve := kind == valveType
	if state.policyAffected(eui) {
		policyID := state.policy.Get("policy_uuid")
		reason := "source_unclaimed"
		rows = state.policySchedules(eui)
		moved := valve && len(rows) != 0
		if moved {
			reason = "device_unclaimed"
		} else {
			rows = state.policySchedules("")
		}
		if err := pauseMembershipPolicy(ctx, tx, policyID.MustString(), reason, at); err != nil {
			return zero, err
		}
		if moved {
			if _, err = tx.ExecContext(ctx, retireSQL+" AND condition_policy_uuid=?", at, at, eui, policyID.MustString()); err != nil {
				return zero, err
			}
		}
		changed = append(changed, policyID)
	}
	cleared := 0
	// #877: only an unclaim that detaches this valve is a removal; repeating
	// it on a valve that is already detached adds no second deactivate, and
	// a pending removal is kept.
	duplicate := valve && nullish(device.Get("user_id")).Kind == jsvalue.Null && nullish(device.Get("irrigation_zone_id")).Kind == jsvalue.Null
	pendingRemoval := false
	if duplicate {
		if pendingRemoval, err = pendingRemovalTx(ctx, tx, device); err != nil {
			return zero, err
		}
	}
	if valve {
		if !pendingRemoval {
			if err := supersedeMembershipClear(ctx, tx, eui, at, "device_membership_changed"); err != nil {
				return zero, err
			}
		}
		// The policy rows are already tombstones. Only the remaining live
		// schedules can be retired here, including fixed and one-time rows.
		remaining, err := queryZones(ctx, tx, "SELECT schedule_uuid,device_eui,condition_policy_uuid FROM valve_schedules WHERE UPPER(device_eui)=? AND deleted_at IS NULL ORDER BY schedule_uuid", eui)
		if err != nil {
			return zero, err
		}
		if len(remaining) > 0 {
			if _, err = tx.ExecContext(ctx, retireSQL, at, at, eui); err != nil {
				return zero, err
			}
			rows = append(rows, remaining...)
		}
		for _, row := range rows {
			if jsvalue.Upper(row.Get("device_eui").MustString()) == eui {
				cleared++
			}
		}
	}
	if kind == membershipWeatherStation && stationLinks {
		if err := clearStationLinksTx(ctx, tx, device.Get("deveui").MustString(), gateway.MustString(), at); err != nil {
			return zero, err
		}
	}
	if _, err = tx.ExecContext(ctx, `UPDATE devices SET user_id=NULL,irrigation_zone_id=NULL,gateway_device_eui=?,updated_at=?,sync_version=?
 WHERE UPPER(deveui)=? AND deleted_at IS NULL`, scheduleSQLValue(gateway), at, next, eui); err != nil {
		return zero, err
	}
	// Bind each revision to the first conditional schedule of that valve,
	// including schedules left on an already zoneless valve.
	var clears []jsvalue.Value
	// The unclaimed valve is always listed, as in retiredByEui, so its EUI is
	// checked even when nothing is left to clear.
	groups := groupMembershipRetirements(rows)
	if valve {
		index := slices.IndexFunc(groups, func(group membershipRetirement) bool { return group.eui == eui })
		if index < 0 {
			index = len(groups)
			groups = append(groups, membershipRetirement{eui: eui})
		}
		groups[index].removal = !duplicate
	}
	for _, group := range groups {
		id := jsvalue.Nil()
		for _, row := range rows {
			if jsvalue.Upper(row.Get("device_eui").MustString()) == group.eui && row.Get("condition_policy_uuid").Truthy() {
				id = row.Get("condition_policy_uuid")
				break
			}
		}
		pending, err := prepareMembershipClears(ctx, tx, []membershipRetirement{group}, id, now)
		if err != nil {
			return zero, err
		}
		clears = append(clears, pending...)
	}
	if _, err = discoverMembership(ctx, tx, change, held); err != nil {
		return zero, err
	}
	saved, err := liveUnclaimDevice(ctx, tx, eui)
	if err != nil {
		return zero, err
	}
	preserved := pendingRemoval && !slices.ContainsFunc(clears, func(clear jsvalue.Value) bool {
		return upperTrim(clear.Get("device_eui").MustString()) == eui
	})
	return jsvalue.Obj(p("device", saved), p("changed_policies", jsvalue.Arr(changed...)), p("clears", jsvalue.Arr(clears...)),
		p("preservedRemoval", jsvalue.Bool(preserved)), p("schedules_cleared", jsvalue.Num(float64(cleared))), p("valve_euis", historyStrings(slices.Sorted(maps.Keys(keys))))), nil
}
