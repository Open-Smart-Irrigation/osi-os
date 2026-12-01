package main

import (
	"slices"

	"osi-edge/internal/jsvalue"
)

type journalResearchStamp struct {
	DatasetID   string `json:"dataset_uuid"`
	ExportID    string `json:"export_uuid"`
	GeneratedAt string `json:"generated_at"`
	Build       string `json:"edgeBuildVersion"`
	Commit      string `json:"edgeBuildCommit"`
}

func researchStringArray(values ...string) jsvalue.Value {
	items := make([]jsvalue.Value, len(values))
	for i, value := range values {
		items[i] = jsvalue.Str(value)
	}
	return jsvalue.Arr(items...)
}

func researchFact(value, absent string) jsvalue.Value {
	value = jsvalue.Trim(value)
	if value == "" {
		return jsvalue.Obj(jsvalue.Property("value", jsvalue.Nil()), jsvalue.Property("reason", jsvalue.Str(absent)))
	}
	return jsvalue.Obj(jsvalue.Property("value", jsvalue.Str(value)), jsvalue.Property("reason", jsvalue.Nil()))
}

func (r *journalResearch) metadata(stamp journalResearchStamp) (jsvalue.Value, error) {
	p := jsvalue.Property
	s := r.summary
	const metadataName = "osi-journal-research-metadata"
	const schemaName = "osi-journal-research"
	const csvSafety = "formula-prefix apostrophe; exact source strings are in records.ndjson"
	const lossless = "records.ndjson"
	pkgMembers := researchStringArray("entries.csv", "values.csv", "vocab_mappings.csv", lossless, "manifest.json")
	metaDescriptor := jsvalue.Obj(
		p("name", jsvalue.Str(metadataName)),
		p("version", jsvalue.Num(1)),
		p("sections", researchStringArray("coverage", "selection", "source", "exporter", "schema", "context_generator",
			"catalog", "definitions", "mapping_sources", "unit_transformations", "record_counts", "provenance")),
		p("unavailable_fact_shape", researchStringArray("value", "reason")),
	)
	schemaDescriptor := jsvalue.Obj(
		p("name", jsvalue.Str(schemaName)),
		p("version", jsvalue.Num(1)),
		p("entry_shape", jsvalue.Str("journal_entry_aggregate_without_author_or_owner_identity")),
		p("value_shape", jsvalue.Str("typed_long_form_with_entered_and_canonical_units")),
		p("missing_value_field", jsvalue.Str("value_status")),
		p("package_members", pkgMembers),
		p("csv_string_safety", jsvalue.Str(csvSafety)),
		p("lossless_member", jsvalue.Str(lossless)),
	)
	metaCanonical, err := jsvalue.Canonical(metaDescriptor)
	if err != nil {
		return jsvalue.Value{}, err
	}
	schemaCanonical, err := jsvalue.Canonical(schemaDescriptor)
	if err != nil {
		return jsvalue.Value{}, err
	}
	return jsvalue.Obj(
		p("metadata_contract", jsvalue.Obj(
			p("name", jsvalue.Str(metadataName)),
			p("version", jsvalue.Num(1)),
			p("hash_scope", jsvalue.Str("research_metadata_semantic_descriptor_v1")),
			p("hash_sha256", jsvalue.Str(journalResearchSHA(metaCanonical))),
		)),
		p("dataset_uuid", jsvalue.Str(stamp.DatasetID)),
		p("export_uuid", jsvalue.Str(stamp.ExportID)),
		p("generated_at", jsvalue.Str(stamp.GeneratedAt)),
		p("coverage", jsvalue.Obj(
			p("occurred_from", researchNullable(s.rangeStart[0])),
			p("occurred_to", researchNullable(s.rangeStart[1])),
			p("occurred_end_from", researchNullable(s.rangeEnd[0])),
			p("occurred_end_to", researchNullable(s.rangeEnd[1])),
			p("occurred_end_semantics", jsvalue.Str("occurred_end_or_occurred_start_for_instantaneous_entries")),
			p("recorded_from", researchNullable(s.recorded[0])),
			p("recorded_to", researchNullable(s.recorded[1])),
		)),
		p("selection", r.selectionJSON()),
		p("source", jsvalue.Obj(
			p("system", jsvalue.Str("OSI OS edge")),
			p("authority", jsvalue.Str("edge-canonical")),
			p("gateway_device_eui", jsvalue.Str(r.principal.gateway)),
			p("farm_identifier", researchFact("", "farm_identifier_not_recorded")),
			p("zone_uuids", researchStringArray(s.zones...)),
			p("plot_uuids", researchStringArray(s.plots...)),
		)),
		p("exporter", jsvalue.Obj(
			p("name", jsvalue.Str("osi-journal")),
			p("version", researchFact("1.0.0", "")),
			p("edge_build_version", researchFact(stamp.Build, "edge_build_version_unavailable")),
			p("commit", researchFact(stamp.Commit, "edge_build_commit_unavailable")),
		)),
		p("schema", jsvalue.Obj(
			p("name", jsvalue.Str(schemaName)),
			p("version", jsvalue.Num(1)),
			p("hash_scope", jsvalue.Str("logical_research_schema_descriptor_v1")),
			p("hash_sha256", jsvalue.Str(journalResearchSHA(schemaCanonical))),
			p("package_members", pkgMembers),
			p("csv_string_safety", jsvalue.Str(csvSafety)),
			p("lossless_member", jsvalue.Str(lossless)),
		)),
		p("context_generator", researchGeneratorMetadata(s)),
		p("catalog", jsvalue.Obj(
			p("hash_scope", jsvalue.Str("core_catalog_state")),
			p("core_version", jsvalue.Num(r.state.version.number())),
			p("core_hash", r.state.hash.json()),
			p("scoped_effective_hash", researchFact("", "scoped_catalog_hash_not_materialized")),
		)),
		p("definitions", jsvalue.Obj(
			p("templates", researchDefinitions(s.templates, r.catalog.templates, "template_definition_not_installed")),
			p("layouts", researchDefinitions(s.layouts, r.catalog.layouts, "layout_definition_not_installed")),
		)),
		p("mapping_sources", researchMappingSources(r.catalog.mappings)),
		p("unit_transformations", researchUnits(s.units, r.catalog.vocab)),
		p("record_counts", jsvalue.Obj(
			p("entries", jsvalue.Num(float64(s.entries))),
			p("values", jsvalue.Num(float64(s.values))),
			p("vocab_mappings", jsvalue.Num(float64(len(r.catalog.mappings)))),
		)),
		p("provenance", jsvalue.Obj(
			p("author_identity_included", jsvalue.Bool(false)),
			p("owner_identity_included", jsvalue.Bool(false)),
			p("context_snapshot_semantics", jsvalue.Str("frozen-at-entry-finalization")),
			p("missing_values", jsvalue.Str("value_status distinguishes not_observed, not_applicable, and below_detection")),
		)),
	), nil
}

