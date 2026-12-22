package main

// The device_assign and device_unassign halves of osi-irrigation-policy
// lifecycle.js applyLifecycleMutation: hold every affected valve writer, then
// move the device, retire what depended on its membership and store valve
// clearing plans in one immediate transaction.

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"
	"time"

	"osi-edge/internal/jsvalue"
)

type zoneMembership struct {
	cloud             *membershipDelivery // nil for local HTTP writes
	assign            bool
	missingTarget     bool
	weatherPair       bool // unassign of a weather station's (station, zone) pair
	requireUnassigned bool
	owned             bool // the device, and an assignment's zone, belong to owner
	owner             int64
	eui               string
	gateway           string // empty keeps the stored gateway
	zoneID            float64
	// authorize runs inside the write transaction, before any check or write.
	authorize func(context.Context, *farmConn) error
}

// membershipOutcome is the device row after the change and the valve clears
// that are still pending.
type membershipOutcome struct {
	zone, gateway, version storedValue
	clears                 []jsvalue.Value
}

func (o membershipOutcome) status() int {
	if len(o.clears) != 0 {
		return 202
	}
	return 200
}

type membershipDevice struct {
	deveui, typeID, owner, zone, gateway, version storedValue
}

type membershipZone struct {
	id          int64
	uuid, owner storedValue
	devices     []jsvalue.Value
	schedules   []jsvalue.Value
	policy      jsvalue.Value // Undefined when the zone has no live policy
}

// membershipRetirement names one valve's schedules that need a clearing plan.
type membershipRetirement struct {
	eui string
	ids []jsvalue.Value
	// removal marks the STREGA valve a device_unclaim detaches (#877): its
	// clear starts with the scheduler deactivate, and is the deactivate
	// alone when no schedule row exists.
	removal bool
}

type membershipDrift struct{ required map[string]struct{} }

func (*membershipDrift) Error() string { return "affected valve membership changed" }

// changeZoneMembership retries with the writer set the last transaction asked
// for; writers are always taken outside SQLite.
func (b *backend) changeZoneMembership(ctx context.Context, change zoneMembership) (membershipOutcome, error) {
	var held map[string]struct{}
	for attempt := 0; attempt <= valvePolicyAttempts; attempt++ {
		outcome, err := b.tryZoneMembership(ctx, change, held)
		var drift *membershipDrift
		if !errors.As(err, &drift) {
			return outcome, err
		}
		held = drift.required
	}
	return membershipOutcome{}, scheduleRefusal(409, "membership_drift",
		"affected valve membership kept changing; retry lifecycle operation")
}

func (b *backend) tryZoneMembership(ctx context.Context, change zoneMembership, held map[string]struct{}) (membershipOutcome, error) {
	if len(held) != 0 {
		unlock, err := b.valves.lockPolicy(ctx, held)
		if errors.Is(err, errValvePolicyBusy) {
			err = scheduleRefusal(409, "valves_busy", err.Error())
		}
		if err != nil {
			return membershipOutcome{}, err
		}
		defer unlock()
	}
	var outcome membershipOutcome
	err := b.db.withImmediateTx(ctx, func(tx *farmConn) (err error) {
		defer jsvalue.CatchConversion(&err)
		outcome, err = applyZoneMembership(ctx, tx, change, held)
		return err
	})
	if err != nil {
		return membershipOutcome{}, err
	}
	return outcome, nil
}

