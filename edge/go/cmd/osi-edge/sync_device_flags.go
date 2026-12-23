package main

import (
	"context"
	"errors"
	"time"

	"osi-edge/internal/jsdate"
	"osi-edge/internal/jsvalue"
)

// Explicit disposable handoff after poll admission. The legacy flag path
// returns a schedule ACK to the cloud guard without entering the ACK queue.
type deviceFlagsAdapter struct {
	gateway string
	now     func() time.Time
	record  func(jsvalue.Value)
}

const deviceFlagsKind = "UPSERT_DEVICE_FLAGS"

func (b *backend) applyDeviceFlags(ctx context.Context, cmd jsvalue.Value, a deviceFlagsAdapter) (err error) {
	if a.now == nil || a.record == nil {
		return errors.New("missing device flags adapter")
	}
	get := cmd.Get
	for _, kind := range []jsvalue.Value{get("commandType"), get("_pendingCommandEnvelope").Get("commandType")} {
		if kind.Kind != jsvalue.String || kind.MustString() != deviceFlagsKind {
			return errors.New("expected admitted UPSERT_DEVICE_FLAGS")
		}
	}
	defer jsvalue.CatchConversion(&err)
	gateway := a.gateway
	if gateway == "" {
		gateway = "UNKNOWN"
	}
	device := upperTrim(commandFirst(get("deviceEui"), get("device_eui"), get("devEui")).OrEmpty().MustString())
	// Build UPDATE SQL falls back to 1 for storage, while the ACK uses
	// Number(appliedSyncVersion || syncVersion || 0) || null.
	version := commandFirst(get("appliedSyncVersion"), get("syncVersion"))
	number := jsvalue.Num(version.MustNumber())
	stored := number.Num
	if !version.Truthy() || !jwrFinite(number) {
		stored = 1
	}
	flag := func(key string) int {
		if get(key).Truthy() {
			return 1
		}
		return 0
	}
	stamp := jsdate.ISOString(a.now())
	b.writes.RLock()
	err = b.db.withImmediateTx(ctx, func(tx *farmConn) error {
		if err := checkCommandPeer(ctx, tx); err != nil {
			return err
		}
		if err := requireCommandDevice(ctx, tx, deviceFlagsKind, device); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `UPDATE devices SET dendro_enabled=?,temp_enabled=?,rain_gauge_enabled=?,
flow_meter_enabled=?,is_reference_tree=?,gateway_device_eui=?,updated_at=?,sync_version=? WHERE deveui=?`,
			flag("dendroEnabled"), flag("tempEnabled"), flag("rainGaugeEnabled"), flag("flowMeterEnabled"),
			flag("isReferenceTree"), jsvalue.Upper(gateway), stamp, stored, device)
		return err
	})
	b.writes.RUnlock()
	if err != nil {
		return err
	}

	// The schedule ACK depends on SQL success.
	p, str := jsvalue.Property, jsvalue.Str
	ack := jsvalue.Obj(p("commandId", commandFirst(get("commandId"))), p("eventUuid", commandFirst(get("eventUuid"))),
		p("aggregateType", commandFirst(get("aggregateType"))), p("aggregateKey", commandFirst(get("aggregateKey"))),
		p("result", str("SUCCESS")), p("state", str("APPLIED")), p("commandType", str(deviceFlagsKind)),
		p("appliedSyncVersion", commandFirst(number)), p("error", jsvalue.Nil()))
	a.record(jsvalue.Obj(p("topic", str("devices/"+gateway+"/command_ack")), p("payload", str(rainJSON(ack))), p("qos", jsvalue.Num(1))))
	return nil
}
