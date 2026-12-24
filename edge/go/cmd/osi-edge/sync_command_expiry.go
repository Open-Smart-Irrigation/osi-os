package main

import (
	"errors"
	"time"

	"osi-edge/internal/jsdate"
	"osi-edge/internal/jsvalue"
)

// valveCommandExpiry computes only the candidate from osi-command-ledger.
// A terminal candidate can apply only after both delivery and effect replay
// miss. The caller supplies a normalized type and the clock text to parse.
func valveCommandExpiry(envelope jsvalue.Value, kind, now string) (decision jsvalue.Value, err error) {
	switch kind {
	case "SET_STREGA_TIMED_ACTION", "SET_STREGA_PARTIAL_OPENING", "SET_STREGA_FLUSHING",
		"OPEN_FOR_DURATION", "UC512_OPEN_FOR_DURATION", "VALVE_COMMAND":
	default:
		return jsvalue.Nil(), nil
	}
	supplied := commandExpiries(envelope)
	if len(supplied) == 0 {
		return jsvalue.Nil(), nil
	}
	p, str := jsvalue.Property, jsvalue.Str
	var expiry time.Time
	for i, v := range supplied {
		at, ok := parseCommandExpiry(v)
		if !ok || (i > 0 && at.UnixMilli() != expiry.UnixMilli()) {
			return jsvalue.Obj(p("result", str("REJECTED_PERMANENT")), p("reason", str("invalid_expires_at")), p("expiresAt", jsvalue.Nil()), p("terminal", jsvalue.Bool(true))), nil
		}
		expiry = at
	}
	clock, ok := jsdate.Parse(now, dailyScheduleLocation())
	if !ok {
		return jsvalue.Nil(), errors.New("invalid_runtime_clock")
	}
	return jsvalue.Obj(p("result", str("EXPIRED")), p("reason", str("effect_expired")), p("expiresAt", str(jsdate.ISOString(expiry))), p("terminal", jsvalue.Bool(expiry.UnixMilli() <= clock.UnixMilli()))), nil
}

// commandExpiries returns the sender's expiry fields that are neither null nor
// blank text. Any other value counts and is refused by parseCommandExpiry, also
// one that 0.9 turns into blank text, such as []. The payload's decide, as in
// 0.9, whose splitters drop the delivery's (sync-pending-split). The delivery's
// count only when the payload has none and are never compared with the
// payload's: the cloud's database rounds them, so the two can differ by a
// millisecond.
func commandExpiries(envelope jsvalue.Value) []jsvalue.Value {
	for _, from := range []jsvalue.Value{envelope.Get("payload"), envelope} {
		if from.Kind != jsvalue.Object {
			continue
		}
		var supplied []jsvalue.Value
		for _, v := range []jsvalue.Value{from.Get("expires_at"), from.Get("expiresAt")} {
			switch {
			case v.Kind == jsvalue.Null, v.Kind == jsvalue.Undefined,
				v.Kind == jsvalue.String && jsvalue.Trim(v.MustString()) == "":
			default:
				supplied = append(supplied, v)
			}
		}
		if len(supplied) > 0 {
			return supplied
		}
	}
	return nil
}

// parseCommandExpiry is the one reading of a sender's expiry, from the ledger
// fence to the enqueue call: new Date, which reads a time without a zone in the
// process's zone. An instant after the year 9999 is refused, since stored times
// have a four-digit year. Only text is read: 0.9's fence takes the number 2030
// for the year and its reservation for 2030 ms after 1970 (dispatch.js:25-35),
// which refuses it.
func parseCommandExpiry(v jsvalue.Value) (time.Time, bool) {
	if v.Kind != jsvalue.String {
		return time.Time{}, false
	}
	at, ok := jsdate.Parse(jsvalue.Trim(v.MustString()), dailyScheduleLocation())
	return at, ok && at.UTC().Year() <= 9999
}
