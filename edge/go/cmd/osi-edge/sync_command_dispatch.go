package main

import (
	"context"
	"database/sql"
	"errors"
	"log"
	"math"
	"regexp"
	"time"

	"osi-edge/internal/jsdate"
	"osi-edge/internal/jsvalue"
)

// The one production caller of the command writers: syncPendingTick, after
// a verified REST poll (2xx, an array, the same account before and after the
// request, and no account change since the tick began). The order follows
// the 0.9 path: Replay Pending Commands, Reject Indefinite Open, S2120
// Unclaim Owner Gate, Deduplicate Pending Command, the family appliers,
// Route Command, Queue REST Command ACK and the cloud MQTT guard.
//
// The poll recipient alone supplies the trusted peer. Every writer checks it
// again inside its own transaction, including the transaction that records a
// failure, and a changed peer stops the rest of the poll. The MQTT notice is
// sent only after a further peer check, through the client's own gate.
//
// Timed opens and closes take the stock valve writer (sync_cloud_valve.go);
// UC512 and a VALVE_COMMAND that is not a timed open are refused as Route
// Command refuses them. SET_FAN uses the fan control of the local route.
// Policy and unclaim commands commit and answer, then run the transport of
// the local policy routes (sync_command_transport.go). The valve schedule,
// settings, resend, scheduler status and cancel commands go through the
// Valve Cloud Command Bridge (sync_cloud_valve_bridge.go); a cancel first
// takes the bound terminal, as the timed opens do. SET_SDI12_IDENTIFY
// answers on the legacy SELECT 1 path and starts the Identify trigger
// independently (sync_sdi12_identify.go).
//
// REGISTER_DEVICE, SYNC_LINKED_AUTH and FORCE_EDGE_SYNC take
// cs-reg-cloud-fn's writers (sync_cloud_special.go). Commands whose writer keeps no ledger of its own
// first take the exact command-ID replay of Deduplicate Pending Command
// (replayStored), so a redelivery never repeats their effect.
//
// In front of every writer stand the checks of import_age_guard.go: the known
// command ID, then on an imported card the age rule and the force-sync guard.
//
// The LSN50, Kiwi and STREGA settings commands take their writers only on a
// fresh miss of the bound answer (sync_settings_dispatch.go). A REBOOT gets
// no effect and no answer while no reboot executor is wired. Field Journal
// commands stay held with the journal.

var errCommandPeerChanged = errors.New("command peer changed")

var journalCommand = regexp.MustCompile(`(?:^|_)JOURNAL(?:_|$)`)

type commandFenceKey struct{}

// withCommandPeer marks ctx so that each late writer checks the poll peer
// inside its transaction.
func withCommandPeer(ctx context.Context, peer dispatchPeer) context.Context {
	return withCommandFence(ctx, peer, jobFence{})
}

type commandFence struct {
	peer  dispatchPeer
	fence jobFence
}

// withCommandFence adds the poll's account generation: a relink that
// leaves the peer reading the same still stops every late writer.
func withCommandFence(ctx context.Context, peer dispatchPeer, fence jobFence) context.Context {
	return context.WithValue(ctx, commandFenceKey{}, commandFence{peer, fence})
}

// checkCommandPeer is a no-op outside a dispatched command. Inside one, the
// account that polled must still be the current peer. A token rotation
// alone keeps it.
func checkCommandPeer(ctx context.Context, q farmReadQueries) error {
	fenced, ok := ctx.Value(commandFenceKey{}).(commandFence)
	if !ok {
		return nil
	}
	peer := fenced.peer
	if !fenced.fence.accountCurrent() {
		return errCommandPeerChanged
	}
	current, err := readRefreshTarget(ctx, q)
	if err != nil {
		return err
	}
	if current.peer.token == "" || dispatchPeerOf(current) != peer {
		return errCommandPeerChanged
	}
	return nil
}

// commandEffectAllowed is the check in front of an effect outside the
// database (fan, reboot): the poll peer, and no account change in progress.
// Call it inside the immediate transaction that spans the effect.
func (b *backend) commandEffectAllowed(ctx context.Context, tx farmReadQueries) error {
	if a := b.accountChanges; a != nil && a.active.Load() {
		return errCommandPeerChanged
	}
	return checkCommandPeer(ctx, tx)
}

