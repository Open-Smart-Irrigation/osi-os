//go:build eventtrace

package main

// Private single-valve conditional due worker for the event-trace harness.
// It exists only in eventtrace builds and registers its timer only when
// OSI_TRACE_CONDITIONAL_DUE=1. Stock builds have no registration, writes or
// checkpoint effect. The synthetic qualification provider admits only the
// valve named by OSI_TRACE_CONDITIONAL_QUALIFIED.
//
// Node source: osi-irrigation-policy/worker.js (runDue, prepareCandidate),
// osi-valve-control/dispatch.js (findConflict, ensureConditionalReservation,
// captureEffectSnapshotTx, claimOwnerAttemptTx, recoverValveCommand). Any
// candidate whose shape this slice does not port is deferred: the admitted
// transaction rolls back, nothing is written and the checkpoint stays put.

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"os"
	"sort"
	"time"

	"github.com/chirpstack/chirpstack/api/go/v4/api"
	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"

	"osi-edge/internal/jsvalue"
)

func init() {
	if os.Getenv("OSI_TRACE_CONDITIONAL_DUE") != "1" {
		return
	}
	// The stock conditional-due-tick registration (conditional_due_tick.go)
	// runs this worker in place of the stock one.
	conditionalDueTraceTick = (*backend).conditionalDueTick
}

const (
	dueLookback      = 24 * time.Hour
	dueAuditOverlap  = 10 * time.Minute
	dueNextHorizon   = 8 * 24 * time.Hour
	dueDecisionLimit = 10 * time.Minute
	dueSyntheticID   = "synthetic-conditional-trace"
)

// errDueDeferred rolls the admitted transaction back with zero effects.
type errDueDeferred struct{ reason string }

func (e errDueDeferred) Error() string { return "conditional due deferred: " + e.reason }

func dueDefer(reason string) error { return errDueDeferred{reason} }

var dueStressRank = map[string]int{"none": 0, "mild": 1, "moderate": 2, "significant": 3, "severe": 4}

var dueKnownActions = map[string]bool{
	"decrease_20": true, "decrease_10": true, "maintain": true, "increase_10": true, "increase_20": true,
	"emergency_irrigate": true, "maintain_recovery_hold": true, "maintain_rain_suppression": true,
}

func dueQualification(eui string) (bool, string, int) {
	if want := os.Getenv("OSI_TRACE_CONDITIONAL_QUALIFIED"); want != "" && valveWriterKey(want) == eui {
		return true, dueSyntheticID, 0
	}
	return false, "", 0
}

func dueParse(s string) (time.Time, bool) {
	at, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return time.Time{}, false
	}
	return at.UTC(), true
}

// worker.js JOINED_COLUMNS, in its order.
const dueJoinedColumns = `p.policy_uuid, p.zone_uuid, p.condition_json, COALESCE(p.timezone,'UTC'),
  p.enabled, p.observation_window_minutes, p.min_interval_minutes, p.max_daily_minutes,
  p.delivery_settings_json, p.effective_from, p.sync_version, p.deleted_at,
  iz.id, iz.zone_uuid, vs.schedule_uuid, vs.device_eui, vs.kind, vs.weekdays_mask, vs.start_time,
  vs.duration_minutes, vs.timezone, vs.enabled, vs.sync_version, vs.condition_policy_uuid,
  vs.effective_from, vs.deleted_at, d.type_id, d.irrigation_zone_id, d.deleted_at,
  d.current_state, d.updated_at`

const dueJoinedFrom = `FROM irrigation_policies p
  JOIN irrigation_zones iz ON iz.zone_uuid=p.zone_uuid AND iz.deleted_at IS NULL
  JOIN valve_schedules vs ON vs.condition_policy_uuid=p.policy_uuid
  JOIN devices d ON UPPER(d.deveui)=UPPER(vs.device_eui)
    AND d.irrigation_zone_id=iz.id AND d.deleted_at IS NULL`

const dueActiveWhere = `WHERE p.enabled=1 AND p.deleted_at IS NULL
    AND vs.kind='WEEKLY' AND vs.enabled=1 AND vs.deleted_at IS NULL
    AND d.type_id='STREGA_VALVE'`

type dueRow struct {
	policyUUID, zoneUUID, conditionJSON, policyTZ string
	policyEnabled                                 sql.NullInt64
	obsWindow, minInterval, maxDaily              sql.NullInt64
	deliveryJSON, policyEffective                 sql.NullString
	policySync                                    sql.NullInt64
	policyDeleted                                 sql.NullString
	zoneID                                        int64
	currentZoneUUID                               string
	scheduleUUID, device, kind                    string
	weekdays                                      sql.NullInt64
	startTime                                     sql.NullString
	duration                                      sql.NullInt64
	scheduleTZ                                    sql.NullString
	scheduleEnabled, scheduleSync                 sql.NullInt64
	conditionPolicy, scheduleEffective            sql.NullString
	scheduleDeleted                               sql.NullString
	typeID                                        sql.NullString
	deviceZone                                    sql.NullInt64
	deviceDeleted, currentState, deviceUpdated    sql.NullString
}

type dueScanner interface{ Scan(...any) error }

func scanDueRow(s dueScanner) (dueRow, error) {
	var r dueRow
	err := s.Scan(&r.policyUUID, &r.zoneUUID, &r.conditionJSON, &r.policyTZ,
		&r.policyEnabled, &r.obsWindow, &r.minInterval, &r.maxDaily,
		&r.deliveryJSON, &r.policyEffective, &r.policySync, &r.policyDeleted,
		&r.zoneID, &r.currentZoneUUID, &r.scheduleUUID, &r.device, &r.kind, &r.weekdays, &r.startTime,
		&r.duration, &r.scheduleTZ, &r.scheduleEnabled, &r.scheduleSync, &r.conditionPolicy,
		&r.scheduleEffective, &r.scheduleDeleted, &r.typeID, &r.deviceZone, &r.deviceDeleted,
		&r.currentState, &r.deviceUpdated)
	r.device = valveWriterKey(r.device)
	return r, err
}

func (r dueRow) scheduleZone() string {
	if r.scheduleTZ.Valid && r.scheduleTZ.String != "" {
		return r.scheduleTZ.String
	}
	return r.policyTZ
}

type dueCandidate struct {
	row                           dueRow
	durable                       bool
	set                           []string
	scheduleUUID, policyUUID      string
	localDate, localTime, dueText string
	due                           time.Time
	device                        string
	policySync, scheduleSync      int64
}

func (c dueCandidate) identity() string {
	return c.scheduleUUID + "|" + c.localDate + "|" + c.localTime
}

type dueSummary struct {
	checkpointSafe bool
}

// conditionalDueTick is runDue. tick() already holds b.writes.RLock.
func (b *backend) conditionalDueTick(ctx context.Context) error {
	if !eventTraceLiveTimers() {
		return nil
	}
	now := eventTraceNow()
	var lastTick, lastDue sql.NullString
	err := b.db.QueryRowContext(ctx, `SELECT last_trusted_tick_at,last_decided_due_at
		FROM irrigation_runtime_state WHERE singleton_id=1`).Scan(&lastTick, &lastDue)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if lastDue.Valid {
		at, ok := dueParse(lastDue.String)
		if !ok || now.Before(at) {
			eventTrace("conditional-due-untrusted", "lower_bound")
			return nil
		}
	}
	candidates, safe, err := b.discoverDueCandidates(ctx, now, lastTick, lastDue)
	if err != nil {
		return err
	}
	summary := dueSummary{checkpointSafe: safe}
	for _, candidate := range candidates {
		if err := b.runDueCandidate(ctx, candidate); err != nil {
			summary.checkpointSafe = false
			var deferred errDueDeferred
			if errors.As(err, &deferred) {
				eventTrace("conditional-due-deferred", candidate.identity()+"="+deferred.reason)
			} else {
				log.Printf("conditional due %s: %v", candidate.identity(), err)
			}
		}
	}
	if !summary.checkpointSafe {
		eventTrace("conditional-due-complete", "checkpoint-held")
		return nil
	}
	tx, err := b.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := dueRuntimeState(ctx, tx, "last_trusted_tick_at", valveISO(now), valveISO(now)); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	eventTrace("conditional-due-complete", "checkpoint-committed")
	return nil
}

