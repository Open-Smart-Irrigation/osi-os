package main

import (
	_ "embed"
	"encoding/json"
	"strconv"
	"strings"
	"sync"
	"time"
	_ "time/tzdata"
)

//go:embed zones_iana.vectors.json
var nodeTimezoneVectors []byte

type nodeTimezoneCorpus struct {
	Cases [][3]string
}

var nodeTimezones = func() map[string]string {
	var corpus nodeTimezoneCorpus
	if err := json.Unmarshal(nodeTimezoneVectors, &corpus); err != nil {
		panic(err)
	}
	zones := make(map[string]string)
	for _, entry := range corpus.Cases {
		if entry[1] != "" {
			zones[strings.ToLower(entry[0])] = entry[1]
		}
	}
	return zones
}()

func nodeCanonicalTimezone(name string) string {
	// ICU's case-insensitive comparison is ASCII for named zones.
	for i := range len(name) {
		if name[i] >= 0x80 {
			return ""
		}
	}
	return nodeTimezones[strings.ToLower(name)]
}

var zoneLocations sync.Map

func zoneLocation(name string, instant time.Time) *time.Location {
	canonical := nodeCanonicalTimezone(name)
	if canonical == "" {
		return time.UTC
	}
	if strings.HasPrefix(canonical, "SystemV/") {
		return systemVLocation(canonical, instant)
	}
	if cached, ok := zoneLocations.Load(canonical); ok {
		return cached.(*time.Location)
	}
	location, err := time.LoadLocation(canonical)
	if err != nil {
		return time.UTC
	}
	zoneLocations.Store(canonical, location)
	return location
}

// ICU retains the SystemV zones that are absent from Go's IANA distribution.
// Their names encode the standard offset and, when present, the DST suffix.
func systemVLocation(canonical string, instant time.Time) *time.Location {
	name := strings.TrimPrefix(canonical, "SystemV/")
	end := 3
	for end < len(name) && name[end] >= '0' && name[end] <= '9' {
		end++
	}
	hours, _ := strconv.Atoi(name[3:end])
	offset := -time.Duration(hours) * time.Hour
	if end < len(name) {
		year := instant.UTC().Year()
		start := lastSunday(year, time.April).Add(2*time.Hour - offset)
		end := lastSunday(year, time.October).Add(time.Hour - offset)
		if !instant.Before(start) && instant.Before(end) {
			offset += time.Hour
		}
	}
	return time.FixedZone(canonical, int(offset/time.Second))
}

func lastSunday(year int, month time.Month) time.Time {
	last := time.Date(year, month+1, 0, 0, 0, 0, 0, time.UTC)
	return last.AddDate(0, 0, -int(last.Weekday()))
}
