package main

import (
	"errors"
	"math"
	"strings"
	"time"

	"osi-edge/internal/jsvalue"
)

// Only recognition and requires_duration from cmd-type-registry at 86d3e16c.
// Membership confers no authority to execute a command.
var pendingRequiresDuration = map[string]bool{
	"ASSIGN_DEVICE_TO_ZONE":               false,
	"CANCEL_VALVE_ACTUATION":              false,
	"CLOSE":                               false,
	"DELETE_USER_PLOT_ASSIGNMENT":         false,
	"DELETE_USER_ZONE_ASSIGNMENT":         false,
	"DELETE_VALVE_SCHEDULE":               false,
	"DELETE_WATERMARK_CALIBRATION":        false,
	"DELETE_ZONE":                         false,
	"ENABLE_KIWI_TEMP_HUMIDITY":           false,
	"FORCE_EDGE_SYNC":                     false,
	"OPEN_FOR_DURATION":                   true,
	"PAUSE_IRRIGATION_POLICY":             false,
	"REBOOT":                              false,
	"REBOOT_DEVICE":                       false,
	"REGISTER_DEVICE":                     false,
	"REMOVE_DEVICE_FROM_ZONE":             false,
	"RESEND_VALVE_PLAN":                   false,
	"RESET_SCOPED_USER_PASSWORD":          false,
	"RETRY_IRRIGATION_VALVE":              false,
	"SET_CHAMELEON_CONFIG":                false,
	"SET_FAN":                             false,
	"SET_KIWI_INTERVAL":                   false,
	"SET_LSN50_5V_WARMUP":                 false,
	"SET_LSN50_INTERRUPT_MODE":            false,
	"SET_LSN50_INTERVAL":                  false,
	"SET_LSN50_MODE":                      false,
	"SET_SDI12_IDENTIFY":                  false,
	"SET_STREGA_FLUSHING":                 false,
	"SET_STREGA_INTERVAL":                 false,
	"SET_STREGA_MAGNET_MODE":              false,
	"SET_STREGA_MODEL":                    false,
	"SET_STREGA_PARTIAL_OPENING":          false,
	"SET_STREGA_TIMED_ACTION":             true,
	"SET_VALVE_SCHEDULER_STATUS":          false,
	"SET_WATERMARK_CALIBRATION":           false,
	"SYNC_LINKED_AUTH":                    false,
	"UC512_OPEN_FOR_DURATION":             true,
	"UNCLAIM_DEVICE":                      false,
	"UPDATE_SCHEDULE":                     false,
	"UPSERT_DEVICE_FLAGS":                 false,
	"UPSERT_DEVICE_INSTALLATION_LOCATION": false,
	"UPSERT_DEVICE_NAME":                  false,
	"UPSERT_DEVICE_RADIO_CONFIGURATION":   false,
	"UPSERT_DEVICE_SOIL_DEPTHS":           false,
	"UPSERT_IRRIGATION_POLICY":            false,
	"UPSERT_JOURNAL_CUSTOM_VOCAB":         false,
	"UPSERT_JOURNAL_ENTRY":                false,
	"UPSERT_JOURNAL_ENTRY_BATCH":          false,
	"UPSERT_JOURNAL_PLOT":                 false,
	"UPSERT_JOURNAL_PLOT_GROUP":           false,
	"UPSERT_SCHEDULE":                     false,
	"UPSERT_SCOPED_USER":                  false,
	"UPSERT_USER_PLOT_ASSIGNMENT":         false,
	"UPSERT_USER_ZONE_ASSIGNMENT":         false,
	"UPSERT_VALVE_SCHEDULE":               false,
	"UPSERT_VALVE_SETTINGS":               false,
	"UPSERT_ZONE":                         false,
	"UPSERT_ZONE_CONFIG":                  false,
	"UPSERT_ZONE_LOCATION":                false,
	"UPSERT_ZONE_NAME":                    false,
	"VALVE_COMMAND":                       true,
	"VOID_JOURNAL_ENTRY":                  false,
}

type pendingGuard struct {
	loaded       bool
	gateway      string
	now          func() time.Time
	pass, refuse func(jsvalue.Value)
}

func (g pendingGuard) entry(kind string) (duration, known bool) {
	if !g.loaded {
		switch kind {
		case "UPSERT_DEVICE_INSTALLATION_LOCATION", "UPSERT_DEVICE_RADIO_CONFIGURATION", "UPSERT_JOURNAL_ENTRY_BATCH":
			return false, false
		}
	}
	duration, known = pendingRequiresDuration[kind]
	return
}