// Discovery reads every row into memory and closes each cursor before any
// writer is taken (valve_writer.go valveDeviceKeys).
func (b *backend) discoverDueCandidates(ctx context.Context, now time.Time, lastTick, lastDue sql.NullString) ([]dueCandidate, bool, error) {
	safe := true
	rows, err := b.db.QueryContext(ctx, "SELECT "+dueJoinedColumns+" "+dueJoinedFrom+" "+dueActiveWhere+
		" ORDER BY vs.device_eui, vs.schedule_uuid")
	if err != nil {
		return nil, false, err
	}
	var active []dueRow
	for rows.Next() {
		row, err := scanDueRow(rows)
		if err != nil {
			rows.Close()
			return nil, false, err
		}
		active = append(active, row)
	}
	if err := rows.Close(); err != nil {
		return nil, false, err
	}
	sets := map[string]map[string]bool{}
	for _, row := range active {
		if sets[row.policyUUID] == nil {
			sets[row.policyUUID] = map[string]bool{}
		}
		sets[row.policyUUID][row.device] = true
	}

	lower := now.Add(-dueLookback)
	if lastTick.Valid {
		if from, ok := dueParse(lastTick.String); ok && !now.Before(from) {
			if floor := now.Add(-dueLookback); from.Before(floor) {
				from = floor
			}
			if overlap := from.Add(-dueAuditOverlap); overlap.After(lower) {
				lower = overlap
			}
		}
	}
	from := lower.Add(-time.Millisecond)
	var decided time.Time
	if lastDue.Valid {
		decided, _ = dueParse(lastDue.String)
	}

	var result []dueCandidate
	for _, row := range active {
		if row.policyTZ != "UTC" || row.scheduleZone() != "UTC" {
			safe = false // non-UTC calendars are not ported
			eventTrace("conditional-due-deferred", row.scheduleUUID+"=timezone_not_ported")
			continue
		}
		var policyEffective time.Time
		if row.policyEffective.Valid {
			policyEffective, _ = dueParse(row.policyEffective.String)
		}
		for _, due := range dueWeeklyBetween(row, from, now) {
			if !policyEffective.IsZero() && !due.After(policyEffective) {
				continue
			}
			set := make([]string, 0, len(sets[row.policyUUID]))
			for device := range sets[row.policyUUID] {
				set = append(set, device)
			}
			sort.Strings(set)
			result = append(result, dueCandidate{row: row, set: set, scheduleUUID: row.scheduleUUID,
				policyUUID: row.policyUUID, localDate: due.Format("2006-01-02"), localTime: due.Format("15:04"),
				dueText: valveISO(due), due: due, device: row.device,
				policySync: row.policySync.Int64, scheduleSync: row.scheduleSync.Int64})
		}
	}
	// A due time below last_decided_due_at is only a lower bound: skip it
	// only when its exact row is terminal.
	kept := result[:0]
	for _, c := range result {
		if !decided.IsZero() && c.due.Before(decided) {
			var state sql.NullString
			err := b.db.QueryRowContext(ctx, `SELECT state FROM irrigation_occurrences
				WHERE schedule_uuid=? AND local_date=? AND local_time=?`, c.scheduleUUID, c.localDate, c.localTime).Scan(&state)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return nil, false, err
			}
			if err == nil && !dueUnfinished(state.String) {
				continue
			}
		}
		kept = append(kept, c)
	}
	result = kept

	// Durable owners. Calendar candidates take precedence for the same key.
	seen := map[string]bool{}
	for _, c := range result {
		seen[c.identity()] = true
	}
	durable, err := b.db.QueryContext(ctx, `SELECT schedule_uuid,local_date,local_time,COALESCE(policy_uuid,''),
		device_eui,due_at,COALESCE(policy_sync_version,policy_revision),COALESCE(schedule_sync_version,schedule_revision)
		FROM irrigation_occurrences WHERE state IN ('PENDING','CLAIMED','RESERVED','ATTEMPTED')
		ORDER BY due_at, schedule_uuid, local_date, local_time`)
	if err != nil {
		return nil, false, err
	}
	var owners []dueCandidate
	for durable.Next() {
		var c dueCandidate
		var policySync, scheduleSync sql.NullInt64
		if err := durable.Scan(&c.scheduleUUID, &c.localDate, &c.localTime, &c.policyUUID, &c.device, &c.dueText,
			&policySync, &scheduleSync); err != nil {
			durable.Close()
			return nil, false, err
		}
		c.device = valveWriterKey(c.device)
		c.durable, c.set = true, []string{c.device}
		c.policySync, c.scheduleSync = policySync.Int64, scheduleSync.Int64
		owners = append(owners, c)
	}
	if err := durable.Close(); err != nil {
		return nil, false, err
	}
	for _, c := range owners {
		due, ok := dueParse(c.dueText)
		if !ok || due.After(now) || seen[c.identity()] {
			continue
		}
		c.due = due
		seen[c.identity()] = true
		result = append(result, c)
	}
	sort.SliceStable(result, func(i, j int) bool {
		x, y := result[i], result[j]
		if x.dueText != y.dueText {
			return x.dueText < y.dueText
		}
		if x.scheduleUUID != y.scheduleUUID {
			return x.scheduleUUID < y.scheduleUUID
		}
		return x.policyUUID < y.policyUUID
	})
	return result, safe, nil
}

func dueUnfinished(state string) bool {
	return state == "PENDING" || state == "CLAIMED" || state == "RESERVED" || state == "ATTEMPTED"
}

// occurrencesBetween for a UTC weekly schedule.
func dueWeeklyBetween(row dueRow, from, to time.Time) []time.Time {
	if row.kind != "WEEKLY" || row.scheduleEnabled.Int64 == 0 || row.scheduleDeleted.Valid || !row.startTime.Valid {
		return nil
	}
	clock, err := time.Parse("15:04", row.startTime.String)
	if err != nil || len(row.startTime.String) != 5 {
		return nil
	}
	var effective time.Time
	if row.scheduleEffective.Valid {
		var ok bool
		if effective, ok = dueParse(row.scheduleEffective.String); !ok {
			return nil
		}
	}
	var out []time.Time
	day := time.Date(from.Year(), from.Month(), from.Day(), 0, 0, 0, 0, time.UTC)
	last := time.Date(to.Year(), to.Month(), to.Day(), 0, 0, 0, 0, time.UTC)
	for ; !day.After(last); day = day.AddDate(0, 0, 1) {
		if (row.weekdays.Int64>>uint(day.Weekday()))&1 == 0 {
			continue
		}
		due := day.Add(time.Duration(clock.Hour())*time.Hour + time.Duration(clock.Minute())*time.Minute)
		if due.Before(from) || due.After(to) || !effective.IsZero() && !due.After(effective) {
			continue
		}
		out = append(out, due)
	}
	return out
}

// runDueCandidate takes the stored device's writer once. The membership
// recheck, recovery and every mutation happen inside the admitted transaction.
func (b *backend) runDueCandidate(ctx context.Context, c dueCandidate) error {
	if len(c.set) != 1 || c.set[0] != c.device {
		return dueDefer("policy_valve_set_not_single")
	}
	unlock, err := b.valves.lock(ctx, c.device, "conditional-due")
	if err != nil {
		return err
	}
	defer unlock()
	send, err := b.admitDueCandidate(ctx, c)
	if err != nil || send == nil {
		return err
	}
	if err := eventTraceGate(ctx, "conditional-before-attempt", c.device); err != nil {
		return err // the owner stays RESERVED and the next tick resumes it
	}
	return b.sendDueOwner(ctx, c, *send)
}

