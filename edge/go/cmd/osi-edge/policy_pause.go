package main

import (
	"context"
	"errors"
	"maps"
	"time"

	"osi-edge/internal/jsvalue"
)

// The offline adapter records post-commit calls. Only cancellation has
// a response. The projection keys belong to the runtime publisher.
type policyIntent struct {
	zoneUUID              string
	valveEUIs             []string
	expectationID, reason string
	wholeQueue            bool
}

func (b *backend) notifyPolicy(ctx context.Context, a policyAccess, euis []string) {
	if b.recordPolicy != nil {
		b.recordPolicy(policyIntent{zoneUUID: a.uuid.jsString(), valveEUIs: euis})
	}
	b.publishPolicyKeys(ctx, &projectionKeys{zones: []string{a.uuid.jsString()}, valves: euis})
}

func policyWriters(ctx context.Context, db scheduleQueryer, id int64) (map[string]struct{}, error) {
	rows, err := queryZones(ctx, db, `SELECT UPPER(vs.device_eui) AS eui FROM valve_schedules vs JOIN devices d ON UPPER(d.deveui)=UPPER(vs.device_eui)
 WHERE d.irrigation_zone_id=? AND d.deleted_at IS NULL
 UNION SELECT UPPER(d.deveui) FROM devices d JOIN irrigation_schedules s ON s.irrigation_zone_id=d.irrigation_zone_id
 WHERE d.irrigation_zone_id=? AND d.type_id='STREGA_VALVE' AND d.deleted_at IS NULL AND s.deleted_at IS NULL AND s.enabled<>0`, id, id)
	if err != nil {
		return nil, err
	}
	keys := make(map[string]struct{})
	for _, row := range rows {
		keys[row.Get("eui").MustString()] = struct{}{}
	}
	return keys, nil
}

func (b *backend) pausePolicy(ctx context.Context, a policyAccess, expected jsvalue.Value) (jsvalue.Value, error) {
	var policy jsvalue.Value
	var active []jsvalue.Value
	var err error
	for attempt := 0; attempt < valvePolicyAttempts; attempt++ {
		held, e := policyWriters(ctx, b.db, a.id)
		if e != nil {
			return jsvalue.Value{}, e
		}
		unlock, e := b.valves.lockPolicy(ctx, held)
		if errors.Is(e, errValvePolicyBusy) {
			return jsvalue.Value{}, scheduleRefusal(409, "valves_busy", e.Error())
		}
		if e != nil {
			return jsvalue.Value{}, e
		}
		err = func() error {
			defer unlock()
			return b.db.withImmediateTx(ctx, func(tx *farmConn) (txErr error) {
				defer jsvalue.CatchConversion(&txErr)
				if e := membershipLinkFence(ctx, tx); e != nil {
					return e
				}
				if e := a.authorize(ctx, tx, true); e != nil {
					return e
				}
				fresh, e := policyWriters(ctx, tx, a.id)
				if e != nil {
					return e
				}
				if !maps.Equal(held, fresh) {
					return &membershipDrift{fresh}
				}
				policy, active, txErr = pausePolicyTx(ctx, tx, a, expected, time.Now())
				return txErr
			})
		}()
		var drift *membershipDrift
		if !errors.As(err, &drift) {
			break
		}
		err = scheduleRefusal(409, "membership_drift", "affected valve membership changed; retry the pause")
	}
	if err != nil {
		return jsvalue.Value{}, err
	}
	p := jsvalue.Property
	var cancellations []jsvalue.Value
	var euis []string
	status := 200
	now := time.Now()
	for _, row := range active {
		eui := row.Get("device_eui").MustString()
		id := row.Get("expectation_id").MustString()
		var result jsvalue.Value
		// The 0.9 route always passes a transport; without a ChirpStack
		// configuration its calls fail, so only an open never sent is
		// cancelled and a flush answers uncertain.
		if b.recordPolicy != nil {
			result = b.recordPolicy(policyIntent{zoneUUID: a.uuid.jsString(), valveEUIs: []string{eui}, expectationID: id, reason: "conditional_policy_paused", wholeQueue: true})
		} else if result, err = b.pauseCancellation(ctx, eui, id, now); err != nil {
			return jsvalue.Value{}, err
		}
		if result.Get("pending").Truthy() || result.Get("transport_uncertain").Truthy() || result.Get("error").MustString() == "transport_uncertain" {
			status = 202
		}
		cancellations = append(cancellations, result)
		euis = append(euis, eui)
	}
	b.notifyPolicy(ctx, a, euis)
	if err := decodePolicyRow(&policy); err != nil {
		return jsvalue.Value{}, err
	}
	return jsvalue.Obj(p("status", jsvalue.Num(float64(status))), p("policy", policy), p("cancellations", jsvalue.Arr(cancellations...)), p("active_expectations", jsvalue.Arr(active...))), nil
}