// commandPeerOpen reports whether no other account answered commands in
// this process. Account changes retire every queued answer and restart.
func (b *backend) commandPeerOpen(peer dispatchPeer) bool {
	d := &b.outboxDelivery
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.commandPeer == (dispatchPeer{}) || d.commandPeer == peer
}

func (b *backend) answeredFor(peer dispatchPeer) {
	d := &b.outboxDelivery
	d.mu.Lock()
	if d.commandPeer == (dispatchPeer{}) {
		d.commandPeer = peer
	}
	d.mu.Unlock()
}

// notifyCommandAck is the cloud guard in front of the MQTT out node. The
// REST ACK queue stays the durable path; this notice is best effort.
func (b *backend) notifyCommandAck(ctx context.Context, peer dispatchPeer, message jsvalue.Value) {
	b.publishCommandAck(ctx, peer, message, false)
}

// publishCommandAck is notifyCommandAck; held reports that the caller
// already holds b.writes for reading.
func (b *backend) publishCommandAck(ctx context.Context, peer dispatchPeer, message jsvalue.Value, held bool) {
	if message.Kind != jsvalue.Object || !b.cloudLinked() || !b.commandPeerOpen(peer) {
		return
	}
	if _, ok := ctx.Value(commandFenceKey{}).(commandFence); !ok {
		ctx = withCommandPeer(ctx, peer)
	}
	if !held {
		b.writes.RLock()
	}
	err := checkCommandPeer(ctx, b.db)
	if !held {
		b.writes.RUnlock()
	}
	if err != nil {
		return
	}
	topic, payload := message.Get("topic"), message.Get("payload")
	if topic.Kind != jsvalue.String {
		return
	}
	body := ""
	if payload.Kind == jsvalue.String {
		body = payload.MustString()
	} else {
		body = rainJSON(payload)
	}
	publish := func(topic string, payload []byte) error { return b.cloud.Publish(topic, payload) }
	if j := b.cloudJobs; j != nil && j.publish != nil {
		publish = j.publish
	}
	if err := publish(topic.MustString(), []byte(body)); err != nil {
		log.Printf("command ACK publish: %v", err)
	}
}

func commandAckMessage(gateway string, payload jsvalue.Value) jsvalue.Value {
	p := jsvalue.Property
	return jsvalue.Obj(p("topic", jsvalue.Str("devices/"+gateway+"/command_ack")), p("payload", payload), p("qos", jsvalue.Num(1)))
}

// queueAndNotify is Queue REST Command ACK followed by the cloud guard.
func (b *backend) queueAndNotify(ctx context.Context, peer dispatchPeer, message jsvalue.Value, clock func() time.Time) error {
	return b.queueOwnedAndNotify(ctx, peer, message, clock, nil, false)
}

// queueOwnedAndNotify is queueAndNotify with the adapter's owner and held
// settings (ackQueueAdapter).
func (b *backend) queueOwnedAndNotify(ctx context.Context, peer dispatchPeer, message jsvalue.Value, clock func() time.Time, owner *queueOwner, held bool) error {
	topic := message.Get("topic")
	return b.queueRecordedAck(ctx, message.Get("payload"), ackQueueAdapter{now: clock, owner: owner, held: held, record: func(serialized string) {
		b.answeredFor(peer)
		b.publishCommandAck(ctx, peer, jsvalue.Obj(jsvalue.Property("topic", topic), jsvalue.Property("payload", jsvalue.Str(serialized))), held)
	}})
}

// pendingAnswer reads the answer a local writer queued for this delivery.
func (b *backend) pendingAnswer(ctx context.Context, id string) (jsvalue.Value, bool) {
	var body string
	b.writes.RLock()
	err := b.db.QueryRowContext(ctx, "SELECT payload_json FROM command_ack_outbox WHERE command_id=? AND delivered_at IS NULL ORDER BY rowid DESC LIMIT 1", id).Scan(&body)
	b.writes.RUnlock()
	if err != nil {
		if !errors.Is(err, sql.ErrNoRows) {
			log.Printf("command=%s queued answer unreadable", id)
		}
		return jsvalue.Value{}, false
	}
	return jsvalue.Str(body), true
}

