package ingest

import (
	"time"

	"osi-edge/internal/jsdate"
	"osi-edge/internal/jsvalue"
)

// EventTime models new Date(value) for timestamps carried by uplinks.
func EventTime(value jsvalue.Value) (time.Time, bool) {
	switch value.Kind {
	case jsvalue.String, jsvalue.Array:
		if value.StringThrows() {
			return time.Time{}, false
		}
		return jsdate.Parse(value.ToString(), nil)
	default:
		return jsdate.FromMilliseconds(value.ToNumber())
	}
}
