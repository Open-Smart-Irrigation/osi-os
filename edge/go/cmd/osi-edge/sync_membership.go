package main

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"osi-edge/internal/jsvalue"
)

// The lifecycle adapter takes a requested device version, not an exact
// base. The weather replacement uses its own versioned assignment set.
type membershipDelivery struct {
	env, version, zoneID, zoneUUID jsvalue.Value
	at                             time.Time
	gateway                        string
	zones                          []string
	failure                        error
}

func (c localDelivery) primaryMembership() bool {
	return c.kind == "ASSIGN_DEVICE_TO_ZONE" || c.kind == "REMOVE_DEVICE_FROM_ZONE"
}

// In lifecycle receipts device_eui identifies the device. Weather receipts
// use the gateway. Neither family deduplicates by effect key alone.
func (c localDelivery) ledgerEUI() string {
	if c.primaryMembership() {
		if c.key != "" {
			return c.key
		}
		return "UNKNOWN"
	}
	return c.gateway
}

func (c *localDelivery) bindMembership() bool {
	if !c.primaryMembership() {
		return c.bindWeatherMembership()
	}
	m := c.membership
	field := func(a, b string) jsvalue.Value {
		if v := c.payload.Get(a); v.Kind != jsvalue.Undefined {
			return v
		}
		if v := c.payload.Get(b); v.Kind != jsvalue.Undefined {
			return v
		}
		return m.env.Get(a)
	}
	m.at, _ = time.Parse(time.RFC3339Nano, c.stamp)
	m.zoneID = field("zoneId", "zone_id")
	m.zoneUUID = field("zoneUuid", "zone_uuid")
	device := commandFirst(field("deviceEui", "device_eui"), field("devEui", "dev_eui"))
	c.key = upperTrim(dispatchText(device))
	m.gateway = commandFirst(field("gatewayDeviceEui", "gateway_device_eui"), jsvalue.Str(c.gateway)).MustString()
	c.effect = dispatchText(m.env.Get("effectKey"))
	v := nullish(field("appliedSyncVersion", "applied_sync_version"))
	if v.Kind == jsvalue.Null {
		v = nullish(field("syncVersion", "sync_version"))
	}
	if v.Kind != jsvalue.Null {
		v = jsvalue.Num(v.MustNumber())
		if !deliveryInteger(v) {
			return false
		}
	}
	m.version = v
	return true
}

// zoneByRef gives an explicit zoneId priority, including a null one.
// A nonnumeric reference is the stored UUID, never a partial decimal ID.
func (m *membershipDelivery) target(ctx context.Context, tx *farmConn) (float64, error) {
	ref := m.zoneID
	if ref.Kind == jsvalue.Undefined {
		ref = m.zoneUUID
	}
	if ref.Kind == jsvalue.Object {
		if id := ref.Get("id"); nullish(id).Kind != jsvalue.Null {
			return id.MustNumber(), nil
		}
		ref = commandFirst(ref.Get("zone_uuid"), ref.Get("zoneUuid"))
	}
	text := dispatchText(ref)
	if text == "" {
		return 0, sql.ErrNoRows
	}
	if strings.Trim(text, "0123456789") == "" {
		return jsvalue.Str(text).MustNumber(), nil
	}
	var id int64
	err := tx.QueryRowContext(ctx, "SELECT id FROM irrigation_zones WHERE zone_uuid=? AND deleted_at IS NULL", text).Scan(&id)
	return float64(id), err
}

func (m *membershipDelivery) checkRemoval(ctx context.Context, tx *farmConn, d membershipDevice) error {
	missing := scheduleRefusal(404, "device_not_found", "device is not assigned to this zone")
	if nullish(m.zoneID).Kind != jsvalue.Null && m.zoneID.MustNumber() != d.zone.number() {
		return missing
	}
	if nullish(m.zoneUUID).Kind != jsvalue.Null {
		var uuid storedValue
		err := tx.QueryRowContext(ctx, "SELECT zone_uuid FROM irrigation_zones WHERE id=?", d.zone.arg()).Scan(&uuid)
		if errors.Is(err, sql.ErrNoRows) {
			return missing
		}
		if err != nil {
			return err
		}
		if uuid.orString("null") != m.zoneUUID.MustString() {
			return missing
		}
	}
	return nil
}

func (c localDelivery) applyPrimaryMembership(ctx context.Context, tx *farmConn, held map[string]struct{}) (jsvalue.Value, error) {
	m := c.membership
	if m.failure != nil {
		status, _, code := membershipError(m.failure)
		if status >= 400 && status < 500 {
			return c.membershipAck("REJECTED_PERMANENT", "NACKED", code), nil
		}
		// Never put a raw database or driver error on the wire.
		return c.membershipAck("FAILED_RETRYABLE", "FAILED_RETRYABLE", code), nil
	}
	if c.key == "" || len(jsvalue.Str(c.key).Text) > 64 {
		return jsvalue.Value{}, scheduleRefusal(422, "invalid_device_eui", "device_eui is required")
	}
	if upperTrim(m.gateway) != c.gateway {
		return jsvalue.Value{}, scheduleRefusal(409, "gateway_mismatch", "command gateway does not match this gateway")
	}
	change := zoneMembership{cloud: m, assign: c.kind == "ASSIGN_DEVICE_TO_ZONE", eui: c.key, gateway: m.gateway}
	if change.assign {
		id, err := m.target(ctx, tx)
		// Discovery can find no destination. Classify the device version
		// before deciding whether that means conflict or zone_not_found.
		change.missingTarget = errors.Is(err, sql.ErrNoRows)
		if err != nil && !change.missingTarget {
			return jsvalue.Value{}, err
		}
		change.zoneID = id
	}
	if _, err := applyZoneMembership(ctx, tx, change, held); err != nil {
		return jsvalue.Value{}, err
	}
	return c.membershipAck("APPLIED", "ACKED", ""), nil
}

func (c localDelivery) membershipAck(result, status, reason string) jsvalue.Value {
	m := c.membership
	p, s := jsvalue.Property, jsvalue.Str
	key := m.env.Get("aggregateKey")
	if nullish(key).Kind == jsvalue.Null {
		key = commandFirst(c.payload.Get("deviceEui"), c.payload.Get("device_eui"), c.payload.Get("devEui"), c.payload.Get("dev_eui"), m.zoneUUID)
	}
	detail := jsvalue.Nil()
	if reason != "" {
		detail = s(reason)
	}
	return jsvalue.Obj(p("commandId", jsvalue.Num(float64(c.id))), p("eventUuid", nullish(m.env.Get("eventUuid"))),
		p("aggregateType", nullish(m.env.Get("aggregateType"))), p("aggregateKey", key), p("commandType", s(c.kind)),
		p("status", s(status)), p("result", s(result)), p("appliedAt", s(c.stamp)), p("requestedSyncVersion", m.version),
		p("appliedSyncVersion", m.version), p("duplicate", jsvalue.Bool(false)), p("reason", detail), p("detail", detail))
}
