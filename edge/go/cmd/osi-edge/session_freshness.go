package main

import (
	"log"
	"regexp"
	"strconv"
	"sync"
	"time"

	"osi-edge/internal/jsvalue"
)

// Session freshness (settings.js, #876, refs #520). A token issued before the
// account's users.updated_at is refused. A null, unparseable or future
// updated_at logs one warning per account per process and skips only this
// check; signature, expiry, disabled_at and the password step still apply.

// The reference matches the SQLite messages with \b.
var (
	missingDisabledAt = regexp.MustCompile(`no such column: disabled_at\b`)
	missingUpdatedAt  = regexp.MustCompile(`no such column: updated_at\b`)
)

// SQLite CURRENT_TIMESTAMP (YYYY-MM-DD HH:MM:SS) or ISO UTC (...T...Z), with an
// optional fraction of 1 to 9 digits.
var updatedAtPattern = regexp.MustCompile(`^(\d{4})-(\d{2})-(\d{2})(?: |T)(\d{2}):(\d{2}):(\d{2})(?:\.(\d{1,9}))?(Z)?$`)

// freshnessWarned is warnedAccountIds: it suppresses repeat log lines only.
var freshnessWarned sync.Map

// parseUpdatedAtUTC is parseUpdatedAtUtc: epoch milliseconds of a stored text
// value read strictly as UTC, or false when it is not text, does not match, or
// names a date that does not exist. It never falls back to local time.
func parseUpdatedAtUTC(value any) (int64, bool) {
	text, ok := storedText(value)
	if !ok {
		return 0, false
	}
	trimmed := jsvalue.Trim(text)
	m := updatedAtPattern.FindStringSubmatch(trimmed)
	if m == nil {
		return 0, false
	}
	// A T separator and a Z suffix come together or not at all.
	if (trimmed[10] == 'T') != (m[8] == "Z") {
		return 0, false
	}
	field := func(i int) int { n, _ := strconv.Atoi(m[i]); return n }
	year, month, day, hour, minute, second := field(1), field(2), field(3), field(4), field(5), field(6)
	ms := 0
	if m[7] != "" {
		// padEnd(3, '0').slice(0, 3): milliseconds, further digits dropped.
		ms, _ = strconv.Atoi((m[7] + "00")[:3])
	}
	// Date.UTC reads years 0 to 99 as 1900 to 1999, so the reference's
	// round-trip check refuses them.
	if year < 100 {
		return 0, false
	}
	t := time.Date(year, time.Month(month), day, hour, minute, second, ms*int(time.Millisecond), time.UTC)
	if t.Year() != year || int(t.Month()) != month || t.Day() != day ||
		t.Hour() != hour || t.Minute() != minute || t.Second() != second {
		return 0, false
	}
	return t.UnixMilli(), true
}

// sessionFresh is the end of settings.js accountActive for an enabled account
// whose users table has updated_at: issuedAt >= updatedAtMs, unless updated_at
// cannot be used.
func sessionFresh(id int64, issuedAt float64, updated any, now time.Time) bool {
	updatedAt, ok := parseUpdatedAtUTC(updated)
	if !ok || updatedAt > now.UnixMilli() {
		if _, seen := freshnessWarned.LoadOrStore(id, true); !seen {
			reason := "missing or unparseable"
			if ok {
				reason = "future"
			}
			log.Printf("[osi-sign-in] WARN account %d has %s updated_at; skipping session freshness check", id, reason)
		}
		return true
	}
	return issuedAt >= float64(updatedAt)
}
