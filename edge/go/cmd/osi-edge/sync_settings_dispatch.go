package main

// Item 8e: the cloud writers of the eleven settings commands, at de8abaa0.
//
//   - LSN50 and Kiwi (six kinds): Route Command's routeNonValveCommand
//     branches (osi-command-ingress command-routing.js), "Build UPDATE SQL"
//     for the LSN50 mode, and lsn50-mode-downlink-fn (sensor_downlinks.go),
//     whose command_ack goes through Queue REST Command ACK.
//   - STREGA interval, magnet mode, partial opening and flushing: routeCommand
//     (command-ingress.js:97-258), the live encoder's opaque path
//     (osi-valve-control live-transport.js, enqueueValveCommand) and "Build
//     Status + ACK".
//   - STREGA model: the devices row and "Build Schedule ACK", over MQTT only.
//
// Authority to act comes from answerBound alone. A delivery it answers, stops
// or does not admit gets nothing here; only its fresh miss (errBoundMiss)
// reaches a writer, and the miss alone sends nothing. The differences from
// 0.9 that the writers keep on purpose are G1, G4 and G5 in
// edge/contracts/dispatch-inventory.json.

import (
	"context"
	"errors"
	"log"
	"math"
	"os"
	"time"

	"osi-edge/internal/jsnum"
	"osi-edge/internal/jsvalue"
)

const (
	stregaIntervalKind = "SET_STREGA_INTERVAL"
	stregaMagnetKind   = "SET_STREGA_MAGNET_MODE"
	stregaPartialKind  = "SET_STREGA_PARTIAL_OPENING"
	stregaFlushingKind = "SET_STREGA_FLUSHING"
	stregaModelKind    = "SET_STREGA_MODEL"
)

// settingsCommand names the eleven kinds this file writes.
func settingsCommand(kind string) bool {
	return boundSetting(kind) != "" || kind == stregaPartialKind || kind == stregaFlushingKind
}