type dueOwner struct {
	expectationID, commandID string
	transport                jsvalue.Value
	expires                  time.Time
	expiresText              string
	frame                    []byte
	minutes                  int
	qualificationID          string
	qualificationMargin      int
}

type dueOccurrence struct {
	state, deviceEUI, dueAt         string
	commandID, expiresAt, attempted sql.NullString
	policyUUID                      sql.NullString
}

func readDueOccurrence(ctx context.Context, tx *farmTx, c dueCandidate) (*dueOccurrence, error) {
	var o dueOccurrence
	err := tx.QueryRowContext(ctx, `SELECT state,UPPER(TRIM(device_eui)),due_at,command_id,expires_at,attempted_at,policy_uuid
		FROM irrigation_occurrences WHERE schedule_uuid=? AND local_date=? AND local_time=?`,
		c.scheduleUUID, c.localDate, c.localTime).Scan(&o.state, &o.deviceEUI, &o.dueAt, &o.commandID, &o.expiresAt, &o.attempted, &o.policyUUID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return &o, err
}

// admitDueCandidate returns an owner to send after its transaction commits,
// or nil when nothing goes to the radio.
func (b *backend) admitDueCandidate(ctx context.Context, c dueCandidate) (*dueOwner, error) {
	now := eventTraceNow()
	tx, err := b.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	current, err := dueCurrentRow(ctx, tx, c.policyUUID, c.scheduleUUID)
	if err != nil {
		return nil, err
	}
	if !c.durable {
		set, err := duePolicySet(ctx, tx, c.policyUUID)
		if err != nil {
			return nil, err
		}
		if len(set) != 1 || set[0] != c.device {
			return nil, dueDefer("policy_valve_set_changed")
		}
	} else if current != nil && current.device != c.device {
		current = nil // durableCandidate falls back when the schedule moved
	}
	existing, err := readDueOccurrence(ctx, tx, c)
	if err != nil {
		return nil, err
	}
	if existing != nil && existing.deviceEUI != c.device {
		return nil, dueDefer("occurrence_device_mismatch")
	}

	if existing != nil && existing.state == "ATTEMPTED" {
		if err := dueRecoverAttempt(ctx, tx, existing, now); err != nil {
			return nil, err
		}
		return nil, tx.Commit()
	}
	if existing != nil && !(existing.state == "PENDING" || existing.state == "CLAIMED" || existing.state == "RESERVED") {
		return nil, nil // terminal replay
	}
	if current == nil || !dueActiveAuthority(*current, c) {
		return nil, dueDefer("scope_lost")
	}
	// The slice shape applies to every candidate that could write or send,
	// durable owners included: a durable RESERVED row must not rescue a
	// calendar shape the slice refuses. Recovery above never sends.
	if current.policyTZ != "UTC" || current.scheduleZone() != "UTC" {
		return nil, dueDefer("timezone_not_ported")
	}
	if set, err := duePolicySet(ctx, tx, c.policyUUID); err != nil {
		return nil, err
	} else if len(set) != 1 || set[0] != c.device {
		return nil, dueDefer("policy_valve_set_not_single")
	}
	if current.policySync.Int64 != c.policySync || current.scheduleSync.Int64 != c.scheduleSync {
		return nil, dueDefer("revision_conflict")
	}
	condition, err := valveStoredJSON(current.conditionJSON)
	if err != nil {
		return nil, dueDefer("condition_malformed")
	}
	if jsvalue.Upper(condition.Get("kind").OrEmpty().MustString()) != "DENDRO" ||
		condition.Get("response_mode").OrEmpty().MustString() != "fixed" {
		return nil, dueDefer("condition_not_ported")
	}
	if err := dueClockBounds(ctx, tx, current.zoneID, now); err != nil {
		return nil, err
	}

	if existing != nil && existing.state == "RESERVED" {
		owner, err := dueResume(ctx, tx, *current, c, existing, now)
		if err != nil || owner == nil {
			if err == nil {
				err = tx.Commit()
			}
			return nil, err
		}
		return owner, tx.Commit()
	}
	if existing != nil {
		return nil, dueDefer("unfinished_claim_not_ported")
	}
	owner, err := dueReserve(ctx, tx, *current, c, condition, now)
	if err != nil {
		return nil, err
	}
	if err := eventTraceGate(ctx, "conditional-before-reservation-commit", c.device); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	eventTrace("conditional-due-reserved", c.device)
	return owner, nil
}

func dueCurrentRow(ctx context.Context, tx *farmTx, policy, schedule string) (*dueRow, error) {
	row, err := scanDueRow(tx.QueryRowContext(ctx, "SELECT "+dueJoinedColumns+" "+dueJoinedFrom+
		" WHERE p.policy_uuid=? AND vs.schedule_uuid=? LIMIT 1", policy, schedule))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &row, nil
}

func duePolicySet(ctx context.Context, tx *farmTx, policy string) ([]string, error) {
	rows, err := tx.QueryContext(ctx, "SELECT DISTINCT UPPER(TRIM(vs.device_eui)) "+dueJoinedFrom+" "+dueActiveWhere+
		" AND p.policy_uuid=? ORDER BY 1", policy)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var set []string
	for rows.Next() {
		var eui string
		if err := rows.Scan(&eui); err != nil {
			return nil, err
		}
		set = append(set, eui)
	}
	return set, rows.Err()
}

// worker.js activeAuthority.
func dueActiveAuthority(r dueRow, c dueCandidate) bool {
	if r.policyEnabled.Int64 != 1 || r.policyDeleted.Valid || r.kind != "WEEKLY" ||
		r.scheduleEnabled.Int64 != 1 || r.scheduleDeleted.Valid || r.scheduleZone() != r.policyTZ {
		return false
	}
	if r.policyUUID != c.policyUUID || r.scheduleUUID != c.scheduleUUID ||
		!r.conditionPolicy.Valid || r.conditionPolicy.String != c.policyUUID {
		return false
	}
	if !c.durable && (r.zoneUUID != c.row.zoneUUID || r.currentZoneUUID != c.row.currentZoneUUID) {
		return false
	}
	return r.typeID.String == "STREGA_VALVE" && r.deviceZone.Valid && r.deviceZone.Int64 == r.zoneID
}

// clock-bounds.js readClockBounds for DENDRO plus openClockStatus.
func dueClockBounds(ctx context.Context, tx *farmTx, zone int64, now time.Time) error {
	var lastDue sql.NullString
	err := tx.QueryRowContext(ctx, "SELECT last_decided_due_at FROM irrigation_runtime_state WHERE singleton_id=1").Scan(&lastDue)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if lastDue.Valid && lastDue.String != "" {
		at, ok := dueParse(lastDue.String)
		if !ok || now.Before(at) {
			return dueDefer("clock_untrusted_lower_bound")
		}
	}
	rows, err := tx.QueryContext(ctx, `SELECT r.recorded_at FROM dendrometer_readings r
		JOIN devices d ON d.deveui=r.deveui
		WHERE d.irrigation_zone_id=? AND d.type_id='DRAGINO_LSN50' AND d.dendro_enabled=1 AND d.deleted_at IS NULL`, zone)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var recorded sql.NullString
		if err := rows.Scan(&recorded); err != nil {
			return err
		}
		at, ok := dueParse(recorded.String)
		if !ok || now.Before(at) {
			return dueDefer("clock_untrusted_lower_bound")
		}
	}
	return rows.Err()
}