func boundFamily(kind string) bool {
	switch kind {
	case "VALVE_COMMAND", "OPEN_FOR_DURATION", "CLOSE", "CANCEL_VALVE_ACTUATION",
		"SET_STREGA_TIMED_ACTION", "SET_STREGA_PARTIAL_OPENING", "SET_STREGA_FLUSHING", "UC512_OPEN_FOR_DURATION":
		return true
	}
	return boundSetting(kind) != ""
}

// dispatchPolled hands each command of one verified poll to its writer, in
// cloud order. It returns the first fault that stops the poll.
//
// One dispatch runs at a time (commandDispatch). The lock covers only this
// loop: an internal manual sync runs in its own goroutine and dispatches
// through here after the loop that started it has returned.
func (b *backend) dispatchPolled(ctx context.Context, poll commandPollResult, clock func() time.Time) error {
	b.commandDispatch.Lock()
	defer b.commandDispatch.Unlock()
	peer := poll.peer
	if peer.gateway == "" || len(poll.sources) != len(poll.normal) {
		return nil
	}
	fenced := withCommandFence(ctx, peer, poll.fence)
	for i, item := range poll.normal {
		if !b.commandPeerOpen(peer) {
			return nil
		}
		err := b.dispatchPolledItem(fenced, peer, item, poll.sources[i], clock)
		if errors.Is(err, errCommandPeerChanged) || ctx.Err() != nil {
			log.Print("pending commands: account changed, remaining commands not dispatched")
			return nil
		}
		if err != nil {
			log.Printf("pending command=%s: %v", item.Get("commandId").OrEmpty().MustString(), err)
		}
	}
	for _, item := range poll.workStatus {
		if !b.commandPeerOpen(peer) {
			return nil
		}
		var message jsvalue.Value
		err := b.applySupportStatus(fenced, item, supportStatusAdapter{gateway: peer.gateway, now: clock, record: func(m jsvalue.Value) { message = m }})
		if err == nil && message.Kind == jsvalue.Object {
			err = b.queueAndNotify(fenced, peer, message, clock)
		}
		if errors.Is(err, errCommandPeerChanged) || ctx.Err() != nil {
			return nil
		}
		if err != nil {
			log.Printf("work request status: %v", err)
		}
	}
	return nil
}

