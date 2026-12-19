package main

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"log"
	"strings"
	"time"

	"google.golang.org/grpc/status"

	"osi-edge/internal/jsvalue"
)

// The Valve Cloud Command Bridge (live-transport.js liveCloudCommand and
// osi-valve-control cloud-commands.js applyCloudCommand at de8abaa0): Route
// Command output 6 for the six cloud valve commands. Each applier runs the
// writer of the matching local route under the write gate and the valve
// writer, with the production ChirpStack transport. The bridge answers
// SUCCESS, REJECTED_PERMANENT or FAILED; the answer goes to the cloud guard
// and to Queue REST Command ACK, as Route Command output 3 does. Its second
// output (MQTT downlinks) is empty whenever a transport exists, which the
// bridge always builds, so Go has no counterpart for it.
//
// The bridge writes no ledger row of its own; Queue REST Command ACK stores
// a terminal answer without an effect key. A redelivery with that row is
// answered by replayStored before this runs; a CANCEL_VALVE_ACTUATION whose
// row has an effect key goes to answerBoundDelivery.

const cancelValveActuation = "CANCEL_VALVE_ACTUATION"

func valveBridgeCommand(kind string) bool {
	switch kind {
	case "UPSERT_VALVE_SCHEDULE", "DELETE_VALVE_SCHEDULE", "RESEND_VALVE_PLAN",
		"SET_VALVE_SCHEDULER_STATUS", "UPSERT_VALVE_SETTINGS", cancelValveActuation:
		return true
	}
	return false
}

// bridgeOutcome is the applier result the bridge reads: ok, error,
// permanent and detail. A transport failure's detail is the object
// push.js transportFailure returns (cloud-commands.js:188-189), which
// ackMsg puts in reason as it is (live-transport.js:610,656).
type bridgeOutcome struct {
	ok          bool
	problem     string
	permanent   bool
	detail      string
	detailValue jsvalue.Value
}

func bridgeRefusal(code string) bridgeOutcome { return bridgeOutcome{problem: code} }

// bridgeFailure is a thrown applier error as the bridge catches it, or a
// transport failure of the plan writer. A refusal keeps its code, as
// transportFailure and the appliers' own refusals answer.
func bridgeFailure(err error) bridgeOutcome {
	var refusal *scheduleError
	if errors.As(err, &refusal) && refusal.code != "" {
		out := bridgeOutcome{problem: refusal.code}
		// The 503 of the local routes is api.js throwTransportFailure, whose
		// details are the same failure.detail.
		if refusal.status == 503 && refusal.details.Kind != jsvalue.Undefined && refusal.details.Kind != jsvalue.Null {
			out.detailValue = refusal.details
		}
		return out
	}
	return bridgeOutcome{problem: bridgeErrorText(err)}
}

// bridgeErrorText is a thrown error's message as liveCloudCommand answers
// it. dispatch.js normalizeDevice throws "device_eui must be a 16-character
// hexadecimal EUI" (dispatch.js:56-60 at de8abaa0), which Queue REST Command
// ACK keeps retryable; Go's errInvalidValveEUI text would read as permanent.
func bridgeErrorText(err error) string {
	if errors.Is(err, errInvalidValveEUI) {
		return invalidValveEUIMessage
	}
	return err.Error()
}

// compiledOutcome is cloud-commands.js compiledOk.
func compiledOutcome(waits jsvalue.Value) bridgeOutcome {
	out := bridgeOutcome{ok: true}
	if waits.Truthy() {
		out.detail = "conversion_waits_for=" + waits.MustString()
	}
	return out
}

// dispatchValveBridge applies one bridge command and answers it.
func (b *backend) dispatchValveBridge(ctx context.Context, peer dispatchPeer, cmd jsvalue.Value, kind string, clock func() time.Time) error {
	out, err := b.applyValveBridge(ctx, cmd, kind, clock())
	if errors.Is(err, errCommandPeerChanged) || ctx.Err() != nil {
		return errCommandPeerChanged
	}
	if err != nil {
		log.Printf("valve-cloud-command: %s failed: %v", kind, err)
		out = bridgeOutcome{problem: bridgeErrorText(err)}
	}
	ack := valveBridgeAck(cmd, out)
	b.notifyRaw(ctx, peer, ack)
	return b.queueAndNotify(ctx, peer, commandAckMessage(peer.gateway, ack), clock)
}

// valveBridgeAck is the bridge's ackMsg payload.
func valveBridgeAck(cmd jsvalue.Value, out bridgeOutcome) jsvalue.Value {
	p, str := jsvalue.Property, jsvalue.Str
	get := cmd.Get
	nonNull := func(values ...jsvalue.Value) jsvalue.Value {
		for _, v := range values {
			if v.Kind != jsvalue.Undefined && v.Kind != jsvalue.Null {
				return v
			}
		}
		return jsvalue.Nil()
	}
	kind := upperTrim(jsOr(get("commandType"), get("command_type"), str("")).MustString())
	result, problem, detail := "SUCCESS", jsvalue.Nil(), jsvalue.Nil()
	if !out.ok {
		result = "FAILED"
		if out.permanent {
			result = "REJECTED_PERMANENT"
		}
		problem = commandFirst(str(out.problem))
	}
	if out.detail != "" {
		detail = str(out.detail)
	}
	if out.detailValue.Kind != jsvalue.Undefined {
		detail = out.detailValue
	}
	return jsvalue.Obj(p("commandId", jsOrNull(get("commandId"), get("command_id"))),
		p("eventUuid", jsOrNull(get("eventUuid"), get("event_uuid"))),
		p("aggregateType", jsOrNull(get("aggregateType"), get("aggregate_type"))),
		p("aggregateKey", jsOrNull(get("aggregateKey"), get("aggregate_key"))),
		p("appliedSyncVersion", nonNull(get("appliedSyncVersion"), get("applied_sync_version"))),
		p("commandType", str(kind)), p("result", str(result)), p("error", problem), p("reason", detail))
}

