package main

import (
	"context"
	"database/sql"
	"errors"
	"log"
	"math"
	"os"
	"time"

	"osi-edge/internal/jsvalue"
)

// The STREGA branch of Route Command for a verified cloud delivery, at
// de8abaa0: osi-command-ingress command-ingress.js routeCommand (VALVE_COMMAND,
// OPEN_FOR_DURATION, CLOSE, SET_STREGA_TIMED_ACTION and the UC512 refusal),
// osi-valve-control live-authorize.js liveWriteExpectation, the
// live-transport.js encoder and "Build Status + ACK".
//
// Authority to send comes only from this order:
//  1. answerBoundDelivery admits the original cloud envelope on its own and
//     answers every delivery that already has an owner, an effect or a
//     terminal expiry. Only its fresh miss continues, and the miss alone
//     sends nothing.
//  2. For a timed open on an imported card the age rule
//     (import_age_guard.go), then Route Command's refusals, for a timed open
//     the device lookup (sync_command_device.go), then
//     write-strega-expectation's actor, scope and duration gates and the
//     encoder's actuators check.
//  3. Under the write gate and the valve writer, dispatchValve's reservation
//     transaction runs the claim: the poll peer is still current, the
//     delivery has not expired, no ledger owner, effect owner or
//     reservation exists, and an open's valve is still on the gateway. The
//     reservation (and for a command with an actor, the IN_PROGRESS ledger
//     owner) commits before the radio call.
//  4. The encoder ACK goes through Queue REST Command ACK and the cloud
//     guard. An accepted, audited command then publishes the status and the
//     second ACK.
//
// A later delivery of the same command is answered by answerBoundDelivery
// from what this left: a settled owner replays, an unresolved owner answers
// FAILED_RETRYABLE transport_pending, and a reservation without an owner
// stops. None of them sends again.

var errCloudValveRaced = errors.New("cloud valve delivery gained an owner before its claim")

// jsOr is JavaScript a || b || c.
func jsOr(values ...jsvalue.Value) jsvalue.Value {
	for _, v := range values[:len(values)-1] {
		if v.Truthy() {
			return v
		}
	}
	return values[len(values)-1]
}

// jsOrNull is a || b || null.
func jsOrNull(values ...jsvalue.Value) jsvalue.Value {
	return jsOr(append(values, jsvalue.Nil())...)
}

// jsDurationSeconds is Number(cmd.duration_seconds || (cmd.durationMinutes ?
// cmd.durationMinutes * 60 : 0) || (cmd.duration_minutes ? cmd.duration_minutes
// * 60 : 0)).
func jsDurationSeconds(cmd jsvalue.Value) float64 {
	if v := cmd.Get("duration_seconds"); v.Truthy() {
		return v.MustNumber()
	}
	if v := cmd.Get("durationMinutes"); v.Truthy() {
		if n := v.MustNumber() * 60; n != 0 && !math.IsNaN(n) {
			return n
		}
	}
	if v := cmd.Get("duration_minutes"); v.Truthy() {
		return v.MustNumber() * 60
	}
	return 0
}

type cloudValveRequest struct {
	kind, device, actor, effect string
	id                          jsvalue.Value
	seconds                     float64
	minutes                     int
	zone                        sql.NullInt64
	expires                     jsvalue.Value // the sender's expiry of a timed open
	refusal                     jsvalue.Value // Route Command's REJECTED_PERMANENT ACK
	data                        jsvalue.Value // the actuator_command data the encoder reads
}

// cloudTimedOpen reports the kinds dispatchCloudValve sends as a timed open.
func cloudTimedOpen(kind string) bool {
	switch kind {
	case valveOpen, "VALVE_COMMAND", "SET_STREGA_TIMED_ACTION":
		return true
	}
	return false
}

// cloudValveExpiry is the expiry executeValveAttempt reads from the command,
// expires_at || expiresAt (dispatch.js:583), chosen as the ledger fence chooses
// it. 0.9 loses it for a VALVE_COMMAND (command-ingress.js:24-27) and never
// sees one that stands only on the delivery; Go uses both (edge/DELTAS.md). A
// blank payload field, no expiry to the fence, is returned as it stands: the
// reservation refuses it, as in 0.9.
func cloudValveExpiry(source jsvalue.Value) jsvalue.Value {
	if supplied := commandExpiries(source); len(supplied) > 0 {
		return supplied[0]
	}
	payload := source.Get("payload")
	return jsOr(payload.Get("expires_at"), payload.Get("expiresAt"))
}