func applyZoneMembership(ctx context.Context, tx *farmConn, change zoneMembership, held map[string]struct{}) (membershipOutcome, error) {
	var none membershipOutcome
	if units := len(jsvalue.Str(change.eui).Text); units == 0 || units > 64 {
		return none, scheduleRefusal(422, "invalid_device_eui", "device_eui is required")
	}
	states, err := discoverMembership(ctx, tx, change, held)
	if err != nil {
		return none, err
	}
	if change.authorize != nil {
		if err := change.authorize(ctx, tx); err != nil {
			return none, err
		}
	}
	if err := membershipLinkFence(ctx, tx); err != nil {
		return none, err
	}
	var current membershipDevice
	err = tx.QueryRowContext(ctx, `SELECT deveui,type_id,user_id,irrigation_zone_id,gateway_device_eui,sync_version
		FROM devices WHERE UPPER(deveui)=UPPER(?) AND deleted_at IS NULL`, change.eui).
		Scan(&current.deveui, &current.typeID, &current.owner, &current.zone, &current.gateway, &current.version)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && change.owned && current.owner.number() != float64(change.owner)) {
		return none, scheduleRefusal(404, "device_not_found", "device does not exist")
	}
	if err != nil {
		return none, err
	}

	now := eventTraceNow()
	if change.cloud != nil {
		now = change.cloud.at
	}
	at := valveISO(now)
	var retired []membershipRetirement
	var policyID jsvalue.Value
	if !change.assign && change.weatherPair {
		retired, policyID, err = detachZoneWeatherPair(ctx, tx, change, current, states, at)
	} else {
		retired, policyID, err = moveZoneDevice(ctx, tx, change, current, states, now)
	}
	if err != nil {
		return none, err
	}
	var outcome membershipOutcome
	outcome.clears, err = prepareMembershipClears(ctx, tx, retired, policyID, now)
	if err != nil {
		return none, err
	}
	if _, err := discoverMembership(ctx, tx, change, held); err != nil {
		return none, err
	}
	err = tx.QueryRowContext(ctx, `SELECT irrigation_zone_id,gateway_device_eui,sync_version FROM devices
		WHERE UPPER(deveui)=UPPER(?)`, change.eui).Scan(&outcome.zone, &outcome.gateway, &outcome.version)
	if err != nil {
		return none, err
	}
	return outcome, nil
}

// moveZoneDevice sets or clears the device's primary zone. It returns no
// retirements and writes nothing when the device is already where asked.
func moveZoneDevice(ctx context.Context, tx *farmConn, change zoneMembership, current membershipDevice,
	states map[int64]*membershipZone, now time.Time) ([]membershipRetirement, jsvalue.Value, error) {
	var none jsvalue.Value
	at := valveISO(now)
	var state, target *membershipZone
	for id, zone := range states {
		if current.zone.notNull() && float64(id) == current.zone.number() {
			state = zone
		}
	}
	// lifecycle.js classifies explicit versions before mutation preconditions.
	// In particular, an equal-version removal replays on an unassigned device
	// even if its previous zone no longer exists.
	versioned := change.cloud != nil && change.cloud.version.Kind == jsvalue.Number
	if versioned && change.cloud.version.Num < current.version.number() {
		return nil, none, scheduleRefusal(409, "stale_sync_version", "device version is stale")
	}
	if change.assign && !change.missingTarget {
		var err error
		target, err = readMembershipZone(ctx, tx, change.zoneID, true)
		if err != nil {
			return nil, none, err
		}
	}
	if versioned && change.cloud.version.Num == current.version.number() {
		exact := !current.zone.notNull()
		if change.assign {
			exact = target != nil && current.zone.number() == float64(target.id) &&
				jsvalue.Upper(current.gateway.orString("")) == jsvalue.Upper(change.gateway)
		}
		if exact {
			return nil, none, nil
		}
		return nil, none, scheduleRefusal(409, "version_conflict", "device version conflicts with current state")
	}
	if change.assign {
		if target == nil || (change.owned && target.owner.number() != float64(change.owner)) {
			return nil, none, scheduleRefusal(404, "zone_not_found", "target zone does not exist")
		}
		if change.requireUnassigned && current.zone.notNull() {
			return nil, none, scheduleRefusal(409, "device_already_assigned", "device is already assigned to a zone")
		}
		if !versioned && current.zone.notNull() && current.zone.number() == float64(target.id) &&
			(change.gateway == "" || upperTrim(change.gateway) == upperTrim(current.gateway.orString(""))) {
			return nil, none, nil
		}
	} else {
		if change.cloud != nil {
			if err := change.cloud.checkRemoval(ctx, tx, current); err != nil {
				return nil, none, err
			}
		} else if current.zone.number() != change.zoneID {
			return nil, none, scheduleRefusal(404, "device_not_found", "device is not assigned to this zone")
		}
		if !versioned && !current.zone.notNull() {
			return nil, none, nil
		}
	}

	valve := jsvalue.Upper(current.typeID.orString("")) == valveType
	var retired []membershipRetirement
	var policyID jsvalue.Value
	if state.policyAffected(change.eui) {
		policyID = state.policy.Get("policy_uuid")
		rows, reason := state.policySchedules(""), "source_removed"
		own := state.policySchedules(change.eui)
		moved := valve && len(own) != 0
		if moved {
			rows, reason = own, "device_membership_changed"
		}
		if err := pauseMembershipPolicy(ctx, tx, policyID.MustString(), reason, at); err != nil {
			return nil, none, err
		}
		if moved {
			if _, err := tx.ExecContext(ctx, `UPDATE valve_schedules SET enabled=0,deleted_at=?,updated_at=?,
				sync_version=COALESCE(sync_version,0)+1
				WHERE UPPER(device_eui)=UPPER(?) AND condition_policy_uuid=? AND deleted_at IS NULL`,
				at, at, change.eui, policyID.MustString()); err != nil {
				return nil, none, err
			}
		}
		retired = groupMembershipRetirements(rows)
	}
	if valve {
		if err := supersedeMembershipClear(ctx, tx, change.eui, at, "device_membership_changed"); err != nil {
			return nil, none, err
		}
	}

	next := 1.0
	if current.version.truthy() {
		next = current.version.number() + 1
	}
	if versioned {
		next = change.cloud.version.Num
	}
	if !change.assign {
		_, err := tx.ExecContext(ctx, `UPDATE devices SET irrigation_zone_id=NULL,updated_at=?,sync_version=?
			WHERE UPPER(deveui)=UPPER(?) AND deleted_at IS NULL`, at, next, change.eui)
		return retired, policyID, err
	}
	var gateway any
	if change.gateway != "" {
		gateway = change.gateway
	}
	_, err := tx.ExecContext(ctx, `UPDATE devices SET irrigation_zone_id=?,
		gateway_device_eui=COALESCE(?,gateway_device_eui),updated_at=?,sync_version=?
		WHERE UPPER(deveui)=UPPER(?) AND deleted_at IS NULL`, target.id, gateway, at, next, change.eui)
	return retired, policyID, err
}