// applyValveBridge is applyCloudCommand.
func (b *backend) applyValveBridge(ctx context.Context, cmd jsvalue.Value, kind string, now time.Time) (out bridgeOutcome, err error) {
	defer jsvalue.CatchConversion(&err)
	eui := upperTrim(jsOr(cmd.Get("device_eui"), cmd.Get("deviceEui"), jsvalue.Str("")).MustString())
	fallback := timezoneChain(storedGatewaySetting(ctx, b.db, "gateway_timezone"))
	switch kind {
	case "UPSERT_VALVE_SCHEDULE":
		return b.bridgeUpsertSchedule(ctx, cmd, eui, fallback, now)
	case "DELETE_VALVE_SCHEDULE":
		return b.bridgeDeleteSchedule(ctx, cmd, eui, fallback, now)
	case "RESEND_VALVE_PLAN":
		return b.bridgeResend(ctx, eui, fallback, now)
	case "SET_VALVE_SCHEDULER_STATUS":
		return b.bridgeSchedulerStatus(ctx, cmd, eui, fallback, now)
	case "UPSERT_VALVE_SETTINGS":
		return b.bridgeSettings(ctx, cmd, eui, fallback, now)
	case cancelValveActuation:
		return b.bridgeCancel(ctx, cmd, eui)
	}
	return bridgeRefusal("unknown_command_type"), nil
}

// bridgeDevice is cloud-commands.js getDevice: the type and the zone
// timezone with its storage class.
func bridgeDevice(ctx context.Context, db scheduleQueryer, eui string) (found bool, kind string, tz storedValue, err error) {
	var typeID sql.NullString
	err = db.QueryRowContext(ctx, `SELECT type_id,(SELECT timezone FROM irrigation_zones WHERE id=devices.irrigation_zone_id)
 FROM devices WHERE UPPER(deveui)=? AND deleted_at IS NULL`, eui).Scan(&typeID, &tz)
	if errors.Is(err, sql.ErrNoRows) {
		return false, "", tz, nil
	}
	return err == nil, typeID.String, tz, err
}

// bridgeValve checks the device as the resend, status and settings
// appliers do before any write.
func bridgeValve(ctx context.Context, db scheduleQueryer, eui string) (storedValue, *bridgeOutcome, error) {
	found, kind, tz, err := bridgeDevice(ctx, db, eui)
	if err != nil {
		return tz, nil, err
	}
	if !found {
		out := bridgeRefusal("not_found")
		return tz, &out, nil
	}
	if kind != valveType {
		out := bridgeRefusal("not_a_valve")
		return tz, &out, nil
	}
	return tz, nil, nil
}

// withBridgeWriter runs an effect under the write gate and the valve
// writer, after the poll peer check that stands in front of every effect
// outside a transaction this command owns. The check follows the valve
// writer wait: an account change takes only the write gate's read lock, so
// it can commit while the command waits.
func (b *backend) withBridgeWriter(ctx context.Context, eui string, effect func() (bridgeOutcome, error)) (bridgeOutcome, error) {
	// withValveWriter's normalizeDevice refuses before the writer and any
	// write, even for a stored row (devices.deveui has no CHECK).
	if _, ok := normalizeValveDispatchEUI(eui); !ok {
		return bridgeOutcome{}, errInvalidValveEUI
	}
	b.writes.RLock()
	defer b.writes.RUnlock()
	unlock, err := b.valves.lock(ctx, eui, "")
	if err != nil {
		return bridgeOutcome{}, err
	}
	defer unlock()
	if err := b.commandEffectAllowed(ctx, b.db); err != nil {
		return bridgeOutcome{}, err
	}
	return effect()
}

func (b *backend) bridgeResend(ctx context.Context, eui string, fallback storedValue, now time.Time) (bridgeOutcome, error) {
	if eui == "" {
		return bridgeRefusal("device_eui is required"), nil
	}
	// getDevice precedes the plan writer's normalizeDevice in 0.9.
	if _, refused, err := bridgeValve(ctx, b.db, eui); refused != nil || err != nil {
		return derefOutcome(refused), err
	}
	return b.withBridgeWriter(ctx, eui, func() (bridgeOutcome, error) {
		tz, refused, err := bridgeValve(ctx, b.db, eui)
		if refused != nil || err != nil {
			return derefOutcome(refused), err
		}
		_, waits, err := b.queueValvePlanResend(ctx, eui, timezoneChain(tz, fallback).jsString(), now)
		if err != nil {
			return bridgeFailure(err), nil
		}
		return compiledOutcome(waits), nil
	})
}

