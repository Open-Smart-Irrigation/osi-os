package main

import (
	"os"
	"strings"
	"time"

	"osi-edge/internal/jsdate"
	"osi-edge/internal/jstimezone"
)

// Node-RED 3.1.15 gives CronosJS "00 06 * * *" without a timezone option. It
// uses the gateway process's local wall clock and finds the first occurrence
// strictly after now. A repeated wall time runs once. CronosJS constructs the
// local Date for a missing wall time, advancing it by the size of the gap.
func nextDailySchedule(now time.Time) time.Time {
	return nextDailyScheduleIn(now, dailyScheduleLocation())
}

func nextDailyScheduleIn(now time.Time, loc *time.Location) time.Time {
	y, m, d := now.In(loc).Date()
	date := time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
	for {
		if at := jsdate.LocalWall(date.Add(6*time.Hour), loc); at.After(now) {
			return at
		}
		date = date.AddDate(0, 0, 1)
	}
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
	if jstimezone.Canonical(zone) != "" {
		return jstimezone.Location(zone)
	}
	loc, err := jstimezone.POSIX("Local", zone)
	if err != nil {
		return time.UTC
	}
	return loc
}
