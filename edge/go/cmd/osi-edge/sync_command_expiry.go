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
func valveCommandExpiry(envelope jsvalue.Value, kind, now string, loc *time.Location) (decision jsvalue.Value, err error) {
	switch kind {
	case "SET_STREGA_TIMED_ACTION", "SET_STREGA_PARTIAL_OPENING", "SET_STREGA_FLUSHING",
		"OPEN_FOR_DURATION", "UC512_OPEN_FOR_DURATION", "VALVE_COMMAND":
	default:
		return jsvalue.Nil(), nil
	}
	defer jsvalue.CatchConversion(&err)
	payload := envelope.Get("payload")
	if payload.Kind != jsvalue.Object {
		payload = jsvalue.Obj()
	}

	// Both splitters preserve payload expiry but omit outer expiry from the
	// protected envelope. The delivery lease is independent of effect expiry.
	var supplied []string
	for _, v := range []jsvalue.Value{envelope.Get("expiresAt"), envelope.Get("expires_at"), payload.Get("expiresAt"), payload.Get("expires_at")} {
		if v.Kind == jsvalue.Null || v.Kind == jsvalue.Undefined {
			continue
		}
		if text := jsvalue.Trim(v.MustString()); text != "" {
			supplied = append(supplied, text)
		}
	}
	if len(supplied) == 0 {
		return jsvalue.Nil(), nil
	}
	if loc == nil {
		loc = time.UTC
	}
	p, str := jsvalue.Property, jsvalue.Str
	var expiry time.Time
	for i, text := range supplied {
		at, ok := jsdate.Parse(text, loc)
		if !ok || (i > 0 && at.UnixMilli() != expiry.UnixMilli()) {
			return jsvalue.Obj(p("result", str("REJECTED_PERMANENT")), p("reason", str("invalid_expires_at")), p("expiresAt", jsvalue.Nil()), p("terminal", jsvalue.Bool(true))), nil
		}
		expiry = at
	}
	clock, ok := jsdate.Parse(now, loc)
	if !ok {
		return jsvalue.Nil(), errors.New("invalid_runtime_clock")
	}
	return jsvalue.Obj(p("result", str("EXPIRED")), p("reason", str("effect_expired")), p("expiresAt", str(jsdate.ISOString(expiry))), p("terminal", jsvalue.Bool(expiry.UnixMilli() <= clock.UnixMilli()))), nil
}
