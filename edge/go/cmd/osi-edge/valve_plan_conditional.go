package main

import (
	"context"
	"database/sql"
	"errors"
	"log"
	"regexp"
	"slices"
	"time"

	"github.com/google/uuid"
	"google.golang.org/grpc/status"

	"osi-edge/internal/jsdate"
	"osi-edge/internal/jsvalue"
)

// A disabled weekly edit can leave the existing conditional mode in place.
// Persist its replacement clear before trying the transport. lazy is the
// valve API's transport (live-transport.js:489), as sendConditionalClear
// takes it: the valve settings, schedule create and resend routes and the
// cloud bridge pass it; the valve tick and the ACK path keep the strict
// radio.
func (b *backend) compileConditionalClear(ctx context.Context, eui, reason string, now time.Time, lazy bool) (int, error) {
	return b.prepareValveClear(ctx, eui, reason, now, func(control jsvalue.Value, _ []planPush) error {
		return b.sendConditionalPlanClear(ctx, eui, control, now, lazy)
	})
}

func (b *backend) prepareValveClear(ctx context.Context, eui, reason string, now time.Time, send func(jsvalue.Value, []planPush) error) (int, error) {
	tx, err := b.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	settings, err := planSettings(ctx, tx, eui)
	if err != nil {
		return 0, err
	}
	control, frames, err := prepareValveClearTx(ctx, tx, eui, reason, settings.Get("strega_generation"), now)
	if err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}

	err = send(control, frames)
	return len(frames), err
}

func prepareValveClearTx(ctx context.Context, tx planWriter, eui, reason string, generation jsvalue.Value, now time.Time) (jsvalue.Value, []planPush, error) {
	control, err := loadValveControl(ctx, tx, eui)
	if err != nil {
		return jsvalue.Value{}, nil, err
	}
	prior, err := queryZones(ctx, tx, "SELECT push_id FROM valve_schedule_pushes WHERE UPPER(device_eui)=? AND state<>'ACKED' AND purpose IN "+planPushPurposes+" ORDER BY rowid", eui)
	if err != nil {
		return jsvalue.Value{}, nil, err
	}
	predecessors := make([]jsvalue.Value, 0, len(prior))
	for _, row := range prior {
		predecessors = append(predecessors, row.Get("push_id"))
	}
	if err := supersedePlanPushes(ctx, tx, eui); err != nil {
		return jsvalue.Value{}, nil, err
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM app_settings WHERE key=?", pendingValvePlan+eui); err != nil {
		return jsvalue.Value{}, nil, err
	}

	frames := weekdayFrames([7][]planWindow{}, generation.MustString(), false)
	ids, err := insertPlanPushes(ctx, tx, eui, frames, jsvalue.Value{})
	if err != nil {
		return jsvalue.Value{}, nil, err
	}
	p := jsvalue.Property
	revision := jsvalue.Str(uuid.NewString())
	control.Set(p("mode", jsvalue.Str("CONDITIONAL")))
	control.Set(p("generation", generation))
	control.Set(p("desired_revision", revision))
	control.Set(p("required_push_ids", jsvalue.Arr(ids...)))
	control.Set(p("predecessor_push_ids", jsvalue.Arr(predecessors...)))
	control.Set(p("readiness", planClearReadiness(revision, "PENDING", "awaiting_clear_ack")))
	control.Set(p("prepared_at", jsvalue.Str(valveISO(now))))
	control.Set(p("reason", jsvalue.Str(reason)))
	if incident := control.Get("incident"); reason == "retry" && incident.Kind == jsvalue.Object {
		incident.Set(p("retry_revision", revision))
		control.Set(p("incident", incident))
	}
	if err := writePlanControl(ctx, tx, eui, control); err != nil {
		return jsvalue.Value{}, nil, err
	}
	return control, frames, nil
}

func planClearReadiness(revision jsvalue.Value, state, reason string) jsvalue.Value {
	p := jsvalue.Property
	return jsvalue.Obj(p("state", jsvalue.Str(state)), p("revision", revision), p("reason", jsvalue.Str(reason)))
}

