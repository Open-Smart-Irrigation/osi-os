package main

import (
	"context"
	"database/sql"
	"errors"
	"maps"
	"slices"
	"time"

	"osi-edge/internal/jsvalue"
)

func legacyScheduleZone(ctx context.Context, tx *farmConn, input jsvalue.Value) (float64, storedValue, error) {
	ref := membershipDelivery{zoneID: input.Get("zoneId"), zoneUUID: commandFirst(input.Get("zoneUuid"), input.Get("zone_uuid"))}
	id, err := ref.target(ctx, tx)
	var uuid storedValue
	if err == nil {
		err = tx.QueryRowContext(ctx, "SELECT zone_uuid FROM irrigation_zones WHERE id=? AND deleted_at IS NULL", id).Scan(&uuid)
	}
	return id, uuid, err
}

// applyLegacyScheduleTx is the legacy_schedule_write branch of lifecycle.js.
// The disposable caller owns the transaction and writers and supplies the
// mapped patch and instant. There is no command admission or ACK here.
func applyLegacyScheduleTx(ctx context.Context, tx *farmConn, input jsvalue.Value, now time.Time, held map[string]struct{}) (jsvalue.Value, error) {
	var zero jsvalue.Value
	if err := membershipLinkFence(ctx, tx); err != nil {
		return zero, err
	}
	raw := input.Get("syncVersion")
	if nullish(raw).Kind == jsvalue.Null {
		raw = input.Get("appliedSyncVersion")
	}
	var requested sql.NullFloat64
	if nullish(raw).Kind != jsvalue.Null {
		v := jsvalue.Num(raw.MustNumber())
		if !deliveryInteger(v) {
			return zero, scheduleRefusal(422, "invalid_sync_version", "syncVersion must be a non-negative safe integer")
		}
		requested = sql.NullFloat64{Float64: v.Num, Valid: true}
	}

	id, uuid, err := legacyScheduleZone(ctx, tx, input)
	if errors.Is(err, sql.ErrNoRows) {
		return zero, scheduleRefusal(404, "zone_not_found", "zone does not exist")
	}
	if err != nil {
		return zero, err
	}

	// stateValveEuis covers devices and schedules, not occurrence-only keys.
	writers := func() (map[string]struct{}, error) {
		keys, e := dailyScheduleWriterSet(ctx, tx, id, uuid, sql.NullString{}, held)
		if errors.Is(e, errDailyPolicyWriterSet) {
			return nil, scheduleRefusal(409, "membership_drift", "affected valve membership changed; retry lifecycle operation")
		}
		return keys, e
	}
	keys, err := writers()
	if err != nil {
		return zero, err
	}
	policy, err := readPlanBindingRow(ctx, tx, "SELECT * FROM irrigation_policies WHERE zone_uuid=? AND deleted_at IS NULL LIMIT 1", uuid.json())
	if err != nil {
		return zero, err
	}
	patch := commandFirst(input.Get("patch"), input.Get("schedule"))
	enabled := patch.Get("enabled")
	managed := policy.Truthy()
	explicitDisable := enabled.Kind == jsvalue.Boolean && !enabled.Bool || enabled.Kind == jsvalue.Number && enabled.Num == 0
	if managed && !explicitDisable {
		return zero, scheduleRefusal(409, "managed_schedule_conflict", "legacy schedule writes are disabled while a conditional policy exists")
	}

	read := func() (jsvalue.Value, error) {
		return readPlanBindingRow(ctx, tx, "SELECT * FROM irrigation_schedules WHERE irrigation_zone_id=?", jsvalue.Num(id))
	}
	row, err := read()
	if err != nil {
		return zero, err
	}
	live := row.Truthy() && row.Get("deleted_at").Kind == jsvalue.Null
	version := zoneFallback(row.Get("sync_version"), jsvalue.Num(0)).MustNumber()
	p := jsvalue.Property
	out := jsvalue.Obj(p("valve_euis", historyStrings(slices.Sorted(maps.Keys(keys)))))
	// A tombstone is absent for classification, but its version still
	// fences revival. Managed disable never revives a deleted legacy row.
	if requested.Valid {
		current := version
		if !live && (managed || requested.Float64 == 0) {
			current = 0
		}
		if requested.Float64 <= current {
			if requested.Float64 == current && live && (!managed || policy.Get("enabled").MustNumber() == 0) && legacyScheduleMatches(row, patch) {
				out.Set(p("replayed", jsvalue.Bool(true)))
				out.Set(p("schedule", row))
				if managed {
					out.Set(p("managed", jsvalue.Bool(true)))
					out.Set(p("policy", policy))
					out.Set(p("disabledSchedules", jsvalue.Num(0)))
					out.Set(p("clears", jsvalue.Arr()))
				}
				return out, nil
			}
			code, msg := "version_conflict", "legacy schedule version conflicts with current state"
			if !live && row.Truthy() && !managed && requested.Float64 > 0 {
				msg = "legacy schedule version is the one of the deleted schedule"
			}
			if requested.Float64 < current {
				code, msg = "stale_sync_version", "legacy schedule version is stale"
			}
			failure := scheduleRefusal(409, code, msg)
			failure.details = jsvalue.Obj(p("current_sync_version", jsvalue.Num(current)), p("requested_sync_version", jsvalue.Num(requested.Float64)))
			return zero, failure
		}
	}
	out.Set(p("managed", jsvalue.Bool(managed)))
	if managed {
		result, e := pauseVersionedDailySchedule(ctx, tx, id, policy.Get("policy_uuid").MustString(), now, requested)
		if e != nil {
			return zero, e
		}
		out.Set(p("policy", result.Get("policy")))
		out.Set(p("disabledSchedules", result.Get("disabledSchedules")))
		out.Set(p("clears", result.Get("clear_results")))
	} else {
		next := version + 1
		if requested.Valid {
			next = requested.Float64
		}
		if err = writeLegacySchedule(ctx, tx, id, row, live, patch, next, valveISO(now)); err != nil {
			return zero, err
		}
		saved, e := read()
		if e != nil {
			return zero, e
		}
		out.Set(p("schedule", saved))
		out.Set(p("disabledSchedules", jsvalue.Num(daFlag(enabled.Kind == jsvalue.Boolean && !enabled.Bool))))
		out.Set(p("clears", jsvalue.Arr()))
	}
	if _, err = writers(); err != nil {
		return zero, err
	}
	return out, nil
}