// Mirror the flow's short-circuit order. A truthy seconds string wins before
// conversion, while a minute alias is multiplied before testing truthiness.
func pendingSeconds(cmd jsvalue.Value, timed bool) float64 {
	v := cmd.Get("duration_seconds")
	if !v.Truthy() {
		v = jsvalue.Num(cmd.Get("durationMinutes").OrEmpty().MustNumber() * 60)
		if !v.Truthy() {
			v = jsvalue.Num(cmd.Get("duration_minutes").OrEmpty().MustNumber() * 60)
		}
	}
	seconds := v.MustNumber()
	unit := upperTrim(cmd.Get("unit").OrEmpty().MustString())
	if timed && (seconds == 0 || math.IsNaN(seconds)) {
		scale := map[string]float64{"SECONDS": 1, "MINUTES": 60, "HOURS": 3600}[unit]
		if scale != 0 {
			amount := cmd.Get("amount").MustNumber()
			if amount >= 1 && amount <= 255 && math.Trunc(amount) == amount {
				return amount * scale
			}
		}
	}
	return seconds
}

// Called explicitly with a disposable poll item. Output one carries the
// recognition bit on the message. Output two carries an object ACK.
func (g pendingGuard) admit(item jsvalue.Value) (err error) {
	if item.Kind != jsvalue.Object || g.now == nil || g.pass == nil || g.refuse == nil {
		return errors.New("missing pending guard input or recorder")
	}
	defer jsvalue.CatchConversion(&err)
	cmd := editCopy(item)
	get, p, str := cmd.Get, jsvalue.Property, jsvalue.Str
	kind := upperTrim(commandFirst(get("command_type"), get("commandType"), get("action")).OrEmpty().MustString())
	cmd.Set(p("command_type", str(kind)))
	reject := func(reason string) error {
		id := get("command_id")
		if nullish(id).Kind == jsvalue.Null {
			id = get("commandId")
		}
		device := upperTrim(commandFirst(get("device_eui"), get("deviceEui"), get("devEui")).OrEmpty().MustString())
		if nullish(id).Kind == jsvalue.Null || (id.Kind == jsvalue.String && len(id.Text) == 0) {
			return nil
		}
		gateway := g.gateway
		if gateway == "" {
			gateway = "UNKNOWN"
		}
		ack := jsvalue.Obj(p("commandId", id), p("eventUuid", commandFirst(get("eventUuid"))), p("aggregateType", commandFirst(get("aggregateType"))),
			p("aggregateKey", commandFirst(get("aggregateKey"))), p("appliedSyncVersion", nullish(get("appliedSyncVersion"))),
			p("commandType", commandFirst(str(kind))), p("effectKey", commandFirst(get("effectKey"), get("effect_key"))), p("deviceEui", commandFirst(str(device))),
			p("result", str("REJECTED_PERMANENT")), p("reason", str(reason)), p("timestamp", str(valveISO(g.now()))))
		g.refuse(jsvalue.Obj(p("topic", str("devices/"+upperTrim(gateway)+"/command_ack")), p("payload", ack), p("qos", jsvalue.Num(1))))
		return nil
	}
	if kind == "OPEN" {
		return reject("indefinite_open_not_allowed")
	}
	duration, known := g.entry(kind)
	if !known {
		if strings.Contains("_"+kind+"_", "_JOURNAL_") {
			g.pass(jsvalue.Obj(p("payload", cmd)))
			return nil
		}
		if !g.loaded {
			return nil
		}
		return reject("unknown_command_type")
	}
	timed := kind == "SET_STREGA_TIMED_ACTION"
	if kind == "VALVE_COMMAND" && upperTrim(get("action").OrEmpty().MustString()) != "OPEN_FOR_DURATION" ||
		timed && upperTrim(commandFirst(get("action"), get("valveAction")).OrEmpty().MustString()) != "OPEN" {
		return reject("valve_action_not_allowed")
	}
	if duration {
		seconds := pendingSeconds(cmd, timed)
		if math.IsNaN(seconds) || math.IsInf(seconds, 0) || seconds <= 0 {
			return reject("missing_or_invalid_duration")
		}
		if (timed || kind == "VALVE_COMMAND") && math.Ceil(seconds/60) > 255 {
			return reject("duration_out_of_range")
		}
		cmd.Set(p("duration_seconds", jsvalue.Num(seconds)))
	}
	g.pass(jsvalue.Obj(p("payload", cmd), p("_commandTypeRecognized", jsvalue.Bool(true))))
	return nil
}
