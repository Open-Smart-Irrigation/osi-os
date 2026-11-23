// Package history implements the durable history row hash (hashVersion 1)
// from osi-history-sync-helper: buildCanonicalColumns, hashHistoryRow and
// historyKey for the tables covered by edge/vectors/history-row-hash.vectors.json.
package history

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"

	"osi-edge/internal/jsvalue"
)

// Column is one [name, type, encoded-value] triple of the canonical column
// list; the encoded value is null, a boolean or a string.
type Column struct {
	Name  string
	Type  string
	Value jsvalue.Value
}

var tableColumns = map[string][]Column{
	"radio_uplinks": {
		{"id", "INTEGER", jsvalue.Value{}},
		{"installation_uuid", "TEXT", jsvalue.Value{}},
		{"deveui", "TEXT", jsvalue.Value{}},
		{"recorded_at", "TIMESTAMP", jsvalue.Value{}},
		{"deduplication_id", "TEXT", jsvalue.Value{}},
		{"metadata_json", "JSON", jsvalue.Value{}},
	},
	"device_data": {
		{"id", "INTEGER", jsvalue.Value{}},
		{"deveui", "TEXT", jsvalue.Value{}},
		{"recorded_at", "TIMESTAMP", jsvalue.Value{}},
		{"swt_1", "REAL", jsvalue.Value{}},
		{"swt_2", "REAL", jsvalue.Value{}},
		{"dendro_valid", "BOOLEAN", jsvalue.Value{}},
	},
	"irrigation_events": {
		{"event_uuid", "TEXT", jsvalue.Value{}},
		{"created_at", "TIMESTAMP", jsvalue.Value{}},
		{"action", "TEXT", jsvalue.Value{}},
		{"reason", "TEXT", jsvalue.Value{}},
		{"aggregate_kpa", "REAL", jsvalue.Value{}},
		{"threshold_kpa", "REAL", jsvalue.Value{}},
		{"duration_minutes", "INTEGER", jsvalue.Value{}},
		{"valve_deveui", "TEXT", jsvalue.Value{}},
		{"payload_json", "JSON", jsvalue.Value{}},
	},
}

// BuildCanonicalColumns encodes every declared column of the row with its
// hash type. Missing row members encode as null.
func BuildCanonicalColumns(table string, row jsvalue.Value) ([]Column, error) {
	spec, ok := tableColumns[table]
	if !ok {
		return nil, errors.New("Error: unsupported history table " + table)
	}
	columns := make([]Column, len(spec))
	copy(columns, spec)
	for i, column := range columns {
		value, err := encodeValue(column.Type, row.Get(column.Name))
		if err != nil {
			return nil, err
		}
		columns[i].Value = value
	}
	return columns, nil
}

// HashHistoryRow is the hashVersion 1 payload hash of one row.
func HashHistoryRow(table, historyKey string, row jsvalue.Value) (string, error) {
	columns, err := BuildCanonicalColumns(table, row)
	if err != nil {
		return "", err
	}
	list := jsvalue.Arr()
	for _, column := range columns {
		entry := jsvalue.Arr(jsvalue.Str(column.Name), jsvalue.Str(column.Type), column.Value)
		list.List = append(list.List, entry)
	}
	input, err := jsvalue.Stringify(jsvalue.Obj(
		jsvalue.Property("hashVersion", jsvalue.Num(1)),
		jsvalue.Property("tableName", jsvalue.Str(table)),
		jsvalue.Property("historyKey", jsvalue.Str(historyKey)),
		jsvalue.Property("columns", list),
	))
	if err != nil {
		return "", err
	}
	hash := sha256.Sum256(input)
	return hex.EncodeToString(hash[:]), nil
}

// HistoryKey is the durable identity of one row within a gateway's history.
func HistoryKey(table, gatewayEui string, row jsvalue.Value) (string, error) {
	gateway := strings.ToUpper(jsvalue.Trim(gatewayEui))
	id := row.Get("id").ToString()
	switch table {
	case "radio_uplinks":
		return "RADIO_UPLINK|" + gateway + "|" + id, nil
	case "device_data":
		return "DEVICE_DATA|" + gateway + "|" + id, nil
	case "irrigation_events":
		return "IRRIGATION_EVENT|" + row.Get("event_uuid").ToString() + "|" + id, nil
	}
	return "", errors.New("Error: unsupported history table " + table)
}

func encodeValue(hashType string, value jsvalue.Value) (jsvalue.Value, error) {
	if value.Kind == jsvalue.Undefined || value.Kind == jsvalue.Null {
		return jsvalue.Nil(), nil
	}
	switch hashType {
	case "TEXT":
		return jsvalue.Str(value.ToString()), nil
	case "INTEGER":
		return encodeInteger(value)
	case "REAL":
		return encodeReal(value)
	case "BOOLEAN":
		return encodeBoolean(value)
	case "TIMESTAMP":
		text, err := encodeTimestamp(value)
		if err != nil {
			return jsvalue.Value{}, err
		}
		return jsvalue.Str(text), nil
	case "JSON":
		return encodeJSON(value)
	}
	return jsvalue.Value{}, errors.New("Error: unsupported hash type " + hashType)
}

