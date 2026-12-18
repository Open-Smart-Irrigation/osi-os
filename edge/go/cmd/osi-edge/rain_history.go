package main

// Read-only port of rain-history-fn and osi-history-helper.rainDailyHistory
// (with instrumentDays and resolveDeviceTimezone) at 86d3e16c.

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"net/http"
	"strings"
	"time"

	"osi-edge/internal/auth"
	"osi-edge/internal/httpbody"
	"osi-edge/internal/jsdate"
	"osi-edge/internal/jsnum"
	"osi-edge/internal/jstimezone"
	"osi-edge/internal/jsvalue"
)

func init() {
	registerWithCatch("GET", "/api/devices/:deveui/rain-history", (*backend).readRainHistory,
		func(w http.ResponseWriter, err *jsvalue.JSError) { message(w, 500, err.Message) })
}

const (
	rainHistoryMaxDays = 366
	// Every current UTC offset is a whole number of quarter hours, so rows
	// summed per UTC quarter hour in SQL fall into one farm day each.
	rainSlotSeconds = 15 * 60
)

// rainRouteDevice is the admission rain-history and sensor-history share before
// any database read: the bearer, then the device parameter. It answers the
// request itself when ok is false.
func rainRouteDevice(w http.ResponseWriter, r *http.Request, path params) (session auth.Session, deveui string, ok bool) {
	// The secret lookup never generates or writes one.
	session, failure := auth.VerifyBearer(r.Header.Get("Authorization"), time.Now().UnixMilli(), recentActuationsSecret)
	if failure != nil {
		if signedNullPayload(failure) {
			message(w, 500, nullPayloadMessage)
		} else {
			message(w, failure.Status, failure.Message)
		}
		return session, "", false
	}
	deveui = upperTrim(path["deveui"])
	if deveui == "" {
		message(w, 400, "Missing deveui")
		return session, "", false
	}
	return session, deveui, true
}

// rainRouteOwner is the account check of both routes. owner is
// optionalUserFilter's parameter: the token's user when scoped access is off,
// nothing when reads are account-wide. It answers the request itself when ok is
// false.
func (b *backend) rainRouteOwner(w http.ResponseWriter, ctx context.Context, session auth.Session) (owner []any, ok bool) {
	if !scopedAccess() {
		return []any{jsnum.Round(session.UserID)}, true
	}
	var uuid storedValue
	err := b.db.QueryRowContext(ctx, "SELECT user_uuid FROM users WHERE id = ? AND username = ?",
		session.UserID, session.Username.MustString()).Scan(&uuid)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		message(w, 500, zoneDBMessage(err))
		return nil, false
	}
	if !uuid.truthy() {
		message(w, 403, "forbidden")
		return nil, false
	}
	if problem := b.assertEnabledAccount(ctx, uuid); problem != nil {
		message(w, problem.status, problem.message)
		return nil, false
	}
	return nil, true
}

// rainOwnerSQL is optionalUserFilter's clause for the devices table alias.
func rainOwnerSQL(alias string, owner []any) string {
	if len(owner) == 0 {
		return ""
	}
	return " AND " + alias + ".user_id = ?"
}

// rainRangeSQL is the helper's recordedAtRangeSql for [start, end). The
// whole-date text bounds keep the index in use, and strftime reads the row's
// instant. Without exact the instant bounds are a millisecond wider on each
// side, and the caller filters the rows.
func rainRangeSQL(column string, start, end time.Time, exact bool) (string, []any) {
	margin, upper := time.Millisecond, "<="
	if exact {
		margin, upper = 0, "<"
	}
	instant := "strftime('%Y-%m-%dT%H:%M:%fZ', " + column + ")"
	return column + " >= ? AND " + column + " < ? AND " + instant + " >= ? AND " + instant + " " + upper + " ?",
		[]any{
			jsdate.ISOString(start.Add(-24 * time.Hour))[:10],
			jsdate.ISOString(end.Add(48 * time.Hour))[:10],
			jsdate.ISOString(start.Add(-margin)),
			jsdate.ISOString(end.Add(margin)),
		}
}