// readMembershipZone is zoneState: nil for a zone that does not exist, or that
// is deleted when live is set.
func readMembershipZone(ctx context.Context, tx scheduleQueryer, ref any, live bool) (*membershipZone, error) {
	query := "SELECT id,zone_uuid,user_id FROM irrigation_zones WHERE id=?"
	if live {
		query += " AND deleted_at IS NULL"
	}
	zone := &membershipZone{}
	err := tx.QueryRowContext(ctx, query+" LIMIT 1", ref).Scan(&zone.id, &zone.uuid, &zone.owner)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	zone.devices, err = queryZones(ctx, tx, `SELECT deveui,type_id,dendro_enabled FROM devices
		WHERE irrigation_zone_id=? AND deleted_at IS NULL ORDER BY UPPER(deveui)`, zone.id)
	if err != nil {
		return nil, err
	}
	zone.schedules, err = queryZones(ctx, tx, `SELECT vs.schedule_uuid,vs.device_eui,vs.condition_policy_uuid
		FROM valve_schedules vs WHERE vs.deleted_at IS NULL AND (
			EXISTS (SELECT 1 FROM devices d WHERE UPPER(d.deveui)=UPPER(vs.device_eui)
				AND d.irrigation_zone_id=? AND d.deleted_at IS NULL)
			OR EXISTS (SELECT 1 FROM irrigation_policies p WHERE p.zone_uuid=?
				AND p.policy_uuid=vs.condition_policy_uuid AND p.deleted_at IS NULL)
		) ORDER BY vs.schedule_uuid`, zone.id, zone.uuid.bindJS())
	if err != nil {
		return nil, err
	}
	policies, err := queryZones(ctx, tx, `SELECT policy_uuid,condition_json,enabled FROM irrigation_policies
		WHERE zone_uuid=? AND deleted_at IS NULL LIMIT 1`, zone.uuid.bindJS())
	if err != nil {
		return nil, err
	}
	if len(policies) != 0 {
		zone.policy = policies[0]
	}
	return zone, nil
}

