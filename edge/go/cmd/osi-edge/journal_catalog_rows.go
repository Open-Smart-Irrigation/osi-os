package main

import (
	"context"
	"errors"
	"slices"
	"strings"
	"unicode/utf16"

	"osi-edge/internal/jscollate"
	"osi-edge/internal/jsvalue"
)

type journalCatalogState struct{ version, hash storedValue }

type journalCatalogRows struct {
	vocab, templates, layouts, products, mappings []jsvalue.Value
}

func (b *backend) readJournalCatalog(ctx context.Context, principal journalReadPrincipal, includeDefinitions bool) (jsvalue.Value, error) {
	state, catalog, err := readJournalCatalogRows(ctx, b.db, principal)
	if err != nil {
		return jsvalue.Value{}, err
	}
	return journalCatalogDTO(state, catalog, includeDefinitions)
}

func readJournalCatalogRows(ctx context.Context, db farmReadQueries, principal journalReadPrincipal) (journalCatalogState, journalCatalogRows, error) {
	state, catalog, err := stableJournalCore(
		func() (journalCatalogState, error) { return readJournalCatalogState(ctx, db) },
		func() (journalCatalogRows, error) { return readJournalCoreRows(ctx, db) },
	)
	if err != nil {
		return state, catalog, err
	}
	owner, isText := principal.owner.text()
	if !isText || owner == "" {
		return state, catalog, errors.New("Journal catalog requires a text owner UUID")
	}
	err = appendJournalScopedRows(ctx, db, &catalog, owner, principal.gateway)
	return state, catalog, err
}

func readJournalCatalogState(ctx context.Context, db farmReadQueries) (journalCatalogState, error) {
	var state journalCatalogState
	err := db.QueryRowContext(ctx, "SELECT catalog_version, catalog_hash FROM journal_catalog_state WHERE id = 1").
		Scan(&state.version, &state.hash)
	return state, err
}

// The factory loads the core between two reads of the catalog version/hash.
// If that marker changes, keep the newest state and retry the entire core.
func stableJournalCore(
	readState func() (journalCatalogState, error),
	readCore func() (journalCatalogRows, error),
) (journalCatalogState, journalCatalogRows, error) {
	state, err := readState()
	if err != nil {
		return journalCatalogState{}, journalCatalogRows{}, err
	}
	for range 3 {
		rows, err := readCore()
		if err != nil {
			return journalCatalogState{}, journalCatalogRows{}, err
		}
		end, err := readState()
		if err != nil {
			return journalCatalogState{}, journalCatalogRows{}, err
		}
		if storedStrictEqual(state.version, end.version) && storedStrictEqual(state.hash, end.hash) {
			return state, rows, nil
		}
		state = end
	}
	return journalCatalogState{}, journalCatalogRows{}, errors.New("Journal catalog changed during load")
}

const journalMappingsOrder = " ORDER BY m.term_code,m.scheme_uri,m.mapping_role,m.external_id"

func readJournalCoreRows(ctx context.Context, db farmReadQueries) (journalCatalogRows, error) {
	var catalog journalCatalogRows
	for _, query := range []struct {
		sql string
		out *[]jsvalue.Value
	}{
		{"SELECT * FROM journal_vocab WHERE scope='core' ORDER BY code", &catalog.vocab},
		{"SELECT m.* FROM journal_vocab_mappings AS m JOIN journal_vocab AS v ON v.code=m.term_code WHERE v.scope='core'" +
			journalMappingsOrder, &catalog.mappings},
		{"SELECT * FROM journal_templates ORDER BY code, version", &catalog.templates},
		{"SELECT * FROM journal_layouts ORDER BY code, version", &catalog.layouts},
		{"SELECT * FROM journal_products WHERE scope='core' ORDER BY product_uuid", &catalog.products},
	} {
		rows, err := queryZones(ctx, db, query.sql)
		if err != nil {
			return journalCatalogRows{}, err
		}
		*query.out = rows
	}
	return catalog, nil
}

func appendJournalScopedRows(ctx context.Context, db farmReadQueries, catalog *journalCatalogRows, owner, gateway string) error {
	vocab, err := queryZones(ctx, db, "SELECT * FROM journal_vocab WHERE scope='custom' AND owner_user_uuid=? AND gateway_device_eui=? ORDER BY code",
		owner, gateway)
	if err != nil {
		return err
	}
	var codes []any
	for _, row := range vocab {
		if row.Get("deleted_at").Kind == jsvalue.Null {
			catalog.vocab = append(catalog.vocab, row)
			codes = append(codes, storedOfJS(row.Get("code")).arg())
		}
	}
	if len(codes) != 0 {
		placeholders := strings.Repeat("?,", len(codes)-1) + "?"
		mappings, err := queryZones(ctx, db,
			"SELECT m.* FROM journal_vocab_mappings AS m WHERE m.term_code IN ("+placeholders+")"+journalMappingsOrder,
			codes...)
		if err != nil {
			return err
		}
		catalog.mappings = append(catalog.mappings, mappings...)
	}
	products, err := queryZones(ctx, db, "SELECT * FROM journal_products WHERE scope='farm' AND owner_user_uuid=? "+
		"AND gateway_device_eui=? AND deleted_at IS NULL ORDER BY product_uuid", owner, gateway)
	if err != nil {
		return err
	}
	catalog.products = append(catalog.products, products...)
	return nil
}