// parseCloudValve is routeCommand's branch for kind, on the merged command
// and its protected envelope.
func parseCloudValve(kind string, cmd, env jsvalue.Value) cloudValveRequest {
	p, str := jsvalue.Property, jsvalue.Str
	r := cloudValveRequest{kind: kind, id: env.Get("commandId"), effect: dispatchText(env.Get("effectKey"))}
	r.device = jsvalue.Upper(jsvalue.Trim(jsOr(cmd.Get("deviceEui"), cmd.Get("device_eui"), cmd.Get("devEui"), str("")).MustString()))
	r.actor = jsvalue.Trim(jsOr(cmd.Get("actor_user_uuid"), cmd.Get("actorUserUuid"), str("")).MustString())
	reject := func(device bool) {
		fields := []jsvalue.Field{p("commandId", jsOrNull(cmd.Get("commandId"), cmd.Get("command_id"))),
			p("eventUuid", jsOrNull(cmd.Get("eventUuid"))), p("aggregateType", jsOrNull(cmd.Get("aggregateType"))),
			p("aggregateKey", jsOrNull(cmd.Get("aggregateKey"))), p("commandType", str(kind))}
		reason := "no_dispatcher_on_gateway"
		if device {
			reason = "valve_action_not_allowed"
			fields = append(fields, p("deviceEui", jsOrNull(str(r.device))))
		}
		fields = append(fields, p("result", str("REJECTED_PERMANENT")), p("reason", str(reason)), p("appliedSyncVersion", nullish(cmd.Get("appliedSyncVersion"))))
		r.refusal = jsvalue.Obj(fields...)
	}
	applied := func(names ...string) jsvalue.Value {
		for _, name := range names {
			if v := nullish(cmd.Get(name)); v.Kind != jsvalue.Null {
				return v
			}
		}
		return jsvalue.Nil()
	}
	data := []jsvalue.Field{p("reason", str("osi_server_command")), p("commandId", jsOrNull(cmd.Get("commandId")))}
	switch kind {
	case "UC512_OPEN_FOR_DURATION":
		reject(false)
		return r
	case valveOpen, valveClose:
		r.seconds = jsDurationSeconds(cmd)
		var minutes jsvalue.Value = jsvalue.Nil()
		if kind == valveOpen {
			minutes = jsvalue.Num(math.Ceil(r.seconds / 60))
		}
		data = []jsvalue.Field{p("action", str(kind)), p("duration_minutes", minutes), p("reason", str("osi_server_command")),
			p("commandId", jsOrNull(cmd.Get("commandId"), cmd.Get("command_id"))),
			p("eventUuid", jsOrNull(cmd.Get("eventUuid"), cmd.Get("event_uuid"))),
			p("aggregateType", jsOrNull(cmd.Get("aggregateType"), cmd.Get("aggregate_type"))),
			p("aggregateKey", jsOrNull(cmd.Get("aggregateKey"), cmd.Get("aggregate_key"))),
			p("appliedSyncVersion", applied("appliedSyncVersion", "applied_sync_version")), p("commandType", str(kind))}
	case "VALVE_COMMAND":
		r.seconds = jsDurationSeconds(cmd)
		minutes := math.Ceil(r.seconds / 60)
		if upperTrim(jsOr(cmd.Get("action"), str("")).MustString()) != valveOpen || !(minutes >= 1 && minutes <= 255) {
			reject(true)
			return r
		}
		// write-strega-expectation rebuilds the duration from the minutes.
		r.seconds = minutes * 60
		data = append(data, p("action", str(valveOpen)), p("duration_minutes", jsvalue.Num(minutes)),
			p("eventUuid", jsOrNull(cmd.Get("eventUuid"))), p("aggregateType", jsOrNull(cmd.Get("aggregateType"))),
			p("aggregateKey", jsOrNull(cmd.Get("aggregateKey"))), p("appliedSyncVersion", applied("appliedSyncVersion")),
			p("commandType", str(kind)))
	case "SET_STREGA_TIMED_ACTION":
		r.seconds = cmd.Get("duration_seconds").MustNumber()
		minutes := math.Ceil(r.seconds / 60)
		if upperTrim(jsOr(cmd.Get("action"), cmd.Get("valveAction"), str("")).MustString()) != "OPEN" || !(minutes >= 1 && minutes <= 255) {
			reject(true)
			return r
		}
		data = append(data, p("action", str(valveOpen)), p("duration_minutes", jsvalue.Num(minutes)),
			p("eventUuid", jsOrNull(cmd.Get("eventUuid"))), p("aggregateType", jsOrNull(cmd.Get("aggregateType"))),
			p("aggregateKey", jsOrNull(cmd.Get("aggregateKey"))), p("appliedSyncVersion", jsOrNull(cmd.Get("appliedSyncVersion"))),
			p("commandType", str(kind)), p("effectKey", jsOrNull(cmd.Get("effectKey"), cmd.Get("effect_key"))))
	}
	r.data = jsvalue.Obj(data...)
	if math.IsNaN(r.seconds) || r.seconds < 0 {
		r.seconds = 0
	}
	r.minutes = int(math.Ceil(r.seconds / 60))
	if kind != "VALVE_COMMAND" {
		// The calibration zone is the command's own (raw.zone_id || raw.zoneId).
		if z := jsOr(cmd.Get("zone_id"), cmd.Get("zoneId"), jsvalue.Nil()); z.Kind == jsvalue.Number && z.Num == math.Trunc(z.Num) {
			r.zone = sql.NullInt64{Int64: int64(z.Num), Valid: true}
		}
	}
	return r
}