func legacyScheduleField(row, patch jsvalue.Value, key string) jsvalue.Value {
	v := patch.Get(key)
	if v.Kind == jsvalue.Undefined {
		return row.Get(key)
	}
	if key == "enabled" {
		return jsvalue.Num(daFlag(v.Truthy()))
	}
	return v
}

func legacyScheduleMatches(row, patch jsvalue.Value) bool {
	for _, k := range []string{"trigger_metric", "threshold_kpa", "duration_minutes", "enabled", "response_mode"} {
		have, want := row.Get(k), legacyScheduleField(row, patch, k)
		if k == "duration_minutes" || k == "enabled" {
			if zoneFallback(have, jsvalue.Num(0)).MustNumber() != zoneFallback(want, jsvalue.Num(0)).MustNumber() {
				return false
			}
		} else if have.Kind != want.Kind || !jwrSame(have, want) {
			return false
		}
	}
	return true
}

func writeLegacySchedule(ctx context.Context, tx *farmConn, id float64, row jsvalue.Value, live bool, patch jsvalue.Value, version float64, at string) error {
	if live {
		field := func(k string) any { return rainArg(legacyScheduleField(row, patch, k)) }
		_, err := tx.ExecContext(ctx, `UPDATE irrigation_schedules SET trigger_metric=?,threshold_kpa=?,duration_minutes=?,enabled=?,response_mode=?,deleted_at=NULL,sync_version=?,updated_at=? WHERE id=? AND deleted_at IS NULL`,
			field("trigger_metric"), field("threshold_kpa"), field("duration_minutes"), field("enabled"), field("response_mode"), version, at, row.Get("id").Num)
		return err
	}
	duration := patch.Get("duration_minutes")
	if nullish(duration).Kind == jsvalue.Null {
		duration = jsvalue.Num(0)
	}
	args := []any{
		rainArg(commandFirst(patch.Get("trigger_metric"))), rainArg(patch.Get("threshold_kpa")),
		rainArg(duration), daFlag(patch.Get("enabled").Truthy()),
		rainArg(zoneFallback(patch.Get("response_mode"), jsvalue.Str("proportional"))), version, at,
	}
	if row.Truthy() {
		_, err := tx.ExecContext(ctx, `UPDATE irrigation_schedules SET trigger_metric=?,threshold_kpa=?,duration_minutes=?,enabled=?,response_mode=?,deleted_at=NULL,sync_version=?,updated_at=? WHERE id=?`, append(args, row.Get("id").Num)...)
		return err
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO irrigation_schedules(trigger_metric,threshold_kpa,duration_minutes,enabled,response_mode,sync_version,updated_at,created_at,irrigation_zone_id) VALUES(?,?,?,?,?,?,?,?,?)`, append(args, at, id)...)
	return err
}
