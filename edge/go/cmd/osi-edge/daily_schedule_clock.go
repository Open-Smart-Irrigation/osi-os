package main

import (
	"os"
	"path/filepath"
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

// dailyScheduleLocation is the process timezone. V8 reads it once at start,
// so osi-edge resolves it once in run() (jsdate.SetProcessZone).
func dailyScheduleLocation() *time.Location {
	if zone := jsdate.ConfiguredProcessZone(); zone != nil {
		return zone
	}
	return resolveProcessZone()
}

// resolveProcessZone finds the zone Node-RED's process runs in, as V8 does
// at start: from ICU's host detection over musl (jstimezone.HostZone).
// node-red.init sets no TZ, so on the gateway musl reads /etc/TZ, which holds
// system.timezone (a POSIX rule; the image ships no zoneinfo).
func resolveProcessZone() *time.Location { return resolveProcessZoneAt(time.Now()) }

func resolveProcessZoneAt(now time.Time) *time.Location {
	loc, _ := jstimezone.HostZone(processHost(), now)
	return loc
}

// processHost reads TZ and the image's files (OSI_EDGE_DATA_ROOT in tests).
func processHost() jstimezone.Host {
	host := jstimezone.Host{
		Read: func(path string) ([]byte, error) { return os.ReadFile(imagePath(path)) },
		Resolve: func(path string) (string, error) {
			real, err := filepath.EvalSymlinks(imagePath(path))
			if err != nil {
				return "", err
			}
			if root := os.Getenv("OSI_EDGE_DATA_ROOT"); root != "" {
				if rel, err := filepath.Rel(root, real); err == nil && !strings.HasPrefix(rel, "..") {
					real = "/" + rel
				}
			}
			return real, nil
		},
	}
	if zone, set := os.LookupEnv("TZ"); set {
		host.TZ = &zone
	}
	return host
}