func requiredPlanRows(ctx context.Context, db scheduleQueryer, eui string, ids jsvalue.Value) ([]jsvalue.Value, error) {
	return queryZones(ctx, db, `SELECT push_id,fport,payload_hex,state,error,transport_json FROM valve_schedule_pushes
		WHERE UPPER(device_eui)=? AND push_id IN (SELECT value FROM json_each(?)) ORDER BY rowid`, eui, valveJSON(ids))
}

func orderRequiredPlanRows(rows, ids []jsvalue.Value) {
	order := make(map[string]int, len(ids))
	for i, id := range ids {
		order[id.MustString()] = i
	}
	slices.SortStableFunc(rows, func(a, b jsvalue.Value) int {
		return order[a.Get("push_id").MustString()] - order[b.Get("push_id").MustString()]
	})
}

func planClearEvidence(row jsvalue.Value) (phase string, uncertain bool) {
	raw := row.Get("transport_json").OrEmpty().MustString()
	if raw == "" {
		return "", row.Get("state").MustString() != "QUEUED"
	}
	state, err := valveStoredJSON(raw)
	if err != nil {
		return "", true
	}
	if state.Get("lifecycle_clear_revision").Kind == jsvalue.String && !state.Get("phase").Truthy() {
		return "", row.Get("state").MustString() != "QUEUED"
	}
	phase = state.Get("phase").MustString()
	return phase, phase != "enqueue_failed_before_acceptance" && phase != "enqueue_rejected"
}

func clearPlanPushClaimable(row jsvalue.Value) bool {
	phase, uncertain := planClearEvidence(row)
	return phase == "" && !uncertain && !terminalPlanACK(row)
}

func terminalPlanACK(row jsvalue.Value) bool {
	return row.Get("state").MustString() == "ACKED" || badPlanACK(row)
}

func badPlanACK(row jsvalue.Value) bool {
	return slices.Contains([]string{"negative_ack", "malformed_ack", "ack_protocol_unverified"}, row.Get("error").MustString())
}

func preacceptancePlanFailure(row jsvalue.Value) bool {
	phase, _ := planClearEvidence(row)
	return phase == "enqueue_failed_before_acceptance" || phase == "enqueue_rejected"
}

func (b *backend) sendConditionalPlanClear(ctx context.Context, eui string, control jsvalue.Value, now time.Time, lazy bool) error {
	_, failure, err := b.sendConditionalClear(ctx, eui, control, now, lazy)
	if err != nil {
		return err
	}
	return failure
}