func (b *backend) dispatchSettings(ctx context.Context, peer dispatchPeer, cmd, source jsvalue.Value, kind string, clock func() time.Time) error {
	c, ack, err := b.answerBound(ctx, boundPoll{peer: peer, trusted: true, raw: source}, clock())
	if err == nil {
		b.answeredFor(peer)
		b.notifyCommandAck(ctx, peer, commandAckMessage(peer.gateway, ack))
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
	if err := requireCommandDevice(ctx, b.db, kind, c.device); err != nil {
		return err
	}
	switch kind {
	case stregaModelKind:
		return b.applyStregaModel(ctx, peer, cmd)
	case stregaIntervalKind, stregaMagnetKind, stregaPartialKind, stregaFlushingKind:
		return b.sendCloudStregaSetting(ctx, peer, cmd, source, kind, c, clock)
	}
	return b.sendCloudSensorSetting(ctx, peer, cmd, kind, c, clock)
}

// commandEffect runs mutate, if any, in one immediate transaction after the
// poll peer check, under the write gate. Every effect of a polled command
// runs only while its peer is current.
func (b *backend) commandEffect(ctx context.Context, mutate func(*farmConn) error) error {
	b.writes.RLock()
	defer b.writes.RUnlock()
	return b.db.withImmediateTx(ctx, func(tx *farmConn) error {
		if err := b.commandEffectAllowed(ctx, tx); err != nil {
			return err
		}
		if mutate == nil {
			return nil
		}
		return mutate(tx)
	})
}

// jsNumberOr is Number(x) || fallback for a number x.
func jsNumberOr(n, fallback float64) float64 {
	if n == 0 || math.IsNaN(n) {
		return fallback
	}
	return n
}

// routedTarget is String(cmd.deviceEui || cmd.devEui || "").trim().toUpperCase().
func routedTarget(cmd jsvalue.Value) string {
	return jsvalue.Upper(jsvalue.Trim(jsOr(cmd.Get("deviceEui"), cmd.Get("devEui"), jsvalue.Str("")).MustString()))
}

// routedCorrelation is the routers' commandId, eventUuid, aggregateType,
// aggregateKey and appliedSyncVersion, each cmd.x || null.
func routedCorrelation(cmd jsvalue.Value) []jsvalue.Field {
	var fields []jsvalue.Field
	for _, name := range []string{"commandId", "eventUuid", "aggregateType", "aggregateKey", "appliedSyncVersion"} {
		fields = append(fields, jsvalue.Property(name, jsOrNull(cmd.Get(name))))
	}
	return fields
}

// sensorCloudDownlink is routeNonValveCommand's downlinkMsg.payload for the
// six LSN50 and Kiwi kinds, and modeCode is the SET_LSN50_MODE branch's mode
// code. payloadHex is left out: lsn50-mode-downlink-fn builds the frame from
// the fields and never reads it.
func sensorCloudDownlink(kind string, cmd jsvalue.Value) (downlink jsvalue.Value, modeCode float64) {
	p, str, num := jsvalue.Property, jsvalue.Str, jsvalue.Num
	get := cmd.Get
	// Number(cmd.fPort || env.get('LSN50_COMMAND_FPORT') || 2), or 100 for Kiwi.
	port := get("fPort")
	if !port.Truthy() {
		port = num(2)
		if text := os.Getenv("LSN50_COMMAND_FPORT"); text != "" {
			port = str(text)
		}
		if kind == "SET_KIWI_INTERVAL" || kind == "ENABLE_KIWI_TEMP_HUMIDITY" {
			port = num(100)
		}
	}
	fields := append([]jsvalue.Field{p("commandType", str(kind))}, routedCorrelation(cmd)...)
	fields = append(fields, p("deviceEui", str(routedTarget(cmd))))
	switch kind {
	case "SET_LSN50_MODE":
		modeText := jsvalue.Upper(jsvalue.Trim(jsOr(get("mode"), str("")).MustString()))
		matched := num(0)
		if match := sensorDigitsPattern.FindStringSubmatch(modeText); match != nil {
			matched = num(str(match[1]).MustNumber())
		}
		modeCode = jsOr(get("modeCode"), matched).MustNumber()
		normalized := modeText
		if normalized == "" && modeCode != 0 && !math.IsNaN(modeCode) {
			normalized = "MOD" + jsnum.String(modeCode)
		}
		fields = append(fields, p("mode", str(normalized)), p("modeCode", num(modeCode)))
	case "SET_LSN50_INTERVAL", "SET_KIWI_INTERVAL", "ENABLE_KIWI_TEMP_HUMIDITY":
		minutes := jsOr(get("intervalMinutes"), get("minutes"), num(0)).MustNumber()
		rounded := 0.0
		if !math.IsNaN(minutes) && !math.IsInf(minutes, 0) {
			rounded = jsnum.Round(minutes * 60)
		}
		seconds := jsOr(get("intervalSeconds"), num(rounded)).MustNumber()
		fields = append(fields, p("intervalMinutes", num(minutes)), p("intervalSeconds", num(seconds)))
	case "SET_LSN50_INTERRUPT_MODE":
		fields = append(fields, p("interruptMode", num(jsOr(get("interruptMode"), get("mode"), num(0)).MustNumber())))
	case "SET_LSN50_5V_WARMUP":
		fields = append(fields, p("milliseconds", num(jsOr(get("milliseconds"), num(0)).MustNumber())))
	}
	return jsvalue.Obj(append(fields, p("fPort", num(port.MustNumber())))...), modeCode
}

// sendCloudSensorSetting is the six LSN50 and Kiwi kinds after a fresh miss.
// Route Command sends the update message to "Build UPDATE SQL", which writes
// device_mode for SET_LSN50_MODE and runs only SELECT 1 for the others (its
// syncAck is dropped by "Route command ACK verification"), and the downlink
// message to lsn50-mode-downlink-fn. The node's ACK is stored with the
// delivery's effect key and device (G4). The JSON downlink goes to the local
// broker unchecked, as in 0.9: the port is any JS number. The device lookup,
// the mode and the downlink share one immediate transaction, as cloudFan's
// effect does, so a removal cannot commit before the publish.
func (b *backend) sendCloudSensorSetting(ctx context.Context, peer dispatchPeer, cmd jsvalue.Value, kind string, c boundDelivery, clock func() time.Time) error {
	downlink, modeCode := sensorCloudDownlink(kind, cmd)
	storeMode := func(tx *farmConn) {
		if kind != "SET_LSN50_MODE" {
			return
		}
		// Build UPDATE SQL reads the update message, whose mode and modeCode
		// are the router's: Number(cmd.modeCode || (mode match)[1] || 0).
		code := modeCode
		if code == 0 || math.IsNaN(code) {
			code = 0
			if match := sensorDigitsPattern.FindStringSubmatch(jsvalue.Upper(downlink.Get("mode").MustString())); match != nil {
				code = jsvalue.Str(match[1]).MustNumber()
			}
		}
		if !(code >= 1 && code <= 9) {
			return
		}
		device := jsvalue.Upper(jsvalue.Trim(jsOr(downlink.Get("deviceEui"), cmd.Get("device_eui"), cmd.Get("devEui"), jsvalue.Str("")).MustString()))
		if _, e := tx.ExecContext(ctx, "UPDATE devices SET device_mode = "+jsnum.String(code)+" WHERE deveui = ?", device); e != nil {
			// The update and the downlink are separate outputs in 0.9; a
			// failed update stops neither the downlink nor its answer.
			log.Printf("pending command=%s LSN50 mode update: %v", c.id, e)
		}
	}
	var result sensorDownlinkResult
	var unbuilt error
	err := b.commandEffect(ctx, func(tx *farmConn) error {
		if err := requireCommandDevice(ctx, tx, kind, c.device); err != nil {
			return err
		}
		storeMode(tx)
		if result, unbuilt = buildSensorDownlink(downlink); unbuilt == nil {
			b.publishSensorDownlink(result)
		}
		return nil
	})
	if err != nil {
		if errors.Is(err, errCommandPeerChanged) || errors.Is(err, errCommandDeviceUnknown) {
			return err
		}
		log.Printf("pending command=%s %s not completed: %v", c.id, kind, err)
		return nil
	}
	if unbuilt != nil {
		// The node throws: no downlink and no answer.
		log.Printf("pending command=%s %s not built: %v", c.id, kind, unbuilt)
		return nil
	}
	if !downlink.Get("commandId").Truthy() {
		return nil
	}
	p, str := jsvalue.Property, jsvalue.Str
	problem := jsvalue.Nil()
	if result.reason != "" {
		problem = str(result.reason)
	}
	d := downlink.Get
	ack := jsvalue.Obj(append([]jsvalue.Field{p("commandId", jsOrNull(d("commandId"))), p("eventUuid", jsOrNull(d("eventUuid"))),
		p("aggregateType", jsOrNull(d("aggregateType"))), p("aggregateKey", jsOrNull(d("aggregateKey"))), p("result", str(result.result)),
		p("state", str("APPLIED")), p("commandType", str(result.commandType)), p("appliedSyncVersion", jsOrNull(d("appliedSyncVersion"))),
		p("error", problem)}, result.extra...)...)
	return b.queueOwnedAndNotify(ctx, peer, commandAckMessage(valveGatewayTopicEUI(), ack), clock, &queueOwner{effect: c.key, device: c.device}, false)
}

// stregaCloudSetting is routeCommand's branch for one of the four STREGA
// settings kinds and the live encoder's reading of its data
// (live-transport.js:100-113): the command the encoder switches on, the port
// it sends on after both port conversions (the router's Number(cmd.fPort ||
// d) and the encoder's Number(data.fPort || d) || d), the router's device,
// and the actuator_command data the ACKs read.
func stregaCloudSetting(kind string, cmd jsvalue.Value) (c stregaCommand, port float64, target string, data jsvalue.Value) {
	p, str, num := jsvalue.Property, jsvalue.Str, jsvalue.Num
	get := cmd.Get
	target = routedTarget(cmd)
	truthText := func(v jsvalue.Value) bool {
		return v.Kind == jsvalue.Boolean && v.Bool || jsvalue.Lower(jsOr(v, str("")).MustString()) == "true"
	}
	c.reason = "osi_server_command"
	var fields []jsvalue.Field
	switch kind {
	case stregaIntervalKind:
		c.action = stregaSetInterval
		c.closedMinutes = jsOr(get("closedIntervalMinutes"), get("intervalMinutes"), get("minutes"), num(0)).MustNumber()
		c.openMinutes = jsOr(get("openIntervalMinutes"), num(2)).MustNumber()
		c.tamperDisabled = truthText(get("tamperDisabled"))
		port = jsNumberOr(jsOr(get("fPort"), num(11)).MustNumber(), 11)
		fields = []jsvalue.Field{p("closed_interval_minutes", num(c.closedMinutes)), p("open_interval_minutes", num(c.openMinutes)),
			p("tamper_disabled", jsvalue.Bool(c.tamperDisabled))}
	case stregaMagnetKind:
		c.action = stregaSetMagnetMode
		c.enabled = truthText(get("enabled"))
		port = jsNumberOr(jsOr(get("fPort"), num(22)).MustNumber(), 22)
		fields = []jsvalue.Field{p("enabled", jsvalue.Bool(c.enabled))}
	case stregaPartialKind:
		c.action = stregaPartialOpening
		c.valveAction = jsvalue.Upper(jsvalue.Trim(jsOr(get("action"), get("valveAction"), str("")).MustString()))
		c.percentage = jsNumberOr(jsOr(get("percentage"), num(0)).MustNumber(), 0)
		port = 27
		fields = []jsvalue.Field{p("valve_action", str(c.valveAction)), p("percentage", num(c.percentage))}
	case stregaFlushingKind:
		c.action = stregaSetFlushing
		c.returnPosition = jsvalue.Upper(jsvalue.Trim(jsOr(get("returnPosition"), str("")).MustString()))
		c.percentage = jsNumberOr(jsOr(get("percentage"), num(0)).MustNumber(), 0)
		port = 28
		fields = []jsvalue.Field{p("return_position", str(c.returnPosition)), p("percentage", num(c.percentage))}
	}
	fields = append(append([]jsvalue.Field{p("action", str(c.action))}, fields...), p("reason", str(c.reason)))
	fields = append(append(fields, routedCorrelation(cmd)...), p("fPort", num(port)), p("commandType", str(kind)))
	if kind == stregaPartialKind || kind == stregaFlushingKind {
		fields = append(fields, p("effectKey", jsOrNull(get("effectKey"), get("effect_key"))))
	}
	return c, port, target, jsvalue.Obj(fields...)
}

// stregaPortNotAllowed is the reason of a settings command refused for its
// port.
const stregaPortNotAllowed = "port_not_allowed"

// stregaSettingPortAllowed locks the two kinds whose port comes from the
// cloud: an interval frame goes to 11 and a magnet-mode frame to 22. On other
// ports the same bytes can open the valve or change its clock, plan or
// scheduler. The router fixes the port of the other two kinds.
func stregaSettingPortAllowed(kind string, port float64) bool {
	switch kind {
	case stregaIntervalKind:
		return port == 11
	case stregaMagnetKind:
		return port == 22
	}
	return true
}

// sendCloudStregaSetting is the four STREGA settings kinds after a fresh
// miss: the port lock, then the encoder's order: the actuators application, the device, the
// encoder's own checks, the ChirpStack client, then the frame class (D3b),
// the owner claim with its replay (N1), the helper's port check (O6) and the
// radio. The write gate and the valve writer are held from the claim through
// the actuator_log row, the status and both ACKs (D6). INTERVAL and MAGNET
// store the delivery's effect key and device on a terminal answer (G4).
func (b *backend) sendCloudStregaSetting(ctx context.Context, peer dispatchPeer, cmd, source jsvalue.Value, kind string, c boundDelivery, clock func() time.Time) error {
	command, port, target, data := stregaCloudSetting(kind, cmd)
	r := cloudValveRequest{kind: kind, id: c.number(), effect: c.key, device: target, data: data}
	var owner *queueOwner
	if kind == stregaIntervalKind || kind == stregaMagnetKind {
		owner = &queueOwner{effect: c.key, device: c.device}
	}
	topic := valveGatewayTopicEUI()
	held := false
	queue := func(ack jsvalue.Value) error {
		return b.queueOwnedAndNotify(ctx, peer, commandAckMessage(topic, ack), clock, owner, held)
	}
	phaseOf := func(phase string) jsvalue.Field { return jsvalue.Property("transportPhase", jsvalue.Str(phase)) }
	fail := func(message string, extra ...jsvalue.Field) error {
		return queue(r.encoderAck("FAILED", jsvalue.Str(message), clock(), extra...))
	}
	if !stregaSettingPortAllowed(kind, port) {
		// Go only (edge/DELTAS.md): a wrong port stays wrong, so the refusal
		// is terminal and comes before every other check, lock and write.
		return queue(r.gateAck(stregaPortNotAllowed, clock()))
	}
	if jsvalue.Trim(os.Getenv("CHIRPSTACK_APP_ACTUATORS")) == "" {
		return fail("Missing CHIRPSTACK_APP_ACTUATORS; refusing STREGA downlink")
	}
	if target == "" {
		return fail("Missing valve devEui")
	}
	_, frame, refusal := encodeStregaCommand(command)
	if refusal != nil {
		return fail(refusal.message)
	}
	if err := chirpstackClientConfigError(); err != nil {
		return fail(err.Error(), phaseOf("UNKNOWN"))
	}
	if class, _ := actuatingValveEffect(port, frame); class != "" {
		// D3b (G1): a settings frame that would open or close the valve is
		// refused before the owner claim. Retryable, with no owner, ledger
		// row, log, status or radio call. No port that passes the lock above
		// classifies today; this stays as the check on the encoded frame.
		return fail(errValveCommandMutated.message, phaseOf(errValveCommandMutated.code))
	}
	b.writes.RLock()
	defer b.writes.RUnlock()
	held = true
	unlock, err := b.valves.lock(ctx, target, "")
	if err != nil {
		log.Printf("pending command=%s %s not sent: %v", c.id, kind, err)
		return nil
	}
	defer unlock()
	ownerID := jsOr(data.Get("commandId"), jsvalue.Str("")).MustString()
	if ownerID == "" {
		ownerID = stregaConfigOwner(time.Now())
	}
	phase, queueID, replayed, err := b.sendStregaSetting(ctx, target, ownerID, port, frame, r.claim(source, clock))
	if errors.Is(err, errCommandPeerChanged) || errors.Is(err, errCloudValveRaced) || ctx.Err() != nil {
		log.Printf("pending command=%s %s not sent: %v", c.id, kind, err)
		if errors.Is(err, errCommandPeerChanged) {
			return err
		}
		return nil
	}
	if errors.Is(err, errCommandDeviceUnknown) {
		return err
	}
	if err != nil {
		log.Printf("pending command=%s %s: %v", c.id, kind, err)
	}
	if phase != "ACCEPTED" {
		detail := stregaTransportRefuse
		switch {
		case phase == "write_failed":
			phase, detail = valveEncoderFault(err)
		case !replayed && err != nil:
			detail = manualValveFailureDetail(phase, err)
		}
		return fail(detail, phaseOf(phase))
	}
	extra := []jsvalue.Field{phaseOf(phase), jsvalue.Property("queueId", jsOrNull(jsvalue.Str(queueID)))}
	if err := queue(r.encoderAck("SUCCESS", jsvalue.Nil(), clock(), extra...)); err != nil || replayed {
		// A replayed owner answers once, with no log, status or second ACK.
		return err
	}
	if !b.insertStregaLog(ctx, target, command, clock()) {
		return nil
	}
	// Build Status + ACK: the status (CLOSED for every settings action), then
	// the ACK again, which the ACK queue answers from the ledger row.
	p, str := jsvalue.Property, jsvalue.Str
	at := clock()
	b.answeredFor(peer)
	b.publishCommandAck(ctx, peer, jsvalue.Obj(p("topic", str("devices/"+topic+"/status")),
		p("payload", str(string(stregaStatusMessage(target, topic, at))))), true)
	d := data.Get
	return queue(jsvalue.Obj(p("deviceEui", str(target)), p("gatewayDeviceEui", str(topic)), p("commandId", jsOrNull(d("commandId"))),
		p("eventUuid", jsOrNull(d("eventUuid"))), p("aggregateType", jsOrNull(d("aggregateType"))), p("aggregateKey", jsOrNull(d("aggregateKey"))),
		p("effectKey", jsOrNull(d("effectKey"))), p("result", str("SUCCESS")), p("state", str("CLOSED")), p("commandType", str(kind)),
		p("appliedSyncVersion", nullish(d("appliedSyncVersion"))), p("timestamp", str(valveISO(at)))))
}

// applyStregaModel is SET_STREGA_MODEL after a fresh miss: Route Command's
// model branch, "Build UPDATE SQL" (strega_model for STANDARD or MOTORIZED,
// else FAILED "Invalid STREGA model") and "Build Schedule ACK", published to
// the cloud guard on the raw DEVICE_EUI topic and never stored, so every
// delivery applies again (D2). A failed update answers nothing.
func (b *backend) applyStregaModel(ctx context.Context, peer dispatchPeer, cmd jsvalue.Value) error {
	p, str := jsvalue.Property, jsvalue.Str
	update := editCopy(cmd)
	update.Set(p("deviceEui", str(routedTarget(cmd))))
	update.Set(p("stregaModel", str(jsvalue.Upper(jsvalue.Trim(jsOr(cmd.Get("stregaModel"), cmd.Get("model"), str("")).MustString())))))
	get := update.Get
	kind := jsvalue.Upper(jsOr(get("commandType"), get("command_type"), get("action"), str("")).MustString())
	result, problem := "SUCCESS", jsvalue.Nil()
	var model, device string
	if kind != stregaModelKind {
		result, problem = "FAILED", str("Unsupported command type on gateway: "+kind)
	} else {
		model = jsvalue.Upper(jsvalue.Trim(jsOr(get("stregaModel"), get("model"), str("")).MustString()))
		device = jsvalue.Upper(jsvalue.Trim(jsOr(get("deviceEui"), get("device_eui"), get("devEui"), str("")).MustString()))
		if model != "STANDARD" && model != "MOTORIZED" {
			result, problem, model = "FAILED", str("Invalid STREGA model"), ""
		}
	}
	err := b.commandEffect(ctx, func(tx *farmConn) error {
		if model == "" {
			return nil
		}
		if err := requireCommandDevice(ctx, tx, stregaModelKind, device); err != nil {
			return err
		}
		_, e := tx.ExecContext(ctx, "UPDATE devices SET strega_model = ? WHERE deveui = ?", model, device)
		return e
	})
	if err != nil {
		if errors.Is(err, errCommandPeerChanged) || errors.Is(err, errCommandDeviceUnknown) {
			return err
		}
		log.Printf("pending command=%s STREGA model not stored: %v", dispatchText(cmd.Get("commandId")), err)
		return nil
	}
	version := jsvalue.Num(jsOr(get("appliedSyncVersion"), get("syncVersion"), jsvalue.Num(0)).MustNumber())
	ack := jsvalue.Obj(p("commandId", jsOrNull(get("commandId"))), p("eventUuid", jsOrNull(get("eventUuid"))),
		p("aggregateType", jsOrNull(get("aggregateType"))), p("aggregateKey", jsOrNull(get("aggregateKey"))),
		p("result", str(result)), p("state", str("APPLIED")), p("commandType", jsOrNull(str(kind))),
		p("appliedSyncVersion", jsOrNull(version)), p("error", problem))
	gateway := os.Getenv("DEVICE_EUI")
	if gateway == "" {
		gateway = "UNKNOWN"
	}
	b.answeredFor(peer)
	b.notifyCommandAck(ctx, peer, jsvalue.Obj(p("topic", str("devices/"+gateway+"/command_ack")), p("payload", str(rainJSON(ack))), p("qos", jsvalue.Num(1))))
	return nil
}
