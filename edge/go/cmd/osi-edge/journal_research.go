package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"hash"
	"slices"
	"unicode/utf16"

	"osi-edge/internal/jsvalue"
)

type journalResearch struct {
	principal journalReadPrincipal
	selection journalEntrySelection
	scope     bool
	reader    farmReadQueries
	backend   *backend

	summary journalResearchSummary
	state   journalCatalogState
	catalog journalCatalogRows
}

// The visitor uses this snapshot for every format-specific page walk. A caller
// must consume it synchronously, before the private reader is closed.
func (b *backend) withJournalResearch(ctx context.Context, principal journalReadPrincipal, scoped bool,
	query jsvalue.Value, visit func(*journalResearch) error) error {
	return b.db.withReadSnapshot(ctx, func(q farmReadQueries) error {
		query.Fields = journalExportFilters(query.Fields)
		sel, err := parseJournalEntrySelection(query)
		if err != nil {
			return err
		}
		sel.limit = journalCSVPageSize // Both research formats use 50 entries per page.
		research := journalResearch{principal: principal, selection: sel, scope: scoped, reader: q, backend: b}
		research.summary, err = scanJournalResearch(ctx, &research)
		if err != nil {
			return err
		}
		// Even a scoped foreign plot selection uses the admitted actor's catalog.
		research.state, research.catalog, err = readJournalCatalogRows(ctx, q, principal)
		if err != nil {
			return err
		}
		return visit(&research)
	})
}

func (r *journalResearch) eachPage(ctx context.Context, visit func([]jsvalue.Value) error) error {
	sel := r.selection
	for {
		page, err := r.backend.listJournalEntries(ctx, r.reader, r.principal, r.scope, sel)
		if err != nil {
			return err
		}
		if err := visit(page.Get("entries").List); err != nil {
			return err
		}
		next := page.Get("next_cursor")
		if !next.Truthy() {
			return nil
		}
		sel.cursor, err = decodeJournalCursor(next.MustString(), sel.hash)
		if err != nil {
			return err
		}
	}
}

func (r *journalResearch) selectionJSON() jsvalue.Value {
	fields := make([]jsvalue.Field, 0, len(r.selection.filters))
	for _, key := range journalEntryFilterKeys {
		if value, ok := r.selection.filters[key]; ok {
			fields = append(fields, jsvalue.Property(key, jsvalue.Str(value)))
		}
	}
	return jsvalue.Obj(append(fields, jsvalue.Property("status", jsvalue.Str(r.selection.filters["status"])))...)
}

func journalResearchEntry(entry jsvalue.Value) jsvalue.Value {
	fields := make([]jsvalue.Field, 0, len(entry.Fields))
	for _, field := range entry.Fields {
		switch string(utf16.Decode(field.Key)) {
		case "owner_user_uuid", "author_principal_uuid", "author_label", "voided_by_principal_uuid":
		default:
			fields = append(fields, field)
		}
	}
	return jsvalue.Obj(fields...)
}

func journalResearchValueRows(entry jsvalue.Value) []jsvalue.Value {
	p := jsvalue.Property
	rows := make([]jsvalue.Value, 0, len(entry.Get("values").List))
	for _, v := range entry.Get("values").List {
		rows = append(rows, jsvalue.Obj(
			p("entry_uuid", entry.Get("entry_uuid")),
			p("attribute_code", v.Get("attribute_code")),
			p("group_index", v.Get("group_index")),
			p("value_status", v.Get("value_status")),
			p("entered_value_num", researchNullable(v.Get("entered_value_num"))),
			p("entered_unit_code", researchNullable(v.Get("entered_unit_code"))),
			p("value_num", researchNullable(v.Get("value_num"))),
			p("value_text", researchNullable(v.Get("value_text"))),
			p("unit_code", researchNullable(v.Get("unit_code"))),
		))
	}
	return rows
}

var journalResearchMappingColumns = []string{
	"term_code", "scheme_uri", "scheme_version", "mapping_role", "external_id",
	"external_parent_id", "mapping_relation", "source_uri", "active",
}

func (r *journalResearch) mappingRows() []jsvalue.Value {
	columns := journalResearchMappingColumns
	rows := make([]jsvalue.Value, len(r.catalog.mappings))
	for i, mapping := range r.catalog.mappings {
		fields := make([]jsvalue.Field, len(columns))
		for j, column := range columns {
			fields[j] = jsvalue.Property(column, mapping.Get(column))
		}
		rows[i] = jsvalue.Obj(fields...)
	}
	return rows
}

func researchNullable(value jsvalue.Value) jsvalue.Value {
	if value.Kind == jsvalue.Undefined {
		return jsvalue.Nil()
	}
	return value
}

func researchStringCompare(a, b string) int {
	return slices.Compare(jsvalue.Str(a).Text, jsvalue.Str(b).Text)
}

func journalResearchSHA(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

type researchArrayHash struct {
	digest hash.Hash
	count  int
}

func newResearchArrayHash() researchArrayHash {
	digest := sha256.New()
	digest.Write([]byte("["))
	return researchArrayHash{digest: digest}
}

// add uses the exact serialized row that a JSON writer emits.
func (h *researchArrayHash) add(serialized []byte) {
	if h.count != 0 {
		h.digest.Write([]byte(","))
	}
	h.digest.Write(serialized)
	h.count++
}

func (h *researchArrayHash) finish() string {
	h.digest.Write([]byte("]"))
	return hex.EncodeToString(h.digest.Sum(nil))
}
