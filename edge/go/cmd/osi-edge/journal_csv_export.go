package main

import (
	"context"
	"fmt"
	"math"
	"slices"
	"strings"

	"osi-edge/internal/jsnum"
	"osi-edge/internal/jsvalue"
)

const (
	journalCSVMaxCells  = 256
	journalCSVMaxHeader = 64 * 1024
	journalCSVPageSize  = 50
	journalCSVFallback  = "/api/journal/export.package"
)

var journalCSVFixedColumns = []string{
	"entry_uuid", "plot_uuid", "zone_uuid", "activity_code", "template_code", "template_version",
	"layout_code", "layout_version", "occurred_start", "occurred_end", "occurred_timezone", "status",
	"campaign_uuid", "protocol_code", "protocol_version", "observation_unit_code", "pass_uuid",
	"combination", "batch_uuid", "note", "sync_version",
}

type journalCSVWidth struct {
	reason, measure string
	count           int
}

func (e *journalCSVWidth) Error() string {
	return "Wide CSV export is too wide; use " + journalCSVFallback + " instead"
}

func (e *journalCSVWidth) json() jsvalue.Value {
	p := jsvalue.Property
	return jsvalue.Obj(
		p("error", jsvalue.Str("wide_export_too_wide")),
		p("message", jsvalue.Str(e.Error())),
		p("details", jsvalue.Obj(
			p("reason", jsvalue.Str(e.reason)),
			p("max_pivot_cells", jsvalue.Num(journalCSVMaxCells)),
			p("max_header_bytes", jsvalue.Num(journalCSVMaxHeader)),
			p("fallback_export", jsvalue.Str(journalCSVFallback)),
			p(e.measure, jsvalue.Num(float64(e.count))),
		)),
	)
}

func (b *backend) exportJournalCSV(ctx context.Context, q farmReadQueries, p journalReadPrincipal, scoped bool,
	sel journalEntrySelection, begin func() error, write func(string) error) error {
	where, args, err := b.journalEntryWhere(ctx, q, p, scoped, sel)
	if err != nil {
		return err
	}
	cells, err := queryZones(ctx, q, "SELECT DISTINCT v.group_index,v.attribute_code FROM journal_entries AS e "+
		"JOIN journal_entry_values AS v ON v.entry_uuid=e.entry_uuid WHERE "+where+" LIMIT ?",
		append(args, journalCSVMaxCells+1)...)
	if err != nil {
		return err
	}
	if len(cells) > journalCSVMaxCells {
		return &journalCSVWidth{"pivot_cells", "observed_pivot_cells", len(cells)}
	}
	columns, header, err := journalCSVHeader(cells)
	if err != nil {
		return err
	}
	if err := begin(); err != nil {
		return err
	}
	if err := write(header); err != nil {
		return err
	}
	// The factory resolves the selection again when the page loop starts.
	where, args, err = b.journalEntryWhere(ctx, q, p, scoped, sel)
	if err != nil {
		return err
	}
	return journalCSVPages(ctx, q, where, args, columns, write)
}

func journalCSVHeader(cells []jsvalue.Value) ([]string, string, error) {
	slices.SortStableFunc(cells, func(a, b jsvalue.Value) int {
		ga, gb := storedOfJS(a.Get("group_index")).number(), storedOfJS(b.Get("group_index")).number()
		if ga < gb {
			return -1
		}
		if ga > gb {
			return 1
		}
		// The factory comparator uses JavaScript's UTF-16 string order.
		ta := jsvalue.Str(storedOfJS(a.Get("attribute_code")).jsString())
		tb := jsvalue.Str(storedOfJS(b.Get("attribute_code")).jsString())
		return slices.Compare(ta.Text, tb.Text)
	})
	columns := slices.Clone(journalCSVFixedColumns)
	for _, cell := range cells {
		prefix := journalCSVValuePrefix(cell)
		columns = append(columns, prefix+".status", prefix+".value", prefix+".unit")
	}
	var header strings.Builder
	for i, column := range columns {
		if i != 0 {
			header.WriteByte(',')
		}
		if err := appendJournalCSVCell(&header, jsvalue.Str(column)); err != nil {
			return nil, "", err
		}
	}
	header.WriteString("\r\n")
	if header.Len() > journalCSVMaxHeader {
		return nil, "", &journalCSVWidth{"header_bytes", "header_bytes", header.Len()}
	}
	return columns, header.String(), nil
}

func journalCSVValuePrefix(cell jsvalue.Value) string {
	return "value." + storedOfJS(cell.Get("group_index")).jsString() + "." + storedOfJS(cell.Get("attribute_code")).jsString()
}