func encodeInteger(value jsvalue.Value) (jsvalue.Value, error) {
	if value.Kind == jsvalue.Number && !math.IsNaN(value.Num) && !math.IsInf(value.Num, 0) &&
		value.Num == math.Trunc(value.Num) && math.Abs(value.Num) <= 9007199254740991 {
		return jsvalue.Str(value.ToString()), nil
	}
	if value.Kind == jsvalue.String {
		text := jsvalue.Trim(value.ToString())
		if integerRE.MatchString(text) {
			normalized, err := normalizeInteger(text)
			if err != nil {
				return jsvalue.Value{}, err
			}
			return jsvalue.Str(normalized), nil
		}
	}
	return jsvalue.Value{}, errors.New("Error: invalid INTEGER " + value.ToString())
}

var integerRE = regexp.MustCompile(`^-?[0-9]+$`)

// normalizeInteger mirrors BigInt(text).toString(): leading zeros vanish and
// "-0" becomes "0".
func normalizeInteger(text string) (string, error) {
	negative := strings.HasPrefix(text, "-")
	digits := strings.TrimPrefix(text, "-")
	digits = strings.TrimLeft(digits, "0")
	if digits == "" {
		return "0", nil
	}
	if negative {
		return "-" + digits, nil
	}
	return digits, nil
}

func encodeReal(value jsvalue.Value) (jsvalue.Value, error) {
	number := value.ToNumber()
	if math.IsNaN(number) || math.IsInf(number, 0) {
		return jsvalue.Value{}, errors.New("Error: invalid REAL " + value.ToString())
	}
	if number == 0 {
		number = 0 // Object.is(-0, ...) normalisation: -0 hashes as +0
	}
	return jsvalue.Str(fmt.Sprintf("%016x", math.Float64bits(number))), nil
}

func encodeBoolean(value jsvalue.Value) (jsvalue.Value, error) {
	switch {
	case value.Kind == jsvalue.Boolean && value.Bool,
		value.Kind == jsvalue.Number && value.Num == 1,
		value.Kind == jsvalue.String && value.ToString() == "1":
		return jsvalue.Bool(true), nil
	case value.Kind == jsvalue.Boolean && !value.Bool,
		value.Kind == jsvalue.Number && value.Num == 0, // -0 === 0 in JS
		value.Kind == jsvalue.String && value.ToString() == "0":
		return jsvalue.Bool(false), nil
	}
	return jsvalue.Value{}, errors.New("Error: invalid BOOLEAN " + value.ToString())
}

// encodeJSON canonicalises a JSON column: JSON.parse when the row carries
// text, then recursively sorted keys with JSON.stringify scalar rendering.
func encodeJSON(value jsvalue.Value) (jsvalue.Value, error) {
	if value.Kind == jsvalue.String {
		parsed, err := jsvalue.Parse([]byte(value.ToString()))
		if err != nil {
			return jsvalue.Value{}, errors.New("SyntaxError: Unexpected token in JSON")
		}
		value = parsed
	}
	text, err := canonicalJSON(value)
	if err != nil {
		return jsvalue.Value{}, err
	}
	return jsvalue.Str(text), nil
}

func canonicalJSON(value jsvalue.Value) (string, error) {
	switch value.Kind {
	case jsvalue.Array:
		var b strings.Builder
		b.WriteByte('[')
		for i, member := range value.List {
			if i != 0 {
				b.WriteByte(',')
			}
			text, err := canonicalJSON(member)
			if err != nil {
				return "", err
			}
			b.WriteString(text)
		}
		b.WriteByte(']')
		return b.String(), nil
	case jsvalue.Object:
		fields := make([]jsvalue.Field, len(value.Fields))
		copy(fields, value.Fields)
		for i := 1; i < len(fields); i++ {
			for j := i; j > 0 && compareKeys(fields[j-1].Key, fields[j].Key) > 0; j-- {
				fields[j-1], fields[j] = fields[j], fields[j-1]
			}
		}
		var b strings.Builder
		b.WriteByte('{')
		for i, field := range fields {
			if i != 0 {
				b.WriteByte(',')
			}
			key, err := jsvalue.Stringify(jsvalue.Value{Kind: jsvalue.String, Text: field.Key})
			if err != nil {
				return "", err
			}
			text, err := canonicalJSON(field.Value)
			if err != nil {
				return "", err
			}
			b.Write(key)
			b.WriteByte(':')
			b.WriteString(text)
		}
		b.WriteByte('}')
		return b.String(), nil
	default:
		text, err := jsvalue.Stringify(value)
		if err != nil {
			return "", err
		}
		return string(text), nil
	}
}