// sendConditionalClear is push.js sendPreparedRevision for the stored
// revision; the caller holds the valve writer. It returns the result object
// 0.9 reports, the first transport failure the valve routes and timers answer
// with, and any other error. lazy is the transport of the policy and valve
// routes: a missing ChirpStack configuration fails each call
// (unavailableTransport, lazyTransport) instead of refusing the send.
func (b *backend) sendConditionalClear(ctx context.Context, eui string, control jsvalue.Value, now time.Time, lazy bool) (jsvalue.Value, error, error) {
	p := jsvalue.Property
	var none jsvalue.Value
	revision := control.Get("desired_revision")
	obsolete := jsvalue.Obj(p("obsolete", jsvalue.Bool(true)), p("sent", jsvalue.Num(0)))
	schedules, err := queryZones(ctx, b.db, planRowsSQL, eui)
	if err != nil {
		return none, nil, err
	}
	conditional, err := planScheduleMode(ctx, b.db, schedules)
	if err != nil {
		var refusal *scheduleError
		if errors.As(err, &refusal) {
			return obsolete, err, nil
		}
		return none, nil, err
	}
	if !conditional {
		obsolete.Set(p("mode", jsvalue.Str("FIXED")))
		return obsolete, nil, nil
	}
	ids := control.Get("required_push_ids")
	if !revision.Truthy() || len(ids.List) == 0 {
		return obsolete, nil, nil
	}
	rows, err := requiredPlanRows(ctx, b.db, eui, ids)
	if err != nil {
		return none, nil, err
	}
	if len(rows) != len(ids.List) {
		return jsvalue.Obj(p("sent", jsvalue.Num(0)), p("invalidRequiredSet", jsvalue.Bool(true)),
			p("readiness", planClearReadiness(revision, "BLOCKED", "invalid_required_push_set")), p("required_push_ids", ids)), nil, nil
	}
	conflictID, conflict, err := b.planConflictUnion(ctx, eui, revision.MustString(), now)
	if err != nil {
		return none, nil, err
	}
	if conflictID.Truthy() {
		blocked := planClearReadiness(revision, "BLOCKED", "active_conflict")
		blocked.Set(p("command_id", zoneFallback(conflict.Get("command_id"), jsvalue.Nil())))
		persisted, err := b.writePlanControlIfRevision(ctx, eui, revision, func(latest jsvalue.Value) jsvalue.Value {
			latest.Set(p("readiness", blocked))
			return latest
		})
		if err != nil {
			return none, nil, err
		}
		return jsvalue.Obj(p("sent", jsvalue.Num(0)), p("blocked", jsvalue.Bool(true)), p("casLost", jsvalue.Bool(!persisted)),
			p("conflict", conflict), p("readiness", blocked)), nil, nil
	}
	uncertain := slices.ContainsFunc(rows, func(row jsvalue.Value) bool {
		_, unsure := planClearEvidence(row)
		return unsure
	})
	if !slices.ContainsFunc(rows, clearPlanPushClaimable) {
		return jsvalue.Obj(p("sent", jsvalue.Num(0)), p("nothingToSend", jsvalue.Bool(true)),
			p("readiness", zoneFallback(control.Get("readiness"), jsvalue.Nil()))), nil, nil
	}
	blocked, err := planBlockingObservation(ctx, b.db, eui)
	if err != nil {
		return none, nil, err
	}
	skipped := func(phase string) jsvalue.Value {
		return jsvalue.Obj(p("ok", jsvalue.Bool(true)), p("phase", jsvalue.Str(phase)), p("skipped", jsvalue.Bool(true)))
	}
	var flushed jsvalue.Value
	switch {
	case blocked:
		flushed = skipped("SKIPPED_PENDING_OBSERVATION")
	case uncertain:
		flushed = skipped("SKIPPED_UNCERTAIN_TRANSPORT")
	default:
		flush, err := b.flushPlanQueue(ctx, eui, "conditional_clear", now)
		if err != nil {
			return none, nil, err
		}
		control, err = loadValveControl(ctx, b.db, eui)
		if err != nil {
			return none, nil, err
		}
		reconcile, err := b.db.BeginTx(ctx, nil)
		if err != nil {
			return none, nil, err
		}
		defer reconcile.Rollback()
		// Only clocks captured by this clear are superseded here.
		if err := supersedePlanClock(ctx, reconcile, eui, planFlushResult{id: flush.id}); err != nil {
			return none, nil, err
		}
		if err := reconcile.Commit(); err != nil {
			return none, nil, err
		}
		flushed = flush.wire()
		if problem := flush.failure(); problem != nil {
			failed := planClearReadiness(revision, "FAILED", "flush_failed")
			persisted, err := b.writePlanControlIfRevision(ctx, eui, revision, func(latest jsvalue.Value) jsvalue.Value {
				latest.Set(p("readiness", failed))
				latest.Set(p("flush_failure", jsvalue.Obj(p("phase", jsvalue.Str("UNKNOWN")), p("error", jsvalue.Str(flush.problem.Error())))))
				return latest
			})
			if err != nil {
				return none, nil, errors.Join(problem, err)
			}
			return jsvalue.Obj(p("sent", jsvalue.Num(0)), p("casLost", jsvalue.Bool(!persisted)), p("flush", flushed), p("readiness", failed)), problem, nil
		}
	}
	return b.sendConditionalRows(ctx, eui, revision, rows, flushed, lazy)
}