func (b *backend) readRainHistory(w http.ResponseWriter, r *http.Request, path params, _ httpbody.Body) {
	session, deveui, ok := rainRouteDevice(w, r, path)
	if !ok {
		return
	}
	ctx := r.Context()
	owner, ok := b.rainRouteOwner(w, ctx, session)
	if !ok {
		return
	}

	days, err := rainHistoryDays(httpbody.ParseQuery(r.URL.RawQuery).Get("days"))
	if err != nil {
		message(w, 500, err.Error())
		return
	}
	history, err := b.rainDailyHistory(ctx, deveui, days, owner, time.Now())
	if err != nil {
		message(w, 500, zoneDBMessage(err))
		return
	}
	respond(w, 200, history.Fields...)
}

// rainHistoryDays is parseDays followed by rainDailyHistory's clamp.
func rainHistoryDays(query jsvalue.Value) (int, error) {
	n, err := query.CoerceNumber()
	if err != nil {
		return 0, err
	}
	if !(n > 0) || math.IsInf(n, 0) {
		return 7, nil
	}
	return int(max(1, min(rainHistoryMaxDays, jsnum.Round(n)))), nil
}

// rainHistoryEUI is the helper's normalizeDeveui: every non-hex character is
// dropped before the length check. It returns "" for anything else.
func rainHistoryEUI(raw string) string {
	eui := jsvalue.Upper(strings.Map(func(c rune) rune {
		if strings.ContainsRune("0123456789abcdefABCDEF", c) {
			return c
		}
		return -1
	}, raw))
	if !hex16.MatchString(eui) {
		return ""
	}
	return eui
}

type rainHistoryDay struct {
	day, start, end, quality string
	// total stays unset for a day without rows: no data, not a dry day.
	total   float64
	samples float64
	reasons []jsvalue.Value
	soFar   bool
}