// push.js conditionalReadinessTx, including its guarded READY write.
func dueReadiness(ctx context.Context, tx *farmTx, eui string) (jsvalue.Value, bool, error) {
	var raw, generation sql.NullString
	err := tx.QueryRowContext(ctx, `SELECT conditional_control_json,strega_generation FROM valve_settings
		WHERE UPPER(device_eui)=UPPER(?)`, eui).Scan(&raw, &generation)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return jsvalue.Value{}, false, err
	}
	if !raw.Valid {
		return jsvalue.Value{}, false, nil
	}
	control, err := valveStoredJSON(raw.String)
	if err != nil {
		return jsvalue.Value{}, false, dueDefer("conditional_control_malformed")
	}
	revision := control.Get("desired_revision")
	required := control.Get("required_push_ids")
	if revision.Kind != jsvalue.String || revision.MustString() == "" || required.Kind != jsvalue.Array || len(required.List) == 0 {
		return jsvalue.Value{}, false, nil
	}
	if g := control.Get("generation"); g.Truthy() && (!generation.Valid || g.Kind != jsvalue.String || g.MustString() != generation.String) {
		return jsvalue.Value{}, false, nil
	}
	ids := make([]string, 0, len(required.List))
	unique := map[string]bool{}
	for _, id := range required.List {
		if id.Kind != jsvalue.String {
			return jsvalue.Value{}, false, dueDefer("required_push_ids_not_ported")
		}
		if unique[id.MustString()] {
			return jsvalue.Value{}, false, nil // the IN query returns fewer rows than required
		}
		unique[id.MustString()] = true
		ids = append(ids, id.MustString())
	}
	for _, id := range ids {
		var state sql.NullString
		err := tx.QueryRowContext(ctx, `SELECT state FROM valve_schedule_pushes WHERE UPPER(device_eui)=UPPER(?) AND push_id=?`,
			eui, id).Scan(&state)
		if errors.Is(err, sql.ErrNoRows) || err == nil && state.String != "ACKED" {
			return jsvalue.Value{}, false, nil
		}
		if err != nil {
			return jsvalue.Value{}, false, err
		}
	}
	p := jsvalue.Property
	control.Set(p("readiness", jsvalue.Obj(p("state", jsvalue.Str("READY")), p("revision", revision),
		p("reason", jsvalue.Str("all_current_clear_acked")))))
	next := valveJSON(control)
	result, err := tx.ExecContext(ctx, `UPDATE valve_settings SET conditional_control_json=?, updated_at=datetime('now')
		WHERE device_eui=? AND conditional_control_json=?`, next, eui, raw.String)
	if err != nil {
		return jsvalue.Value{}, false, err
	}
	if count, err := result.RowsAffected(); err != nil || count != 1 {
		return jsvalue.Value{}, false, dueDefer("readiness_revision_changed")
	}
	readiness := jsvalue.Obj(p("state", jsvalue.Str("READY")), p("ready", jsvalue.Bool(true)), p("persisted", jsvalue.Bool(true)),
		p("revision", revision), p("required_push_ids", required), p("blocking_predecessor_push_ids", jsvalue.Arr()),
		p("reason", jsvalue.Str("all_current_clear_acked")))
	return readiness, true, nil
}

// worker.js resumeGateReason: readiness, skip-today, pause, incident.
func dueResumeGate(ctx context.Context, tx *farmTx, eui, localDate string) (string, jsvalue.Value, error) {
	readiness, ready, err := dueReadiness(ctx, tx, eui)
	if err != nil {
		return "", readiness, err
	}
	if !ready {
		return "plan_update_pending", readiness, nil
	}
	var schedulerStatus, skipDate, raw sql.NullString
	err = tx.QueryRowContext(ctx, `SELECT scheduler_status,skip_today_date,conditional_control_json FROM valve_settings
		WHERE UPPER(device_eui)=UPPER(?)`, eui).Scan(&schedulerStatus, &skipDate, &raw)
	if err != nil {
		return "", readiness, err
	}
	statusText := jsvalue.Upper(schedulerStatus.String)
	if statusText == "SKIP_TODAY" && skipDate.String == localDate {
		return "skip_today", readiness, nil
	}
	if statusText == "DEACTIVATED" {
		return "scheduler_paused", readiness, nil
	}
	control, err := valveStoredJSON(raw.String)
	if err != nil {
		return "", readiness, dueDefer("conditional_control_malformed")
	}
	if incident := control.Get("incident"); incident.Truthy() {
		if incident.Kind != jsvalue.Object || incident.Get("state").Kind != jsvalue.String {
			return "", readiness, dueDefer("incident_malformed")
		}
		if incident.Get("state").MustString() != "RECONCILED" {
			return "unexpected_watering", readiness, nil
		}
	}
	return "", readiness, nil
}

// readDendroEvidence plus evaluateDendro. Only a MET result is ported.
func dueDendroEvidence(ctx context.Context, tx *farmTx, zone int64, condition jsvalue.Value, due time.Time) (observation, evaluation jsvalue.Value, action string, err error) {
	rows, err := tx.QueryContext(ctx, `SELECT recommendation_json, computed_at FROM zone_daily_recommendations
		WHERE zone_id = ? ORDER BY computed_at DESC, id DESC`, zone)
	if err != nil {
		return
	}
	type recommendation struct {
		raw      sql.NullString
		computed time.Time
		text     sql.NullString
	}
	var list []recommendation
	for rows.Next() {
		var r recommendation
		if err = rows.Scan(&r.raw, &r.text); err != nil {
			rows.Close()
			return
		}
		at, ok := dueParse(r.text.String)
		if !ok {
			continue
		}
		r.computed = at
		list = append(list, r)
	}
	if err = rows.Close(); err != nil {
		return
	}
	sort.SliceStable(list, func(i, j int) bool { return list[i].computed.After(list[j].computed) })
	var chosen *recommendation
	for i := range list {
		if list[i].computed.After(due) || due.Sub(list[i].computed) > 36*time.Hour {
			continue
		}
		chosen = &list[i]
		break
	}
	if chosen == nil || !chosen.raw.Valid {
		err = dueDefer("dendro_evidence_missing")
		return
	}
	parsed, perr := valveStoredJSON(chosen.raw.String)
	if perr != nil {
		err = dueDefer("dendro_raw_evidence_missing")
		return
	}
	rawEvidence := parsed.Get("raw_evidence")
	if !rawEvidence.Truthy() {
		rawEvidence = parsed.Get("rawEvidence")
	}
	rawDecision := parsed.Get("raw_decision")
	if !rawDecision.Truthy() {
		rawDecision = parsed.Get("rawDecision")
	}
	if rawEvidence.Kind != jsvalue.Object || rawDecision.Kind != jsvalue.Object {
		err = dueDefer("dendro_raw_evidence_missing")
		return
	}
	inner := rawEvidence.Get("analysis")
	if !inner.Truthy() {
		inner = rawEvidence
	}
	if inner.Kind != jsvalue.Object {
		err = dueDefer("dendro_evidence_shape_not_ported")
		return
	}
	version := rawEvidence.Get("version")
	if !version.Truthy() {
		version = rawDecision.Get("version")
	}
	if !version.Truthy() {
		version = jsvalue.Num(1)
	}
	if version.Kind != jsvalue.Number {
		err = dueDefer("dendro_version_not_ported")
		return
	}
	p := jsvalue.Property
	analysis := jsvalue.Obj(p("version", version))
	for _, field := range inner.Fields {
		analysis.Set(field)
	}
	pick := func(a, b jsvalue.Value) jsvalue.Value {
		if a.Truthy() {
			return a
		}
		return b
	}
	analysis.Set(p("computed_at", pick(inner.Get("computed_at"), pick(rawDecision.Get("computed_at"), jsvalue.Str(chosen.text.String)))))
	analysis.Set(p("action", pick(inner.Get("action"), rawDecision.Get("action"))))
	analysis.Set(p("stress", pick(inner.Get("stress"), pick(rawDecision.Get("stress"), parsed.Get("zone_stress")))))
	trees := inner.Get("usable_tree_count")
	if trees.Kind == jsvalue.Undefined || trees.Kind == jsvalue.Null {
		trees = rawDecision.Get("usable_tree_count")
	}
	if trees.Kind == jsvalue.Undefined || trees.Kind == jsvalue.Null {
		trees = parsed.Get("usable_tree_count")
	}
	analysis.Set(p("usable_tree_count", trees))

	computed := analysis.Get("computed_at")
	computedAt, ok := dueParse(computed.OrEmpty().MustString())
	if computed.Kind != jsvalue.String || !ok || computedAt.After(due) || due.Sub(computedAt) > 36*time.Hour {
		err = dueDefer("dendro_evidence_stale")
		return
	}
	if !valveWhole(trees, 1, 1e15) {
		err = dueDefer("dendro_no_usable_trees")
		return
	}
	stress := analysis.Get("stress")
	minimum := condition.Get("minimum_stress")
	if stress.Kind != jsvalue.String || minimum.Kind != jsvalue.String || analysis.Get("action").Kind != jsvalue.String {
		err = dueDefer("dendro_shape_not_ported")
		return
	}
	stressText, minimumText := jsvalue.Lower(stress.MustString()), jsvalue.Lower(minimum.MustString())
	action = analysis.Get("action").MustString()
	rank, known := dueStressRank[stressText]
	floor, knownFloor := dueStressRank[minimumText]
	if !known || stressText == "none" || !dueKnownActions[action] || !knownFloor || minimumText == "none" ||
		action == "maintain_recovery_hold" || action == "maintain_rain_suppression" || rank < floor {
		err = dueDefer("condition_not_met_or_unknown")
		return
	}
	observation = jsvalue.Obj(p("analysis", analysis), p("sources", jsvalue.Arr(jsvalue.Obj(
		p("kind", jsvalue.Str("DENDRO")), p("version", analysis.Get("version")), p("computed_at", computed)))))
	evaluation = jsvalue.Obj(p("status", jsvalue.Str("MET")), p("reason", jsvalue.Str("stress_threshold_met")),
		p("value", jsvalue.Str(stressText)), p("unit", jsvalue.Str("stress")),
		p("sources", jsvalue.Arr(jsvalue.Obj(p("analysis", analysis)))))
	return
}

