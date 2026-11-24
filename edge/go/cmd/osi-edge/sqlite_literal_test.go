package main

import (
	"fmt"
	"math"
	"testing"
)

// Review confirm-ld113: values the flows embed as SQL literals, on this
// build's long double (the x86 oracle's bits on amd64).
func TestSQLiteNumberLiteral(t *testing.T) {
	if got := sqliteNumberLiteral(float64(485)); got != int64(485) {
		t.Errorf("485 -> %#v", got)
	}
	if got := sqliteNumberLiteral(float64(-30)); got != int64(-30) {
		t.Errorf("-30 -> %#v", got)
	}
	if got := sqliteNumberLiteral(nil); got != nil {
		t.Errorf("nil -> %#v", got)
	}
	cases := map[float64][2]string{
		4.352696532970292e-40:   {"37c2f56b377cae16", "37c2f56b377cae15"}, // daily threshold probe
		1.8230333467945457e+123: {"59860fe43021d256", "59860fe43021d256"}, // integral, exponent spelling
		-61831.86851429741:      {"c0ee30fbcade7ef0", "c0ee30fbcade7eef"},
	}
	for n, want := range cases {
		got, ok := sqliteNumberLiteral(n).(float64)
		if !ok {
			t.Fatalf("%v not bound as REAL", n)
		}
		expect := want[0]
		if sqliteLongDoubleBits == 113 {
			expect = want[1]
		}
		if bits := fmt.Sprintf("%016x", math.Float64bits(got)); bits != expect {
			t.Errorf("%v -> %s, want %s", n, bits, expect)
		}
	}
}