func journalCSVPages(ctx context.Context, q farmReadQueries, where string, baseArgs []any, columns []string, write func(string) error) error {
	selected := make([]string, 0, len(journalCSVFixedColumns)-1)
	for _, column := range journalCSVFixedColumns {
		if column != "combination" {
			selected = append(selected, "e."+column)
		}
	}
	selectPage := "SELECT " + strings.Join(selected, ",") + " FROM journal_entries AS e WHERE " + where
	args := make([]any, 0, len(baseArgs)+4)
	combinations := make(map[string]int)
	count := 0
	var last jsvalue.Value
	for {
		query := selectPage
		args = append(args[:0], baseArgs...)
		if last.Kind != jsvalue.Undefined {
			query += " AND (e.occurred_start<? OR (e.occurred_start=? AND e.entry_uuid>?))"
			start := storedOfJS(last.Get("occurred_start")).arg()
			args = append(args, start, start, storedOfJS(last.Get("entry_uuid")).arg())
		}
		rows, err := queryZones(ctx, q, query+" ORDER BY e.occurred_start DESC,e.entry_uuid ASC LIMIT ?",
			append(args, journalCSVPageSize)...)
		if err != nil || len(rows) == 0 {
			return err
		}
		ids := make([]any, len(rows))
		for i, row := range rows {
			ids[i] = storedOfJS(row.Get("entry_uuid")).arg()
		}
		values, err := queryZones(ctx, q, "SELECT entry_uuid,attribute_code,group_index,value_status,value_num,value_text,unit_code "+
			"FROM journal_entry_values WHERE entry_uuid IN ("+journalPlaceholders(len(ids))+") "+
			"ORDER BY entry_uuid,group_index,attribute_code", ids...)
		if err != nil {
			return err
		}
		byEntry := make(map[string][]jsvalue.Value)
		for _, value := range values {
			if key, ok := storedOfJS(value.Get("entry_uuid")).key(); ok {
				byEntry[key] = append(byEntry[key], value)
			}
		}
		for _, row := range rows {
			key, _ := storedOfJS(row.Get("entry_uuid")).key()
			combination := jsvalue.Nil()
			if pass := storedOfJS(row.Get("pass_uuid")); pass.truthy() {
				key, cacheable := pass.key()
				n := combinations[key]
				if !cacheable || n == 0 {
					count++
					n = count
					if cacheable {
						combinations[key] = n
					}
				}
				combination = jsvalue.Num(float64(n))
			}
			line, err := journalCSVRow(row, byEntry[key], combination, columns)
			if err != nil {
				return err
			}
			if err := write(line); err != nil {
				return err
			}
		}
		if len(rows) < journalCSVPageSize {
			return nil
		}
		last = rows[len(rows)-1]
	}
}

func journalCSVRow(row jsvalue.Value, values []jsvalue.Value, combination jsvalue.Value, columns []string) (string, error) {
	cells := make(map[string]jsvalue.Value, len(journalCSVFixedColumns)+3*len(values))
	for _, column := range journalCSVFixedColumns {
		cells[column] = row.Get(column)
	}
	cells["combination"] = combination
	for _, value := range values {
		prefix := journalCSVValuePrefix(value)
		cells[prefix+".status"] = value.Get("value_status")
		data := value.Get("value_num")
		if data.Kind == jsvalue.Null {
			data = value.Get("value_text")
		}
		cells[prefix+".value"] = data
		cells[prefix+".unit"] = value.Get("unit_code")
	}

	var line strings.Builder
	for i, column := range columns {
		if i != 0 {
			line.WriteByte(',')
		}
		if err := appendJournalCSVCell(&line, cells[column]); err != nil {
			return "", err
		}
	}
	line.WriteString("\r\n")
	return line.String(), nil
}

func appendJournalCSVCell(out *strings.Builder, v jsvalue.Value) error {
	var text string
	switch v.Kind {
	case jsvalue.Number:
		if !math.IsInf(v.Num, 0) && !math.IsNaN(v.Num) {
			out.WriteString(jsnum.String(v.Num))
			return nil
		}
		text = v.MustString()
	case jsvalue.Null, jsvalue.Undefined:
	case jsvalue.Object, jsvalue.Array:
		json, err := jsvalue.Stringify(v)
		if err != nil {
			return fmt.Errorf("encode CSV cell: %w", err)
		}
		text = string(json)
	default:
		text = v.MustString()
	}
	out.WriteByte('"')
	remainder := strings.TrimLeft(text, " \u00a0")
	if len(remainder) > 0 && strings.ContainsRune("=+-@\t\r", rune(remainder[0])) {
		out.WriteByte('\'')
	}
	out.WriteString(strings.ReplaceAll(text, `"`, `""`))
	out.WriteByte('"')
	return nil
}
