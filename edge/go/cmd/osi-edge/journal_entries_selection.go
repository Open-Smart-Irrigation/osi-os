package main

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"math"
	"slices"
	"strings"

	"golang.org/x/text/unicode/norm"

	"osi-edge/internal/auth"
	"osi-edge/internal/jsdate"
	"osi-edge/internal/jsvalue"
)

type journalEntryCursor struct {
	start string
	id    string
}

type journalEntrySelection struct {
	filters  map[string]string
	from, to string
	hash     string
	limit    int
	cursor   *journalEntryCursor
}

var journalEntryFilterKeys = []string{
	"entry_uuid", "plot_uuid", "station_code", "group_uuid", "zone_uuid",
	"activity_code", "occurred_from", "occurred_to", "campaign_uuid", "protocol_code",
	"protocol_version", "observation_unit_code", "batch_uuid", "pass_uuid",
}

func parseJournalEntrySelection(raw jsvalue.Value) (journalEntrySelection, error) {
	sel := journalEntrySelection{filters: make(map[string]string), limit: 50}
	for _, field := range journalEntryFilterKeys {
		rawValue := raw.Get(field)
		if journalFilterEmpty(rawValue) {
			continue
		}
		if rawValue.Kind != jsvalue.String || len(rawValue.MustString()) > 4096 {
			return sel, journalInvalidFilter(field)
		}
		value := rawValue.MustString()
		switch field {
		case "entry_uuid", "plot_uuid", "group_uuid", "zone_uuid", "campaign_uuid", "batch_uuid", "pass_uuid":
			var ok bool
			value, ok = canonicalJournalUUID(value)
			if !ok {
				return sel, &journalReadProblem{400, "invalid_uuid", field + " must be a UUID"}
			}
		case "occurred_from", "occurred_to":
			at, ok := jsdate.Parse(value, nil)
			if !ok {
				return sel, &journalReadProblem{400, "invalid_filter", field + " must be an ISO timestamp"}
			}
			if field == "occurred_from" {
				sel.from = jsdate.ISOString(at)
			} else {
				sel.to = jsdate.ISOString(at)
			}
		}
		sel.filters[field] = value
	}
	scopes := 0
	for _, field := range []string{"plot_uuid", "station_code", "group_uuid"} {
		if sel.filters[field] != "" {
			scopes++
		}
	}
	if scopes > 1 {
		return sel, &journalReadProblem{400, "conflicting_scope_filters", "Only one entry scope filter may be supplied"}
	}
	if station := sel.filters["station_code"]; station != "" {
		station = jsvalue.Trim(norm.NFKC.String(station))
		if station == "" || len(station) > 240 {
			return sel, journalInvalidFilter("station_code")
		}
		sel.filters["station_code"] = station
	}

	status := "final"
	if input := raw.Get("status"); input.Truthy() {
		text, err := input.CoerceTrimmedString()
		if err != nil {
			return sel, err
		}
		status = jsvalue.Lower(text.MustString())
	}
	switch status {
	case "draft", "final", "voided", "all":
		sel.filters["status"] = status
	default:
		return sel, journalInvalidFilter("status")
	}
	if input := raw.Get("limit"); !journalFilterEmpty(input) {
		limit, err := input.CoerceNumber()
		if err != nil {
			return sel, err
		}
		if !(limit >= 1) || math.IsInf(limit, 0) || limit != math.Trunc(limit) {
			return sel, &journalReadProblem{400, "invalid_limit", "limit must be a positive integer"}
		}
		sel.limit = int(min(limit, 100))
	}
	keys := make([]string, 0, len(sel.filters))
	for key := range sel.filters {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	fields := make([]jsvalue.Field, len(keys))
	for i, key := range keys {
		fields[i] = jsvalue.Property(key, jsvalue.Str(sel.filters[key]))
	}
	encoded, err := jsvalue.Stringify(jsvalue.Obj(fields...))
	if err != nil {
		return sel, err
	}
	hash := sha256.Sum256(encoded)
	sel.hash = hex.EncodeToString(hash[:])
	if input := raw.Get("cursor"); !journalFilterEmpty(input) {
		text, err := input.StringValue()
		if err != nil {
			return sel, err
		}
		if text.Truthy() {
			sel.cursor, err = decodeJournalCursor(text.MustString(), sel.hash)
			if err != nil {
				return sel, err
			}
		}
	}
	return sel, nil
}

func journalInvalidFilter(field string) *journalReadProblem {
	return &journalReadProblem{400, "invalid_filter", field + " filter is invalid"}
}

func canonicalJournalUUID(raw string) (string, bool) {
	if !journalUUIDPattern.MatchString(raw) {
		return "", false
	}
	h := jsvalue.Lower(strings.ReplaceAll(raw, "-", ""))
	return h[:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:], true
}

func decodeJournalCursor(raw, hash string) (*journalEntryCursor, error) {
	// The token decoder implements the same Node Buffer base64url and JSON rules.
	v, err := auth.DecodeTokenPart(raw)
	if err == nil && v.Kind == jsvalue.Array && len(v.List) == 3 &&
		v.List[0].Kind == jsvalue.String && v.List[1].Kind == jsvalue.String &&
		v.List[2].Kind == jsvalue.String && v.List[2].MustString() == hash {
		if id, ok := canonicalJournalUUID(v.List[1].MustString()); ok {
			return &journalEntryCursor{start: v.List[0].MustString(), id: id}, nil
		}
	}
	return nil, &journalReadProblem{400, "invalid_cursor", "Cursor does not match these filters"}
}

func (s journalEntrySelection) nextCursor(last jsvalue.Value) (jsvalue.Value, error) {
	data, err := jsvalue.Stringify(jsvalue.Arr(last.Get("occurred_start"), last.Get("entry_uuid"), jsvalue.Str(s.hash)))
	if err != nil {
		return jsvalue.Value{}, err
	}
	return jsvalue.Str(base64.RawURLEncoding.EncodeToString(data)), nil
}
