package main

import (
	"errors"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"

	"osi-edge/internal/jsdate"
	"osi-edge/internal/jsnum"
	"osi-edge/internal/jsvalue"
)

var (
	errJournalAggregate = errors.New("invalid Journal aggregate")
	journalEUI          = regexp.MustCompile(`^[0-9a-fA-F]{12}([0-9a-fA-F]{4})?$`)
	journalTimestamp    = regexp.MustCompile(`^([0-9]{4})-([0-9]{2})-([0-9]{2})T([0-9]{2}):([0-9]{2}):([0-9]{2})(?:\.([0-9]+))?(Z|[+-]([0-9]{2}):?([0-9]{2}))$`)
)

func journalSafeGroup(n float64) bool {
	return n >= 0 && n <= 9007199254740991 && n == math.Trunc(n)
}

// buildAggregate validates and measures canonical JSON, then returns the
// original projection. Keep the measurement separate from the wire fields.
func journalAggregateSize(aggregate jsvalue.Value) (int, error) {
	size := 2
	for i, field := range aggregate.Fields {
		if i != 0 {
			size++
		}
		key := string(utf16.Decode(field.Key))
		quoted, err := journalJSONStringSize(field.Key)
		if err != nil {
			return 0, err
		}
		size += quoted + 1
		if key == "values" {
			size += 2
			for j, item := range field.Value.List {
				n, err := journalAggregateSize(item)
				if err != nil {
					return 0, err
				}
				size += n
				if j != 0 {
					size++
				}
			}
			continue
		}
		n, err := journalCanonicalCellSize(key, field.Value)
		if err != nil {
			return 0, err
		}
		size += n
	}
	return size, nil
}

func journalCanonicalCellSize(key string, v jsvalue.Value) (int, error) {
	if v.Kind == jsvalue.Null {
		return len("null"), nil
	}
	isUUID := key == "uuid" || strings.HasSuffix(key, "_uuid")
	isEUI := key == "eui" || strings.HasSuffix(key, "_eui")
	isTime := key == "timestamp" || strings.HasSuffix(key, "_at") ||
		key == "occurred_start" || key == "occurred_end"
	if v.Kind == jsvalue.String {
		s := v.MustString()
		uuid := journalUUIDPattern.MatchString(s)
		eui := journalEUI.MatchString(s)
		stamp := journalTimestamp.FindStringSubmatch(s)
		if isUUID && !uuid || isEUI && !eui || isTime && stamp == nil {
			return 0, errJournalAggregate
		}
		switch {
		case uuid:
			return 38, nil
		case eui:
			return 18, nil // 48-bit hex also normalizes to 64-bit hex.
		case stamp != nil:
			if !validJournalTimestamp(s, stamp) {
				return 0, errJournalAggregate
			}
			return 26, nil
		default:
			return journalJSONStringSize(v.Text)
		}
	}
	if isUUID || isEUI || isTime {
		return 0, errJournalAggregate
	}
	switch v.Kind {
	case jsvalue.Number:
		if math.IsInf(v.Num, 0) || math.IsNaN(v.Num) {
			return 0, errJournalAggregate
		}
		return journalFixedNumberSize(v.Num), nil
	case jsvalue.Boolean:
		if v.Bool {
			return len("true"), nil
		}
		return len("false"), nil
	default:
		// Node rejects a SQLite Buffer as a non-plain JSON value.
		return 0, errJournalAggregate
	}
}

func journalJSONStringSize(units []uint16) (int, error) {
	for i := 0; i < len(units); i++ {
		if utf16.IsSurrogate(rune(units[i])) {
			if i+1 == len(units) || utf16.DecodeRune(rune(units[i]), rune(units[i+1])) == '\uFFFD' {
				return 0, errJournalAggregate
			}
			i++
		}
	}
	data, err := jsvalue.Stringify(jsvalue.Value{Kind: jsvalue.String, Text: units})
	return len(data), err
}

func validJournalTimestamp(raw string, stamp []string) bool {
	dec := func(s string) int {
		n, _ := strconv.Atoi(s)
		return n
	}
	year, month, day := dec(stamp[1]), time.Month(dec(stamp[2])), dec(stamp[3])
	calendar := time.Date(year, month, day, 0, 0, 0, 0, time.UTC)
	if calendar.Year() != year || calendar.Month() != month || calendar.Day() != day ||
		dec(stamp[4]) > 23 || dec(stamp[5]) > 59 || dec(stamp[6]) > 59 || len(stamp[7]) > 9 {
		return false
	}
	hours, minutes := dec(stamp[9]), dec(stamp[10])
	if hours > 18 || minutes > 59 || hours == 18 && minutes != 0 {
		return false
	}
	at, ok := jsdate.Parse(raw, time.UTC)
	return ok && at.Year() >= 0 && at.Year() <= 9999
}

func journalFixedNumberSize(n float64) int {
	text := jsnum.String(n)
	coefficient, exp, scientific := strings.Cut(text, "e")
	if !scientific {
		return len(text)
	}
	unsigned := strings.TrimPrefix(coefficient, "-")
	if len(unsigned) == 1 {
		coefficient, exp, _ = strings.Cut(strconv.FormatFloat(n, 'e', 1, 64), "e")
		unsigned = strings.TrimPrefix(coefficient, "-")
	}
	sign := len(coefficient) - len(unsigned)
	power, _ := strconv.Atoi(exp)
	digits := unsigned
	if integer, fraction, ok := strings.Cut(unsigned, "."); ok {
		digits = integer + fraction
		power -= len(fraction)
	}
	for power < 0 && strings.HasSuffix(digits, "0") {
		digits = digits[:len(digits)-1]
		power++
	}
	switch {
	case power >= 0:
		return sign + len(digits) + power
	case len(digits)+power > 0:
		return sign + len(digits) + 1
	default:
		return sign + 2 - power
	}
}