// sendConditionalRows is the send loop of push.js sendPreparedRevision.
// Before each row the stored revision must still be the one being sent,
// otherwise {obsolete, sent} ends the loop. A claim or outcome write that
// fails is an error, as its throw is: the loop stops, no other frame leaves
// and no readiness is written. The readiness is written only while the
// revision holds; when it no longer does, {obsolete, sent, results}.
func (b *backend) sendConditionalRows(ctx context.Context, eui string, revision jsvalue.Value, rows []jsvalue.Value, flushed jsvalue.Value, lazy bool) (jsvalue.Value, error, error) {
	p := jsvalue.Property
	var none jsvalue.Value
	open := openValveRadio
	if lazy {
		open = openValveRadioLazy
	}
	radio, err := open()
	if err != nil {
		return none, nil, scheduleRefusal(503, "transport_uncertain", "Valve transport did not confirm the write")
	}
	defer radio.conn.Close()
	var failure *scheduleError
	results := []jsvalue.Value{}
	rejected := false
	for _, row := range rows {
		_, unsure := planClearEvidence(row)
		if unsure || terminalPlanACK(row) {
			continue
		}
		current, err := loadValveControl(ctx, b.db, eui)
		if err == nil {
			err = validatePlanControl(current)
		}
		if err != nil {
			return none, nil, err
		}
		if !planSameRevision(current.Get("desired_revision"), revision) {
			return jsvalue.Obj(p("obsolete", jsvalue.Bool(true)), p("sent", jsvalue.Num(float64(len(results))))), nil, nil
		}
		if !clearPlanPushClaimable(row) {
			// A row refused before acceptance is not sent again: the
			// claim answers it as a replay of its stored phase.
			phase, _ := planClearEvidence(row)
			results = append(results, jsvalue.Obj(p("push_id", row.Get("push_id")), p("accepted", jsvalue.Bool(false)),
				p("phase", jsvalue.Str(phase)), p("queue_id", jsvalue.Nil()), p("replayed", jsvalue.Bool(true))))
			rejected = true
			continue
		}
		phase, queueID, problem, claimErr, persistErr := enqueuePlanPushAttempt(ctx, b, radio, eui, row)
		if claimErr != nil {
			return none, nil, claimErr
		}
		if phase == "ACCEPTED" {
			if persistErr != nil {
				log.Printf("[valve-control] accepted enqueue bookkeeping failed; recovery required for device %s owner push:%s queue %s: %v",
					eui, row.Get("push_id").MustString(), queueID, persistErr)
			}
			results = append(results, jsvalue.Obj(p("push_id", row.Get("push_id")), p("accepted", jsvalue.Bool(true)),
				p("phase", jsvalue.Str(phase)), p("queue_id", jsvalue.Str(queueID))))
			continue
		}
		if persistErr != nil {
			return none, nil, persistErr
		}
		if phase != "UNKNOWN" {
			rejected = true
		}
		refused := planSendFailure(row, phase, problem)
		results = append(results, refused.details)
		if failure == nil {
			failure = refused
		}
	}
	readiness := planClearReadiness(revision, "PENDING", "awaiting_clear_ack")
	if rejected {
		readiness = planClearReadiness(revision, "FAILED", "enqueue_failed")
	}
	persisted, err := b.writePlanControlIfRevision(ctx, eui, revision, func(latest jsvalue.Value) jsvalue.Value {
		latest.Set(p("readiness", readiness))
		return latest
	})
	if err != nil {
		return none, nil, err
	}
	var out jsvalue.Value
	if persisted {
		out = jsvalue.Obj(p("sent", jsvalue.Num(float64(len(results)))), p("flush", flushed), p("results", jsvalue.Arr(results...)), p("readiness", readiness))
	} else {
		out = jsvalue.Obj(p("obsolete", jsvalue.Bool(true)), p("sent", jsvalue.Num(float64(len(results)))), p("results", jsvalue.Arr(results...)))
	}
	if failure != nil {
		return out, failure, nil
	}
	return out, nil, nil
}