// Accounting, observation and conflict are ported only for a valve with no
// other owner: no expectation, no occurrence holding a command and no opaque
// queue entry. getDailyAccountingTx, hasBlockingObservation and findConflict
// read exactly these rows, so the empty case is exact.
func dueValveHasOwners(ctx context.Context, tx *farmTx, eui string) (bool, error) {
	var expectations, occurrences int
	err := tx.QueryRowContext(ctx, `SELECT
		(SELECT count(*) FROM valve_actuation_expectations WHERE UPPER(device_eui)=UPPER(?1)),
		(SELECT count(*) FROM irrigation_occurrences WHERE UPPER(device_eui)=UPPER(?1) AND command_id IS NOT NULL)`, eui).
		Scan(&expectations, &occurrences)
	if err != nil {
		return false, err
	}
	var raw sql.NullString
	err = tx.QueryRowContext(ctx, `SELECT conditional_control_json FROM valve_settings WHERE device_eui=?`, eui).Scan(&raw)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	control, perr := valveStoredJSON(raw.String)
	if perr != nil {
		return true, nil
	}
	opaque := control.Get("opaque")
	return expectations > 0 || occurrences > 0 || opaque.Kind == jsvalue.Array && len(opaque.List) > 0 ||
		opaque.Kind != jsvalue.Undefined && opaque.Kind != jsvalue.Array && opaque.Kind != jsvalue.Null, nil
}

func dueOtherSchedules(ctx context.Context, tx *farmTx, eui, schedule string) (bool, error) {
	var count int
	err := tx.QueryRowContext(ctx, `SELECT count(*) FROM valve_schedules WHERE UPPER(device_eui)=UPPER(?)
		AND kind='WEEKLY' AND enabled=1 AND deleted_at IS NULL AND schedule_uuid<>?`, eui, schedule).Scan(&count)
	return count > 0, err
}

func dueDeliveryInterval(raw sql.NullString, eui string) (int, string) {
	settings, err := valveStoredJSON(raw.String)
	if err == nil {
		if candidate := settings.Get(eui).Get("delivery_interval_minutes"); valveWhole(candidate, 1, 60) {
			return int(candidate.Num), "policy"
		}
	}
	return 10, "documented_default"
}

