package main

import (
	"math"
	"sync"
	"time"
	"unicode/utf16"

	"osi-edge/internal/jsvalue"
)

// edgeErrorCounts is global.error_counts as Record Error keeps it
// (osi-health-helper recordError): the total and the last error, {at (epoch
// ms), src, message (its first 120 UTF-16 units)}. Go fills it from the
// errors its timer runner and its ingest worker already receive and log; it
// adds no catch of its own.
type edgeErrorCounts struct {
	mu    sync.Mutex
	total float64
	last  jsvalue.Value
}

func (c *edgeErrorCounts) record(src string, err error, now time.Time) {
	if err == nil {
		return
	}
	message := err.Error()
	if message == "" {
		message = "unknown error"
	}
	if units := utf16.Encode([]rune(message)); len(units) > 120 {
		message = string(utf16.Decode(units[:120]))
	}
	if src == "" {
		src = "unknown"
	}
	p := jsvalue.Property
	c.mu.Lock()
	defer c.mu.Unlock()
	c.total++
	c.last = jsvalue.Obj(p("at", jsvalue.Num(float64(now.UnixMilli()))), p("src", jsvalue.Str(src)), p("message", jsvalue.Str(message)))
}

// value is the global as Node-RED holds it: absent until the first error.
func (c *edgeErrorCounts) value() jsvalue.Value {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.total == 0 {
		return jsvalue.Value{}
	}
	p := jsvalue.Property
	last := c.last
	return jsvalue.Obj(p("total", jsvalue.Num(c.total)), p("last", jsvalue.Obj(p("at", last.Get("at")), p("src", last.Get("src")), p("message", last.Get("message")))))
}

// globals is the part of the Node-RED global context Go keeps: error_counts.
func (c *edgeErrorCounts) globals() jsvalue.Value {
	globals := jsvalue.Obj()
	if counts := c.value(); counts.Kind == jsvalue.Object {
		globals.Set(jsvalue.Property("error_counts", counts))
	}
	return globals
}

// heartbeatErrors is refreshGlobal's error meta: errors_total and
// errors_last_at, null before the first error.
type heartbeatErrors struct{ total, lastAt jsvalue.Value }

func (e heartbeatErrors) fields() (jsvalue.Value, jsvalue.Value) {
	total, last := e.total, e.lastAt
	if total.Kind != jsvalue.Number {
		total = jsvalue.Nil()
	}
	if last.Kind != jsvalue.Number {
		last = jsvalue.Nil()
	}
	return total, last
}

// heartbeat reads the counts once, as refreshGlobal does at its start.
func (c *edgeErrorCounts) heartbeat() heartbeatErrors {
	counts := c.value()
	if counts.Kind != jsvalue.Object {
		return heartbeatErrors{}
	}
	return heartbeatErrors{total: counts.Get("total"), lastAt: counts.Get("last").Get("at")}
}

// positiveCount is Number.isFinite(n) && n > 0.
func positiveCount(n jsvalue.Value) bool {
	return n.Kind == jsvalue.Number && n.Num > 0 && !math.IsInf(n.Num, 0)
}