func (b *backend) dispatchPolledItem(ctx context.Context, peer dispatchPeer, item, source jsvalue.Value, clock func() time.Time) (err error) {
	defer jsvalue.CatchConversion(&err)
	if item, source, err = b.numberKnownID(ctx, item, source); err != nil {
		return err
	}
	var passed, refused jsvalue.Value
	guard := pendingGuard{loaded: true, gateway: peer.gateway, now: clock,
		pass: func(m jsvalue.Value) { passed = m }, refuse: func(m jsvalue.Value) { refused = m }}
	if err := guard.admit(item); err != nil {
		return err
	}
	if refused.Kind == jsvalue.Object {
		return b.queueAndNotify(ctx, peer, refused, clock)
	}
	if passed.Kind != jsvalue.Object {
		return nil
	}
	cmd := passed.Get("payload")
	env := cmd.Get("_pendingCommandEnvelope")
	if env.Kind != jsvalue.Object {
		return errors.New("no protected delivery envelope")
	}
	kind := upperTrim(env.Get("commandType").OrEmpty().MustString())
	id := env.Get("commandId").OrEmpty().MustString()
	notify := func(m jsvalue.Value) {
		b.answeredFor(peer)
		b.notifyCommandAck(ctx, peer, m)
	}
	adapter := scheduleCommandAdapter{gateway: peer.gateway, now: clock, record: notify}
	defer func() {
		if errors.Is(err, errCommandDeviceUnknown) {
			err = b.refuseUnknownDevice(ctx, peer, cmd, env, kind, clock)
		}
	}()
	switch {
	case kind == "":
		return errors.New("no protected delivery command type")
	case journalCommand.MatchString(kind):
		// Field Journal commands stay held with the journal (EB17/CL11).
		log.Printf("pending command=%s %s held", id, kind)
		return nil
	case kind == "REBOOT" && b.systemReboot == nil:
		log.Printf("pending command=%s REBOOT left pending: no reboot executor on this path", id)
		return nil
	}
	if done, err := b.guardDelivery(ctx, peer, cmd, source, kind, clock); done || err != nil {
		return err
	}
	if ledgerlessCommand(kind) {
		replayed, err := b.replayStored(ctx, peer, env, clock)
		if replayed || err != nil {
			return err
		}
	}
	switch {
	case kind == unclaimCommandType:
		return b.dispatchUnclaim(ctx, passed, adapter)
	case kind == "UC512_OPEN_FOR_DURATION", kind == "VALVE_COMMAND", kind == valveOpen, kind == valveClose, kind == "SET_STREGA_TIMED_ACTION":
		return b.dispatchCloudValve(ctx, peer, cmd, env, source, kind, clock)
	case kind == cancelValveActuation:
		// Deduplicate Pending Command replays every unprotected ID with a
		// ledger row (osi-command-ledger/index.js:704-718 at de8abaa0). Go
		// replays here only a CANCEL row without an effect key, which is how
		// the bridge's own answer is stored; the bound terminal answers a
		// delivery whose row has a key, and stops on any other row, such as
		// another command type under a reused ID (owner type mismatch), where
		// 0.9 would replay that command's answer. Only its fresh miss reaches
		// the bridge.
		if b.unboundLedgerRow(ctx, env) {
			_, err := b.replayStored(ctx, peer, env, clock)
			return err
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
			return nil
		}
		return b.dispatchValveBridge(ctx, peer, cmd, kind, clock)
	case valveBridgeCommand(kind):
		return b.dispatchValveBridge(ctx, peer, cmd, kind, clock)
	case settingsCommand(kind):
		return b.dispatchSettings(ctx, peer, cmd, source, kind, clock)
	case kind == sdi12IdentifyKind:
		return b.applySdi12Identify(ctx, cmd, deviceFlagsAdapter{gateway: peer.gateway, now: clock, record: notify})
	case boundFamily(kind):
		ack, err := b.answerBoundDelivery(ctx, boundPoll{peer: peer, trusted: true, raw: source}, clock())
		if errors.Is(err, errCommandPeerChanged) {
			return err
		}
		if err != nil {
			// A stop or a fresh miss already logged why; neither may send.
			return nil
		}
		notify(commandAckMessage(peer.gateway, ack))
		return nil
	case kind == "UPDATE_SCHEDULE", kind == "UPSERT_SCHEDULE":
		return b.applyScheduleCommand(ctx, cmd, adapter)
	case kind == deviceFlagsKind:
		return b.applyDeviceFlags(ctx, cmd, deviceFlagsAdapter{gateway: peer.gateway, now: clock, record: notify})
	case kind == upsertCommandType || kind == pauseCommandType || kind == retryCommandType:
		return b.applyPolicyCommand(ctx, cmd, adapter, kind)
	case kind == "REGISTER_DEVICE", kind == "SYNC_LINKED_AUTH", kind == "FORCE_EDGE_SYNC":
		return b.dispatchSpecial(ctx, peer, cmd, kind, clock)
	case kind == "SET_FAN":
		ack, err := b.cloudFan(ctx, cmd)
		if err != nil {
			return err
		}
		// Route Command output 3 feeds the cloud guard and Queue REST
		// Command ACK: the raw answer first, then the durable one.
		b.notifyRaw(ctx, peer, ack)
		return b.queueAndNotify(ctx, peer, commandAckMessage(peer.gateway, ack), clock)
	case kind == "REBOOT":
		return b.cloudReboot(ctx, peer, cmd, clock)
	}
	if _, ok := parseLocalDelivery(env, peer.gateway, ""); ok {
		if err := b.dispatchLocal(ctx, peer, env, jsdate.ISOString(clock())); err != nil {
			return err
		}
		if answer, ok := b.pendingAnswer(ctx, id); ok {
			notify(commandAckMessage(peer.gateway, answer))
		}
		return nil
	}
	log.Printf("pending command=%s %s has no writer", id, kind)
	return nil
}

