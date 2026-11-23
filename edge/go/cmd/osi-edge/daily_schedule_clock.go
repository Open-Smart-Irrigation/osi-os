package main

import (
	"encoding/binary"
	"os"
	"strings"
	"time"
)

// Node-RED 3.1.15 gives CronosJS "00 06 * * *" without a timezone option. It
// uses the gateway process's local wall clock and finds the first occurrence
// strictly after now. A repeated wall time runs once, and a gap runs at the
// start of the first valid hour.
func nextDailySchedule(now time.Time) time.Time {
	return nextDailyScheduleIn(now, dailyScheduleLocation())
}

func nextDailyScheduleIn(now time.Time, loc *time.Location) time.Time {
	y, m, d := now.In(loc).Date()
	date := time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
	for {
		if at := resolveScheduleWall(date.Add(6*time.Hour), loc, true); at.After(now) {
			return at
		}
		date = date.AddDate(0, 0, 1)
	}
}

func resolveScheduleWall(wall time.Time, loc *time.Location, gapBoundary bool) time.Time {
	y, m, d := wall.Date()
	hours, minutes, seconds := wall.Clock()
	probe := time.Date(y, m, d, hours, minutes, seconds, wall.Nanosecond(), loc)
	start, end := probe.ZoneBounds()
	offset := func(at time.Time) time.Duration {
		_, seconds := at.In(loc).Zone()
		return time.Duration(seconds) * time.Second
	}
	var earliest time.Time
	found := false
	check := func(near time.Time) {
		at := wall.Add(-offset(near))
		if at.Add(offset(at)).Equal(wall) && (!found || at.Before(earliest)) {
			earliest, found = at, true
		}
	}
	check(probe)
	if !start.IsZero() {
		check(start.Add(-time.Second))
	}
	if !end.IsZero() {
		check(end)
	}
	if found {
		return earliest
	}
	for _, transition := range []time.Time{start, end} {
		if transition.IsZero() {
			continue
		}
		before := transition.Add(offset(transition.Add(-time.Second)))
		after := transition.Add(offset(transition))
		if !wall.Before(before) && wall.Before(after) {
			if !gapBoundary {
				return transition.Add(wall.Sub(before))
			}
			return transition
		}
	}
	return probe
}

func dailyScheduleLocation() *time.Location {
	if zone, set := os.LookupEnv("TZ"); set {
		if zone == "" || strings.HasPrefix(zone, "/") || strings.HasPrefix(zone, ":/") {
			return time.Local
		}
		return dailyNamedLocation(strings.TrimPrefix(zone, ":"))
	}
	// OpenWrt can expose either a zoneinfo symlink or a POSIX rule.
	if data, err := os.ReadFile(imagePath("/etc/localtime")); err == nil {
		if loc, err := time.LoadLocationFromTZData("Local", data); err == nil {
			return loc
		}
	}
	if data, err := os.ReadFile(imagePath("/etc/TZ")); err == nil {
		return dailyNamedLocation(strings.TrimSpace(string(data)))
	}
	return time.Local
}

func dailyNamedLocation(zone string) *time.Location {
	if loc, err := time.LoadLocation(zone); err == nil {
		return loc
	}
	// TZif v2 permits a POSIX footer. Use Go's timezone parser for OpenWrt's
	// POSIX rules without depending on libc or a separately shipped zone file.
	data := make([]byte, 0, 112+len(zone))
	for range 2 {
		var header [44]byte
		copy(header[:], "TZif2")
		binary.BigEndian.PutUint32(header[36:], 1) // one placeholder local time type
		binary.BigEndian.PutUint32(header[40:], 4) // "UTC\0"
		data = append(data, header[:]...)
		data = append(data, 0, 0, 0, 0, 0, 0, 'U', 'T', 'C', 0)
	}
	data = append(data, '\n')
	data = append(data, zone...)
	data = append(data, '\n')
	loc, err := time.LoadLocationFromTZData("Local", data)
	if err != nil {
		return time.UTC
	}
	return loc
}