// discoverMembership reads the zones the change touches and asks for a retry
// unless every valve in them is held.
func discoverMembership(ctx context.Context, tx *farmConn, change zoneMembership, held map[string]struct{}) (map[int64]*membershipZone, error) {
	var zoneID, typeID storedValue
	err := tx.QueryRowContext(ctx, "SELECT irrigation_zone_id,type_id FROM devices WHERE UPPER(deveui)=UPPER(?) LIMIT 1",
		change.eui).Scan(&zoneID, &typeID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	states := make(map[int64]*membershipZone)
	add := func(ref any, live bool) error {
		zone, err := readMembershipZone(ctx, tx, ref, live)
		if err != nil || zone == nil || states[zone.id] != nil {
			return err
		}
		states[zone.id] = zone
		return nil
	}
	if zoneID.notNull() {
		if err := add(zoneID.arg(), false); err != nil {
			return nil, err
		}
	}
	if (change.assign && !change.missingTarget) || change.weatherPair {
		if err := add(change.zoneID, true); err != nil {
			return nil, err
		}
	}
	required := make(map[string]struct{})
	note := func(eui string) {
		if key, valid := normalizeValveDispatchEUI(eui); valid {
			required[key] = struct{}{}
		}
	}
	for _, zone := range states {
		zone.noteWriters(note)
	}
	if jsvalue.Upper(typeID.orString("")) == valveType {
		note(change.eui)
	}
	for key := range required {
		if _, present := held[key]; !present {
			return nil, &membershipDrift{required}
		}
	}
	return states, nil
}

// policySchedules is the zone policy's live schedules, of one valve unless eui
// is empty.
func (z *membershipZone) policySchedules(eui string) []jsvalue.Value {
	var rows []jsvalue.Value
	policy := z.policy.Get("policy_uuid")
	for _, row := range z.schedules {
		if eui != "" && jsvalue.Upper(row.Get("device_eui").MustString()) != eui {
			continue
		}
		if under := row.Get("condition_policy_uuid"); under.Kind == jsvalue.String && under.MustString() == policy.MustString() {
			rows = append(rows, row)
		}
	}
	return rows
}

// policyAffected is affectedPoliciesForDevice: the device runs a schedule of
// the zone policy or feeds its condition.
func (z *membershipZone) policyAffected(eui string) bool {
	if z == nil || z.policy.Kind != jsvalue.Object {
		return false
	}
	if len(z.policySchedules(eui)) != 0 {
		return true
	}
	condition, err := jsvalue.Parse([]byte(z.policy.Get("condition_json").OrEmpty().MustString()))
	if err != nil {
		return false
	}
	switch jsvalue.Upper(condition.Get("kind").OrEmpty().MustString()) {
	case "SWT", "VWC":
		return slices.ContainsFunc(condition.Get("sources").List, func(source jsvalue.Value) bool {
			named := zoneFallback(source.Get("device_eui"), zoneFallback(source.Get("deveui"), source.Get("deviceEui")))
			return upperTrim(named.OrEmpty().MustString()) == eui
		})
	case "DENDRO":
		return slices.ContainsFunc(z.devices, func(device jsvalue.Value) bool {
			return jsvalue.Upper(device.Get("type_id").OrEmpty().MustString()) == "DRAGINO_LSN50" &&
				device.Get("dendro_enabled").MustNumber() == 1 &&
				jsvalue.Upper(device.Get("deveui").MustString()) == eui
		})
	}
	return false
}

func groupMembershipRetirements(rows []jsvalue.Value) []membershipRetirement {
	var groups []membershipRetirement
	for _, row := range rows {
		eui := jsvalue.Upper(row.Get("device_eui").MustString())
		index := slices.IndexFunc(groups, func(group membershipRetirement) bool { return group.eui == eui })
		if index < 0 {
			index = len(groups)
			groups = append(groups, membershipRetirement{eui: eui})
		}
		groups[index].ids = append(groups[index].ids, row.Get("schedule_uuid"))
	}
	return groups
}

func pauseMembershipPolicy(ctx context.Context, tx *farmConn, policyID, reason, at string) error {
	if _, err := tx.ExecContext(ctx, `UPDATE irrigation_policies SET enabled=0,updated_at=?,
		sync_version=COALESCE(sync_version,0)+1 WHERE policy_uuid=? AND enabled=1 AND deleted_at IS NULL`,
		at, policyID); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `UPDATE irrigation_occurrences SET state='SKIPPED',decision='SKIPPED',
		decision_reason=?,decision_at=?,updated_at=? WHERE policy_uuid=? AND state IN ('PENDING','CLAIMED')`,
		reason, at, at, policyID)
	return err
}

