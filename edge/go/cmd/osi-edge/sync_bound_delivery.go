package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"math/big"
	"strings"
	"time"

	"osi-edge/internal/jsvalue"
)

// A poll origin is supplied by the trusted recipient, never decoded from payload.
type boundPoll struct {
	peer    dispatchPeer
	trusted bool
	raw     jsvalue.Value
}

type boundDelivery struct {
	boundPoll
	id, kind, device, event, key string
	valve                        bool
	now                          time.Time
	seconds                      jsvalue.Value
}

var errNotAdmitted = errors.New("not admitted")
var errBoundMiss = errors.New("fresh delivery without a terminal answer")

type boundStop string

func (s boundStop) Error() string { return string(s) }

func boundSetting(kind string) string {
	switch kind {
	case "SET_LSN50_MODE":
		return "mode"
	case "SET_LSN50_INTERVAL", "SET_KIWI_INTERVAL":
		return "uplink_interval"
	case "SET_LSN50_INTERRUPT_MODE":
		return "interrupt_mode"
	case "SET_LSN50_5V_WARMUP":
		return "5v_warmup"
	case "ENABLE_KIWI_TEMP_HUMIDITY":
		return "temperature_humidity"
	case "SET_STREGA_INTERVAL":
		return "reporting_interval"
	case "SET_STREGA_MODEL":
		return "model"
	case "SET_STREGA_MAGNET_MODE":
		return "magnet_mode"
	}
	return ""
}

func boundAliases(obj jsvalue.Value, want string, names ...string) bool {
	for _, name := range names {
		if v := obj.Get(name); v.Kind != jsvalue.Undefined && !stationString(v, want) {
			return false
		}
	}
	return true
}

func (c boundDelivery) aliases(obj jsvalue.Value) bool {
	for _, name := range []string{"commandId", "command_id"} {
		if v := obj.Get(name); v.Kind != jsvalue.Undefined && !(deliveryInteger(v) && v.MustString() == c.id || stationString(v, c.id)) {
			return false
		}
	}
	for _, name := range []string{"commandType", "command_type"} {
		if v := obj.Get(name); v.Kind != jsvalue.Undefined && (v.Kind != jsvalue.String || upperTrim(v.MustString()) != c.kind) {
			return false
		}
	}
	return boundAliases(obj, c.device, "device_eui", "deviceEui", "devEui", "dev_eui", "device") &&
		boundAliases(obj, c.key, "effect_key", "effectKey") && boundAliases(obj, c.event, "eventUuid", "event_uuid") &&
		boundAliases(obj, c.peer.gateway, "gatewayDeviceEui", "gateway_device_eui", "leased_to_gateway")
}

func (c *boundDelivery) admit() error {
	cmd := c.raw
	get := cmd.Get
	if !c.trusted || c.peer.gateway == "" || cmd.Kind != jsvalue.Object {
		return boundStop("untrusted poll")
	}
	kind := commandFirst(get("commandType"), get("command_type"))
	if kind.Kind != jsvalue.String {
		return boundStop("missing type")
	}
	c.kind = upperTrim(kind.MustString())
	// These paths have no validated adapter here. In particular, station
	// unclaim cannot be passed to ordinary unclaim.
	switch c.kind {
	case "UC512_OPEN_FOR_DURATION":
		return boundStop("UC512 disabled")
	case "UNCLAIM_DEVICE":
		return boundStop("station validation required")
	case "VALVE_COMMAND", "OPEN_FOR_DURATION", "CLOSE", "CANCEL_VALVE_ACTUATION",
		"SET_STREGA_TIMED_ACTION", "SET_STREGA_PARTIAL_OPENING", "SET_STREGA_FLUSHING":
		c.valve = true
	default:
		if boundSetting(c.kind) == "" {
			return boundStop("outside ordinary set")
		}
	}
	id, event, key, data := commandFirst(get("commandId"), get("command_id")), get("eventUuid"), commandFirst(get("effectKey"), get("effect_key")), get("payload")
	if !deliveryInteger(id) || id.Num == 0 {
		return boundStop("invalid command number")
	}
	if event.Kind != jsvalue.String || !membershipZoneUUID.MatchString(event.MustString()) {
		return boundStop("invalid issuance")
	}
	if key.Kind != jsvalue.String || data.Kind != jsvalue.Object {
		return boundStop("missing outer key or payload")
	}
	device := commandFirst(data.Get("device_eui"), data.Get("deviceEui"), data.Get("devEui"))
	if device.Kind != jsvalue.String || !valveDispatchEUI.MatchString(device.MustString()) {
		return boundStop("invalid device")
	}
	c.id, c.event, c.key, c.device = id.MustString(), event.MustString(), key.MustString(), device.MustString()
	if !c.aliases(cmd) || !c.aliases(data) || !boundAliases(data, c.peer.gateway, "leasedToGateway") {
		return boundStop("identity alias conflict")
	}
	if action := commandFirst(data.Get("action"), data.Get("valveAction"), data.Get("valve_action")); action.Kind != jsvalue.Null && (action.Kind != jsvalue.String || !boundAliases(data, action.MustString(), "action", "valveAction", "valve_action")) {
		return boundStop("action alias conflict")
	}
	item, err := pendingEnvelope(cmd)
	if err != nil {
		return err
	}
	var passed jsvalue.Value
	guard := pendingGuard{loaded: true, gateway: c.peer.gateway, now: func() time.Time { return c.now }, pass: func(m jsvalue.Value) { passed = m }, refuse: func(jsvalue.Value) {}}
	if err := guard.admit(item); err != nil {
		return err
	}
	known := passed.Get("_commandTypeRecognized")
	if known.Kind != jsvalue.Boolean || !known.Bool {
		return boundStop("guard refused")
	}
	c.seconds = passed.Get("payload").Get("duration_seconds")
	switch c.kind {
	case "VALVE_COMMAND", "OPEN_FOR_DURATION", "CLOSE", "CANCEL_VALVE_ACTUATION":
		if c.key != "irrigation:manual:"+c.device+":cloud:"+c.event {
			return boundStop("unbound manual")
		}
	case "SET_STREGA_TIMED_ACTION", "SET_STREGA_PARTIAL_OPENING", "SET_STREGA_FLUSHING":
		// The family validator checks UUID syntax, not which issuance it names.
		issuance := c.key[strings.LastIndexByte(c.key, ':')+1:]
		if issuance != c.event || actionEffectKey(item.Get("_pendingCommandEnvelope"), c.kind, known) != c.key {
			return boundStop("unbound action")
		}
	default:
		version, ok := new(big.Int).SetString(strings.ReplaceAll(c.event, "-", ""), 16)
		if !ok || c.key != "config:"+c.device+":"+boundSetting(c.kind)+":"+version.String() {
			return boundStop("unbound config")
		}
	}
	return nil
}

