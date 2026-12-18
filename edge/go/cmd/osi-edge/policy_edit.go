package main

import (
	"context"
	"errors"
	"maps"
	"slices"
	"time"

	"osi-edge/internal/jsvalue"
)

type policyEdit struct {
	access policyAccess
	fields jsvalue.Value
	edits  []jsvalue.Value
	now    time.Time
	clears map[string][]planPush
	result jsvalue.Value
}

func (e *policyEdit) keys(ctx context.Context, db scheduleQueryer) (map[string]struct{}, error) {
	keys, err := policyWriters(ctx, db, e.access.id)
	if err != nil {
		return nil, err
	}
	for _, edit := range e.edits {
		if v := edit.Get("device_eui"); v.Truthy() {
			keys[valveWriterKey(v.MustString())] = struct{}{}
		}
	}
	return keys, nil
}

// policyOperation holds writes.RLock. Acquire every writer before sampling
// activation time and release all of them before any notification callback.
func (b *backend) editPolicy(ctx context.Context, a policyAccess, body jsvalue.Value) (jsvalue.Value, error) {
	var empty jsvalue.Value
	list := body.Get("schedule_edits")
	if list.Kind == jsvalue.Undefined {
		list = body.Get("schedules")
	}
	if err := validateEditList(list); err != nil {
		return empty, err
	}
	e := policyEdit{access: a, edits: list.List, fields: editCopy(body)}
	for _, f := range body.Get("policy").Fields {
		e.fields.Set(f)
	}
	for attempt := 0; attempt < valvePolicyAttempts; attempt++ {
		held, err := e.keys(ctx, b.db)
		if err != nil {
			return empty, err
		}
		if len(held) == 0 {
			return empty, scheduleRefusal(422, "no_targets", "at least one valve target is required")
		}
		if err = editKeys(e.fields, "unknown_policy_field", "policy policy_uuid expected_policy_version zone_uuid condition timezone enabled observation_window_minutes min_interval_minutes max_daily_minutes delivery_settings schedules schedule_edits zone_id zoneRef"); err != nil {
			return empty, err
		}
		unlock, err := b.valves.lockPolicy(ctx, held)
		if errors.Is(err, errValvePolicyBusy) {
			return empty, scheduleRefusal(409, "valves_busy", err.Error())
		}
		if err != nil {
			return empty, err
		}
		err = func() (err error) {
			defer unlock()
			defer jsvalue.CatchConversion(&err)
			e.now = time.Now().Truncate(time.Millisecond)
			e.clears = map[string][]planPush{}
			if _, _, _, err = e.inputs(ctx, b.db, false); err != nil {
				return err
			}
			return b.db.withImmediateTx(ctx, func(tx *farmConn) (err error) {
				defer jsvalue.CatchConversion(&err)
				return e.save(ctx, b, tx, held)
			})
		}()
		var drift *membershipDrift
		if errors.As(err, &drift) {
			continue
		}
		if err != nil {
			return empty, err
		}
		if b.recordValve == nil {
			if err := b.completePolicyEditTransport(ctx, &e); err != nil {
				return empty, err
			}
		}
		b.notifyPolicy(ctx, a, e.recordEdit(b))
		return e.result, nil
	}
	return empty, scheduleRefusal(409, "membership_drift", "affected valve membership changed; retry the edit")
}

func (e *policyEdit) inputs(ctx context.Context, db scheduleQueryer, inTx bool) (before, condition jsvalue.Value, enabled bool, err error) {
	rows, err := queryZones(ctx, db, "SELECT * FROM irrigation_policies WHERE zone_uuid=? AND deleted_at IS NULL", e.access.uuid.jsString())
	if err != nil {
		return
	}
	before = jsvalue.Nil()
	enabled = true
	if len(rows) > 0 {
		before = rows[0]
		if err = decodePolicyRow(&before); err != nil {
			return
		}
		enabled = before.Get("enabled").Bool
	}
	if v := e.fields.Get("enabled"); v.Kind != jsvalue.Undefined {
		if v.Kind != jsvalue.Boolean {
			err = scheduleRefusal(422, "invalid_enabled", "enabled must be boolean")
			return
		}
		enabled = v.Bool
	}
	condition = e.fields.Get("condition")
	supplied := condition.Kind != jsvalue.Undefined
	if !supplied {
		condition = before.Get("condition")
	}
	if !enabled {
		return
	}
	if jsvalue.Upper(condition.Get("kind").MustString()) == "VWC" && !policyVWCGate(ctx, db) {
		err = scheduleRefusal(422, "vwc_condition_disabled", "VWC conditions are turned off on this gateway (conditional_irrigation_vwc_enabled)")
		return
	}
	if supplied {
		if condition, err = parseEditCondition(condition); err != nil {
			return
		}
	}
	if !condition.Truthy() {
		err = scheduleRefusal(422, "invalid_condition", "condition is required")
		return
	}
	err = policyClock(ctx, db, e.access.id, condition, e.now, inTx)
	return
}

