package main

// Item 8e paired comparison, link evidence (final successor). The oracle
// gateway was not linked, so 0.9 wrote no sync_outbox row; the Go rig is
// linked, and two schema triggers write a row for some of the compared
// writes. For each such row the collector records what the trigger itself
// projects from the row as it stands after the vector: the trigger's own
// VALUES expressions, read from sqlite_master, evaluated over that row. It
// also records the full devices and valve_settings rows before and after
// the vector, so the comparator can count the writes the triggers cover.
// The schema's AFTER INSERT ON sync_outbox triggers then rewrite some rows
// (trg_sentek_device_outbox_payload_ai adds sdi12_channel_layout_json to a
// DEVICE payload); the projection applies them the same way, from their
// own text, and fails closed on one it cannot read.
// Nothing here is compared; the comparator does that.

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"regexp"
	"strings"
)

// pairedLinkTriggers are the two link-gated trigger kinds: the table each
// fires on and the column the row's aggregate_key names.
var pairedLinkTriggers = map[string]struct{ table, key, aggregate string }{
	"trg_sync_valve_settings_outbox_ai": {"valve_settings", "device_eui", "VALVE_SETTINGS"},
	"trg_sync_valve_settings_outbox_au": {"valve_settings", "device_eui", "VALVE_SETTINGS"},
	"trg_sync_devices_outbox_au":        {"devices", "deveui", "DEVICE"},
}

// pairedProjected are the sync_outbox columns whose trigger expressions
// depend only on the row (event_uuid is random, occurred_at is the clock,
// and the DEVICE op reads OLD).
var pairedProjected = []string{"aggregate_type", "aggregate_key", "payload_json", "sync_version", "gateway_device_eui"}

type pairedLink struct {
	Rowid       any                       `json:"rowid"`
	Projections map[string]map[string]any `json:"projections"`
	Errors      []string                  `json:"errors"`
}

var (
	pairedOutboxInsert = regexp.MustCompile(`(?is)INSERT\s+INTO\s+sync_outbox\s*\(`)
	pairedValues       = regexp.MustCompile(`(?is)^\s*VALUES\s*\(`)
	pairedNewRef       = regexp.MustCompile(`\bNEW\.`)
)

// pairedParen returns the text inside the parenthesis s starts with and the
// text after it; single-quoted SQL strings are skipped.
func pairedParen(s string) (string, string, error) {
	depth, quoted := 0, false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if quoted {
			quoted = c != '\''
			continue
		}
		switch c {
		case '\'':
			quoted = true
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				return s[1:i], s[i+1:], nil
			}
		}
	}
	return "", "", errors.New("unbalanced parenthesis")
}

// pairedSplit splits s at its top-level commas.
func pairedSplit(s string) []string {
	var out []string
	depth, quoted, start := 0, false, 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		if quoted {
			quoted = c != '\''
			continue
		}
		switch c {
		case '\'':
			quoted = true
		case '(':
			depth++
		case ')':
			depth--
		case ',':
			if depth == 0 {
				out = append(out, strings.TrimSpace(s[start:i]))
				start = i + 1
			}
		}
	}
	return append(out, strings.TrimSpace(s[start:]))
}

// pairedTriggerValues maps each sync_outbox column of the trigger's insert
// to its VALUES expression.
func pairedTriggerValues(text string) (map[string]string, error) {
	loc := pairedOutboxInsert.FindStringIndex(text)
	if loc == nil {
		return nil, errors.New("no INSERT INTO sync_outbox")
	}
	columns, rest, err := pairedParen(text[loc[1]-1:])
	if err != nil {
		return nil, err
	}
	at := pairedValues.FindStringIndex(rest)
	if at == nil {
		return nil, errors.New("no VALUES after the column list")
	}
	values, _, err := pairedParen(rest[at[1]-1:])
	if err != nil {
		return nil, err
	}
	c, v := pairedSplit(columns), pairedSplit(values)
	if len(c) != len(v) {
		return nil, errors.New("column and value counts differ")
	}
	out := map[string]string{}
	for i := range c {
		out[c[i]] = v[i]
	}
	return out, nil
}

// triggerTexts reads the three link trigger statements and every trigger on
// sync_outbox as the rig's schema holds them.
func (r *pairedRig) triggerTexts() map[string]string {
	r.t.Helper()
	out := map[string]string{}
	for name := range pairedLinkTriggers {
		var text string
		if err := r.b.db.QueryRowContext(r.t.Context(), "SELECT sql FROM sqlite_master WHERE type='trigger' AND name=?", name).Scan(&text); err != nil {
			r.t.Fatalf("trigger %s: %v", name, err)
		}
		out[name] = text
	}
	for _, row := range r.rows("SELECT name, sql FROM sqlite_master WHERE type='trigger' AND tbl_name='sync_outbox' ORDER BY name") {
		out[row["name"].(string)] = row["sql"].(string)
	}
	return out
}