func researchGeneratorMetadata(summary journalResearchSummary) jsvalue.Value {
	p := jsvalue.Property
	count := func(n int, reason string) jsvalue.Value {
		flag := jsvalue.Nil()
		if n != 0 {
			flag = jsvalue.Str(reason)
		}
		return jsvalue.Obj(p("count", jsvalue.Num(float64(n))), p("reason", flag))
	}
	generators := make([]jsvalue.Value, len(summary.generators))
	for i, gen := range summary.generators {
		generators[i] = jsvalue.Obj(
			p("generator_name", jsvalue.Str(gen.name)),
			p("generator_version", jsvalue.Num(gen.version)),
			p("generator_contract_sha256", jsvalue.Str(gen.contract)),
			p("entry_count", jsvalue.Num(float64(gen.count))),
		)
	}
	return jsvalue.Obj(
		p("hash_scope", jsvalue.Str("frozen_context_json_generator_contract")),
		p("pinned", jsvalue.Arr(generators...)),
		p("per_capture_binary_hash", researchFact("", "context_generator_binary_hash_not_recorded_at_capture")),
		p("unpinned_entries", count(summary.unpinned, "context_generator_pin_not_recorded")),
		p("no_context_entries", count(summary.noContext, "context_snapshot_not_recorded")),
	)
}

func researchRawHash(raw jsvalue.Value) jsvalue.Value {
	if raw.Kind != jsvalue.String {
		return jsvalue.Nil()
	}
	return jsvalue.Str(journalResearchSHA([]byte(raw.MustString())))
}