// A direct policy pause always advances the policy version. Unlike
// disable-all it leaves occurrences and the legacy version alone.
func pausePolicyTx(ctx context.Context, tx *farmConn, a policyAccess, expected jsvalue.Value, now time.Time) (jsvalue.Value, []jsvalue.Value, error) {
	rows, err := queryZones(ctx, tx, "SELECT * FROM irrigation_policies WHERE zone_uuid=? AND deleted_at IS NULL", a.uuid.arg())
	if err != nil {
		return jsvalue.Value{}, nil, err
	}
	if len(rows) == 0 {
		return jsvalue.Value{}, nil, scheduleRefusal(404, "policy_not_found", "policy does not exist")
	}
	version := rows[0].Get("sync_version")
	if expected.Kind != jsvalue.Undefined && expected.Kind != jsvalue.Null && expected.MustNumber() != version.MustNumber() {
		p := jsvalue.Property
		return jsvalue.Value{}, nil, policyRefusal(409, "version_conflict", "policy version conflict", jsvalue.Obj(p("expected", expected), p("actual", version)))
	}
	id := rows[0].Get("policy_uuid").MustString()
	at := valveISO(now)
	if _, err = tx.ExecContext(ctx, "UPDATE irrigation_policies SET enabled=0,sync_version=sync_version+1,updated_at=? WHERE policy_uuid=?", at, id); err != nil {
		return jsvalue.Value{}, nil, err
	}
	if _, err = tx.ExecContext(ctx, "UPDATE irrigation_schedules SET enabled=0,updated_at=? WHERE irrigation_zone_id=? AND deleted_at IS NULL AND enabled<>0", at, a.id); err != nil {
		return jsvalue.Value{}, nil, err
	}
	active, err := queryZones(ctx, tx, `SELECT vae.* FROM valve_actuation_expectations vae WHERE UPPER(vae.device_eui) IN
 (SELECT UPPER(vs.device_eui) FROM valve_schedules vs JOIN devices d ON UPPER(d.deveui)=UPPER(vs.device_eui)
 WHERE d.irrigation_zone_id=? AND d.deleted_at IS NULL)
 AND vae.reconciliation_state IN ('PENDING_OBSERVATION','OBSERVED_RUNNING')
 AND (vae.trigger='conditional' OR EXISTS(SELECT 1 FROM irrigation_occurrences io WHERE io.command_id=vae.command_id AND io.policy_uuid=?))
 ORDER BY vae.device_eui,vae.commanded_at,vae.expectation_id`, a.id, id)
	if err != nil {
		return jsvalue.Value{}, nil, err
	}
	rows, err = queryZones(ctx, tx, "SELECT * FROM irrigation_policies WHERE policy_uuid=?", id)
	if err != nil {
		return jsvalue.Value{}, nil, err
	}
	if len(rows) != 1 {
		return jsvalue.Value{}, nil, errors.New("policy missing after pause")
	}
	return rows[0], active, nil
}
