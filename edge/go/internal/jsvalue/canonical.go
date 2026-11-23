package jsvalue

import (
	"regexp"
	"strconv"
	"strings"
	"time"
)

var (
	uuid = regexp.MustCompile(`(?i)^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	eui  = regexp.MustCompile(`(?i)^[0-9a-f]{16}$`)
	iso  = regexp.MustCompile(`^([0-9]{4})-([0-9]{2})-([0-9]{2})T([0-9]{2}):([0-9]{2}):([0-9]{2})(?:\.([0-9]+))?(Z|[+-][0-9]{2}:?[0-9]{2})$`)
)

func normalizeString(v Value) Value {
	s := v.ToString()
	switch {
	case uuid.MatchString(s):
		return Str(strings.ToLower(s))
	case eui.MatchString(s):
		return Str(strings.ToUpper(s))
	case iso.MatchString(s):
		if date, ok := normalizeDate(s); ok {
			return Str(date)
		}
	}
	return v
}

func normalizeDate(s string) (string, bool) {
	part := iso.FindStringSubmatch(s)
	year, month, day := decimal(part[1]), decimal(part[2]), decimal(part[3])
	hour, minute, second := decimal(part[4]), decimal(part[5]), decimal(part[6])
	if month < 1 || month > 12 || day < 1 || day > 31 ||
		hour > 24 || minute > 59 || second > 59 {
		return "", false
	}
	if hour == 24 && (minute != 0 || second != 0 || strings.Trim(part[7], "0") != "") {
		return "", false
	}
	ms := decimal((part[7] + "000")[:3])
	var offset int
	if zone := strings.ReplaceAll(part[8], ":", ""); zone != "Z" {
		h, m := decimal(zone[1:3]), decimal(zone[3:5])
		if h > 23 || m > 59 {
			return "", false
		}
		offset = h*3600 + m*60
		if zone[0] == '-' {
			offset = -offset
		}
	}
	t := time.Date(year, time.Month(month), day, hour, minute, second, ms*int(time.Millisecond), time.FixedZone("", offset)).UTC()
	if year := t.Year(); year < 0 || year > 9999 {
		sign := "+"
		if year < 0 {
			sign, year = "-", -year
		}
		return sign + (strconv.Itoa(year + 1000000))[1:] + t.Format("-01-02T15:04:05.000Z"), true
	}
	return t.Format("2006-01-02T15:04:05.000Z"), true
}

func decimal(s string) int {
	n, _ := strconv.Atoi(s)
	return n
}
