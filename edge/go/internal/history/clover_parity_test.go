package history

import (
	"math"
	"testing"

	"osi-edge/internal/jsvalue"
)

func TestCloverParityDeviceDataPayload(t *testing.T) {
	base := []jsvalue.Field{
		jsvalue.Property("id", jsvalue.Num(7)),
		jsvalue.Property("deveui", jsvalue.Str("A840410000000001")),
		jsvalue.Property("recorded_at", jsvalue.Str("2025-01-02T03:04:05.000Z")),
		jsvalue.Property("swt_1", jsvalue.Nil()),
	}
	want, err := HashHistoryRow("device_data", "DEVICE_DATA|G|7", jsvalue.Obj(base...))
	if err != nil {
		t.Fatal(err)
	}
	null := jsvalue.Nil()
	for i, c := range []struct {
		ratio, category jsvalue.Value
		kept            string
	}{
		{jsvalue.Num(0), null, "clover_gwc_mass_ratio"},
		{jsvalue.Num(0.3), jsvalue.Value{}, "clover_gwc_mass_ratio"},
		{null, jsvalue.Str("Dry"), "clover_gwc_category"},
		{null, jsvalue.Str("Wet"), "clover_gwc_category"},
		{null, null, ""},
		{jsvalue.Num(0.3), jsvalue.Str("Dry"), ""},
		{jsvalue.Num(-0.1), null, ""},
		{jsvalue.Num(math.Inf(1)), null, ""},
		{jsvalue.Num(math.NaN()), null, ""},
		{jsvalue.Str("0.3"), null, ""},
		{null, jsvalue.Str("dry"), ""},
	} {
		row := jsvalue.Obj(append(append([]jsvalue.Field{}, base...),
			jsvalue.Property("uplink_key", jsvalue.Str("local")),
			jsvalue.Property("clover_gwc_mass_ratio", c.ratio),
			jsvalue.Property("clover_gwc_category", c.category))...)
		payload := DeviceDataPayload(row)
		if payload.Get("uplink_key").Kind != jsvalue.Undefined {
			t.Errorf("case %d: uplink_key left the gateway", i)
		}
		for _, name := range []string{"clover_gwc_mass_ratio", "clover_gwc_category"} {
			if present := payload.Get(name).Kind != jsvalue.Undefined; present != (name == c.kept) {
				t.Errorf("case %d: %s present = %v", i, name, present)
			}
		}
		if len(payload.Fields) != len(base)+min(len(c.kept), 1) {
			t.Errorf("case %d: %d payload fields", i, len(payload.Fields))
		}
		if got, err := HashHistoryRow("device_data", "DEVICE_DATA|G|7", payload); err != nil || got != want {
			t.Errorf("case %d: v1 hash = %s, %v; want %s", i, got, err, want)
		}
	}
}