func derefOutcome(out *bridgeOutcome) bridgeOutcome {
	if out == nil {
		return bridgeOutcome{}
	}
	return *out
}

func (b *backend) bridgeSchedulerStatus(ctx context.Context, cmd jsvalue.Value, eui string, fallback storedValue, now time.Time) (bridgeOutcome, error) {
	status := upperTrim(cmd.Get("status").OrEmpty().MustString())
	if eui == "" || (status != "ACTIVE" && status != "SKIP_TODAY" && status != "DEACTIVATED") {
		return bridgeRefusal("invalid_status"), nil
	}
	if _, refused, err := bridgeValve(ctx, b.db, eui); refused != nil || err != nil {
		return derefOutcome(refused), err
	}
	return b.withBridgeWriter(ctx, eui, func() (bridgeOutcome, error) {
		tz, refused, err := bridgeValve(ctx, b.db, eui)
		if refused != nil || err != nil {
			return derefOutcome(refused), err
		}
		skip := jsvalue.Nil()
		if status == "SKIP_TODAY" {
			skip = jsvalue.Str(now.In(timezoneChain(tz, fallback).location()).Format("2006-01-02"))
		}
		patch := jsvalue.Obj(jsvalue.Property("scheduler_status", jsvalue.Str(status)), jsvalue.Property("skip_today_date", skip))
		if err := b.recordSchedulerStatus(ctx, eui, fallback.jsString(), patch, now); err != nil {
			return bridgeFailure(err), nil
		}
		return bridgeOutcome{ok: true}, nil
	})
}

func (b *backend) bridgeSettings(ctx context.Context, cmd jsvalue.Value, eui string, fallback storedValue, now time.Time) (bridgeOutcome, error) {
	if eui == "" {
		return bridgeRefusal("device_eui is required"), nil
	}
	_, refused, err := bridgeValve(ctx, b.db, eui)
	if refused != nil || err != nil {
		return derefOutcome(refused), err
	}
	if cmd.Get("scheduler_status").Kind != jsvalue.Undefined {
		return bridgeRefusal("scheduler_status_not_supported"), nil
	}
	// The local settings route's validation, which the applier mirrors.
	patch, err := valveSettingsPatch(cmd, now)
	if err != nil {
		return bridgeFailure(err), nil
	}
	return b.withBridgeWriter(ctx, eui, func() (bridgeOutcome, error) {
		changed := false
		err := b.bridgeTx(ctx, func(tx *farmTx) error {
			before, err := planSettings(ctx, tx, eui)
			if err != nil {
				return err
			}
			if err := writeValveSettings(ctx, tx, eui, patch); err != nil {
				return err
			}
			gen := patch.Get("strega_generation")
			changed = gen.Truthy() && gen.MustString() != before.Get("strega_generation").MustString()
			if changed {
				return invalidatePlanFor(ctx, tx, eui, now, "generation_changed")
			}
			return nil
		})
		if err != nil {
			return bridgeOutcome{}, err
		}
		if !changed {
			return bridgeOutcome{ok: true}, nil
		}
		_, waits, err := b.recordValvePlan(ctx, eui, fallback.jsString(), true, now)
		if err != nil {
			return bridgeFailure(err), nil
		}
		return compiledOutcome(waits), nil
	})
}

// bridgeTx is db.transaction for an applier, with the poll peer checked
// inside it.
func (b *backend) bridgeTx(ctx context.Context, write func(*farmTx) error) error {
	tx, err := b.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := checkCommandPeer(ctx, tx); err != nil {
		return err
	}
	if err := write(tx); err != nil {
		return err
	}
	return tx.Commit()
}

func bridgeScheduleUUID(cmd jsvalue.Value) string {
	return jsvalue.Trim(jsOr(cmd.Get("schedule_uuid"), cmd.Get("scheduleUuid"), jsvalue.Str("")).MustString())
}

func (b *backend) bridgeDeleteSchedule(ctx context.Context, cmd jsvalue.Value, eui string, fallback storedValue, now time.Time) (bridgeOutcome, error) {
	id := bridgeScheduleUUID(cmd)
	if eui == "" || id == "" {
		return bridgeRefusal("device_eui and schedule_uuid are required"), nil
	}
	var owner string
	err := b.db.QueryRowContext(ctx, "SELECT device_eui FROM valve_schedules WHERE schedule_uuid=? AND deleted_at IS NULL", id).Scan(&owner)
	if errors.Is(err, sql.ErrNoRows) {
		return bridgeRefusal("not_found"), nil
	}
	if err != nil {
		return bridgeOutcome{}, err
	}
	if upperTrim(owner) != eui {
		return bridgeRefusal("schedule_device_mismatch"), nil
	}
	return b.withBridgeWriter(ctx, eui, func() (bridgeOutcome, error) {
		var deleted string
		err := b.bridgeTx(ctx, func(tx *farmTx) error {
			var kind string
			var gone sql.NullString
			err := tx.QueryRowContext(ctx, "SELECT kind,deleted_at FROM valve_schedules WHERE schedule_uuid=? AND UPPER(device_eui)=UPPER(?)", id, eui).Scan(&kind, &gone)
			if errors.Is(err, sql.ErrNoRows) || (err == nil && gone.Valid) {
				return nil
			}
			if err != nil {
				return err
			}
			deleted = kind
			if err := softDeleteValveSchedule(ctx, tx, id, eui); err != nil {
				return err
			}
			return invalidatePlanFor(ctx, tx, eui, now, "schedule_deleted")
		})
		if err != nil {
			return bridgeOutcome{}, err
		}
		if deleted == "" {
			return bridgeRefusal("not_found"), nil
		}
		if deleted != "WEEKLY" {
			return bridgeOutcome{ok: true}, nil
		}
		_, waits, err := b.recordValvePlan(ctx, eui, fallback.jsString(), false, now)
		if err != nil {
			return bridgeFailure(err), nil
		}
		return compiledOutcome(waits), nil
	})
}