func (e *policyEdit) save(ctx context.Context, b *backend, tx *farmConn, held map[string]struct{}) error {
	if err := membershipLinkFence(ctx, tx); err != nil {
		return err
	}
	if err := e.access.authorize(ctx, tx, true); err != nil {
		return err
	}
	zones, err := queryZones(ctx, tx, "SELECT * FROM irrigation_zones WHERE id=?", e.access.id)
	if err != nil {
		return err
	}
	before, condition, enabled, err := e.inputs(ctx, tx, true)
	if err != nil {
		return err
	}
	fresh, err := e.keys(ctx, tx)
	if err != nil {
		return err
	}
	for k := range fresh {
		if _, ok := held[k]; !ok {
			return &membershipDrift{fresh}
		}
	}
	policy, err := editPolicyValue(e.fields, before, zones[0], condition, enabled)
	if err != nil {
		return err
	}
	if err = validateEditSources(ctx, tx, e.access.id, policy.Get("condition"), e.now); err != nil {
		return err
	}
	rows, err := policyZoneSchedules(ctx, tx, e.access.id)
	if err != nil {
		return err
	}
	at := jsvalue.Str(valveISO(e.now))
	schedules, err := previewEditSchedules(rows, e.edits, policy, at)
	if err != nil {
		return err
	}
	if err = schedules.validate(ctx, tx, e.access.id, &policy); err != nil {
		return err
	}
	if err = editPeerGate(ctx, tx, schedules.rows); err != nil {
		return err
	}
	keys := slices.Sorted(maps.Keys(fresh))
	for _, k := range keys {
		if err = editValveGuard(ctx, tx, k, e.now); err != nil {
			return err
		}
	}
	p := jsvalue.Property
	targets := slices.Clone(schedules.targets)
	slices.Sort(targets)
	qualification := b.editorQualification(jsvalue.Obj(p("zone", zones[0]), p("policy", policy), p("schedules", jsvalue.Arr(schedules.active...)), p("valve_euis", historyStrings(targets))))
	if enabled && !qualification.Get("qualified").Bool {
		return policyRefusal(503, "qualification_unavailable", "conditional activation is not qualified", qualification)
	}
	validation, err := schedules.feasibility(policy, e.now)
	if err != nil {
		return err
	}
	return e.persist(ctx, tx, schedules, keys, policy, at, qualification, validation)
}

func validateEditList(list jsvalue.Value) error {
	if list.Kind != jsvalue.Undefined && list.Kind != jsvalue.Array {
		return scheduleRefusal(400, "invalid_schedule_edits", "schedules must be an array")
	}
	for _, item := range list.List {
		if err := checkEditSchedule(item); err != nil {
			return err
		}
	}
	return nil
}

// recordEdit lists the valves to notify. On a disposable backend it also
// hands the committed intents to the recorder. A recorder error cannot turn
// a committed revision into an attempted or acknowledged push.
func (e *policyEdit) recordEdit(b *backend) []string {
	var keys []string
	for _, r := range e.result.Get("revisions").List {
		k := r.Get("device_eui").MustString()
		keys = append(keys, k)
		if b.recordValve != nil {
			_ = b.recordValve(k, "clear", e.clears[k])
		}
	}
	for _, v := range e.result.Get("fixed_conversions").List {
		k := v.MustString()
		keys = append(keys, k)
		if b.recordValve != nil {
			_ = b.recordValve(k, "fixed_conversion", nil)
		}
	}
	for _, r := range e.result.Get("schedules").List {
		keys = append(keys, r.Get("device_eui").MustString())
	}
	return keys
}
