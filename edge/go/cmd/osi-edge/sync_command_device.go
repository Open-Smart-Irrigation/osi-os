package main

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"time"

	"osi-edge/internal/jsvalue"
)

// A cloud command for a device that is not on this gateway is refused here,
// before any reservation, log row, frame or publish. 0.9 has no such check
// for most of these commands; edge/DELTAS.md lists the difference.
//
// A writer looks the device up twice. The lookup at the entry of a command
// family only decides the answer, so that an unknown device reads the same
// whatever else is wrong with the command. The lookup that protects the
// effect runs under the lock the send holds, so a removal cannot commit
// between them. Both return errCommandDeviceUnknown and dispatchPolledItem
// answers it.
//
// CLOSE and CANCEL_VALVE_ACTUATION are not refused: a valve removed from the
// farm can still be open and known to ChirpStack.

var errCommandDeviceUnknown = errors.New("command device is not on this gateway")

const deviceNotFound = "device_not_found"

// commandDeviceTypes are the device types a command applies to. None means
// any type (UPSERT_DEVICE_FLAGS).
func commandDeviceTypes(kind string) []string {
	switch kind {
	case "SET_LSN50_MODE", "SET_LSN50_INTERVAL", "SET_LSN50_INTERRUPT_MODE", "SET_LSN50_5V_WARMUP":
		return lsn50Types
	case "SET_KIWI_INTERVAL", "ENABLE_KIWI_TEMP_HUMIDITY":
		return kiwiTypes
	case sdi12IdentifyKind:
		return []string{"DRAGINO_SDI12"}
	case deviceFlagsKind:
		return nil
	}
	return []string{valveType}
}

// requireCommandDevice is errCommandDeviceUnknown when kind's device is
// missing, soft-deleted or of another type.
func requireCommandDevice(ctx context.Context, q farmReadQueries, kind, eui string) error {
	var stored sql.NullString
	err := q.QueryRowContext(ctx, "SELECT type_id FROM devices WHERE UPPER(deveui)=? AND deleted_at IS NULL", eui).Scan(&stored)
	if errors.Is(err, sql.ErrNoRows) {
		return errCommandDeviceUnknown
	}
	if err != nil {
		return err
	}
	if types := commandDeviceTypes(kind); types != nil && !slices.Contains(types, stored.String) {
		return errCommandDeviceUnknown
	}
	return nil
}

// refuseUnknownDevice stores and publishes the terminal answer.
func (b *backend) refuseUnknownDevice(ctx context.Context, peer dispatchPeer, cmd, env jsvalue.Value, kind string, clock func() time.Time) error {
	ack := commandRefusal(cmd, env, kind, deviceNotFound, clock())
	ack.Set(jsvalue.Property("appliedSyncVersion", nullish(cmd.Get("appliedSyncVersion"))))
	return b.queueAndNotify(ctx, peer, commandAckMessage(peer.gateway, ack), clock)
}

// commandRefusal is the REJECTED_PERMANENT answer of a check in front of the
// writers, without a version. The aggregate fields are repeated exactly as
// they arrived, because the cloud compares them character by character. The
// kinds answerBound admits keep the admitted effect key and device, which
// their replay checks; the others are replayed by command ID alone.
func commandRefusal(cmd, env jsvalue.Value, kind, reason string, at time.Time) jsvalue.Value {
	p, str := jsvalue.Property, jsvalue.Str
	effect := jsvalue.Nil()
	if answeredByBound(kind) {
		effect = jsOrNull(env.Get("effectKey"))
	}
	device := upperTrim(jsOr(cmd.Get("deviceEui"), cmd.Get("device_eui"), cmd.Get("devEui"), str("")).MustString())
	return jsvalue.Obj(p("commandId", env.Get("commandId")), p("eventUuid", jsOrNull(cmd.Get("eventUuid"))),
		p("aggregateType", env.Get("aggregateType")), p("aggregateKey", env.Get("aggregateKey")),
		p("commandType", str(kind)), p("effectKey", effect), p("deviceEui", str(device)), p("result", str("REJECTED_PERMANENT")),
		p("reason", str(reason)), p("timestamp", str(valveISO(at))))
}