// softDeleteValveSchedule is store.js softDeleteSchedule.
func softDeleteValveSchedule(ctx context.Context, tx *farmTx, id, eui string) error {
	_, err := tx.ExecContext(ctx, "UPDATE valve_schedules SET deleted_at=datetime('now'),sync_version=COALESCE(sync_version,0)+1,updated_at=datetime('now') WHERE schedule_uuid=? AND UPPER(device_eui)=? AND deleted_at IS NULL", id, eui)
	return err
}

// bridgeCancel is applyCancelValveActuation: the local cancel writer under
// the valve writer, its HTTP answer read back as the cancelActuation result.
func (b *backend) bridgeCancel(ctx context.Context, cmd jsvalue.Value, eui string) (bridgeOutcome, error) {
	if eui == "" {
		return bridgeRefusal("device_eui is required"), nil
	}
	named := cmd.Get("expectation_id")
	if named.Kind == jsvalue.Undefined || named.Kind == jsvalue.Null {
		named = cmd.Get("expectationId")
	}
	expectation := ""
	if named.Kind != jsvalue.Undefined && named.Kind != jsvalue.Null {
		expectation = named.TrimmedString().MustString()
	}
	reason := ""
	if r := cmd.Get("reason"); r.Kind != jsvalue.Undefined && r.Kind != jsvalue.Null {
		reason = r.TrimmedString().MustString()
	}
	if reason == "" {
		reason = "operator_cancel"
	}
	var reply bridgeCancelReply
	out, err := b.withBridgeWriter(ctx, eui, func() (bridgeOutcome, error) {
		_, refused, err := bridgeValve(ctx, b.db, eui)
		if refused != nil || err != nil {
			return derefOutcome(refused), err
		}
		b.cancelValveTarget(&reply, context.WithoutCancel(ctx), eui, expectation, reason)
		return bridgeOutcome{ok: true}, nil
	})
	if err != nil || !out.ok {
		return out, err
	}
	if reply.failure != nil {
		// cancelActuation threw: applyCloudCommand's caller answers FAILED
		// with the message (live-transport.js:646-647). A client that cannot
		// be built is the bridge's stand-in transport, whose every call
		// rejects with chirpstack_transport_unavailable (:626-628).
		if errors.Is(reply.failure, errValveTransportUnavailable) {
			return bridgeRefusal(errValveTransportUnavailable.Error()), nil
		}
		return bridgeRefusal(chirpstackFailureText(reply.failure)), nil
	}
	return cancelReplyOutcome(reply.capturedReply)
}

// chirpstackFailureText is the message a failed ChirpStack call throws in
// 0.9: toGrpcError builds it from the status details alone
// (osi-chirpstack-helper/index.js:90-105 at de8abaa0), not grpc-go's
// "rpc error: code = ... desc = ...". The status is taken from the innermost
// error that carries one: status.FromError of a wrapped error keeps the code
// but answers the whole wrapped text as its message. Queue REST Command ACK
// classifies the answer by its text (osi-command-ledger/index.js:892-908),
// so an INVALID_ARGUMENT is terminal only when its details say "invalid", as
// in 0.9. Any other error keeps its own text.
func chirpstackFailureText(err error) string {
	var carrier interface{ GRPCStatus() *status.Status }
	if errors.As(err, &carrier) {
		if text := carrier.GRPCStatus().Message(); text != "" {
			return text
		}
	}
	return bridgeErrorText(err)
}

// bridgeCancelReply captures the cancel answer and the error behind a
// cancel the writer could not finish.
type bridgeCancelReply struct {
	capturedReply
	failure error
}

func (r *bridgeCancelReply) cancelFailed(err error) { r.failure = err }