// rainDailyHistory sums one device's rain over the farm's calendar days, from
// local midnight to local midnight in the device's zone timezone. The last
// day ends at now. A device the owner filter excludes answers in UTC with no
// data.
func (b *backend) rainDailyHistory(ctx context.Context, rawEUI string, days int, owner []any, now time.Time) (jsvalue.Value, error) {
	now = time.UnixMilli(now.UnixMilli())
	eui := rainHistoryEUI(rawEUI)
	zone := deviceTimezone{"UTC", "unassigned_default"}
	owned := false
	if eui != "" {
		rows, err := queryValues(ctx, b.db, "SELECT 1 AS ok FROM devices d WHERE d.deveui = ? AND d.deleted_at IS NULL"+
			rainOwnerSQL("d", owner)+" LIMIT 1", append([]any{eui}, owner...)...)
		if err != nil {
			return jsvalue.Value{}, err
		}
		// The helper's timezone query has the same device predicate, so only
		// an owned, live device can have anything but the default.
		if owned = len(rows) > 0; owned {
			zones, err := b.resolveDeviceTimezones(ctx, []string{eui})
			if err != nil {
				return jsvalue.Value{}, err
			}
			zone = zones[eui]
		}
	}

	loc := jstimezone.Location(zone.timezone)
	dayStart := func(day string) time.Time {
		date, _ := time.Parse("2006-01-02", day)
		return zoneEnvDayStart(date, loc)
	}
	today := now.In(loc).Format("2006-01-02")
	first := zoneEnvAddDays(today, -(days - 1))
	periodStart := dayStart(first)
	periodEnd := jsdate.ISOString(now)

	var buckets []*rainHistoryDay
	byDay := make(map[string]*rainHistoryDay, days)
	for day := first; day != "" && day <= today; day = zoneEnvAddDays(day, 1) {
		bucket := &rainHistoryDay{day: day, start: jsdate.ISOString(dayStart(day)), end: periodEnd,
			quality: "received_only", soFar: day == today}
		if !bucket.soFar {
			bucket.end = jsdate.ISOString(dayStart(zoneEnvAddDays(day, 1)))
		}
		buckets = append(buckets, bucket)
		byDay[day] = bucket
	}

	if owned {
		rows, err := queryValues(ctx, b.db, `SELECT date, coverage, reasons FROM rain_instrument_days
			WHERE deveui = ? AND timezone = ? AND date >= ? AND date <= ?`, eui, zone.timezone, first, today)
		// A database from before migration 0072 has no instrument days.
		if err != nil && !strings.Contains(jsvalue.Lower(err.Error()), "no such table") {
			return jsvalue.Value{}, err
		}
		for _, row := range rows {
			bucket := byDay[row.Get("date").MustString()]
			if bucket == nil {
				continue
			}
			switch coverage := row.Get("coverage").MustString(); coverage {
			case "complete", "complete_so_far", "partial", "unknown":
				bucket.quality = coverage
			default:
				bucket.quality = "unknown"
			}
			bucket.reasons = rainHistoryReasons(row.Get("reasons"))
		}
	}

	if eui != "" {
		// Exact bounds: SQL sums the rows, so it decides on each instant.
		within, bounds := rainRangeSQL("dd.recorded_at", periodStart, now, true)
		args := append([]any{rainSlotSeconds, eui}, owner...)
		rows, err := queryValues(ctx, b.db, `SELECT
			CAST(strftime('%s', dd.recorded_at) AS INTEGER) / ? AS slot,
			SUM(dd.rain_mm_delta) AS total_mm,
			COUNT(*) AS samples
			FROM device_data dd
			JOIN devices dv ON dv.deveui = dd.deveui
			WHERE dd.deveui = ?`+rainOwnerSQL("dv", owner)+`
			AND dd.rain_mm_delta IS NOT NULL
			AND `+within+`
			GROUP BY slot`, append(args, bounds...)...)
		if err != nil {
			return jsvalue.Value{}, err
		}
		for _, row := range rows {
			slot, total, samples := row.Get("slot"), row.Get("total_mm"), row.Get("samples").Num
			if slot.Kind != jsvalue.Number || total.Kind != jsvalue.Number ||
				math.IsNaN(total.Num) || math.IsInf(total.Num, 0) || samples <= 0 {
				continue
			}
			bucket := byDay[time.Unix(int64(slot.Num)*rainSlotSeconds, 0).In(loc).Format("2006-01-02")]
			if bucket == nil {
				continue
			}
			bucket.total += total.Num
			bucket.samples += samples
		}
	}

	p := jsvalue.Property
	items := make([]jsvalue.Value, 0, len(buckets))
	for _, bucket := range buckets {
		total := jsvalue.Nil()
		if bucket.samples > 0 {
			total = jsvalue.Num(zoneEnvRounded(bucket.total, 3))
		}
		items = append(items, jsvalue.Obj(
			p("day", jsvalue.Str(bucket.day)),
			p("period_start", jsvalue.Str(bucket.start)),
			p("period_end", jsvalue.Str(bucket.end)),
			p("total_mm", total),
			p("samples", jsvalue.Num(bucket.samples)),
			p("quality", jsvalue.Str(bucket.quality)),
			p("reasons", jsvalue.Arr(bucket.reasons...)),
			p("so_far", jsvalue.Bool(bucket.soFar)),
		))
	}
	device := jsvalue.Nil()
	if eui != "" {
		device = jsvalue.Str(eui)
	}
	return jsvalue.Obj(
		p("version", jsvalue.Num(2)),
		p("deveui", device),
		p("timezone", jsvalue.Str(zone.timezone)),
		p("timezone_basis", jsvalue.Str(zone.basis)),
		p("period_start", jsvalue.Str(jsdate.ISOString(periodStart))),
		p("period_end", jsvalue.Str(periodEnd)),
		p("days", jsvalue.Arr(items...)),
	), nil
}

// rainHistoryReasons is instrumentDays' `JSON.parse(reasons || '[]')`, with
// every array element as a string.
func rainHistoryReasons(raw jsvalue.Value) []jsvalue.Value {
	unreadable := []jsvalue.Value{jsvalue.Str("quality_reasons_unreadable")}
	text := "[]"
	if raw.Truthy() {
		text = raw.MustString()
	}
	parsed, err := jsvalue.Parse([]byte(text))
	if err != nil {
		return unreadable
	}
	if parsed.Kind != jsvalue.Array {
		return nil
	}
	reasons := make([]jsvalue.Value, 0, len(parsed.List))
	for _, value := range parsed.List {
		reason, err := value.StringValue()
		if err != nil {
			return unreadable
		}
		reasons = append(reasons, reason)
	}
	return reasons
}