// planSameRevision is `current.desired_revision === revision`.
func planSameRevision(current, revision jsvalue.Value) bool {
	return current.Kind == jsvalue.String && revision.Kind == jsvalue.String && slices.Equal(current.Text, revision.Text)
}

var planControlBusy = regexp.MustCompile(`(?i)cannot start a transaction within a transaction|database is locked`)

// writePlanControlIfRevision is store.js writeConditionalControlIfRevision:
// build's control, made from the stored one in the same transaction, is
// written only while the stored desired_revision is still revision and the
// stored text is unchanged. A busy database answers false, as there.
func (b *backend) writePlanControlIfRevision(ctx context.Context, eui string, revision jsvalue.Value, build func(latest jsvalue.Value) jsvalue.Value) (bool, error) {
	persisted, err := func() (bool, error) {
		tx, err := b.db.BeginTx(ctx, nil)
		if err != nil {
			return false, err
		}
		defer tx.Rollback()
		var raw sql.NullString
		err = tx.QueryRowContext(ctx, "SELECT conditional_control_json FROM valve_settings WHERE UPPER(device_eui)=UPPER(?)", eui).Scan(&raw)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return false, err
		}
		current, err := valveStoredJSON(raw.String)
		if err == nil {
			err = validatePlanControl(current)
		}
		if err != nil {
			return false, errPlanControlMalformed
		}
		if !revision.Truthy() || !planSameRevision(current.Get("desired_revision"), revision) || !raw.Valid {
			return false, nil
		}
		next := build(current)
		if err := validatePlanControl(next); err != nil {
			return false, err
		}
		result, err := tx.ExecContext(ctx, "UPDATE valve_settings SET conditional_control_json=?, updated_at=datetime('now') WHERE device_eui=? AND conditional_control_json=?",
			valveJSON(next), eui, raw.String)
		if err != nil {
			return false, err
		}
		if n, err := result.RowsAffected(); err != nil || n != 1 {
			return false, err
		}
		return true, tx.Commit()
	}()
	if err != nil && planControlBusy.MatchString(err.Error()) {
		return false, nil
	}
	return persisted, err
}

func (b *backend) sendPlanClearRows(ctx context.Context, eui string, control jsvalue.Value, rows []jsvalue.Value) error {
	_, failure, err := b.sendPlanClearRowsResult(ctx, eui, control, rows, false)
	if err != nil {
		return err
	}
	return failure
}

// sendPlanClearRowsResult sends each claimable required row and returns the
// 0.9 result entry of every row the send loop reached: {push_id, ...the
// enqueue result}. In conditional mode a row refused before acceptance is
// not sent again; it answers as a replay and fails the readiness. lazy is
// the caller's transport, as in sendConditionalRows.
func (b *backend) sendPlanClearRowsResult(ctx context.Context, eui string, control jsvalue.Value, rows []jsvalue.Value, lazy bool) ([]jsvalue.Value, error, error) {
	p := jsvalue.Property
	revision := control.Get("desired_revision")
	open := openValveRadio
	if lazy {
		open = openValveRadioLazy
	}
	radio, err := open()
	if err != nil {
		return nil, nil, scheduleRefusal(503, "transport_uncertain", "Valve transport did not confirm the write")
	}
	defer radio.conn.Close()
	var failure *scheduleError
	var results []jsvalue.Value
	conditional := control.Get("mode").MustString() == "CONDITIONAL"
	rejected := control.Get("mode").MustString() == "LIFECYCLE_CLEAR" && slices.ContainsFunc(rows, preacceptancePlanFailure)
	for _, row := range rows {
		if !clearPlanPushClaimable(row) {
			if conditional && preacceptancePlanFailure(row) && !terminalPlanACK(row) {
				phase, _ := planClearEvidence(row)
				results = append(results, jsvalue.Obj(p("push_id", row.Get("push_id")), p("accepted", jsvalue.Bool(false)),
					p("phase", jsvalue.Str(phase)), p("queue_id", jsvalue.Nil()), p("replayed", jsvalue.Bool(true))))
				rejected = true
			}
			continue
		}
		phase, queueID, problem := enqueuePlanPushQueued(ctx, b, radio, eui, row)
		if phase == "ACCEPTED" {
			results = append(results, jsvalue.Obj(p("push_id", row.Get("push_id")), p("accepted", jsvalue.Bool(true)),
				p("phase", jsvalue.Str(phase)), p("queue_id", jsvalue.Str(queueID))))
			continue
		}
		if phase != "UNKNOWN" {
			rejected = true
		}
		refused := planSendFailure(row, phase, problem)
		results = append(results, refused.details)
		if failure == nil {
			failure = refused
		}
	}
	readiness := planClearReadiness(revision, "PENDING", "awaiting_clear_ack")
	if rejected {
		readiness = planClearReadiness(revision, "FAILED", "enqueue_failed")
	}
	control.Set(p("readiness", readiness))
	if err := b.savePlanControl(ctx, eui, control); err != nil {
		return nil, nil, err
	}
	if failure != nil {
		return results, failure, nil
	}
	return results, nil, nil
}