// cancelReplyOutcome reads a cancelHttpResponse answer back as the result
// applyCancelValveActuation hands the bridge.
func cancelReplyOutcome(reply capturedReply) (bridgeOutcome, error) {
	body, err := jsvalue.Parse(reply.body.Bytes())
	if err != nil {
		return bridgeOutcome{}, err
	}
	collateral := body.Get("collateral")
	out := bridgeOutcome{ok: reply.status == 200}
	if !out.ok {
		out.problem = dispatchText(body.Get("error"))
		if out.problem == "" {
			// refuse(500, r.error || ...): the writer's own failure.
			out.problem = dispatchText(body.Get("message"))
		}
		switch out.problem {
		case "ambiguous_actuation", "actuation_not_active", "actuation_handed_off":
			out.permanent = true
		}
	}
	outcome := body.Get("outcome")
	if collateral.Kind == jsvalue.Array {
		var owners []string
		for _, c := range collateral.List {
			owners = append(owners, collateralLabel(c))
		}
		text := "unknown"
		if outcome.Truthy() {
			text = outcome.MustString()
		}
		detail := "outcome=" + text
		if len(owners) > 0 {
			detail += "; collateral=" + strings.Join(owners, ",")
		}
		out.detail = truncateUnits(detail, 255)
		return out, nil
	}
	dropped := body.Get("dropped_opens")
	switch {
	case out.ok && dropped.Kind == jsvalue.Null:
		out.detail = "dropped_opens=unknown"
	case dropped.Kind == jsvalue.Object && dropped.Get("count").Truthy():
		var ids []string
		for _, id := range dropped.Get("expectationIds").List {
			ids = append(ids, id.MustString())
		}
		out.detail = truncateUnits("dropped_opens="+dropped.Get("count").MustString()+" expectation_ids="+strings.Join(ids, ","), 255)
	}
	if out.ok && body.Get("transport_uncertain").Truthy() {
		if out.detail != "" {
			out.detail += "; transport_outcome_uncertain"
		} else {
			out.detail = "transport_outcome_uncertain"
		}
	}
	return out, nil
}

// collateralLabel is cloud-commands.js collateralLabel.
func collateralLabel(c jsvalue.Value) string {
	switch dispatchText(c.Get("owner_type")) {
	case "push":
		label := "push:" + jsOr(c.Get("purpose"), jsvalue.Str("?")).MustString()
		if w := c.Get("weekday"); w.Kind != jsvalue.Null && w.Kind != jsvalue.Undefined {
			label += ":" + w.MustString()
		}
		return label
	case "expectation":
		return "expectation:" + c.Get("owner_id").MustString()
	}
	label := jsOr(c.Get("owner_type"), jsvalue.Str("item")).MustString()
	if f := c.Get("fport"); f.Kind != jsvalue.Null && f.Kind != jsvalue.Undefined {
		label += ":fport" + f.MustString()
	}
	return label
}

// truncateUnits is String.prototype.slice(0, n) on UTF-16 code units.
func truncateUnits(text string, n int) string {
	units := jsvalue.Str(text)
	if len(units.Text) <= n {
		return text
	}
	return jsvalue.Value{Kind: jsvalue.String, Text: units.Text[:n]}.MustString()
}

// scheduleBindingFields is cloud-commands.js SCHEDULE_BINDING_FIELDS.
var scheduleBindingFields = []string{"kind", "label", "weekdays_mask", "start_time", "fire_at", "duration_minutes", "timezone", "enabled", "once_state", "once_fired_at", "condition_policy_uuid", "effective_from"}

// jsStrictEqualNull is (a == null ? null : a) === (b == null ? null : b)
// for the scalar values a schedule row holds.
func jsStrictEqualNull(a, b jsvalue.Value) bool {
	a, b = nullish(a), nullish(b)
	if a.Kind != b.Kind {
		return false
	}
	switch a.Kind {
	case jsvalue.Null:
		return true
	case jsvalue.Number:
		return a.Num == b.Num
	case jsvalue.Boolean:
		return a.Bool == b.Bool
	case jsvalue.String:
		return a.MustString() == b.MustString()
	}
	return false
}

func scheduleBindingChanged(before, next jsvalue.Value) bool {
	for _, field := range scheduleBindingFields {
		if !jsStrictEqualNull(before.Get(field), next.Get(field)) {
			return true
		}
	}
	return false
}

func onceDispatchMarker(id, fireAt string) string { return "one_time_open:" + id + ":" + fireAt }

// historicalOnceDispatch is the actuator_log marker of an earlier fire.
func historicalOnceDispatch(ctx context.Context, tx *farmTx, id, fireAt string) (jsvalue.Value, error) {
	rows, err := queryZones(ctx, tx, "SELECT created_at FROM actuator_log WHERE action='OPEN_FOR_DURATION' AND reason=? ORDER BY id LIMIT 1", onceDispatchMarker(id, fireAt))
	if err != nil || len(rows) == 0 {
		return jsvalue.Value{}, err
	}
	return rows[0], nil
}

// ensureOnceDispatchMarker keeps a legacy terminal fire in actuator_log
// before an upsert can replace its fire_at or kind.
func ensureOnceDispatchMarker(ctx context.Context, tx *farmTx, schedule, intent jsvalue.Value) error {
	if schedule.Kind != jsvalue.Object || dispatchText(schedule.Get("kind")) != "ONCE" || !schedule.Get("fire_at").Truthy() || intent.Kind != jsvalue.Object {
		return nil
	}
	switch intent.Get("state").MustString() {
	case "ATTEMPTED", "SENT", "UNKNOWN":
	default:
		return nil
	}
	marker := onceDispatchMarker(schedule.Get("schedule_uuid").MustString(), schedule.Get("fire_at").MustString())
	firedAt := jsOrNull(schedule.Get("once_fired_at"), intent.Get("attempted_at"))
	_, err := tx.ExecContext(ctx, `INSERT INTO actuator_log(deveui,irrigation_zone_id,action,duration_minutes,reason,created_at)
 SELECT ?,?,'OPEN_FOR_DURATION',?,?,COALESCE(?,datetime('now'))
 WHERE NOT EXISTS (SELECT 1 FROM actuator_log WHERE action='OPEN_FOR_DURATION' AND reason=? LIMIT 1)`,
		scheduleSQLValue(schedule.Get("device_eui")), scheduleSQLValue(jsOrNull(schedule.Get("irrigation_zone_id"))),
		scheduleSQLValue(schedule.Get("duration_minutes")), marker, scheduleSQLValue(firedAt), marker)
	return err
}