// encoderAck is the encoder's ack(result, error, extra).
func (r cloudValveRequest) encoderAck(result string, problem jsvalue.Value, at time.Time, extra ...jsvalue.Field) jsvalue.Value {
	p, d := jsvalue.Property, r.data.Get
	device := jsvalue.Nil()
	if r.device != "" {
		device = jsvalue.Str(r.device)
	}
	fields := []jsvalue.Field{p("commandId", jsOrNull(d("commandId"))), p("eventUuid", jsOrNull(d("eventUuid"))),
		p("aggregateType", jsOrNull(d("aggregateType"))), p("aggregateKey", jsOrNull(d("aggregateKey"))),
		p("effectKey", jsOrNull(d("effectKey"))), p("deviceEui", device), p("gatewayDeviceEui", jsvalue.Str(valveGatewayTopicEUI())),
		p("result", jsvalue.Str(result)), p("state", jsvalue.Nil()), p("status", jsvalue.Str("APPLIED")),
		p("commandType", jsvalue.Str(upperTrim(jsOr(d("commandType"), jsvalue.Str("SET_STREGA_INTERVAL")).MustString()))),
		p("appliedSyncVersion", nullish(d("appliedSyncVersion"))), p("error", jsOrNull(problem)),
		p("timestamp", jsvalue.Str(valveISO(at)))}
	return jsvalue.Obj(append(fields, extra...)...)
}

// gateAck is the REJECTED_PERMANENT ACK write-strega-expectation queues
// itself, before the encoder answers again.
func (r cloudValveRequest) gateAck(code string, at time.Time) jsvalue.Value {
	p := jsvalue.Property
	return jsvalue.Obj(p("commandId", r.id), p("commandType", jsvalue.Str(r.kind)), p("effectKey", jsOrNull(jsvalue.Str(r.effect))),
		p("deviceEui", jsvalue.Str(r.device)), p("result", jsvalue.Str("REJECTED_PERMANENT")), p("reason", jsvalue.Str(code)),
		p("timestamp", jsvalue.Str(valveISO(at))))
}