// planSendFailure is the 503 of a plan push the transport did not accept:
// transport_uncertain for an unknown outcome, otherwise the phase.
func planSendFailure(row jsvalue.Value, phase string, problem error) *scheduleError {
	p := jsvalue.Property
	code := phase
	if phase == "UNKNOWN" {
		code = "transport_uncertain"
	}
	details := jsvalue.Obj(p("push_id", row.Get("push_id")), p("accepted", jsvalue.Bool(false)),
		p("phase", jsvalue.Str(phase)), p("queue_id", jsvalue.Nil()), p("error", planEnqueueError(phase, problem)))
	return &scheduleError{status: 503, code: code, message: "Valve transport did not confirm the write", details: details}
}

func planEnqueueError(phase string, err error) jsvalue.Value {
	p := jsvalue.Property
	if errors.Is(err, errValveTransportUnavailable) {
		// The policy route's unavailableTransport rejects with a bare
		// Error whose only enumerable property is its code.
		return jsvalue.Obj(p("code", jsvalue.Str("transport_unavailable")))
	}
	code, provenance := phase, "local_preflight"
	switch phase {
	case "UNKNOWN":
		code, provenance = "enqueue_unknown", "post_start_unknown"
	case "enqueue_rejected":
		provenance = "chirpstack_enqueue_preacceptance"
	case "enqueue_failed_before_acceptance":
	default:
		return jsvalue.Obj()
	}
	detail := jsvalue.Obj(p("step", jsvalue.Str("enqueueDownlink")), p("code", jsvalue.Str(code)),
		p("classification", jsvalue.Str(phase)), p("accepted", jsvalue.Bool(false)), p("queue_id", jsvalue.Nil()),
		p("provenance", jsvalue.Str(provenance)))
	if st, ok := status.FromError(err); err != nil && ok {
		detail.Set(p("grpcCode", jsvalue.Num(float64(st.Code()))))
	}
	return detail
}

// emitPendingConditionalPlans is push.js emitPendingClears. The first pass
// reads and validates every stored control and fails the whole valve tick on
// a malformed one, as parseControl's throw does, before anything is sent. The
// second pass sends each candidate; a candidate's failure, including the
// withValveWriter EUI refusal, is logged and the next candidate still runs.
func (b *backend) emitPendingConditionalPlans(ctx context.Context, now time.Time) error {
	rows, err := queryZones(ctx, b.db, `SELECT device_eui,conditional_control_json FROM valve_settings
		WHERE conditional_control_json IS NOT NULL AND conditional_control_json<>''`)
	if err != nil {
		log.Printf("valve pending clears unreadable: %v", err)
		return nil
	}
	var candidates []string
	for _, row := range rows {
		eui := row.Get("device_eui").MustString()
		work, err := b.pendingValveClear(ctx, eui, row.Get("conditional_control_json").MustString(), now)
		if err != nil {
			return err
		}
		if work != nil {
			candidates = append(candidates, eui)
		}
	}
	// A transport that cannot be built sends and writes nothing.
	if configErr := chirpstackClientConfigError(); len(candidates) > 0 && configErr != nil {
		log.Printf("valve pending clears not sent: %v", configErr)
		return nil
	}
	for _, eui := range candidates {
		if err := b.emitPendingValveClear(ctx, eui, now); err != nil {
			log.Printf("valve %s pending clear: %v", eui, err)
		}
	}
	return nil
}