// dueReserve is the fresh path of prepareCandidate for the ported shape. It
// issues the five occurrence writes and the expectation writes in Node order.
func dueReserve(ctx context.Context, tx *farmTx, r dueRow, c dueCandidate, condition jsvalue.Value, now time.Time) (*dueOwner, error) {
	elapsed := now.Sub(c.due)
	if elapsed < 0 || elapsed > dueDecisionLimit {
		return nil, dueDefer("outside_decision_window")
	}
	gate, readiness, err := dueResumeGate(ctx, tx, c.device, c.localDate)
	if err != nil {
		return nil, err
	}
	if gate != "" {
		return nil, dueDefer(gate)
	}
	observation, evaluation, action, err := dueDendroEvidence(ctx, tx, r.zoneID, condition, c.due)
	if err != nil {
		return nil, err
	}
	qualified, identity, margin := dueQualification(c.device)
	if !qualified {
		return nil, dueDefer("qualification_unavailable")
	}
	minutes := int(r.duration.Int64)
	if !r.duration.Valid || minutes < 1 || minutes > 240 || !dueKnownActions[action] {
		return nil, dueDefer("invalid_duration")
	}
	if other, err := dueOtherSchedules(ctx, tx, c.device, c.scheduleUUID); err != nil || other {
		if err == nil {
			err = dueDefer("multiple_schedules_not_ported")
		}
		return nil, err
	}
	var next time.Time
	for _, at := range dueWeeklyBetween(r, c.due.Add(time.Millisecond), c.due.Add(dueNextHorizon)) {
		next = at
		break
	}
	gap := int(r.minInterval.Int64)
	if !r.minInterval.Valid || gap < 0 || gap > 1440 || !r.maxDaily.Valid {
		return nil, dueDefer("invalid_policy_bounds")
	}
	interval, source := dueDeliveryInterval(r.deliveryJSON, c.device)
	allowance := 10 + 2*interval + 1
	latest := c.due.Add(time.Duration(allowance) * time.Minute)
	if !next.IsZero() {
		delta := next.Sub(c.due)
		if delta < time.Duration(minutes+gap+allowance)*time.Minute {
			return nil, dueDefer("bounds_failure")
		}
	}
	queueExpiry := latest.Add(-time.Duration(margin) * time.Second)
	reservationEnd := latest.Add(time.Duration(minutes) * time.Minute)
	if !queueExpiry.After(now) {
		return nil, dueDefer("command_expired")
	}
	localDays := dueUTCDays(now, reservationEnd)
	if len(localDays) == 0 {
		return nil, dueDefer("command_expired")
	}
	if owners, err := dueValveHasOwners(ctx, tx, c.device); err != nil || owners {
		if err == nil {
			err = dueDefer("valve_owners_not_ported")
		}
		return nil, err
	}
	if int64(minutes) > r.maxDaily.Int64 {
		return nil, dueDefer("daily_limit")
	}

	p := jsvalue.Property
	str := func(t time.Time) jsvalue.Value { return jsvalue.Str(valveISO(t)) }
	nowText, dueText := valveISO(now), c.dueText
	exclusion := reservationEnd.Add(time.Duration(gap) * time.Minute)
	days := make([]jsvalue.Value, 0, len(localDays))
	for _, day := range localDays {
		days = append(days, jsvalue.Str(day))
	}
	nextValue := jsvalue.Nil()
	if !next.IsZero() {
		nextValue = str(next)
	}
	qualification := jsvalue.Obj(p("qualified", jsvalue.Bool(true)), p("identity", jsvalue.Str(identity)),
		p("margin_seconds", jsvalue.Num(float64(margin))))
	qualificationContext := jsvalue.Obj(p("device_eui", jsvalue.Str(c.device)), p("identity", jsvalue.Str(identity)))
	bounds := jsvalue.Obj(p("dueAt", jsvalue.Str(dueText)), p("next_dueAt", nextValue), p("next_due_at", nextValue),
		p("expiryAt", str(queueExpiry)), p("queue_expires_at", str(queueExpiry)), p("latest_physical_start_at", str(latest)),
		p("future_effect_end", str(reservationEnd)), p("delivery_allowance_minutes", jsvalue.Num(float64(allowance))),
		p("max_duration_minutes", jsvalue.Num(float64(minutes))), p("minimum_gap_minutes", jsvalue.Num(float64(gap))),
		p("reservation_start_at", jsvalue.Str(nowText)), p("reservation_end_at", str(reservationEnd)),
		p("local_days", jsvalue.Arr(days...)), p("exclusion_end_at", str(exclusion)))
	evidence := jsvalue.Obj(p("due_at", jsvalue.Str(dueText)), p("timezone", jsvalue.Str(r.policyTZ)),
		p("policy_uuid", jsvalue.Str(r.policyUUID)), p("schedule_uuid", jsvalue.Str(r.scheduleUUID)),
		p("policy_sync_version", jsvalue.Num(float64(r.policySync.Int64))), p("schedule_sync_version", jsvalue.Num(float64(r.scheduleSync.Int64))),
		p("reason", jsvalue.Str("condition_met")), p("condition", condition), p("evaluation", evaluation),
		p("observation", observation), p("readiness", readiness), p("qualification", qualification),
		p("qualification_context", qualificationContext), p("selected_at", jsvalue.Str(nowText)),
		p("requested_duration_minutes", jsvalue.Num(float64(minutes))), p("source_policy", jsvalue.Str(c.policyUUID)),
		p("bounds", bounds), p("minimum_gap_minutes", jsvalue.Num(float64(gap))), p("exclusion_end_at", str(exclusion)),
		p("effect_bounds", jsvalue.Obj(p("anchor_at", jsvalue.Str(dueText)), p("interval_minutes", jsvalue.Num(float64(interval))),
			p("interval_source", jsvalue.Str(source)), p("allowance_minutes", jsvalue.Num(float64(allowance))),
			p("latest_physical_start_at", str(latest)), p("queue_expires_at", str(queueExpiry)),
			p("future_effect_end", str(reservationEnd)), p("exclusion_end_at", str(exclusion)))),
		p("accounting", jsvalue.Obj(p("timezone", jsvalue.Str(r.policyTZ)), p("local_days", jsvalue.Arr(days...)))))

	key := []any{c.scheduleUUID, c.localDate, c.localTime}
	// 1. store.js insertOccurrenceTx
	if _, err := tx.ExecContext(ctx, `INSERT INTO irrigation_occurrences(schedule_uuid,local_date,local_time,policy_uuid,zone_uuid,
		device_eui,due_at,policy_revision,schedule_revision,policy_sync_version,schedule_sync_version,created_at,updated_at)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?) ON CONFLICT(schedule_uuid,local_date,local_time) DO NOTHING`,
		c.scheduleUUID, c.localDate, c.localTime, r.policyUUID, r.zoneUUID, c.device, dueText,
		r.policySync.Int64, r.scheduleSync.Int64, r.policySync.Int64, r.scheduleSync.Int64, nowText, nowText); err != nil {
		return nil, err
	}
	// 2. store.js claimOccurrenceTx
	if err := dueExecOne(ctx, tx, `UPDATE irrigation_occurrences SET state='CLAIMED', claimed_at=?, updated_at=?
		WHERE schedule_uuid=? AND local_date=? AND local_time=? AND state='PENDING'`, append([]any{nowText, nowText}, key...)...); err != nil {
		return nil, err
	}
	// 3. worker.js expiry snapshot
	if err := dueExecOne(ctx, tx, `UPDATE irrigation_occurrences SET expires_at=?, updated_at=?
		WHERE schedule_uuid=? AND local_date=? AND local_time=? AND state='CLAIMED'`, append([]any{valveISO(queueExpiry), nowText}, key...)...); err != nil {
		return nil, err
	}
	// 4. dispatch.js ensureConditionalReservation
	commandID := uuid.NewString()
	if err := dueExecOne(ctx, tx, `UPDATE irrigation_occurrences SET state='RESERVED', decision='IRRIGATE',
		decision_reason='condition_met', decision_evidence_json=?, decision_at=?, command_id=?, expires_at=?,
		requested_duration_minutes=?, effective_duration_minutes=?, reservation_start_at=?, reservation_end_at=?,
		reserved_minutes=?, updated_at=?
		WHERE schedule_uuid=? AND local_date=? AND local_time=? AND state='CLAIMED' AND command_id IS NULL`,
		append([]any{valveJSON(evidence), nowText, commandID, valveISO(queueExpiry), minutes, minutes, nowText,
			valveISO(reservationEnd), minutes, nowText}, key...)...); err != nil {
		return nil, err
	}
	// dispatch.js reserveValveCommandTx expectation row
	expectationID := uuid.NewString()
	transport := jsvalue.Obj(p("explicit_expiry_at", str(queueExpiry)))
	if _, err := tx.ExecContext(ctx, `INSERT INTO valve_actuation_expectations(expectation_id,device_eui,zone_id,command_id,
		effect_key,commanded_at,commanded_duration_seconds,expected_close_at,flow_rate_lpm,flow_rate_source,
		estimated_gross_liters,volume_source,reconciliation_state,cancel_reason,created_at,trigger,transport_json)
		VALUES (?,?,?,?,NULL,?,?,?,NULL,NULL,NULL,'unknown','PENDING_OBSERVATION',NULL,?,'conditional',?)`,
		expectationID, c.device, r.zoneID, commandID, nowText, minutes*60,
		valveISO(now.Add(time.Duration(minutes)*time.Minute)), nowText, valveJSON(transport)); err != nil {
		return nil, err
	}
	// dispatch.js captureEffectSnapshotTx
	frame := []byte{0x41, byte(minutes)}
	snapshot := jsvalue.Obj(p("version", jsvalue.Num(1)), p("fPort", jsvalue.Num(2)),
		p("data", jsvalue.Str(base64.StdEncoding.EncodeToString(frame))),
		p("bytes_hex", jsvalue.Str(jsvalue.Upper(hex.EncodeToString(frame)))),
		p("confirmed", jsvalue.Bool(false)), p("encrypted", jsvalue.Bool(false)),
		p("provenance", jsvalue.Obj(p("source", jsvalue.Str("local_encoder")), p("encoder", jsvalue.Str("strega-v1")))),
		p("encoded_duration_seconds", jsvalue.Num(float64(minutes*60))), p("effect_class", jsvalue.Str("SELF_CLOSING_OPEN")),
		p("snapshot_version", jsvalue.Num(1)), p("anchor_at", jsvalue.Str(dueText)), p("device_eui", jsvalue.Str(c.device)),
		p("interval_minutes", jsvalue.Num(float64(interval))), p("interval_source", jsvalue.Str(source)),
		p("allowance_minutes", jsvalue.Num(float64(allowance))), p("latest_physical_start_at", str(latest)),
		p("calculated_queue_expires_at", str(queueExpiry)), p("explicit_expiry_at", str(queueExpiry)),
		p("queue_expires_at", str(queueExpiry)), p("future_effect_end", str(reservationEnd)),
		p("exclusion_end_at", str(exclusion)), p("minimum_gap_minutes", jsvalue.Num(float64(gap))),
		p("qualification", qualification), p("qualification_context", qualificationContext),
		p("reservation_end_at", str(reservationEnd)), p("expires_at", str(queueExpiry)))
	transport.Set(p("effect_snapshot", snapshot))
	if err := dueExecOne(ctx, tx, "UPDATE valve_actuation_expectations SET transport_json=? WHERE expectation_id=?",
		valveJSON(transport), expectationID); err != nil {
		return nil, err
	}
	// 5. occurrence evidence gains the immutable snapshot
	evidence.Set(p("effect_snapshot", snapshot))
	if err := dueExecOne(ctx, tx, `UPDATE irrigation_occurrences SET decision_evidence_json=?, updated_at=?
		WHERE command_id=? AND state='RESERVED'`, valveJSON(evidence), valveISO(eventTraceNow()), commandID); err != nil {
		return nil, err
	}
	return &dueOwner{expectationID: expectationID, commandID: commandID, transport: transport, expires: queueExpiry,
		expiresText: valveISO(queueExpiry), frame: frame, minutes: minutes, qualificationID: identity, qualificationMargin: margin}, nil
}