// scheduleColumns is store.js SCHEDULE_COLUMNS.
var scheduleColumns = []string{"label", "weekdays_mask", "start_time", "fire_at", "duration_minutes", "timezone", "enabled", "once_state", "once_fired_at"}

// bridgeUpsertSchedule is applyUpsertValveSchedule.
func (b *backend) bridgeUpsertSchedule(ctx context.Context, cmd jsvalue.Value, eui string, fallback storedValue, now time.Time) (bridgeOutcome, error) {
	id := bridgeScheduleUUID(cmd)
	if eui == "" || id == "" {
		return bridgeRefusal("device_eui and schedule_uuid are required"), nil
	}
	remove := cmd.Get("deleted_at").Truthy()
	var v jsvalue.Value
	if !remove {
		var err error
		if v, err = parseValveSchedule(cmd); err != nil {
			var refusal *scheduleError
			if errors.As(err, &refusal) {
				return bridgeRefusal(refusal.code), nil
			}
			return bridgeOutcome{}, err
		}
	}
	return b.withBridgeWriter(ctx, eui, func() (bridgeOutcome, error) {
		var refused *bridgeOutcome
		weekly := false
		// A refusal returned inside the 0.9 transaction callback commits what
		// ran before it (the once marker, a dropped intent); a thrown mode or
		// fire_at refusal rolls back.
		err := b.bridgeTx(ctx, func(tx *farmTx) error {
			var err error
			refused, weekly, err = upsertValveScheduleTx(ctx, tx, eui, id, v, remove, fallback, now)
			return err
		})
		var thrown *bridgeThrown
		if errors.As(err, &thrown) {
			return bridgeRefusal(thrown.code), nil
		}
		if err != nil {
			return bridgeOutcome{}, err
		}
		if refused != nil {
			return *refused, nil
		}
		if !weekly {
			return bridgeOutcome{ok: true}, nil
		}
		_, waits, err := b.recordValvePlan(ctx, eui, fallback.jsString(), false, now)
		if err != nil {
			return bridgeFailure(err), nil
		}
		return compiledOutcome(waits), nil
	})
}

// bridgeThrown is a refusal the 0.9 applier throws inside its transaction
// and catches outside it (modeRefusal, once_fire_at_immutable).
type bridgeThrown struct{ code string }

func (t *bridgeThrown) Error() string { return t.code }

