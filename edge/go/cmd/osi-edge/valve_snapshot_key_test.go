package main

import (
	"testing"

	"osi-edge/internal/jsvalue"
)

func bufferValue(data []byte) jsvalue.Value {
	list := make([]jsvalue.Value, len(data))
	for i, b := range data {
		list[i] = jsvalue.Num(float64(b))
	}
	return jsvalue.Obj(jsvalue.Property("type", jsvalue.Str("Buffer")), jsvalue.Property("data", jsvalue.Arr(list...)))
}

// parsePending's key.slice(prefix length), then String(...).toUpperCase().
func TestPendingPlanDevice(t *testing.T) {
	for _, c := range []struct {
		name string
		key  jsvalue.Value
		want string
	}{
		{"ordinary", jsvalue.Str("valve_snapshot_pending:a840410000000001"), "A840410000000001"},
		{"upper-case prefix", jsvalue.Str("VALVE_SNAPSHOT_PENDING:0840410000000021"), "0840410000000021"},
		{"wildcard prefix", jsvalue.Str("valveXsnapshotXpending:0840410000000021"), "0840410000000021"},
		{"blob", bufferValue([]byte("valve_snapshot_pending:a840410000000024")), "A840410000000024"},
		{"blob invalid utf-8", bufferValue(append([]byte("valve_snapshot_pending:a"), 0xff)), "A�"},
		{"astral before cut", jsvalue.Str("valve_snapshot_pending\U0001F600a1"), "�A1"},
		{"prefix only", jsvalue.Str("valve_snapshot_pending:"), ""},
	} {
		if got := pendingPlanDevice(c.key); got != c.want {
			t.Errorf("%s: pendingPlanDevice = %q, want %q", c.name, got, c.want)
		}
	}
}
