package main

import (
	"context"
	"errors"

	"osi-edge/internal/jsvalue"
)

const sdi12IdentifyKind = "SET_SDI12_IDENTIFY"

// applySdi12Identify is Route Command's SET_SDI12_IDENTIFY at de8abaa0
// (command-routing.js:139-150). It has two independent outputs:
//
//   - output 2 passes through the lifecycle adapter to Build UPDATE SQL,
//     whose branch runs only SELECT 1 (FAILED "Invalid SDI-12 Identify device
//     identity" for an EUI that is not 16 hex digits), then Route command ACK
//     verification and Build Schedule ACK to the cloud guard, as
//     UPSERT_DEVICE_FLAGS does (sync_device_flags.go);
//   - output 7 hands { deviceRow: { deveui } } to the SDI12 Identify Trigger
//     (sdi12TriggerIdentify), which refuses a bad identity on its own and
//     only warns.
//
// The answer never waits for or depends on the trigger. Like every effect of
// a polled command, both run only while the poll peer is current. A device
// that is not an SDI-12 device of this gateway gets neither
// (sync_command_device.go).
func (b *backend) applySdi12Identify(ctx context.Context, cmd jsvalue.Value, a deviceFlagsAdapter) (err error) {
	if a.now == nil || a.record == nil {
		return errors.New("missing SDI-12 identify adapter")
	}
	defer jsvalue.CatchConversion(&err)
	get := cmd.Get
	gateway := a.gateway
	if gateway == "" {
		gateway = "UNKNOWN"
	}
	device := upperTrim(jsOr(get("deviceEui"), get("device_eui"), get("devEui"), jsvalue.Str("")).MustString())
	result, problem := "SUCCESS", jsvalue.Nil()
	if !hex16.MatchString(device) {
		result, problem = "FAILED", jsvalue.Str("Invalid SDI-12 Identify device identity")
	}
	// DB: update schedule runs SELECT 1; only the peer check is left of it.
	b.writes.RLock()
	err = checkCommandPeer(ctx, b.db)
	if err == nil && hex16.MatchString(device) {
		err = requireCommandDevice(ctx, b.db, sdi12IdentifyKind, device)
	}
	b.writes.RUnlock()
	if err != nil {
		return err
	}
	p, str := jsvalue.Property, jsvalue.Str
	kind := jsvalue.Upper(jsOr(get("commandType"), get("command_type"), get("action"), str("")).MustString())
	version := jsvalue.Num(jsOr(get("appliedSyncVersion"), get("syncVersion"), jsvalue.Num(0)).MustNumber())
	ack := jsvalue.Obj(p("commandId", commandFirst(get("commandId"))), p("eventUuid", commandFirst(get("eventUuid"))),
		p("aggregateType", commandFirst(get("aggregateType"))), p("aggregateKey", commandFirst(get("aggregateKey"))),
		p("result", str(result)), p("state", str("APPLIED")), p("commandType", commandFirst(str(kind))),
		p("appliedSyncVersion", commandFirst(version)), p("error", problem))
	a.record(jsvalue.Obj(p("topic", str("devices/"+gateway+"/command_ack")), p("payload", str(rainJSON(ack))), p("qos", jsvalue.Num(1))))

	// Output 7. The trigger reads the device's own ChirpStack application;
	// the cloud message carries none. It looks the device up again; the
	// exclusive gate keeps a removal out from there to the downlink.
	b.writes.Lock()
	defer b.writes.Unlock()
	if err := b.commandEffectAllowed(ctx, b.db); err != nil {
		return err
	}
	b.sdi12TriggerFromUplink(context.WithoutCancel(ctx), device, "", nil)
	return nil
}
