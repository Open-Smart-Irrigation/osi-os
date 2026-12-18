package main

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"

	"osi-edge/internal/jsvalue"
)

// Recording a flush is distinct from recording the committed snapshot.
// A blocked observation skips the former but still stores the latter.
func (b *backend) recordPlanFlush(ctx context.Context, eui, reason string, now time.Time) (planFlushResult, error) {
	// Capture only clock owners that could have reached the simulated queue.
	// An uncertain flush is a transport outcome. Storage failures still abort.
	rows, err := queryZones(ctx, b.db, "SELECT * FROM valve_schedule_pushes WHERE UPPER(device_eui)=? AND purpose='CLOCK_SYNC' AND state='QUEUED'", eui)
	if err != nil {
		return planFlushResult{}, err
	}
	var clocks []planQueueOwner
	for _, row := range rows {
		state, err := valveStoredJSON(row.Get("transport_json").OrEmpty().MustString())
		if err != nil {
			return planFlushResult{}, err
		}
		if planOwnerBlocks("push", row, state) {
			clocks = append(clocks, planQueueOwner{"push", row.Get("push_id").MustString(), state, row})
		}
	}
	result := planFlushResult{id: uuid.NewString(), attempted: true}
	result.problem = b.recordValve(eui, reason, nil)
	result.ok = result.problem == nil
	if len(clocks) == 0 {
		return result, nil
	}
	tx, err := b.db.BeginTx(ctx, nil)
	if err != nil {
		return result, err
	}
	defer tx.Rollback()
	var control jsvalue.Value
	for _, clock := range clocks {
		if err := invalidatePlanFlushOwner(ctx, tx, eui, result, &control, clock.wire(eui), now); err != nil {
			return result, err
		}
	}
	// A successful fixed snapshot supersedes all queued clocks in its own
	// transaction. Otherwise re-arm only the clocks captured by this flush.
	if reason == "conditional_clear" || !result.ok {
		if err := supersedePlanClock(ctx, tx, eui, planFlushResult{id: result.id}); err != nil {
			return result, err
		}
	}
	return result, tx.Commit()
}

func (b *backend) recordValvePlan(ctx context.Context, eui, fallback string, generationChanged bool, now time.Time) (int, jsvalue.Value, error) {
	rows, err := queryZones(ctx, b.db, planRowsSQL, eui)
	if err != nil {
		return 0, jsvalue.Value{}, err
	}
	conditional, err := planScheduleMode(ctx, b.db, rows)
	if err != nil {
		return 0, jsvalue.Value{}, err
	}
	if !conditional {
		return b.queueFixedSnapshot(ctx, eui, fallback, now, jsvalue.Value{}, b.planFlush(), b.recordValve)
	}
	reason := "conversion"
	if generationChanged {
		reason = "resend"
	}
	if b.recordValve == nil {
		count, err := b.compileConditionalClear(ctx, eui, reason, now, true)
		return count, jsvalue.Value{}, err
	}
	count, err := b.prepareValveClear(ctx, eui, reason, now, func(control jsvalue.Value, frames []planPush) error {
		return b.recordPreparedClear(ctx, eui, control, frames, now)
	})
	return count, jsvalue.Value{}, err
}

func (b *backend) recordPreparedClear(ctx context.Context, eui string, control jsvalue.Value, frames []planPush, now time.Time) error {
	conflict, err := b.planConversionConflict(ctx, eui, now)
	if err != nil {
		return err
	}
	if conflict.Truthy() {
		ready := planClearReadiness(control.Get("desired_revision"), "BLOCKED", "active_conflict")
		ready.Set(jsvalue.Property("command_id", conflict))
		control.Set(jsvalue.Property("readiness", ready))
		return b.savePlanControl(ctx, eui, control)
	}
	blocked, err := planBlockingObservation(ctx, b.db, eui)
	if err != nil {
		return err
	}
	if !blocked {
		flush, err := b.recordPlanFlush(ctx, eui, "conditional_clear", now)
		if err != nil {
			return err
		}
		if problem := flush.failure(); problem != nil {
			p := jsvalue.Property
			control.Set(p("readiness", planClearReadiness(control.Get("desired_revision"), "FAILED", "flush_failed")))
			control.Set(p("flush_failure", jsvalue.Obj(p("phase", jsvalue.Str("UNKNOWN")), p("error", jsvalue.Str(flush.problem.Error())))))
			if err := b.savePlanControl(ctx, eui, control); err != nil {
				return err
			}
			return problem
		}
	}
	return b.recordValve(eui, "clear", frames)
}