func compareKeys(a, b []uint16) int {
	for i := 0; i < len(a) && i < len(b); i++ {
		if a[i] != b[i] {
			if a[i] < b[i] {
				return -1
			}
			return 1
		}
	}
	return len(a) - len(b)
}

// encodeTimestamp is new Date(value).toISOString(): the value may be epoch
// milliseconds or a Date-parseable string. Space-separated date-times parse
// as local time, exactly as Node's fallback parser does.
func encodeTimestamp(value jsvalue.Value) (string, error) {
	var instant time.Time
	switch value.Kind {
	case jsvalue.Number:
		if math.IsNaN(value.Num) || math.IsInf(value.Num, 0) || math.Abs(value.Num) > 8.64e15 {
			return "", errors.New("Error: invalid timestamp " + value.ToString())
		}
		instant = time.UnixMilli(int64(value.Num)).UTC()
	case jsvalue.String:
		parsed, ok := parseDate(value.ToString(), localZone)
		if !ok {
			return "", errors.New("Error: invalid timestamp " + value.ToString())
		}
		instant = parsed
	default:
		return "", errors.New("Error: invalid timestamp " + value.ToString())
	}
	if instant.Year() < 0 || instant.Year() > 9999 {
		return "", errors.New("RangeError: Invalid time value")
	}
	return instant.UTC().Format("2006-01-02T15:04:05.000Z"), nil
}

// localZone is the timezone Node would run in for the space-separated
// date-time fallback; tests pin it to the generating host's zone.
var localZone = time.Local

var (
	isoDateTime   = regexp.MustCompile(`^([0-9]{4})-([0-9]{2})-([0-9]{2})T([0-9]{2}):([0-9]{2}):([0-9]{2})(?:\.([0-9]+))?(Z|[+-][0-9]{2}:?[0-9]{2})?$`)
	spaceDateTime = regexp.MustCompile(`^([0-9]{4})-([0-9]{2})-([0-9]{2}) ([0-9]{2}):([0-9]{2})(?::([0-9]{2}))?(?:\.([0-9]+))?$`)
	dateOnly      = regexp.MustCompile(`^([0-9]{4})-([0-9]{2})-([0-9]{2})$`)
)

// parseDate covers the ISO forms the flows rely on plus the space-separated
// fallback (local time) and the bare date (UTC midnight). Fraction digits
// beyond milliseconds are truncated, as V8 does.
func parseDate(text string, local *time.Location) (time.Time, bool) {
	if match := isoDateTime.FindStringSubmatch(text); match != nil {
		zone := match[8]
		location := local
		if zone == "Z" {
			location = time.UTC
		} else if zone != "" {
			compact := strings.Replace(zone, ":", "", 1)
			hours, _ := strconv.Atoi(compact[1:3])
			minutes, _ := strconv.Atoi(compact[3:5])
			offset := hours*3600 + minutes*60
			if zone[0] == '-' {
				offset = -offset
			}
			location = time.FixedZone("", offset)
		}
		return buildTime(match, 6, location)
	}
	if match := spaceDateTime.FindStringSubmatch(text); match != nil {
		if match[6] == "" {
			match[6] = "0"
		}
		return buildTime(match, 6, local)
	}
	if match := dateOnly.FindStringSubmatch(text); match != nil {
		year, month, day := atoi(match[1]), atoi(match[2]), atoi(match[3])
		if !validDate(year, month, day) {
			return time.Time{}, false
		}
		return time.Date(year, time.Month(month), day, 0, 0, 0, 0, time.UTC), true
	}
	return time.Time{}, false
}

func buildTime(match []string, secondsIndex int, location *time.Location) (time.Time, bool) {
	year, month, day := atoi(match[1]), atoi(match[2]), atoi(match[3])
	hour, minute, second := atoi(match[4]), atoi(match[5]), atoi(match[secondsIndex])
	if !validDate(year, month, day) || hour > 23 || minute > 59 || second > 59 {
		return time.Time{}, false
	}
	milliseconds := 0
	if match[7] != "" {
		milliseconds = atoi((match[7] + "000")[:3])
	}
	return time.Date(year, time.Month(month), day, hour, minute, second, milliseconds*int(time.Millisecond), location).UTC(), true
}

func validDate(year, month, day int) bool {
	if month < 1 || month > 12 || day < 1 {
		return false
	}
	days := 31
	switch month {
	case 4, 6, 9, 11:
		days = 30
	case 2:
		if year%400 == 0 || (year%4 == 0 && year%100 != 0) {
			days = 29
		} else {
			days = 28
		}
	}
	return day <= days
}

func atoi(s string) int {
	n, _ := strconv.Atoi(s)
	return n
}