// claim is the fresh-miss check again, inside the reservation transaction.
func (r cloudValveRequest) claim(source jsvalue.Value, clock func() time.Time) func(context.Context, *farmTx) error {
	return func(ctx context.Context, tx *farmTx) error {
		if err := checkCommandPeer(ctx, tx); err != nil {
			return err
		}
		// The reservation answers an elapsed expiry of a timed open itself. A
		// partial opening and a flushing (sendCloudStregaSetting) have only this.
		if r.kind != valveClose && !cloudTimedOpen(r.kind) {
			expiry, err := valveCommandExpiry(source, r.kind, valveISO(clock()))
			if err != nil {
				return err
			}
			if expiry.Get("terminal").Bool {
				return errCloudValveRaced
			}
		}
		var owned bool
		err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM applied_commands WHERE command_id=? OR (?<>'' AND effect_key=?))
 OR EXISTS(SELECT 1 FROM valve_actuation_expectations WHERE command_id=? AND device_eui=? COLLATE NOCASE)`,
			r.id.MustString(), r.effect, r.effect, r.id.MustString(), r.device).Scan(&owned)
		if err != nil {
			return err
		}
		if owned {
			return errCloudValveRaced
		}
		if r.kind == valveClose {
			return nil
		}
		return requireCommandDevice(ctx, tx, r.kind, r.device)
	}
}

func (b *backend) dispatchCloudValve(ctx context.Context, peer dispatchPeer, cmd, env, source jsvalue.Value, kind string, clock func() time.Time) error {
	notify := func(m jsvalue.Value) {
		b.answeredFor(peer)
		b.notifyCommandAck(ctx, peer, m)
	}
	queue := func(ack jsvalue.Value) error {
		return b.queueAndNotify(ctx, peer, commandAckMessage(peer.gateway, ack), clock)
	}
	// Route Command's refusals leave on output 3 (command-ingress.js:75,157,
	// 264), which feeds the cloud guard and Queue REST Command ACK: the raw
	// refusal is published first, then the durable answer.
	refuse := func(refusal jsvalue.Value) error {
		b.notifyRaw(ctx, peer, refusal)
		return queue(refusal)
	}
	r := parseCloudValve(kind, cmd, env)
	if r.refusal.Kind == jsvalue.Object && kind == "UC512_OPEN_FOR_DURATION" {
		// Route Command answers UC512 before any owner lookup in 0.9 as well;
		// a repeat is answered from the ledger by replayStored first.
		return refuse(r.refusal)
	}
	ack, err := b.answerBoundDelivery(ctx, boundPoll{peer: peer, trusted: true, raw: source}, clock())
	if err == nil {
		notify(commandAckMessage(peer.gateway, ack))
		return nil
	}
	if errors.Is(err, errCommandPeerChanged) {
		return err
	}
	if !errors.Is(err, errBoundMiss) {
		// A stop already logged why. It may not send or answer.
		return nil
	}
	if refused, err := b.refuseBeforeImport(ctx, peer, cmd, source, kind, clock); refused || err != nil {
		return err
	}
	if r.refusal.Kind == jsvalue.Object {
		return refuse(r.refusal)
	}
	// write-strega-expectation gates only timed opens: actor and scope (in
	// scoped mode), then the duration. A deliberate refusal queues its own
	// REJECTED_PERMANENT ACK; a transient scope fault (no statusCode) is
	// the outer catch's write_failed. The encoder answers either again.
	open := kind != valveClose
	if cloudTimedOpen(kind) {
		// The fence behind errBoundMiss has read these fields.
		r.expires = cloudValveExpiry(source)
	}
	if open {
		if err := requireCommandDevice(ctx, b.db, kind, r.device); err != nil {
			return err
		}
	}
	code, terminal := "", false
	if open {
		scoped := scopedAccess()
		gated := false
		if scoped {
			if gate := b.valveDispatchScopeProblem(ctx, r.device, r.actor); gate != nil {
				code, terminal, gated = gate.code, gate.status != 503, gate.status != 503
			}
		}
		if code == "" && !(r.seconds > 0) {
			code, terminal, gated = "missing_or_invalid_expectation_duration", true, scoped
		}
		if gated {
			if err := b.queueRecordedAck(ctx, r.gateAck(code, clock()), ackQueueAdapter{now: clock, record: func(string) {}}); err != nil {
				return err
			}
		}
	}
	if jsvalue.Trim(os.Getenv("CHIRPSTACK_APP_ACTUATORS")) == "" {
		return queue(r.encoderAck("FAILED", jsvalue.Str("Missing CHIRPSTACK_APP_ACTUATORS; refusing STREGA downlink"), clock()))
	}
	if code != "" {
		result := "FAILED"
		if terminal {
			result = "REJECTED_PERMANENT"
		}
		return queue(r.encoderAck(result, jsvalue.Str(code), clock(), jsvalue.Property("transportPhase", jsvalue.Str("REJECTED"))))
	}
	if open && r.minutes > 255 {
		// The frame carries one duration byte; never send a different one.
		return queue(r.encoderAck("FAILED", jsvalue.Str("authorized STREGA command no longer matches the encoded frame"), clock(),
			jsvalue.Property("transportPhase", jsvalue.Str("command_mutated"))))
	}
	phase, queueID, audited, err := b.sendCloudValve(ctx, r, source, clock)
	if errors.Is(err, errCommandPeerChanged) || errors.Is(err, errCloudValveRaced) || ctx.Err() != nil {
		log.Printf("cloud valve command=%s not sent: %v", r.id.MustString(), err)
		if errors.Is(err, errCommandPeerChanged) {
			return err
		}
		return nil
	}
	if errors.Is(err, errCommandDeviceUnknown) {
		return err
	}
	if err != nil {
		log.Printf("cloud valve command=%s: %v", r.id.MustString(), err)
	}
	if phase != "ACCEPTED" {
		detail := manualValveFailureDetail(phase, err)
		if phase == "write_failed" {
			phase, detail = valveEncoderFault(err)
			if r.actor != "" && open {
				b.settleScopedValveFault(ctx, r.id.MustString(), phase, detail)
			}
		}
		return queue(r.encoderAck("FAILED", jsvalue.Str(detail), clock(), jsvalue.Property("transportPhase", jsvalue.Str(phase))))
	}
	queued := jsvalue.Nil()
	if queueID != "" {
		queued = jsvalue.Str(queueID)
	}
	if err := queue(r.encoderAck("SUCCESS", jsvalue.Nil(), clock(), jsvalue.Property("transportPhase", jsvalue.Str(phase)), jsvalue.Property("queueId", queued))); err != nil || !audited {
		return err
	}
	// Build Status + ACK, after the actuator_log insert.
	p, str := jsvalue.Property, jsvalue.Str
	state := "CLOSED"
	if open {
		state = "OPEN"
	}
	at := str(valveISO(clock()))
	gateway := str(valveGatewayTopicEUI())
	notify(jsvalue.Obj(p("topic", str("devices/"+peer.gateway+"/status")), p("payload", jsvalue.Obj(p("deviceEui", str(r.device)),
		p("gatewayDeviceEui", gateway), p("state", str(state)), p("timestamp", at))), p("qos", jsvalue.Num(1))))
	d := r.data.Get
	commandType := upperTrim(jsOr(d("commandType"), str("")).MustString())
	if commandType == "" {
		commandType = "VALVE_COMMAND"
	}
	return queue(jsvalue.Obj(p("deviceEui", str(r.device)), p("gatewayDeviceEui", gateway), p("commandId", jsOrNull(d("commandId"))),
		p("eventUuid", jsOrNull(d("eventUuid"))), p("aggregateType", jsOrNull(d("aggregateType"))), p("aggregateKey", jsOrNull(d("aggregateKey"))),
		p("effectKey", d("effectKey")), p("result", str("SUCCESS")), p("state", str(state)), p("commandType", str(commandType)),
		p("appliedSyncVersion", nullish(d("appliedSyncVersion"))), p("timestamp", at)))
}

// sendCloudValve runs the stock writer under the write gate and the valve
// writer, as the manual route does. audited reports the actuator_log insert.
func (b *backend) sendCloudValve(ctx context.Context, r cloudValveRequest, source jsvalue.Value, clock func() time.Time) (phase, queueID string, audited bool, err error) {
	b.writes.RLock()
	defer b.writes.RUnlock()
	unlock, err := b.valves.lock(ctx, r.device, "")
	if err != nil {
		return "write_failed", "", false, err
	}
	defer unlock()
	valve := valveDevice{eui: r.device, zone: r.zone}
	logZone := sql.NullInt64{}
	if stored, e := b.findValve(ctx, r.device, false); e == nil {
		logZone = stored.zone
	} else if !errors.Is(e, sql.ErrNoRows) {
		return "write_failed", "", false, e
	}
	action := valveOpen
	if r.kind == valveClose {
		action = valveClose
	}
	options := valveDispatchOptions{cloud: &cloudValveClaim{kind: r.kind, effect: r.effect, logZone: logZone, claim: r.claim(source, clock),
		expires: r.expires, clock: clock,
		seconds: int(math.Ceil(r.seconds/60)) * 60}}
	if action == valveOpen {
		options.actor = r.actor
	}
	phase, queueID, err = b.dispatchValve(ctx, valve, r.id.MustString(), action, r.minutes, options)
	var audit valveAuditError
	return phase, queueID, !errors.As(err, &audit), err
}