// answerBoundDelivery is called by dispatchPolledItem for the bound kinds.
// Even a genuine miss returns an error and grants no authority to send.
// Never publish a speculative ACK. A changed peer or account generation of a
// dispatched command returns errCommandPeerChanged, which stops the poll.
func (b *backend) answerBoundDelivery(ctx context.Context, poll boundPoll, now time.Time) (jsvalue.Value, error) {
	_, ack, err := b.answerBound(ctx, poll, now)
	return ack, err
}

// answerBound is answerBoundDelivery that also returns the admitted delivery,
// whose effect key and canonical device a settings writer stores after a
// fresh miss (G4 in edge/contracts/dispatch-inventory.json).
func (b *backend) answerBound(ctx context.Context, poll boundPoll, now time.Time) (c boundDelivery, ack jsvalue.Value, err error) {
	c = boundDelivery{boundPoll: poll, now: now}
	defer func() {
		if err != nil {
			ack = jsvalue.Nil()
			var stop boundStop
			switch {
			case errors.As(err, &stop):
				log.Printf("ordinary command=%s stopped: %s", c.id, stop)
			case errors.Is(err, errCommandPeerChanged):
				log.Printf("ordinary command=%s stopped: %v", c.id, err)
			case errors.Is(err, errBoundMiss):
				log.Printf("ordinary command=%s fresh miss", c.id)
			default:
				log.Printf("ordinary command=%s transaction or conversion fault", c.id)
			}
		}
	}()
	defer jsvalue.CatchConversion(&err)
	if e := c.admit(); e != nil {
		return c, ack, fmt.Errorf("%w: %w", errNotAdmitted, e)
	}
	b.writes.RLock()
	defer b.writes.RUnlock()
	d := &b.outboxDelivery
	d.mu.Lock()
	defer d.mu.Unlock()
	current, e := readRefreshTarget(ctx, b.db)
	if e != nil {
		return c, ack, e
	}
	if dispatchPeerOf(current) != c.peer || d.commandPeer != (dispatchPeer{}) && d.commandPeer != c.peer {
		return c, ack, boundStop("poll peer changed")
	}
	err = b.db.withImmediateTx(ctx, func(tx *farmConn) error {
		var fault error
		ack, fault = c.decide(ctx, tx)
		if fault != nil {
			return fault
		}
		// Ignore/redirect triggers must not let an unqueued candidate escape.
		var count, matching int
		if e := tx.QueryRowContext(ctx, `SELECT count(*),count(CASE WHEN payload_json=? THEN 1 END)
 FROM command_ack_outbox WHERE command_id=? AND delivered_at IS NULL`, rainJSON(ack), c.id).Scan(&count, &matching); e != nil {
			return e
		}
		if count != 1 || matching != 1 {
			return boundStop("queue postcondition")
		}
		return nil
	})
	if err == nil {
		d.commandPeer = c.peer
	}
	return c, ack, err
}