// dispatchUnclaim is S2120 Unclaim Owner Gate and the lifecycle adapter: a
// weather station goes to the station applier, any other device to the
// ordinary unclaim with its valve cleanup. Both use the production
// transport (sync_command_transport.go) under the writers they hold.
func (b *backend) dispatchUnclaim(ctx context.Context, passed jsvalue.Value, a scheduleCommandAdapter) error {
	var station bool
	var routed jsvalue.Value
	if err := b.gateStationCommand(ctx, passed.Get("payload"), func(s bool, command jsvalue.Value) { station, routed = s, command }); err != nil {
		return err
	}
	if station {
		return b.applyStationCommand(ctx, routed, stationCommandAdapter{scheduleCommandAdapter: a, recordClear: func(plan jsvalue.Value) {
			b.heldClear(plan, a.now())
		}})
	}
	err := b.applyUnclaimCleanup(ctx, routed, b.unclaimCleanup(a))
	if errors.Is(err, errUnclaimStation) {
		log.Printf("pending command unclaim: station owner changed during dispatch, held")
		return nil
	}
	return err
}

// systemAck is Route Command's SET_FAN and REBOOT answer
// (command-routing.js:254-255,264-265): JSON.stringify drops an undefined
// correlation field.
func systemAck(cmd jsvalue.Value, kind, result string, problem jsvalue.Value) jsvalue.Value {
	p := jsvalue.Property
	fields := []jsvalue.Field{}
	for _, key := range []string{"commandId", "eventUuid", "aggregateType", "aggregateKey"} {
		if v := cmd.Get(key); v.Kind != jsvalue.Undefined {
			fields = append(fields, p(key, v))
		}
	}
	return jsvalue.Obj(append(fields, p("result", jsvalue.Str(result)), p("commandType", jsvalue.Str(kind)),
		p("appliedSyncVersion", jsOrNull(cmd.Get("appliedSyncVersion"))), p("error", problem))...)
}

// notifyRaw publishes Route Command's output-3 answer as 0.9's cloud guard
// does, under the same peer and MQTT gates; it is never stored.
func (b *backend) notifyRaw(ctx context.Context, peer dispatchPeer, ack jsvalue.Value) {
	b.answeredFor(peer)
	b.notifyCommandAck(ctx, peer, commandAckMessage(peer.gateway, jsvalue.Str(rainJSON(ack))))
}

// cloudFan is Route Command's SET_FAN branch (command-routing.js:245-258):
// the speed goes through the same fan control as POST /api/system/fan, and
// the answer is SUCCESS or FAILED with the error. The peer is checked inside
// an immediate transaction held across the effect: an account change
// commits in its own immediate transaction, so it cannot commit between the
// check and the effect. A change in progress stops the command unanswered,
// as a changed peer does.
func (b *backend) cloudFan(ctx context.Context, cmd jsvalue.Value) (jsvalue.Value, error) {
	speed := 0
	if v := cmd.Get("speed"); v.Kind == jsvalue.Number {
		speed = int(max(0, min(255, math.Round(v.Num))))
	}
	var failure *fanProblem
	b.writes.RLock()
	err := b.db.withImmediateTx(ctx, func(tx *farmConn) error {
		if err := b.commandEffectAllowed(ctx, tx); err != nil {
			return err
		}
		_, failure = b.fan.apply(speed)
		return nil
	})
	b.writes.RUnlock()
	if err != nil {
		return jsvalue.Value{}, err
	}
	if failure != nil {
		return systemAck(cmd, "SET_FAN", "FAILED", jsvalue.Str(failure.ackText())), nil
	}
	return systemAck(cmd, "SET_FAN", "SUCCESS", jsvalue.Nil()), nil
}

var errRebootAnswered = errors.New("reboot command already answered")

