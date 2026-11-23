package main

import (
	"testing"
)

func TestDailyScheduleCronosDates(t *testing.T) {
	// Node-RED's CronosExpression.parse("00 06 * * *") on Node 20.18.3.
	for _, tc := range []struct{ zone, after, want string }{
		{"Europe/Zurich", "2026-03-28T05:00:00Z", "2026-03-29T04:00:00Z"},
		{"Europe/Zurich", "2026-03-29T01:30:00Z", "2026-03-29T04:00:00Z"},
		{"Europe/Zurich", "2026-03-29T04:00:00Z", "2026-03-30T04:00:00Z"},
		{"Europe/Zurich", "2026-10-24T04:00:00Z", "2026-10-25T05:00:00Z"},
		{"Europe/Zurich", "2026-10-25T01:30:00Z", "2026-10-25T05:00:00Z"},
		{"Europe/Zurich", "2026-10-25T05:00:00Z", "2026-10-26T05:00:00Z"},
		{"Africa/Kampala", "2026-03-28T05:00:00Z", "2026-03-29T03:00:00Z"},
		{"Africa/Kampala", "2026-03-29T01:30:00Z", "2026-03-29T03:00:00Z"},
		{"Africa/Kampala", "2026-03-29T04:00:00Z", "2026-03-30T03:00:00Z"},
		{"Africa/Kampala", "2026-10-24T04:00:00Z", "2026-10-25T03:00:00Z"},
		{"Africa/Kampala", "2026-10-25T01:30:00Z", "2026-10-25T03:00:00Z"},
		{"Africa/Kampala", "2026-10-25T05:00:00Z", "2026-10-26T03:00:00Z"},
		{"CET-1CEST,M3.5.0,M10.5.0/3", "2026-03-29T01:30:00Z", "2026-03-29T04:00:00Z"},
		{"CET-1CEST,M3.5.0,M10.5.0/3", "2026-10-25T01:30:00Z", "2026-10-25T05:00:00Z"},
		{"EAT-3", "2026-10-25T01:30:00Z", "2026-10-25T03:00:00Z"},
		// Synthetic transitions within the 06:00 cron's own hour.
		{"CET-1CEST,M3.5.0/6,M10.5.0/7", "2026-03-29T04:30:00Z", "2026-03-29T05:00:00Z"},
		{"CET-1CEST,M3.5.0/6,M10.5.0/7", "2026-10-25T03:30:00Z", "2026-10-25T04:00:00Z"},
		{"CET-1CEST,M3.5.0/6,M10.5.0/7", "2026-10-25T04:30:00Z", "2026-10-26T05:00:00Z"},
	} {
		t.Run(tc.zone+"/"+tc.after, func(t *testing.T) {
			at := valveInstant(tc.after)
			got := nextDailyScheduleIn(at, dailyNamedLocation(tc.zone))
			if want := valveInstant(tc.want); !got.Equal(want) {
				t.Errorf("next occurrence = %v, want %v", got, want)
			}
		})
	}
}

func TestScheduleFireAtMatchesDateParse(t *testing.T) {
	loc := dailyNamedLocation("Europe/Zurich")
	for _, tc := range []struct{ value, want string }{
		{"2026-03-29T02:30", "2026-03-29T01:30:00.000Z"},
		{"2026-10-25T02:30", "2026-10-25T00:30:00.000Z"},
		{"2026-02-31T24:00Z", "2026-03-04T00:00:00.000Z"},
		{"2026-10-25T06:00:00.123456+0300", "2026-10-25T03:00:00.123Z"},
		{"0001-01-01T00:00Z", "0001-01-01T00:00:00.000Z"},
		{"2026-10-25T06:00+00:60", ""},
	} {
		t.Run(tc.value, func(t *testing.T) {
			at, ok := scheduleFireAt(tc.value, loc)
			if ok != (tc.want != "") {
				t.Fatalf("scheduleFireAt(%q) valid = %t, want %t", tc.value, ok, tc.want != "")
			}
			if ok && valveISO(at) != tc.want {
				t.Errorf("scheduleFireAt(%q) = %s, want %s", tc.value, valveISO(at), tc.want)
			}
		})
	}
}