func dueUTCDays(start, end time.Time) []string {
	if !end.After(start) {
		return nil
	}
	last := end.Add(-time.Millisecond)
	var days []string
	for day := time.Date(start.Year(), start.Month(), start.Day(), 0, 0, 0, 0, time.UTC); !day.After(last); day = day.AddDate(0, 0, 1) {
		days = append(days, day.Format("2006-01-02"))
	}
	return days
}

func dueExecOne(ctx context.Context, tx *farmTx, query string, args ...any) error {
	result, err := tx.ExecContext(ctx, query, args...)
	if err != nil {
		return err
	}
	count, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if count != 1 {
		return dueDefer(fmt.Sprintf("guarded write matched %d rows", count))
	}
	return nil
}

// dueOwnerRow selects the durable owner as worker.js recoverExistingOwner does.
func dueOwnerRow(ctx context.Context, tx *farmTx, commandID, eui string) (string, jsvalue.Value, bool, error) {
	var id string
	var raw sql.NullString
	err := tx.QueryRowContext(ctx, `SELECT expectation_id, transport_json FROM valve_actuation_expectations
		WHERE command_id=? AND UPPER(device_eui)=UPPER(?) ORDER BY rowid DESC LIMIT 1`, commandID, eui).Scan(&id, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		return "", jsvalue.Value{}, false, nil
	}
	if err != nil {
		return "", jsvalue.Value{}, false, err
	}
	transport, perr := valveStoredJSON(raw.String)
	if perr != nil {
		return "", jsvalue.Value{}, false, dueDefer("transport_state_malformed")
	}
	return id, transport, true, nil
}

// dispatch.js recoverValveCommand for an ATTEMPTED occurrence: a matching
// ACCEPTED receipt repairs SENT; an uncertain attempt becomes UNKNOWN. Neither
// sends.
func dueRecoverAttempt(ctx context.Context, tx *farmTx, o *dueOccurrence, now time.Time) error {
	if !o.commandID.Valid {
		return nil
	}
	id, transport, found, err := dueOwnerRow(ctx, tx, o.commandID.String, o.deviceEUI)
	if err != nil || !found {
		return err
	}
	at := valveISO(now)
	phase := transport.Get("phase").OrEmpty().MustString()
	queueID := transport.Get("queue_id")
	switch {
	case phase == "ACCEPTED" && queueID.Truthy():
		sentAt := at
		if accepted, ok := dueParse(transport.Get("accepted_at").OrEmpty().MustString()); ok {
			sentAt = valveISO(accepted)
		}
		if err := dueExecOne(ctx, tx, `UPDATE irrigation_occurrences SET state='SENT', queue_id=?, sent_at=?, updated_at=?
			WHERE command_id=? AND UPPER(device_eui)=? AND state='ATTEMPTED'`, queueID.MustString(), sentAt, at,
			o.commandID.String, o.deviceEUI); err != nil {
			return err
		}
		eventTrace("conditional-due-repaired-sent", o.deviceEUI)
	case phase == "INTENT" || phase == "ATTEMPTED":
		transport.Set(jsvalue.Property("phase", jsvalue.Str("UNKNOWN")))
		transport.Set(jsvalue.Property("recovered_at", jsvalue.Str(at)))
		if err := dueExecOne(ctx, tx, "UPDATE valve_actuation_expectations SET transport_json=? WHERE expectation_id=?",
			valveJSON(transport), id); err != nil {
			return err
		}
		if err := dueExecOne(ctx, tx, `UPDATE irrigation_occurrences SET state='UNKNOWN', updated_at=?
			WHERE command_id=? AND UPPER(device_eui)=? AND state IN ('ATTEMPTED','SENT')`, at, o.commandID.String, o.deviceEUI); err != nil {
			return err
		}
		eventTrace("conditional-due-recovered-unknown", o.deviceEUI)
	case phase == "UNKNOWN":
		// A transport already settled UNKNOWN (Node leaves its occurrence
		// ATTEMPTED). Settle the occurrence without sending.
		if err := dueExecOne(ctx, tx, `UPDATE irrigation_occurrences SET state='UNKNOWN', updated_at=?
			WHERE command_id=? AND UPPER(device_eui)=? AND state='ATTEMPTED'`, at, o.commandID.String, o.deviceEUI); err != nil {
			return err
		}
		eventTrace("conditional-due-recovered-unknown", o.deviceEUI)
	}
	return nil
}