// cloudReboot is Route Command's REBOOT branch (command-routing.js:260-267)
// with the delayed reboot moved after the durable answer: the APPLIED ledger
// row and its outbox row commit first, in a transaction that checks the poll
// peer, refuses during an account change and refuses a command that already
// has a ledger row. Only then is the reboot scheduled, then the raw answer
// and the durable one are published. A failed commit publishes nothing and
// schedules nothing. A redelivery, even after the reboot, finds the ledger
// row and is replayed by replayStored.
func (b *backend) cloudReboot(ctx context.Context, peer dispatchPeer, cmd jsvalue.Value, clock func() time.Time) error {
	if b.systemReboot == nil {
		return nil
	}
	ack := systemAck(cmd, "REBOOT", "SUCCESS", jsvalue.Nil())
	id := dispatchText(cmd.Get("commandId"))
	var durable string
	err := b.queueRecordedAck(ctx, ack, ackQueueAdapter{now: clock, record: func(s string) { durable = s },
		fence: func(ctx context.Context, tx *farmConn) error {
			if err := b.commandEffectAllowed(ctx, tx); err != nil {
				return err
			}
			var answered bool
			if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM applied_commands WHERE command_id=?)", id).Scan(&answered); err != nil {
				return err
			}
			if answered {
				return errRebootAnswered
			}
			return nil
		}})
	if err != nil {
		return err
	}
	if !b.scheduleReboot() {
		return errors.New("reboot executor missing after commit")
	}
	b.notifyRaw(ctx, peer, ack)
	b.answeredFor(peer)
	b.notifyCommandAck(ctx, peer, commandAckMessage(peer.gateway, jsvalue.Str(durable)))
	return nil
}

// unboundLedgerRow reports an unprotected CANCEL_VALVE_ACTUATION ledger row
// without an effect key for this delivery ID: Queue REST Command ACK stores
// the bridge's answer that way (index.js:1038-1044 at de8abaa0). A row of
// another type is left to the bound owner checks, which refuse it.
func (b *backend) unboundLedgerRow(ctx context.Context, env jsvalue.Value) bool {
	id := env.Get("commandId")
	if !deliveryInteger(id) || id.Num == 0 {
		return false
	}
	var found bool
	b.writes.RLock()
	err := b.db.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM applied_commands WHERE command_id=? AND command_type='CANCEL_VALVE_ACTUATION' AND effect_key IS NULL AND binding_hash IS NULL AND intent_hash IS NULL)", id.MustString()).Scan(&found)
	b.writes.RUnlock()
	if err != nil {
		log.Printf("command=%s ledger row unreadable", id.MustString())
	}
	return err == nil && found
}

// ledgerlessCommand names the writers that keep no command ledger of their
// own; the others replay inside their own transaction.
func ledgerlessCommand(kind string) bool {
	switch kind {
	case "SET_FAN", "REBOOT", "REGISTER_DEVICE", "SYNC_LINKED_AUTH", "FORCE_EDGE_SYNC", deviceFlagsKind, "UC512_OPEN_FOR_DURATION",
		sdi12IdentifyKind, "UPSERT_VALVE_SCHEDULE", "DELETE_VALVE_SCHEDULE", "RESEND_VALVE_PLAN",
		"SET_VALVE_SCHEDULER_STATUS", "UPSERT_VALVE_SETTINGS":
		return true
	}
	return false
}

// replayStored is the exact command-ID branch of Deduplicate Pending
// Command (osi-command-ledger/index.js:698-719 at de8abaa0): a delivery
// whose ID already has a ledger row gets the stored answer again, queued in
// the same transaction as persistReplayAck queues it, and no second effect.
// A delivery ID that is not a positive safe integer fails closed there, so
// it gets neither an effect nor an answer here.
func (b *backend) replayStored(ctx context.Context, peer dispatchPeer, env jsvalue.Value, clock func() time.Time) (bool, error) {
	id := env.Get("commandId")
	if !deliveryInteger(id) || id.Num == 0 {
		log.Printf("pending command: malformed delivery id, not dispatched")
		return true, nil
	}
	var stored string
	b.writes.RLock()
	err := b.db.withImmediateTx(ctx, func(tx *farmConn) error {
		if err := checkCommandPeer(ctx, tx); err != nil {
			return err
		}
		prior, result, err := (queueDecision{id: id, stored: id.MustString()}).prior(ctx, tx)
		if err != nil || prior.Kind != jsvalue.Object {
			return err
		}
		if result == "IN_PROGRESS" {
			// Only the valve transport owner may recover an IN_PROGRESS row.
			return errScheduleOwner
		}
		stored = rainJSON(prior)
		return localDelivery{id: int64(id.Num), stamp: valveISO(clock())}.queue(ctx, tx, prior)
	})
	b.writes.RUnlock()
	if err != nil || stored == "" {
		return err != nil, err
	}
	b.answeredFor(peer)
	b.notifyCommandAck(ctx, peer, commandAckMessage(peer.gateway, jsvalue.Str(stored)))
	return true, nil
}