func (b *backend) recordSchedulerStatus(ctx context.Context, eui, fallback string, patch jsvalue.Value, now time.Time) error {
	control, err := loadValveControl(ctx, b.db, eui)
	if err != nil {
		return err
	}
	if err = validatePlanControl(control); err != nil {
		return err
	}
	rows, err := queryZones(ctx, b.db, planRowsSQL, eui)
	if err != nil {
		return err
	}
	conditional, err := planScheduleMode(ctx, b.db, rows)
	var invalid *scheduleError
	if err != nil && !errors.As(err, &invalid) {
		return err
	}
	mode := control.Get("mode").MustString()
	conditional = conditional || mode == "CONDITIONAL" || mode == "LIFECYCLE_CLEAR"
	status := patch.Get("scheduler_status").MustString()
	if status == "ACTIVE" {
		ready, rev := control.Get("readiness"), control.Get("desired_revision")
		if conditional && (mode != "CONDITIONAL" || !rev.Truthy() || ready.Get("state").MustString() != "READY" || !valveEffectValuesEqual(ready.Get("revision"), rev)) {
			return scheduleRefusal(409, "conditional_readiness_pending", "ACTIVE cannot resume a valve-resident schedule while conditional mode is active")
		}
		if invalid != nil {
			return invalid
		}
	}
	if !conditional && invalid == nil {
		_, _, err = b.queueFixedSnapshot(ctx, eui, fallback, now, patch, b.planFlush(), b.recordValve)
		return err
	}
	// Pausing an invalid program or a conditional valve must never flush
	// its queue, replace a clear or install a fixed program.
	code := map[string]byte{"ACTIVE": '0', "SKIP_TODAY": '1', "DEACTIVATED": '2'}[status]
	frames := []planPush{{purpose: "SCHEDULER_STATUS", port: 21, data: []byte{code}}}
	tx, err := b.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, "UPDATE valve_schedule_pushes SET state='SUPERSEDED' WHERE UPPER(device_eui)=? AND state='QUEUED' AND purpose='SCHEDULER_STATUS'", eui); err != nil {
		return err
	}
	ids, err := insertPlanPushes(ctx, tx, eui, frames, jsvalue.Value{})
	if err != nil {
		return err
	}
	if err = writeValveSettings(ctx, tx, eui, patch); err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	if b.recordValve != nil {
		return b.recordValve(eui, "status", frames)
	}
	pushes, err := requiredPlanRows(ctx, b.db, eui, jsvalue.Arr(ids...))
	if err != nil {
		return err
	}
	return b.sendPlanStatusRows(ctx, eui, pushes)
}

// planFlush is the queue flush of a fixed snapshot: the injected recorder on
// a disposable backend, otherwise the ChirpStack queue itself.
func (b *backend) planFlush() func(context.Context, string, string, time.Time) (planFlushResult, error) {
	if b.recordValve != nil {
		return b.recordPlanFlush
	}
	return b.flushPlanQueue
}

// sendPlanStatusRows sends a status-only push at once, as push.js sendRows
// does for a valve in conditional mode or with an invalid program. It never
// flushes the queue. The caller holds the valve writer.
func (b *backend) sendPlanStatusRows(ctx context.Context, eui string, rows []jsvalue.Value) error {
	radio, err := openValveRadioLazy()
	if err != nil {
		return scheduleRefusal(503, "transport_uncertain", "Valve transport did not confirm the write")
	}
	defer radio.conn.Close()
	for _, row := range rows {
		if phase, problem := enqueuePlanPush(ctx, b.db, radio, eui, row); phase != "ACCEPTED" {
			return planSendFailure(row, phase, problem)
		}
	}
	return nil
}
