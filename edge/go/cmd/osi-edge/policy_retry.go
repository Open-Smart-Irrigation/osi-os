package main

import (
	"context"
	"errors"
	"time"

	"osi-edge/internal/jsvalue"
)

func (b *backend) retryPolicyValve(ctx context.Context, a policyAccess, eui string) (jsvalue.Value, error) {
	unlock, err := b.valves.lock(ctx, eui, "")
	if err != nil {
		return jsvalue.Value{}, err
	}
	var result jsvalue.Value
	err = func() error {
		defer unlock()
		var frames []planPush
		err := b.db.withImmediateTx(ctx, func(tx *farmConn) (e error) {
			defer jsvalue.CatchConversion(&e)
			if e = membershipLinkFence(ctx, tx); e != nil {
				return e
			}
			if e = a.authorize(ctx, tx, true); e != nil {
				return e
			}
			result, frames, e = retryPolicyTx(ctx, tx, a, eui, time.Now())
			return e
		})
		if err != nil {
			return err
		}
		// Deferred transport. Observe the durable frames, never claim delivery.
		_ = b.recordValve(eui, "clear", frames)
		return nil
	}()
	if err != nil {
		return jsvalue.Value{}, err
	}
	b.notifyPolicy(ctx, a, []string{eui})
	return result, nil
}

func retryPolicyTx(ctx context.Context, tx *farmConn, a policyAccess, eui string, now time.Time) (jsvalue.Value, []planPush, error) {
	refuse := func(status int, code, message string) error {
		return policyRefusal(status, code, message, jsvalue.Value{}, eui)
	}
	var present bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM devices WHERE UPPER(deveui)=? AND deleted_at IS NULL AND type_id='STREGA_VALVE' AND irrigation_zone_id=?)`, eui, a.id).Scan(&present)
	if err != nil {
		return jsvalue.Value{}, nil, err
	}
	if !present {
		return jsvalue.Value{}, nil, refuse(422, "device_not_in_zone", "retry valve is not assigned to this zone")
	}
	policies, err := queryZones(ctx, tx, "SELECT policy_uuid FROM irrigation_policies WHERE zone_uuid=? AND deleted_at IS NULL", a.uuid.arg())
	if err != nil {
		return jsvalue.Value{}, nil, err
	}
	if len(policies) == 0 {
		return jsvalue.Value{}, nil, refuse(409, "policy_not_found", "policy does not exist")
	}
	schedules, err := queryZones(ctx, tx, "SELECT * FROM valve_schedules WHERE UPPER(device_eui)=? AND deleted_at IS NULL ORDER BY kind,start_time,fire_at,schedule_uuid", eui)
	if err != nil {
		return jsvalue.Value{}, nil, err
	}
	member := false
	for _, row := range schedules {
		if row.Get("condition_policy_uuid").MustString() == policies[0].Get("policy_uuid").MustString() {
			member = true
			break
		}
	}
	if !member {
		return jsvalue.Value{}, nil, refuse(409, "valve_not_conditional", "valve is not a current conditional policy member")
	}
	var gen string
	if err := tx.QueryRowContext(ctx, "SELECT COALESCE((SELECT UPPER(NULLIF(strega_generation,'')) FROM valve_settings WHERE UPPER(device_eui)=?),'GEN1')", eui).Scan(&gen); err != nil {
		return jsvalue.Value{}, nil, err
	}
	if gen != "GEN1" && gen != "GEN2" {
		return jsvalue.Value{}, nil, refuse(409, "invalid_generation", "persisted valve generation is invalid")
	}
	conditional, err := planScheduleMode(ctx, tx, schedules)
	if err != nil {
		var refusal *scheduleError
		if errors.As(err, &refusal) {
			refusal.message = "mixed_schedule_mode"
		}
		return jsvalue.Value{}, nil, err
	}
	mode := "FIXED"
	if conditional {
		mode = "CONDITIONAL"
	}
	control, frames, err := prepareValveClearTx(ctx, tx, eui, "retry", jsvalue.Str(gen), now)
	if err != nil {
		return jsvalue.Value{}, nil, err
	}
	ids := control.Get("required_push_ids")
	rows, err := queryZones(ctx, tx, `SELECT push_id,device_eui,purpose,weekday,fport,payload_hex,plan_hash,transport_json FROM valve_schedule_pushes
 WHERE device_eui=? AND push_id IN (SELECT value FROM json_each(?)) ORDER BY rowid`, eui, valveJSON(ids))
	if err != nil {
		return jsvalue.Value{}, nil, err
	}
	if len(rows) != len(frames) {
		return jsvalue.Value{}, nil, errors.New("incomplete conditional clear revision")
	}
	p := jsvalue.Property
	return jsvalue.Obj(p("status", jsvalue.Num(202)), p("device_eui", jsvalue.Str(eui)), p("revision", control.Get("desired_revision")),
		p("generation", jsvalue.Str(gen)), p("required_push_ids", ids), p("predecessor_push_ids", control.Get("predecessor_push_ids")),
		p("rows", jsvalue.Arr(rows...)), p("mode", jsvalue.Str(mode)), p("force", jsvalue.Bool(true)), p("send", jsvalue.Nil())), frames, nil
}