// dueResume handles a RESERVED owner: an attempted transport is replayed, a
// failed resume gate expires the never-attempted reservation, and anything
// else returns the stored owner for one send.
func dueResume(ctx context.Context, tx *farmTx, r dueRow, c dueCandidate, o *dueOccurrence, now time.Time) (*dueOwner, error) {
	if !o.commandID.Valid {
		return nil, dueDefer("reservation_without_command")
	}
	id, transport, found, err := dueOwnerRow(ctx, tx, o.commandID.String, c.device)
	if err != nil {
		return nil, err
	}
	snapshot := transport.Get("effect_snapshot")
	if !found || snapshot.Kind != jsvalue.Object {
		return nil, dueDefer("effect_snapshot_missing")
	}
	if transport.Get("phase").Truthy() {
		return nil, nil // claimOwnerAttemptTx replays without a send
	}
	gate, _, err := dueResumeGate(ctx, tx, c.device, c.localDate)
	if err != nil {
		return nil, err
	}
	at := valveISO(now)
	if gate != "" {
		if err := dueExecOne(ctx, tx, `UPDATE irrigation_occurrences SET state='EXPIRED', decision_reason='command_expired', updated_at=?
			WHERE schedule_uuid=? AND local_date=? AND local_time=? AND state='RESERVED'`, at, c.scheduleUUID, c.localDate, c.localTime); err != nil {
			return nil, err
		}
		transport.Set(jsvalue.Property("phase", jsvalue.Str("enqueue_failed_before_acceptance")))
		transport.Set(jsvalue.Property("cancelled_before_send_at", jsvalue.Str(at)))
		if err := dueExecOne(ctx, tx, "UPDATE valve_actuation_expectations SET transport_json=? WHERE expectation_id=?", valveJSON(transport), id); err != nil {
			return nil, err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE valve_actuation_expectations SET reconciliation_state='CANCELLED', cancel_reason=?
			WHERE expectation_id=? AND reconciliation_state IN ('PENDING_OBSERVATION','OBSERVED_RUNNING')`, gate, id); err != nil {
			return nil, err
		}
		eventTrace("conditional-due-resume-expired", c.device+"="+gate)
		return nil, nil
	}
	frame, ferr := base64.StdEncoding.DecodeString(snapshot.Get("data").OrEmpty().MustString())
	expires, ok := dueParse(o.expiresAt.String)
	if ferr != nil || len(frame) != 2 || frame[0] != 0x41 || snapshot.Get("fPort").Num != 2 || !o.expiresAt.Valid || !ok ||
		snapshot.Get("queue_expires_at").OrEmpty().MustString() != o.expiresAt.String {
		return nil, dueDefer("stored_frame_not_ported")
	}
	q := snapshot.Get("qualification")
	return &dueOwner{expectationID: id, commandID: o.commandID.String, transport: transport, expires: expires,
		expiresText: o.expiresAt.String, frame: frame, minutes: int(frame[1]),
		qualificationID: q.Get("identity").OrEmpty().MustString(), qualificationMargin: int(q.Get("margin_seconds").Num)}, nil
}

// sendDueOwner is enqueueValveCommand for a conditional owner: one claim
// transaction (INTENT, occurrence ATTEMPTED, ATTEMPTED), then one RPC with
// the stored expiry and no SQLite connection, then acceptance.
func (b *backend) sendDueOwner(ctx context.Context, c dueCandidate, owner dueOwner) error {
	now := eventTraceNow()
	if !now.Before(owner.expires) {
		// claimOwnerAttemptTx command_expired: the occurrence expires, nothing is sent.
		tx, err := b.db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		if err := dueExecOne(ctx, tx, `UPDATE irrigation_occurrences SET state='EXPIRED', decision_reason='command_expired', updated_at=?
			WHERE schedule_uuid=? AND local_date=? AND local_time=? AND state='RESERVED'`, valveISO(now), c.scheduleUUID, c.localDate, c.localTime); err != nil {
			return err
		}
		if err := dueRuntimeState(ctx, tx, "last_decided_due_at", c.dueText, valveISO(now)); err != nil {
			return err
		}
		return tx.Commit()
	}
	qualified, identity, margin := dueQualification(c.device)
	if !qualified || identity != owner.qualificationID || margin > owner.qualificationMargin {
		return dueDefer("qualification_revoked")
	}
	radio, err := openValveRadioLazy()
	if err != nil {
		return dueDefer("transport_unavailable")
	}
	defer radio.conn.Close()

	p := jsvalue.Property
	transport := owner.transport
	attemptAt := valveISO(now)
	// The last commit before the open is on disk before the RPC starts.
	tx, err := b.db.beginDurableTx(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	transport.Set(p("phase", jsvalue.Str("INTENT")))
	transport.Set(p("intent_at", jsvalue.Str(attemptAt)))
	if err := dueExecOne(ctx, tx, "UPDATE valve_actuation_expectations SET transport_json=? WHERE expectation_id=?",
		valveJSON(transport), owner.expectationID); err != nil {
		return err
	}
	if err := dueExecOne(ctx, tx, `UPDATE irrigation_occurrences SET attempted_at=?, state='ATTEMPTED', updated_at=?
		WHERE schedule_uuid=? AND local_date=? AND local_time=? AND state='RESERVED' AND attempted_at IS NULL`,
		attemptAt, attemptAt, c.scheduleUUID, c.localDate, c.localTime); err != nil {
		return err
	}
	transport.Set(p("phase", jsvalue.Str("ATTEMPTED")))
	transport.Set(p("attempted_at", jsvalue.Str(attemptAt)))
	transport.Set(p("enqueue_timeout_ms", jsvalue.Num(valveRPCDeadlineMS())))
	if receipt := readValveReceipt(); receipt.bootID != "" {
		transport.Set(p("attempt_receipt", jsvalue.Obj(receipt.fields()...)))
	}
	if err := dueExecOne(ctx, tx, "UPDATE valve_actuation_expectations SET transport_json=? WHERE expectation_id=?",
		valveJSON(transport), owner.expectationID); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	eventTrace("conditional-due-attempted", c.device)

	callCtx, stop := radio.request(ctx)
	reply, rpcErr := radio.Enqueue(callCtx, &api.EnqueueDeviceQueueItemRequest{
		QueueItem: &api.DeviceQueueItem{DevEui: c.device, FPort: 2, Data: owner.frame, ExpiresAt: timestamppb.New(owner.expires)},
	})
	stop()
	eventTrace("enqueue-continuation", c.device)
	at := valveISO(eventTraceNow())
	queueID := reply.GetId()
	accepted := rpcErr == nil && valveQueueID.MatchString(jsvalue.Trim(queueID))
	switch {
	case accepted:
		transport.Set(p("phase", jsvalue.Str("ACCEPTED")))
		transport.Set(p("queue_id", jsvalue.Str(queueID)))
		transport.Set(p("accepted_at", jsvalue.Str(at)))
	case status.Code(rpcErr) == codes.InvalidArgument || status.Code(rpcErr) == codes.Unauthenticated:
		transport.Set(p("phase", jsvalue.Str("enqueue_rejected")))
		transport.Set(p("failure_code", jsvalue.Str("enqueue_rejected")))
		transport.Set(p("failed_at", jsvalue.Str(at)))
	default:
		message := "enqueue returned an invalid queue id"
		if rpcErr != nil {
			message = valveRPCMessage(rpcErr)
		}
		transport.Set(p("phase", jsvalue.Str("UNKNOWN")))
		transport.Set(p("error", jsvalue.Str(message)))
		transport.Set(p("unknown_at", jsvalue.Str(at)))
	}
	settle := func() error {
		tx, err := b.db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		if err := dueExecOne(ctx, tx, "UPDATE valve_actuation_expectations SET transport_json=? WHERE expectation_id=?",
			valveJSON(transport), owner.expectationID); err != nil {
			return err
		}
		switch transport.Get("phase").MustString() {
		case "ACCEPTED":
			if err := dueExecOne(ctx, tx, `UPDATE irrigation_occurrences SET queue_id=?, state='SENT', sent_at=?, updated_at=?
				WHERE command_id=? AND UPPER(device_eui)=? AND state='ATTEMPTED'`, queueID, attemptAt, at, owner.commandID, c.device); err != nil {
				return err
			}
		case "enqueue_rejected":
			if _, err := tx.ExecContext(ctx, `UPDATE irrigation_occurrences SET state='EXPIRED', decision_reason='command_expired', updated_at=?
				WHERE command_id=? AND UPPER(device_eui)=? AND state='ATTEMPTED' AND queue_id IS NULL AND sent_at IS NULL`,
				at, owner.commandID, c.device); err != nil {
				return err
			}
		case "UNKNOWN":
			// Intended divergence from Node, which leaves the occurrence
			// ATTEMPTED after an ambiguous enqueue: the frame may have been
			// queued, so both rows settle UNKNOWN together and no tick can
			// send this occurrence again.
			if err := dueExecOne(ctx, tx, `UPDATE irrigation_occurrences SET state='UNKNOWN', updated_at=?
				WHERE command_id=? AND UPPER(device_eui)=? AND state='ATTEMPTED'`, at, owner.commandID, c.device); err != nil {
				return err
			}
		}
		if err := dueRuntimeState(ctx, tx, "last_decided_due_at", c.dueText, at); err != nil {
			return err
		}
		return tx.Commit()
	}
	if err := settle(); err != nil {
		if accepted {
			// The radio accepted the frame. Recovery repairs SENT after this
			// writer is released; it never sends again.
			b.retryValveAcceptance(ctx, c.device, owner.expectationID, owner.commandID, attemptAt, queueID, jsvalue.Str(at))
		}
		return errors.Join(err, rpcErr)
	}
	if accepted {
		eventTrace("conditional-due-sent", c.device)
	}
	if rpcErr != nil {
		return fmt.Errorf("conditional enqueue: %w", rpcErr)
	}
	return nil
}

// store.js updateRuntimeStateTx: keep the later instant, insert the singleton
// when absent.
func dueRuntimeState(ctx context.Context, tx *farmTx, column, value, updated string) error {
	var tick, due sql.NullString
	err := tx.QueryRowContext(ctx, `SELECT last_trusted_tick_at,last_decided_due_at FROM irrigation_runtime_state WHERE singleton_id=1`).
		Scan(&tick, &due)
	exists := err == nil
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	target := &tick
	if column == "last_decided_due_at" {
		target = &due
	}
	next, _ := dueParse(value)
	if old, ok := dueParse(target.String); !target.Valid || !ok || next.After(old) {
		*target = sql.NullString{String: value, Valid: true}
	}
	if exists {
		_, err = tx.ExecContext(ctx, `UPDATE irrigation_runtime_state SET last_trusted_tick_at=?, last_decided_due_at=?, updated_at=?
			WHERE singleton_id=1`, tick, due, updated)
	} else {
		_, err = tx.ExecContext(ctx, `INSERT INTO irrigation_runtime_state(singleton_id,last_trusted_tick_at,last_decided_due_at,updated_at)
			VALUES (1,?,?,?)`, tick, due, updated)
	}
	return err
}