type pendingValveClear struct {
	mode     string
	control  jsvalue.Value
	required []jsvalue.Value
	retry    bool
}

func (b *backend) pendingValveClear(ctx context.Context, eui, raw string, now time.Time) (*pendingValveClear, error) {
	control, err := valveStoredJSON(raw)
	if err != nil {
		return nil, errPlanControlMalformed
	}
	if err := validatePlanControl(control); err != nil {
		return nil, err
	}
	mode := control.Get("mode").MustString()
	if (mode != "CONDITIONAL" && mode != "LIFECYCLE_CLEAR") || !control.Get("desired_revision").Truthy() {
		return nil, nil
	}
	if mode == "LIFECYCLE_CLEAR" && control.Get("lifecycle_clear").Get("state").MustString() == "SUPERSEDED" {
		return nil, nil
	}
	stage := control.Get("readiness").Get("state").MustString()
	ids := control.Get("required_push_ids")
	if stage == "READY" || stage == "INVALID" || len(ids.List) == 0 {
		return nil, nil
	}
	required, err := requiredPlanRows(ctx, b.db, eui, ids)
	if err != nil {
		return nil, err
	}
	if slices.ContainsFunc(required, func(row jsvalue.Value) bool {
		phase, uncertain := planClearEvidence(row)
		return phase == "" && !uncertain
	}) {
		return &pendingValveClear{mode: mode, control: control, required: required}, nil
	}
	prepared, valid := jsdate.Parse(control.Get("prepared_at").OrEmpty().MustString(), dailyScheduleLocation())
	if slices.ContainsFunc(required, preacceptancePlanFailure) && (!valid || now.Sub(prepared) >= 30*time.Minute) {
		return &pendingValveClear{mode: mode, control: control, required: required, retry: true}, nil
	}
	return nil, nil
}

func (b *backend) emitPendingValveClear(ctx context.Context, eui string, now time.Time) error {
	if _, valid := normalizeValveDispatchEUI(jsvalue.Upper(eui)); !valid {
		return errInvalidValveEUI
	}
	unlock, err := b.valves.lock(ctx, eui, "")
	if err != nil {
		return err
	}
	defer unlock()
	// The plan or push status may have changed while this writer waited.
	var raw storedValue
	err = b.db.QueryRowContext(ctx, `SELECT conditional_control_json FROM valve_settings
		WHERE device_eui=? AND conditional_control_json IS NOT NULL AND conditional_control_json<>''`, eui).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	work, err := b.pendingValveClear(ctx, eui, raw.jsString(), now)
	if err != nil || work == nil {
		return err
	}
	if !work.retry {
		if work.mode == "LIFECYCLE_CLEAR" {
			return b.sendPendingLifecycleClear(ctx, eui, work.control, work.required, now, false)
		}
		return b.sendConditionalPlanClear(ctx, eui, work.control, now, false)
	}
	if work.mode == "LIFECYCLE_CLEAR" {
		_, err := b.resendLifecycleClear(ctx, eui, work.control, now, false)
		return err
	}
	modeRows, err := queryZones(ctx, b.db, planRowsSQL, eui)
	if err != nil {
		return err
	}
	conditional, err := planScheduleMode(ctx, b.db, modeRows)
	if err != nil || !conditional {
		return err
	}
	_, err = b.compileConditionalClear(ctx, eui, "retry", now, false)
	return err
}