// supersedeMembershipClear drops a clearing plan bound to the old membership.
func supersedeMembershipClear(ctx context.Context, tx *farmConn, eui, at, reason string) error {
	control, err := loadValveControl(ctx, tx, eui)
	if err != nil {
		return err
	}
	if err := validatePlanControl(control); err != nil {
		return err
	}
	lifecycle := control.Get("lifecycle_clear")
	if control.Get("mode").MustString() != "LIFECYCLE_CLEAR" || !lifecycle.Truthy() {
		return nil
	}
	p := jsvalue.Property
	lifecycle.Set(p("state", jsvalue.Str("SUPERSEDED")))
	lifecycle.Set(p("superseded_at", jsvalue.Str(at)))
	lifecycle.Set(p("superseded_reason", jsvalue.Str(reason)))
	control.Set(p("lifecycle_clear", lifecycle))
	setFixedPlanMode(&control, "lifecycle_clear_superseded")
	return writePlanControl(ctx, tx, eui, control)
}

// prepareMembershipClears is prepareValveClearTx for each retired valve. A
// valve that still has a live fixed or other-policy schedule is left alone.
// The EUI is checked first; a valve with no schedule and no removal then
// gets no clear.
func prepareMembershipClears(ctx context.Context, tx *farmConn, retired []membershipRetirement,
	policyID jsvalue.Value, now time.Time) ([]jsvalue.Value, error) {
	var clears []jsvalue.Value
	for _, valve := range retired {
		var typeID storedValue
		err := tx.QueryRowContext(ctx, "SELECT type_id FROM devices WHERE UPPER(deveui)=UPPER(?)", valve.eui).Scan(&typeID)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if jsvalue.Upper(typeID.orString("")) != valveType {
			continue
		}
		if !hex16.MatchString(valve.eui) {
			return nil, scheduleRefusal(422, "invalid_device_eui", "device_eui must be 16 hexadecimal characters")
		}
		live, err := queryZones(ctx, tx, `SELECT condition_policy_uuid FROM valve_schedules
			WHERE UPPER(device_eui)=UPPER(?) AND deleted_at IS NULL`, valve.eui)
		if err != nil {
			return nil, err
		}
		if len(valve.ids) == 0 && len(live) == 0 && !valve.removal {
			continue
		}
		if slices.ContainsFunc(live, func(row jsvalue.Value) bool {
			under := row.Get("condition_policy_uuid")
			return under.Kind != jsvalue.String || under.MustString() != policyID.MustString()
		}) {
			continue
		}
		binding, err := readValveLifecycleBinding(ctx, tx, valve.eui, policyID, valve.ids, false)
		if err != nil {
			return nil, err
		}
		if binding.Kind != jsvalue.Object {
			return nil, scheduleRefusal(500, "lifecycle_binding_missing", "lifecycle_binding_missing")
		}
		control, err := prepareLifecycleClear(ctx, tx, valve.eui, binding, "lifecycle_clear", now,
			valve.removal, len(valve.ids) > 0 || len(live) > 0)
		if err != nil {
			return nil, err
		}
		p := jsvalue.Property
		clears = append(clears, jsvalue.Obj(p("pending", jsvalue.Bool(true)), p("device_eui", jsvalue.Str(valve.eui)),
			p("revision", control.Get("desired_revision")), p("reason", jsvalue.Str("transport_unavailable"))))
	}
	return clears, nil
}

// membershipLinkFence refuses the write while account linking is in progress.
func membershipLinkFence(ctx context.Context, tx *farmConn) error {
	var attempt sql.NullString
	err := tx.QueryRowContext(ctx, "SELECT link_attempt_json FROM sync_link_state WHERE peer_node='cloud'").Scan(&attempt)
	if err != nil && !errors.Is(err, sql.ErrNoRows) && !strings.Contains(err.Error(), "no such column") {
		return err
	}
	if jsvalue.Trim(attempt.String) != "" {
		return scheduleRefusal(409, "link_in_progress", "gateway account linking is in progress")
	}
	return nil
}

func (zone *membershipZone) noteWriters(note func(string)) {
	for _, device := range zone.devices {
		if jsvalue.Upper(device.Get("type_id").OrEmpty().MustString()) == valveType {
			note(device.Get("deveui").MustString())
		}
	}
	for _, schedule := range zone.schedules {
		note(schedule.Get("device_eui").MustString())
	}
}
