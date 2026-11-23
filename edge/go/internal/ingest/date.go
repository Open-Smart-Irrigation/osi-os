package ingest

import (
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"

	"osi-edge/internal/jsvalue"
)

var networkDate = regexp.MustCompile(`^([+-][0-9]{6}|[0-9]{4})(?:-([0-9]{2})(?:-([0-9]{2}))?)?(?:([Tt ])([0-9]{2}):([0-9]{2})(?::([0-9]{2})(?:\.([0-9]+))?)?([Zz]|[+-][0-9]{2}:?[0-9]{2})?)?$`)

const maxDateMilliseconds = 8.64e15

// EventTime models new Date(value) for the timestamp forms used by uplinks.
func EventTime(value jsvalue.Value) (time.Time, bool) {
	switch value.Kind {
	case jsvalue.String, jsvalue.Array:
		return parseDate(value.ToString())
	default:
		ms := value.ToNumber()
		if math.IsNaN(ms) || math.Abs(ms) > maxDateMilliseconds {
			return time.Time{}, false
		}
		return time.UnixMilli(int64(ms)).UTC(), true
	}
}

// ISOTime renders a Date in JavaScript's toISOString format.
func ISOTime(value time.Time) string {
	value = value.UTC()
	const rest = "-01-02T15:04:05.000Z"
	year := value.Year()
	if year >= 0 && year <= 9999 {
		return value.Format("2006" + rest)
	}
	prefix := "+"
	if year < 0 {
		prefix, year = "-", -year
	}
	return prefix + strconv.Itoa(year + 1000000)[1:] + value.Format(rest)
}

func parseDate(raw string) (time.Time, bool) {
	text := jsvalue.Trim(raw)
	parts := networkDate.FindStringSubmatch(text)
	if parts == nil {
		// Date.parse also accepts legacy UTC and local date strings.
		for _, layout := range []string{time.RFC1123, time.RFC1123Z, time.RFC822, time.RFC822Z,
			"January 2, 2006", "1/2/2006", "2006/1/2", "2006-1-2", "2006-1-2 15:04:05"} {
			if date, err := time.ParseInLocation(layout, text, time.Local); err == nil {
				return date.UTC(), true
			}
		}
		return time.Time{}, false
	}
	if raw != text && strings.EqualFold(parts[4], "T") {
		return time.Time{}, false
	}

	year, month, day := dateInteger(parts[1]), 1, 1
	if parts[2] != "" {
		month = dateInteger(parts[2])
	}
	if parts[3] != "" {
		day = dateInteger(parts[3])
	}
	hour, minute, second := dateInteger(parts[5]), dateInteger(parts[6]), dateInteger(parts[7])
	if parts[1] == "-000000" || month < 1 || month > 12 || day < 1 || day > 31 ||
		hour > 24 || minute > 59 || second > 59 ||
		hour == 24 && (minute != 0 || second != 0 || strings.Trim(parts[8], "0") != "") {
		return time.Time{}, false
	}
	ms := dateInteger((parts[8] + "000")[:3])
	location := time.UTC
	switch zone := strings.ReplaceAll(parts[9], ":", ""); zone {
	case "":
		if parts[4] != "" || raw != text {
			location = time.Local
		}
	case "Z", "z":
	default:
		h, m := dateInteger(zone[1:3]), dateInteger(zone[3:5])
		if h > 23 || m > 59 {
			return time.Time{}, false
		}
		offset := h*3600 + m*60
		if zone[0] == '-' {
			offset = -offset
		}
		location = time.FixedZone("", offset)
	}
	date := time.Date(year, time.Month(month), day, hour, minute, second, ms*int(time.Millisecond), location).UTC()
	return date, math.Abs(float64(date.UnixMilli())) <= maxDateMilliseconds
}

func dateInteger(raw string) int {
	n, _ := strconv.Atoi(raw)
	return n
}
