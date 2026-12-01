package main

import (
	"context"
	"errors"
	"slices"
	"strings"
	"unicode/utf16"

	"osi-edge/internal/jsvalue"
)

func projectJournalEntryPage(ctx context.Context, q farmReadQueries, rows []jsvalue.Value) ([]jsvalue.Value, error) {
	if len(rows) == 0 {
		return nil, nil
	}
	ids, err := journalEntryKeys(rows, "entry_uuid")
	if err != nil {
		return nil, err
	}
	values, err := queryZones(ctx, q, "SELECT * FROM journal_entry_values WHERE entry_uuid IN ("+
		journalPlaceholders(len(ids))+") ORDER BY entry_uuid,group_index,attribute_code", ids...)
	if err != nil {
		return nil, err
	}
	byEntry := journalGroupRows(values, "entry_uuid")
	plots, err := journalEntryKeys(rows, "plot_uuid")
	if err != nil {
		return nil, err
	}
	var openRows []jsvalue.Value
	if len(plots) != 0 {
		openRows, err = queryZones(ctx, q, "SELECT ccp.plot_uuid,cc.cycle_uuid,cc.crop_code,cc.variety,cc.starts_on "+
			"FROM journal_crop_cycle_plots AS ccp "+
			"JOIN journal_crop_cycles AS cc ON cc.cycle_uuid=ccp.cycle_uuid AND cc.deleted_at IS NULL "+
			"WHERE ccp.ends_on IS NULL AND ccp.plot_uuid IN ("+journalPlaceholders(len(plots))+")", plots...)
		if err != nil {
			return nil, err
		}
	}
	live := journalGroupRows(openRows, "plot_uuid")
	closedRows, err := queryZones(ctx, q, "SELECT ccp.closed_by_entry_uuid AS entry_uuid,cc.crop_code,cc.variety "+
		"FROM journal_crop_cycle_plots AS ccp "+
		"JOIN journal_crop_cycles AS cc ON cc.cycle_uuid=ccp.cycle_uuid AND cc.deleted_at IS NULL "+
		"WHERE ccp.closed_by_entry_uuid IN ("+journalPlaceholders(len(ids))+")", ids...)
	if err != nil {
		return nil, err
	}
	closed := make(map[string]jsvalue.Value, len(closedRows))
	for _, row := range closedRows {
		if id := row.Get("entry_uuid"); id.Kind == jsvalue.String {
			closed[id.MustString()] = row
		}
	}
	entries := make([]jsvalue.Value, len(rows))
	for i, row := range rows {
		id := row.Get("entry_uuid").MustString()
		if plot := row.Get("plot_uuid"); plot.Kind == jsvalue.String {
			if err := applyJournalLiveCrop(&row, live[plot.MustString()]); err != nil {
				return nil, err
			}
		}
		if crop, exists := closed[id]; exists {
			row.Set(jsvalue.Property("closed_crop_code", crop.Get("crop_code")))
			row.Set(jsvalue.Property("closed_crop_variety", crop.Get("variety")))
		}
		entries[i], err = journalEntryAggregate(row, byEntry[id])
		if err != nil {
			return nil, err
		}
	}
	return entries, nil
}

func journalEntryKeys(rows []jsvalue.Value, column string) ([]any, error) {
	seen := make(map[string]bool)
	var keys []any
	for _, row := range rows {
		field := row.Get(column)
		if field.Kind == jsvalue.Null && column != "entry_uuid" {
			continue
		}
		if field.Kind != jsvalue.String {
			return nil, errors.New("invalid Journal key storage type")
		}
		key := field.MustString()
		if !seen[key] {
			seen[key] = true
			keys = append(keys, key)
		}
	}
	return keys, nil
}

func journalGroupRows(rows []jsvalue.Value, column string) map[string][]jsvalue.Value {
	groups := make(map[string][]jsvalue.Value)
	for _, row := range rows {
		if field := row.Get(column); field.Kind == jsvalue.String {
			id := field.MustString()
			groups[id] = append(groups[id], row)
		}
	}
	return groups
}

func applyJournalLiveCrop(row *jsvalue.Value, candidates []jsvalue.Value) error {
	if len(candidates) == 0 || row.Get("occurred_start").Kind == jsvalue.Null {
		return nil
	}
	local, err := journalEntryLocalDate(*row)
	if err != nil {
		return err
	}
	var covering jsvalue.Value
	for _, cycle := range candidates {
		if start := cycle.Get("starts_on"); start.Kind == jsvalue.String && start.MustString() <= local {
			if covering.Kind != jsvalue.Undefined {
				return nil // Ambiguous cover preserves the saved season fields.
			}
			covering = cycle
		}
	}
	if covering.Kind != jsvalue.Undefined {
		row.Set(jsvalue.Property("season_uuid", jsvalue.Nil()))
		row.Set(jsvalue.Property("season_crop", covering.Get("crop_code")))
		row.Set(jsvalue.Property("season_variety", covering.Get("variety")))
	}
	return nil
}

func journalEntryAggregate(entry jsvalue.Value, rows []jsvalue.Value) (jsvalue.Value, error) {
	id, ok := canonicalJournalUUID(entry.Get("entry_uuid").MustString())
	if !ok {
		return jsvalue.Value{}, errJournalAggregate
	}
	type cell struct {
		group float64
		code  string
	}
	seen := make(map[cell]bool, len(rows))
	values := make([]jsvalue.Value, len(rows))
	for i, row := range rows {
		if field := row.Get("entry_uuid"); field.Kind != jsvalue.Null {
			if field.Kind != jsvalue.String {
				return jsvalue.Value{}, errJournalAggregate
			}
			owner, ok := canonicalJournalUUID(field.MustString())
			if !ok || owner != id {
				return jsvalue.Value{}, errJournalAggregate
			}
		}
		group, attr := row.Get("group_index"), row.Get("attribute_code")
		if group.Kind != jsvalue.Number || !journalSafeGroup(group.Num) ||
			attr.Kind != jsvalue.String || jsvalue.Trim(attr.MustString()) == "" {
			return jsvalue.Value{}, errJournalAggregate
		}
		key := cell{group.Num, attr.MustString()}
		if seen[key] {
			return jsvalue.Value{}, errJournalAggregate
		}
		seen[key] = true
		values[i] = jsvalue.Obj(journalWireFields(row, "id", "rowid", "entry_uuid")...)
	}
	slices.SortStableFunc(values, func(a, b jsvalue.Value) int {
		ga, gb := a.Get("group_index").Num, b.Get("group_index").Num
		if ga < gb {
			return -1
		}
		if ga > gb {
			return 1
		}
		// UTF-8 byte order preserves Unicode code point order.
		return strings.Compare(a.Get("attribute_code").MustString(), b.Get("attribute_code").MustString())
	})
	fields := []jsvalue.Field{jsvalue.Property("contract_version", jsvalue.Num(1))}
	fields = append(fields, journalWireFields(entry, "id", "rowid", "user_id", "zone_id", "values")...)
	fields = append(fields, jsvalue.Property("values", jsvalue.Arr(values...)))
	aggregate := jsvalue.Obj(fields...)
	size, err := journalAggregateSize(aggregate)
	if err != nil || size > 256*1024 {
		return jsvalue.Value{}, errJournalAggregate
	}
	return aggregate, nil
}

func journalWireFields(row jsvalue.Value, skip ...string) []jsvalue.Field {
	fields := make([]jsvalue.Field, 0, len(row.Fields))
	for _, field := range row.Fields {
		if !slices.Contains(skip, string(utf16.Decode(field.Key))) {
			fields = append(fields, field)
		}
	}
	return fields
}