// pairedOutboxRewrite is the one shape of trigger on sync_outbox the schema
// has: AFTER INSERT, a WHEN over NEW, and one UPDATE of the inserted row's
// payload_json.
var (
	pairedOutboxRewrite = regexp.MustCompile(`(?is)^CREATE\s+TRIGGER\s+(\w+)\s+AFTER\s+INSERT\s+ON\s+sync_outbox\s+FOR\s+EACH\s+ROW\s+WHEN\s+(.*?)\s+BEGIN\s+UPDATE\s+sync_outbox\s+SET\s+payload_json\s*=\s*(.*?)\s+WHERE\s+event_uuid\s*=\s*NEW\.event_uuid\s*;\s*END\s*;?\s*$`)
	pairedRowRef        = regexp.MustCompile(`\bNEW\.(\w+)|\bpayload_json\b`)
)

// rewrite applies the sync_outbox triggers whose WHEN holds for a row with
// the given columns, as SQLite would after the insert. payload_json in the
// SET expression is the row's current payload.
func (r *pairedRig) rewrite(texts map[string]string, row map[string]any) ([]string, error) {
	applied := []string{}
	for name, text := range texts {
		if _, link := pairedLinkTriggers[name]; link {
			continue
		}
		m := pairedOutboxRewrite.FindStringSubmatch(text)
		if m == nil {
			return applied, errors.New(name + ": not an AFTER INSERT payload rewrite")
		}
		var args []any
		bind := func(ref string) string {
			if sub := pairedRowRef.FindStringSubmatch(ref); sub[1] != "" {
				args = append(args, row[sub[1]])
			} else {
				args = append(args, row["payload_json"])
			}
			return "?"
		}
		when := pairedRowRef.ReplaceAllStringFunc(m[2], bind)
		set := pairedRowRef.ReplaceAllStringFunc(m[3], bind)
		got := r.rows("SELECT ("+when+") AS fires, "+set+" AS payload_json", args...)
		if len(got) != 1 {
			return applied, errors.New(name + ": no result")
		}
		if fires, _ := got[0]["fires"].(int64); fires == 1 {
			row["payload_json"] = got[0]["payload_json"]
			applied = append(applied, name)
		}
	}
	if len(applied) > 1 {
		return applied, errors.New("more than one sync_outbox rewrite applies; their order is not determined here")
	}
	return applied, nil
}

func pairedHashes(texts map[string]string) map[string]string {
	out := map[string]string{}
	for name, text := range texts {
		sum := sha256.Sum256([]byte(text))
		out[name] = hex.EncodeToString(sum[:])
	}
	return out
}

// linkRows are the full rows of the two trigger tables for the vector's devices.
func (r *pairedRig) linkRows(euis []string) map[string][]map[string]any {
	return map[string][]map[string]any{
		"devices":        r.in("SELECT * FROM devices WHERE deveui IN (?) ORDER BY deveui", euis),
		"valve_settings": r.in("SELECT * FROM valve_settings WHERE device_eui IN (?) ORDER BY device_eui", euis),
	}
}

// project evaluates, for each link row, every trigger of its aggregate type
// over the row its aggregate_key names, as that row stands now.
func (r *pairedRig) project(texts map[string]string, outbox []map[string]any) []pairedLink {
	links := []pairedLink{}
	for _, row := range outbox {
		link := pairedLink{Rowid: row["rowid"], Projections: map[string]map[string]any{}, Errors: []string{}}
		for name, spec := range pairedLinkTriggers {
			if row["aggregate_type"] != spec.aggregate {
				continue
			}
			values, err := pairedTriggerValues(texts[name])
			if err != nil {
				link.Errors = append(link.Errors, name+": "+err.Error())
				continue
			}
			exprs := []string{}
			for _, column := range pairedProjected {
				expr, ok := values[column]
				if !ok {
					link.Errors = append(link.Errors, name+": no expression for "+column)
					continue
				}
				exprs = append(exprs, pairedNewRef.ReplaceAllString(expr, "n.")+" AS "+column)
			}
			got := r.rows("SELECT "+strings.Join(exprs, ", ")+" FROM "+spec.table+" AS n WHERE n."+spec.key+" = ?", row["aggregate_key"])
			if len(got) != 1 {
				link.Errors = append(link.Errors, name+": the aggregate_key names no single row")
				continue
			}
			projected := got[0]
			// The rewrite triggers' WHEN reads the inserted row: the projected
			// columns, and op and event_uuid as the row holds them.
			candidate := map[string]any{"op": row["op"], "event_uuid": row["event_uuid"]}
			for k, v := range projected {
				candidate[k] = v
			}
			applied, err := r.rewrite(texts, candidate)
			if err != nil {
				link.Errors = append(link.Errors, name+": "+err.Error())
			}
			projected["payload_json"] = candidate["payload_json"]
			projected["rewritten_by"] = strings.Join(applied, ",")
			link.Projections[name] = projected
		}
		links = append(links, link)
	}
	return links
}