// upsertValveScheduleTx is the transaction of applyUpsertValveSchedule. A
// returned outcome is a refusal; the caller commits nothing then, as the
// 0.9 applier writes nothing before any of its refusals.
func upsertValveScheduleTx(ctx context.Context, tx *farmTx, eui, id string, v jsvalue.Value, remove bool, fallback storedValue, now time.Time) (*bridgeOutcome, bool, error) {
	refuse := func(code string) (*bridgeOutcome, bool, error) {
		out := bridgeRefusal(code)
		return &out, false, nil
	}
	found, kind, zoneTZ, err := bridgeDevice(ctx, tx, eui)
	if err != nil {
		return nil, false, err
	}
	if !found {
		return refuse("not_found")
	}
	if kind != valveType {
		return refuse("not_a_valve")
	}
	rows, err := queryZones(ctx, tx, "SELECT * FROM valve_schedules WHERE schedule_uuid=?", id)
	if err != nil {
		return nil, false, err
	}
	var existing, intent jsvalue.Value
	if len(rows) > 0 {
		existing = rows[0]
		if upperTrim(existing.Get("device_eui").OrEmpty().MustString()) != eui {
			return refuse("schedule_device_mismatch")
		}
		intents, err := queryZones(ctx, tx, "SELECT state,attempted_at FROM valve_once_dispatch_intents WHERE schedule_uuid=?", id)
		if err != nil {
			return nil, false, err
		}
		if len(intents) > 0 {
			intent = intents[0]
		}
	}
	if err := ensureOnceDispatchMarker(ctx, tx, existing, intent); err != nil {
		return nil, false, err
	}
	tombstone := existing.Kind == jsvalue.Object && existing.Get("deleted_at").Kind != jsvalue.Null && existing.Get("deleted_at").Kind != jsvalue.Undefined
	if remove {
		if existing.Kind != jsvalue.Object {
			return nil, false, nil
		}
		if !tombstone {
			if err := softDeleteValveSchedule(ctx, tx, id, eui); err != nil {
				return nil, false, err
			}
			if err := invalidatePlanFor(ctx, tx, eui, now, "schedule_deleted"); err != nil {
				return nil, false, err
			}
		}
		var gone sql.NullString
		err := tx.QueryRowContext(ctx, "SELECT deleted_at FROM valve_schedules WHERE schedule_uuid=? AND UPPER(device_eui)=?", id, eui).Scan(&gone)
		if errors.Is(err, sql.ErrNoRows) || (err == nil && !gone.Valid) {
			return refuse("not_found")
		}
		if err != nil {
			return nil, false, err
		}
		return nil, dispatchText(existing.Get("kind")) == "WEEKLY", nil
	}
	p := jsvalue.Property
	newKind := v.Get("kind").MustString()
	if newKind == "WEEKLY" {
		live, err := queryZones(ctx, tx, planRowsSQL, eui)
		if err != nil {
			return nil, false, err
		}
		candidate := jsvalue.Obj(p("schedule_uuid", jsvalue.Str(id)), p("device_eui", jsvalue.Str(eui)), p("deleted_at", jsvalue.Nil()))
		if existing.Kind == jsvalue.Object {
			for _, f := range existing.Fields {
				candidate.Set(f)
			}
		}
		for _, f := range v.Fields {
			candidate.Set(f)
		}
		candidate.Set(p("deleted_at", jsvalue.Nil()))
		trial := live
		if existing.Kind == jsvalue.Object && !tombstone {
			trial = make([]jsvalue.Value, len(live))
			for i, row := range live {
				trial[i] = row
				if row.Get("schedule_uuid").MustString() == id {
					trial[i] = candidate
				}
			}
		} else {
			trial = append(append([]jsvalue.Value(nil), live...), candidate)
		}
		if plan := compileValvePlan(trial); len(plan.errors) > 0 {
			return refuse("plan_conflict")
		}
	}
	fireAt := v.Get("fire_at")
	switch {
	case tombstone:
		patch := editCopy(v)
		var historical jsvalue.Value
		if newKind == "ONCE" {
			if historical, err = historicalOnceDispatch(ctx, tx, id, fireAt.MustString()); err != nil {
				return nil, false, err
			}
		}
		state := ""
		if intent.Kind == jsvalue.Object {
			state = dispatchText(intent.Get("state"))
		}
		terminal := intent.Kind == jsvalue.Object && (state == "ATTEMPTED" || state == "SENT" || state == "UNKNOWN" || state == "SKIPPED")
		deleteIntent := false
		switch {
		case historical.Kind == jsvalue.Object:
			deleteIntent = intent.Kind == jsvalue.Object && state == "PENDING"
			patch.Set(p("once_state", jsvalue.Str("FIRED")))
			patch.Set(p("once_fired_at", jsOr(existing.Get("once_fired_at"), historical.Get("created_at"))))
		case newKind != "ONCE":
			deleteIntent = true
			patch.Set(p("once_state", jsvalue.Nil()))
			patch.Set(p("once_fired_at", jsvalue.Nil()))
		case dispatchText(existing.Get("kind")) == "ONCE" && jsStrictEqualNull(existing.Get("fire_at"), fireAt) && terminal:
			fired := "FIRED"
			if state == "SKIPPED" {
				fired = "SKIPPED"
			}
			patch.Set(p("once_state", jsvalue.Str(fired)))
			patch.Set(p("once_fired_at", existing.Get("once_fired_at")))
		case intent.Kind == jsvalue.Object && state == "PENDING":
			patch.Set(p("once_state", jsvalue.Str("PENDING")))
			patch.Set(p("once_fired_at", jsvalue.Nil()))
		default:
			deleteIntent = intent.Kind == jsvalue.Object && terminal
			patch.Set(p("once_state", jsvalue.Str("PENDING")))
			patch.Set(p("once_fired_at", jsvalue.Nil()))
		}
		if deleteIntent {
			if _, err := tx.ExecContext(ctx, "DELETE FROM valve_once_dispatch_intents WHERE schedule_uuid=?", id); err != nil {
				return nil, false, err
			}
		}
		revived, err := reviveValveSchedule(ctx, tx, id, patch, eui)
		if err != nil {
			return nil, false, err
		}
		if !revived {
			return refuse("not_found")
		}
		if _, err := tx.ExecContext(ctx, "UPDATE valve_schedules SET condition_policy_uuid=NULL,effective_from=NULL WHERE schedule_uuid=? AND UPPER(device_eui)=?", id, eui); err != nil {
			return nil, false, err
		}
		if err := invalidatePlanFor(ctx, tx, eui, now, "schedule_revived"); err != nil {
			return nil, false, err
		}
	case existing.Kind == jsvalue.Object:
		if dispatchText(existing.Get("kind")) == "ONCE" && newKind == "ONCE" && !jsStrictEqualNull(existing.Get("fire_at"), fireAt) {
			historical, err := historicalOnceDispatch(ctx, tx, id, fireAt.MustString())
			if err != nil {
				return nil, false, err
			}
			if historical.Kind == jsvalue.Object {
				return nil, false, nil
			}
		}
		if err := updateValveSchedule(ctx, tx, id, v, eui); err != nil {
			var refusal *scheduleError
			if errors.As(err, &refusal) && refusal.code == "once_fire_at_immutable" {
				return nil, false, &bridgeThrown{refusal.code}
			}
			return nil, false, err
		}
		if scheduleBindingChanged(existing, v) {
			if err := invalidatePlanFor(ctx, tx, eui, now, "schedule_changed"); err != nil {
				return nil, false, err
			}
		}
	default:
		state := jsvalue.Nil()
		if newKind == "ONCE" {
			state = jsvalue.Str("PENDING")
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO valve_schedules(schedule_uuid,device_eui,kind,label,weekdays_mask,
		start_time,fire_at,duration_minutes,timezone,enabled,once_state) VALUES (?,?,?,?,?,?,?,?,?,?,?)`,
			id, eui, newKind, scheduleSQLValue(v.Get("label")), scheduleSQLValue(v.Get("weekdays_mask")),
			scheduleSQLValue(v.Get("start_time")), scheduleSQLValue(fireAt), v.Get("duration_minutes").Num,
			timezoneChain(zoneTZ, fallback).bindJS(), v.Get("enabled").Num, scheduleSQLValue(state))
		if err != nil {
			return nil, false, err
		}
		if err := invalidatePlanFor(ctx, tx, eui, now, "schedule_created"); err != nil {
			return nil, false, err
		}
	}
	// The local route's mode check (assertScheduleModeTx): a refusal rolls
	// the command back.
	live, err := queryZones(ctx, tx, planRowsSQL, eui)
	if err != nil {
		return nil, false, err
	}
	if _, err := planScheduleMode(ctx, tx, live); err != nil {
		var refusal *scheduleError
		if errors.As(err, &refusal) {
			return nil, false, &bridgeThrown{cmp.Or(refusal.code, "mixed_schedule_mode")}
		}
		return nil, false, err
	}
	return nil, newKind == "WEEKLY", nil
}

// updateValveSchedule is store.js updateSchedule: the SCHEDULE_COLUMNS the
// patch carries, fenced so a terminal ONCE keeps its fire_at.
func updateValveSchedule(ctx context.Context, tx *farmTx, id string, patch jsvalue.Value, eui string) error {
	var sets []string
	var args []any
	for _, col := range scheduleColumns {
		if v := patch.Get(col); v.Kind != jsvalue.Undefined {
			sets = append(sets, col+"=?")
			args = append(args, scheduleSQLValue(v))
		}
	}
	if len(sets) == 0 {
		return nil
	}
	fireAt := patch.Get("fire_at")
	hasFireAt := fireAt.Kind != jsvalue.Undefined
	query := "UPDATE valve_schedules SET " + strings.Join(sets, ", ") + ", sync_version = COALESCE(sync_version,0)+1, updated_at=datetime('now') WHERE schedule_uuid=? AND UPPER(device_eui)=? AND deleted_at IS NULL"
	args = append(args, id, eui)
	if hasFireAt {
		query += " AND (kind <> 'ONCE' OR once_state IS NULL OR once_state NOT IN ('FIRED','SKIPPED') OR fire_at=?)"
		args = append(args, scheduleSQLValue(fireAt))
	}
	if _, err := tx.ExecContext(ctx, query, args...); err != nil {
		return err
	}
	if !hasFireAt {
		return nil
	}
	after, err := queryZones(ctx, tx, "SELECT kind,fire_at,once_state FROM valve_schedules WHERE schedule_uuid=? AND UPPER(device_eui)=? AND deleted_at IS NULL", id, eui)
	if err != nil || len(after) == 0 {
		return err
	}
	state := dispatchText(after[0].Get("once_state"))
	if dispatchText(after[0].Get("kind")) == "ONCE" && (state == "FIRED" || state == "SKIPPED") && !jsStrictEqualNull(after[0].Get("fire_at"), fireAt) {
		return scheduleRefusal(409, "once_fire_at_immutable", "A live terminal ONCE schedule cannot change fire_at; delete and revive it with the new time.")
	}
	return nil
}

// reviveValveSchedule is store.js reviveSchedule: true only when the row
// became live with every patched column as written.
func reviveValveSchedule(ctx context.Context, tx *farmTx, id string, patch jsvalue.Value, eui string) (bool, error) {
	cols := []string{}
	var sets []string
	var args []any
	for _, col := range append([]string{"kind"}, scheduleColumns...) {
		if v := patch.Get(col); v.Kind != jsvalue.Undefined {
			cols = append(cols, col)
			sets = append(sets, col+"=?")
			args = append(args, scheduleSQLValue(v))
		}
	}
	sets = append(sets, "deleted_at=NULL", "sync_version=COALESCE(sync_version,0)+1", "updated_at=datetime('now')")
	result, err := tx.ExecContext(ctx, "UPDATE valve_schedules SET "+strings.Join(sets, ", ")+" WHERE schedule_uuid=? AND UPPER(device_eui)=? AND deleted_at IS NOT NULL", append(args, id, eui)...)
	if err != nil {
		return false, err
	}
	if n, err := result.RowsAffected(); err != nil || n != 1 {
		return false, err
	}
	rows, err := queryZones(ctx, tx, "SELECT kind,label,weekdays_mask,start_time,fire_at,duration_minutes,timezone,enabled,once_state,once_fired_at,deleted_at FROM valve_schedules WHERE schedule_uuid=? AND UPPER(device_eui)=?", id, eui)
	if err != nil || len(rows) == 0 {
		return false, err
	}
	row := rows[0]
	if row.Get("deleted_at").Kind != jsvalue.Null {
		return false, nil
	}
	for _, col := range cols {
		if !jsStrictEqualNull(row.Get(col), patch.Get(col)) {
			return false, nil
		}
	}
	return true, nil
}
