package main

import (
	"context"
	"encoding/base64"
	"math"
	"net/url"
	"regexp"
	"time"

	"osi-edge/internal/jsdate"
	"osi-edge/internal/jsvalue"
)

func policyObject(v jsvalue.Value, name string, fallback jsvalue.Value) (jsvalue.Value, error) {
	if v.Kind == jsvalue.Null || v.Kind == jsvalue.Undefined || v.Kind == jsvalue.String && !v.Truthy() {
		return fallback, nil
	}
	if v.Kind == jsvalue.String {
		parsed, err := jsvalue.Parse([]byte(v.MustString()))
		if err == nil {
			v = parsed
		}
	}
	if v.Kind != jsvalue.Object {
		return jsvalue.Value{}, scheduleRefusal(422, name, name+" must be a JSON object")
	}
	return v, nil
}

var policySQLiteTime = regexp.MustCompile(`^[0-9]{4}-[0-9]{2}-[0-9]{2}[ T][0-9]{2}:[0-9]{2}:[0-9]{2}(\.[0-9]+)?$`)

func policyInstant(raw string) bool {
	s := jsvalue.Trim(raw)
	if len(s) < 11 {
		return false
	}
	day, err := time.Parse("2006-01-02", s[:10])
	if err != nil || day.Year() < 100 {
		return false
	}
	if policySQLiteTime.MatchString(s) {
		_, err = time.Parse("2006-01-02 15:04:05", s[:10]+" "+s[11:19])
		return err == nil
	}
	_, ok := jsdate.Parse(s, time.UTC)
	return s[10] == 'T' && ok
}

func decisionBefore(raw string) (jsvalue.Value, error) {
	bad := scheduleRefusal(422, "invalid_cursor", "before cursor is invalid")
	if len(raw) > 2048 {
		return jsvalue.Value{}, bad
	}
	data, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil || base64.RawURLEncoding.EncodeToString(data) != raw {
		return jsvalue.Value{}, bad
	}
	v, err := jsvalue.Parse(data)
	if err != nil || v.Get("v").Kind != jsvalue.Number || v.Get("v").Num != 1 {
		return jsvalue.Value{}, bad
	}
	for _, k := range []string{"order_at", "schedule_uuid", "local_date", "local_time"} {
		if field := v.Get(k); field.Kind != jsvalue.String || !field.Truthy() {
			return jsvalue.Value{}, bad
		}
	}
	if !policyInstant(v.Get("order_at").MustString()) {
		return jsvalue.Value{}, bad
	}
	return v, nil
}

func decisionCursor(row jsvalue.Value) (jsvalue.Value, error) {
	at := row.Get("decision_at")
	if !at.Truthy() {
		at = row.Get("due_at")
	}
	p := jsvalue.Property
	v := jsvalue.Obj(p("v", jsvalue.Num(1)), p("order_at", at))
	for _, k := range []string{"schedule_uuid", "local_date", "local_time"} {
		v.Set(p(k, jsvalue.Str(row.Get(k).MustString())))
	}
	data, err := jsvalue.Stringify(v)
	return jsvalue.Str(base64.RawURLEncoding.EncodeToString(data)), err
}

func policyDecisions(ctx context.Context, db scheduleQueryer, zone string, q url.Values) (jsvalue.Value, error) {
	limit := 100
	if q.Has("limit") {
		n := jsvalue.Str(q.Get("limit")).MustNumber()
		if n != math.Trunc(n) || n < 1 || n > 100 {
			return jsvalue.Value{}, scheduleRefusal(422, "invalid_limit", "limit must be between 1 and 100")
		}
		limit = int(n)
	}
	predicate := ""
	args := []any{zone}
	if raw := q.Get("before"); raw != "" {
		cursor, err := decisionBefore(raw)
		if err != nil {
			return jsvalue.Value{}, err
		}
		// The timestamp descends, but all three tie breakers ascend.
		predicate = " AND (COALESCE(decision_at,due_at) < ? OR (COALESCE(decision_at,due_at) = ? AND (schedule_uuid,local_date,local_time) > (?,?,?)))"
		at := cursor.Get("order_at").MustString()
		args = append(args, at, at, cursor.Get("schedule_uuid").MustString(), cursor.Get("local_date").MustString(), cursor.Get("local_time").MustString())
	}
	policies, err := queryZones(ctx, db, "SELECT policy_uuid FROM irrigation_policies WHERE zone_uuid=? AND deleted_at IS NULL", zone)
	if err != nil {
		return jsvalue.Value{}, err
	}
	p := jsvalue.Property
	var rows []jsvalue.Value
	next := jsvalue.Nil()
	if len(policies) == 0 {
		limit = 0
	} else {
		args[0] = policies[0].Get("policy_uuid").MustString()
		rows, err = queryZones(ctx, db, "SELECT * FROM irrigation_occurrences WHERE policy_uuid=?"+predicate+" ORDER BY COALESCE(decision_at,due_at) DESC,schedule_uuid,local_date,local_time LIMIT ?", append(args, limit+1)...)
		if err != nil {
			return jsvalue.Value{}, err
		}
		if len(rows) > limit {
			rows = rows[:limit]
			next, err = decisionCursor(rows[limit-1])
			if err != nil {
				return jsvalue.Value{}, err
			}
		}
		for i := range rows {
			evidence, err := policyObject(rows[i].Get("decision_evidence_json"), "decision_evidence_json", jsvalue.Nil())
			if err != nil {
				return jsvalue.Value{}, err
			}
			rows[i].Set(p("decision_evidence", evidence))
		}
	}
	return jsvalue.Obj(p("decisions", jsvalue.Arr(rows...)), p("next_cursor", next), p("limit", jsvalue.Num(float64(limit)))), nil
}