type journalDefinitionField struct {
	column, wire string
	nullable     bool
}

func journalCatalogDTO(state journalCatalogState, catalog journalCatalogRows, include bool) (jsvalue.Value, error) {
	for _, table := range []struct {
		rows      []jsvalue.Value
		key       string
		versioned bool
		fields    []journalDefinitionField
	}{
		{catalog.vocab, "code", false, []journalDefinitionField{
			{"labels_json", "labels", false}, {"constraints_json", "constraints", true},
		}},
		{catalog.templates, "code", true, []journalDefinitionField{
			{"labels_json", "labels", false}, {"definition_json", "definition", false},
		}},
		{catalog.layouts, "code", true, []journalDefinitionField{
			{"labels_json", "labels", false}, {"definition_json", "definition", false},
		}},
		{catalog.products, "product_uuid", false, []journalDefinitionField{{"composition_json", "composition", false}}},
	} {
		for i, row := range table.rows {
			if row.Get(table.key).Kind != jsvalue.String {
				return jsvalue.Value{}, errors.New("Journal catalog ordering key is not text")
			}
			table.rows[i] = projectJournalDefinitions(row, table.fields, include)
		}
		slices.SortStableFunc(table.rows, func(a, b jsvalue.Value) int {
			order := jscollate.CompareUTF16(a.Get(table.key).Text, b.Get(table.key).Text)
			if order != 0 || !table.versioned {
				return order
			}
			delta := storedOfJS(a.Get("version")).number() - storedOfJS(b.Get("version")).number()
			switch {
			case delta < 0:
				return -1
			case delta > 0:
				return 1
			default:
				return 0
			}
		})
	}
	for i, mapping := range catalog.mappings {
		fields := make([]jsvalue.Field, 0, len(mapping.Fields))
		for _, field := range mapping.Fields {
			if string(utf16.Decode(field.Key)) != "id" {
				fields = append(fields, field)
			}
		}
		catalog.mappings[i] = jsvalue.Obj(fields...)
	}
	return jsvalue.Obj(
		jsvalue.Property("catalog_version", jsvalue.Num(state.version.number())),
		jsvalue.Property("catalog_hash", state.hash.json()),
		jsvalue.Property("vocab", jsvalue.Arr(catalog.vocab...)),
		jsvalue.Property("templates", jsvalue.Arr(catalog.templates...)),
		jsvalue.Property("layouts", jsvalue.Arr(catalog.layouts...)),
		jsvalue.Property("products", jsvalue.Arr(catalog.products...)),
		jsvalue.Property("mappings", jsvalue.Arr(catalog.mappings...)),
	), nil
}

func projectJournalDefinitions(row jsvalue.Value, metadata []journalDefinitionField, include bool) jsvalue.Value {
	fields := make([]jsvalue.Field, 0, len(row.Fields)+1)
	for _, field := range row.Fields {
		name := string(utf16.Decode(field.Key))
		if !slices.ContainsFunc(metadata, func(column journalDefinitionField) bool { return column.column == name }) {
			fields = append(fields, field)
		}
	}
	var invalid []jsvalue.Value
	for _, column := range metadata {
		raw := row.Get(column.column)
		fallback := jsvalue.Obj()
		if column.nullable {
			fallback = jsvalue.Nil()
		}
		parsed, err := jsvalue.Parse([]byte(storedOfJS(raw).jsString()))
		// safeJson permits an object as read (including SQLite BLOBs returned
		// as Buffers) but reports non-object parsed text. The DTO parses again
		// and returns even valid scalar values.
		if raw.Kind != jsvalue.Object && !(column.nullable && raw.Kind == jsvalue.Null) &&
			(err != nil || parsed.Kind != jsvalue.Object) {
			invalid = append(invalid, jsvalue.Str(column.column))
		}
		if include {
			if err != nil || raw.Kind == jsvalue.Null {
				parsed = fallback
			}
			fields = append(fields, jsvalue.Property(column.wire, parsed))
		}
	}
	return jsvalue.Obj(append(fields, jsvalue.Property("catalog_errors", jsvalue.Arr(invalid...)))...)
}
