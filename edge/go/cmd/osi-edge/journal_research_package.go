package main

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"time"

	"osi-edge/internal/httpbody"
	"osi-edge/internal/jsvalue"
)

const journalResearchPackagePath = "/api/journal/export.package"

var journalPackageEntryColumns = []string{
	"contract_version", "entry_uuid", "plot_uuid", "zone_uuid", "device_eui",
	"season_uuid", "season_crop", "season_variety", "campaign_uuid", "protocol_code",
	"protocol_version", "observation_unit_code", "pass_uuid", "batch_uuid", "activity_code",
	"template_code", "template_version", "layout_code", "layout_version", "catalog_version",
	"occurred_start", "occurred_end", "occurred_timezone", "occurred_utc_offset_minutes",
	"recorded_at", "origin", "status", "voided_at", "void_reason", "note", "context_json",
	"sync_version", "gateway_device_eui", "created_at", "updated_at", "deleted_at",
}

var journalPackageValueColumns = []string{
	"entry_uuid", "attribute_code", "group_index", "value_status", "entered_value_num",
	"entered_unit_code", "value_num", "value_text", "unit_code",
}

func init() {
	registerWithCatch("GET", "/api/journal/export.package", (*backend).getJournalResearchPackage, journalReadCatch)
}

func (b *backend) getJournalResearchPackage(w http.ResponseWriter, r *http.Request, _ params, _ httpbody.Body) {
	b.serveJournalResearchPackage(w, r, false)
}

func (b *backend) serveJournalResearchPackage(w http.ResponseWriter, r *http.Request, userSurface bool) {
	b.serveJournalResearch(w, r, userSurface, journalResearchPackagePath, "application/zip", ".zip", (*journalResearch).writePackage)
}

type journalPackageWalk func(func(jsvalue.Value) error) error

func (r *journalResearch) writePackage(ctx context.Context, stamp journalResearchStamp, write func(string) error) error {
	generated, err := time.Parse(time.RFC3339Nano, stamp.GeneratedAt)
	if err != nil {
		return err
	}
	archive, err := newJournalStoredZIP(generated, write)
	if err != nil {
		return err
	}
	members := make([]jsvalue.Value, 0, 4)
	valuesKey := jsvalue.Str("values").Text
	walkEntries := func(visit func(jsvalue.Value) error) error {
		return r.eachPage(ctx, func(page []jsvalue.Value) error {
			for _, entry := range page {
				row := journalResearchEntry(entry)
				// NDJSON entry records keep the aggregate order and exclude child values.
				row.Fields = slices.DeleteFunc(row.Fields, func(field jsvalue.Field) bool {
					return slices.Equal(valuesKey, field.Key)
				})
				if err := visit(row); err != nil {
					return err
				}
			}
			return nil
		})
	}
	walkValues := func(visit func(jsvalue.Value) error) error {
		return r.eachPage(ctx, func(page []jsvalue.Value) error {
			for _, entry := range page {
				for _, value := range journalResearchValueRows(entry) {
					if err := visit(value); err != nil {
						return err
					}
				}
			}
			return nil
		})
	}
	mappings := r.mappingRows()
	walkMappings := func(visit func(jsvalue.Value) error) error {
		for _, row := range mappings {
			if err := visit(row); err != nil {
				return err
			}
		}
		return nil
	}
	formats := []struct {
		name, recordType string
		columns          []string
		walk             journalPackageWalk
	}{
		{"entries.csv", "entry", journalPackageEntryColumns, walkEntries},
		{"values.csv", "value", journalPackageValueColumns, walkValues},
		{"vocab_mappings.csv", "vocab_mapping", journalResearchMappingColumns, walkMappings},
	}
	for _, format := range formats {
		member, err := archive.member(format.name, func(write func(string) error) error {
			header, err := journalPackageCSVLine(format.columns, jsvalue.Value{})
			if err != nil {
				return err
			}
			if err := write(header); err != nil {
				return err
			}
			return writeJournalPackageRows(format.walk, func(row jsvalue.Value) (string, error) {
				return journalPackageCSVLine(format.columns, row)
			}, write)
		})
		if err != nil {
			return err
		}
		members = append(members, member)
	}
	records, err := archive.member("records.ndjson", func(write func(string) error) error {
		for _, format := range formats {
			if err := writeJournalPackageRows(format.walk, func(row jsvalue.Value) (string, error) {
				data, err := jsvalue.Stringify(jsvalue.Obj(
					jsvalue.Property("record_type", jsvalue.Str(format.recordType)),
					jsvalue.Property("data", row),
				))
				return string(data) + "\n", err
			}, write); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	members = append(members, records)
	metadata, err := r.metadata(stamp)
	if err != nil {
		return err
	}
	encodedMeta, err := jsvalue.Stringify(metadata)
	if err != nil {
		return err
	}
	p := jsvalue.Property
	manifest, err := jsvalue.Stringify(jsvalue.Obj(
		p("schema", jsvalue.Str("osi-journal-research-package-v1")),
		p("research_metadata", metadata),
		p("members", jsvalue.Arr(members...)),
		p("record_counts", metadata.Get("record_counts")),
		p("checksums", jsvalue.Obj(p("research_metadata_sha256", jsvalue.Str(journalResearchSHA(encodedMeta))))),
		p("missing_value_semantics", jsvalue.Str("See values.csv value_status; blank values are not assumed observed.")),
	))
	if err != nil {
		return err
	}
	if _, err := archive.member("manifest.json", func(write func(string) error) error {
		return write(string(manifest))
	}); err != nil {
		return err
	}
	return archive.finish()
}

func journalPackageCSVLine(columns []string, row jsvalue.Value) (string, error) {
	var line strings.Builder
	for i, column := range columns {
		if i != 0 {
			line.WriteByte(',')
		}
		value := row.Get(column)
		if row.Kind == jsvalue.Undefined {
			value = jsvalue.Str(column)
		}
		if err := appendJournalCSVCell(&line, value); err != nil {
			return "", err
		}
	}
	line.WriteString("\r\n")
	return line.String(), nil
}

func writeJournalPackageRows(walk journalPackageWalk, serialize func(jsvalue.Value) (string, error), write func(string) error) error {
	var chunk strings.Builder
	if err := walk(func(row jsvalue.Value) error {
		line, err := serialize(row)
		if err != nil {
			return err
		}
		if chunk.Len() > 0 && len(line) > journalExportChunkSize-chunk.Len() {
			if err := write(chunk.String()); err != nil {
				return err
			}
			chunk.Reset()
		}
		if len(line) >= journalExportChunkSize {
			// The transport splits a single oversized row into bounded writes.
			return write(line)
		}
		chunk.WriteString(line)
		return nil
	}); err != nil {
		return err
	}
	if chunk.Len() > 0 {
		return write(chunk.String())
	}
	return nil
}