func researchDefinitions(uses []journalResearchVersion, rows []jsvalue.Value, absent string) jsvalue.Value {
	p := jsvalue.Property
	index := make(map[journalResearchVersion]jsvalue.Value, len(rows))
	for _, row := range rows {
		code, version := row.Get("code"), row.Get("version")
		if code.Kind == jsvalue.String && version.Kind == jsvalue.Number {
			index[journalResearchVersion{code: code.MustString(), version: version.Num}] = row
		}
	}
	results := make([]jsvalue.Value, len(uses))
	for i, use := range uses {
		hash := researchRawHash(index[use].Get("definition_json"))
		reason := jsvalue.Nil()
		if hash.Kind == jsvalue.Null {
			reason = jsvalue.Str(absent)
		}
		results[i] = jsvalue.Obj(
			p("code", jsvalue.Str(use.code)),
			p("version", jsvalue.Num(use.version)),
			p("hash_scope", jsvalue.Str("raw_definition_json_utf8")),
			p("definition_sha256", hash),
			p("reason", reason),
		)
	}
	return jsvalue.Arr(results...)
}

func researchMappingSources(rows []jsvalue.Value) jsvalue.Value {
	type source struct {
		uri, version jsvalue.Value
		url          string
		count        int
	}
	index := make(map[string]int)
	var sources []source
	for _, row := range rows {
		uri, version := researchNullable(row.Get("scheme_uri")), researchNullable(row.Get("scheme_version"))
		link := row.Get("source_uri")
		url := ""
		if link.Kind == jsvalue.String {
			url = jsvalue.Trim(link.MustString())
		}
		key := storedOfJS(uri).orString("") + "\x00" + storedOfJS(version).orString("") + "\x00" + url
		i, exists := index[key]
		if !exists {
			i = len(sources)
			index[key] = i
			sources = append(sources, source{uri: uri, version: version, url: url})
		}
		sources[i].count++
	}
	slices.SortStableFunc(sources, func(a, b source) int {
		if n := researchStringCompare(storedOfJS(a.uri).orString(""), storedOfJS(b.uri).orString("")); n != 0 {
			return n
		}
		if n := researchStringCompare(storedOfJS(a.version).orString(""), storedOfJS(b.version).orString("")); n != 0 {
			return n
		}
		return researchStringCompare(a.url, b.url)
	})
	p := jsvalue.Property
	result := make([]jsvalue.Value, len(sources))
	for i, src := range sources {
		result[i] = jsvalue.Obj(
			p("scheme_uri", src.uri),
			p("scheme_version", src.version),
			p("source_uri", researchFact(src.url, "mapping_source_uri_not_recorded")),
			p("license", researchFact("", "mapping_license_not_recorded")),
			p("mapping_count", jsvalue.Num(float64(src.count))),
		)
	}
	return jsvalue.Arr(result...)
}

func researchUnits(uses []journalResearchUnit, vocab []jsvalue.Value) jsvalue.Value {
	index := make(map[string]jsvalue.Value, len(vocab))
	for _, row := range vocab {
		if code := row.Get("code"); code.Kind == jsvalue.String {
			index[code.MustString()] = row
		}
	}
	p := jsvalue.Property
	result := make([]jsvalue.Value, len(uses))
	for i, use := range uses {
		row := index[use.code]
		hash := jsvalue.Nil()
		transformation := jsvalue.Nil()
		reason := jsvalue.Str("unit_definition_not_installed")
		if kind := row.Get("kind"); kind.Kind == jsvalue.String && kind.MustString() == "unit" {
			raw := row.Get("constraints_json")
			hash = researchRawHash(raw)
			var constraints jsvalue.Value
			if raw.Kind == jsvalue.String {
				constraints, _ = jsvalue.Parse([]byte(raw.MustString()))
			}
			toCanonical := constraints.Get("to_canonical")
			formula := jsvalue.Nil()
			reason = jsvalue.Str("unit_transformation_not_recorded")
			if toCanonical.Kind == jsvalue.Object || toCanonical.Kind == jsvalue.Array {
				reason = jsvalue.Nil()
				formula = jsvalue.Str("canonical_value = entered_value * scale + offset")
			} else {
				toCanonical = jsvalue.Nil()
			}
			transformation = jsvalue.Obj(
				p("quantity_kind", researchNullable(row.Get("quantity_kind"))),
				p("basis", researchNullable(row.Get("basis"))),
				p("dimension", researchNullable(constraints.Get("dimension"))),
				p("to_canonical", toCanonical),
				p("formula", formula),
			)
		}
		result[i] = jsvalue.Obj(
			p("unit_code", jsvalue.Str(use.code)),
			p("roles", researchStringArray(use.roles...)),
			p("transformation", transformation),
			p("hash_scope", jsvalue.Str("raw_constraints_json_utf8")),
			p("definition_sha256", hash),
			p("reason", reason),
		)
	}
	return jsvalue.Arr(result...)
}
