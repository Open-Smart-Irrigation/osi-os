package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"osi-edge/internal/jsvalue"
)

type journalResearchHashes struct {
	Metadata string `json:"research_metadata_sha256"`
	Entries  string `json:"entries_sha256"`
	Values   string `json:"values_sha256"`
}

type journalResearchResult struct {
	hashes  journalResearchHashes
	counts  []byte
	mapping string
	pages   []int
}

func researchObserved(ctx context.Context, r *journalResearch, stamp journalResearchStamp) (journalResearchResult, error) {
	var outcome journalResearchResult
	metadata, err := r.metadata(stamp)
	if err != nil {
		return outcome, err
	}
	data, err := jsvalue.Stringify(metadata)
	if err != nil {
		return outcome, err
	}
	outcome.hashes.Metadata = journalResearchSHA(data)
	outcome.counts, err = jsvalue.Stringify(metadata.Get("record_counts"))
	if err != nil {
		return outcome, err
	}
	mappings, err := jsvalue.Stringify(jsvalue.Arr(r.mappingRows()...))
	if err != nil {
		return outcome, err
	}
	outcome.mapping = journalResearchSHA(mappings)

	entries, values := newResearchArrayHash(), newResearchArrayHash()
	err = r.eachPage(ctx, func(page []jsvalue.Value) error {
		outcome.pages = append(outcome.pages, len(page))
		for _, entry := range page {
			projected := journalResearchEntry(entry)
			for _, key := range []string{"owner_user_uuid", "author_principal_uuid", "author_label",
				"voided_by_principal_uuid", "user_id"} {
				if projected.Get(key).Kind != jsvalue.Undefined {
					return fmt.Errorf("research entry exposed %s", key)
				}
			}
			encoded, err := jsvalue.Stringify(projected)
			if err != nil {
				return err
			}
			entries.add(encoded)
			for _, value := range journalResearchValueRows(entry) {
				encoded, err := jsvalue.Stringify(value)
				if err != nil {
					return err
				}
				values.add(encoded)
			}
		}
		return nil
	})
	outcome.hashes.Entries, outcome.hashes.Values = entries.finish(), values.finish()
	if err == nil && (entries.count != r.summary.entries || values.count != r.summary.values) {
		err = errors.New("research counts drifted between snapshot scans")
	}
	return outcome, err
}

type journalResearchJSONWire struct {
	Bytes  int
	SHA256 string
}

func requireJournalResearchJSON(t *testing.T, wire journalResearchJSONWire, raw string) {
	t.Helper()
	if len(raw) != wire.Bytes || journalResearchSHA([]byte(raw)) != wire.SHA256 {
		t.Fatalf("JSON body: got %d bytes sha256 %s, want %+v", len(raw), journalResearchSHA([]byte(raw)), wire)
	}
}

func TestJournalResearchOracle(t *testing.T) {
	var expected struct {
		Stamp   journalResearchStamp
		Vectors []struct {
			ID, Gateway               string
			Scoped                    bool
			Actor, Error              int
			Filters, Response, Counts json.RawMessage
			Checksums                 journalResearchHashes
			Mapping                   string `json:"mapping_sha256"`
		}
		WriterProof struct {
			Before, After journalResearchHashes
			Counts        json.RawMessage
		}
	}
	raw := readFixture(t, "testdata/wp15-journal-research.json")
	if err := json.Unmarshal(raw, &expected); err != nil {
		t.Fatal(err)
	}
	wire := map[string]journalResearchJSONWire{}
	if err := json.Unmarshal(readFixture(t, "testdata/wp15-journal-research-json.json"), &wire); err != nil {
		t.Fatal(err)
	}
	db := journalCSVFixture(t)
	b := &backend{db: db}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := db.ExecContext(ctx, string(readFixture(t, "../../../harness/fixtures/wp15-journal-research.sql"))); err != nil {
		t.Fatal(err)
	}
	for _, vector := range expected.Vectors {
		t.Run(vector.ID, func(t *testing.T) {
			gateway := vector.Gateway
			if gateway == "" {
				gateway = "0016C001F1000001"
			}
			actor := fmt.Sprintf("51010000-0000-4000-8000-%012d", vector.Actor)
			principal := journalReadPrincipal{actor: actor, owner: storedOf(actor), gateway: gateway, userID: float64(5100 + vector.Actor)}
			filters, err := jsvalue.Parse(vector.Filters)
			if err != nil {
				t.Fatal(err)
			}
			var observed journalResearchResult
			var body strings.Builder
			err = b.withJournalResearch(ctx, principal, vector.Scoped, filters, func(r *journalResearch) error {
				var err error
				observed, err = researchObserved(ctx, r, expected.Stamp)
				if err != nil {
					return err
				}
				return r.writeJSON(ctx, expected.Stamp, func(chunk string) error {
					body.WriteString(chunk)
					return nil
				})
			})
			if vector.Error != 0 {
				var problem *journalReadProblem
				if !errors.As(err, &problem) || problem.status != vector.Error {
					t.Fatalf("expected %d, got %v", vector.Error, err)
				}
				if body.Len() != 0 {
					t.Fatal("preflight failure emitted JSON")
				}
				var response struct{ Error, Message string }
				if err := json.Unmarshal(vector.Response, &response); err != nil {
					t.Fatal(err)
				}
				if problem.code != response.Error || problem.message != response.Message {
					t.Fatalf("response got %+v, want %+v", problem, response)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			requireJournalResearchJSON(t, wire[vector.ID], body.String())
			var wantCounts bytes.Buffer
			if err := json.Compact(&wantCounts, vector.Counts); err != nil {
				t.Fatal(err)
			}
			if observed.hashes != vector.Checksums || observed.mapping != vector.Mapping ||
				!bytes.Equal(observed.counts, wantCounts.Bytes()) {
				t.Fatalf("counts %s (want %s), hashes %+v (want %+v), mapping %s (want %s)",
					observed.counts, wantCounts.Bytes(), observed.hashes, vector.Checksums, observed.mapping, vector.Mapping)
			}
			switch vector.ID {
			case "legacy-all":
				if !slices.Equal(observed.pages, []int{50, 5}) {
					t.Fatalf("legacy pages = %v", observed.pages)
				}
			case "scoped-all":
				if !slices.Equal(observed.pages, []int{50, 8}) {
					t.Fatalf("scoped pages = %v", observed.pages)
				}
			}
		})
	}
	t.Run("writer", func(t *testing.T) {
		p := journalReadPrincipal{actor: snapshotActor, owner: storedOf(snapshotActor), gateway: "0016C001F1000001", userID: 5101}
		writer := string(readFixture(t, "../../../harness/fixtures/wp15-research-writer.sql"))
		var during, fresh journalResearchResult
		err := b.withJournalResearch(ctx, p, false, jsvalue.Obj(), func(r *journalResearch) error {
			var body strings.Builder
			err := r.writeJSON(ctx, expected.Stamp, func(chunk string) error {
				first := body.Len() == 0
				body.WriteString(chunk)
				if !first {
					return nil
				}
				return db.withImmediateTx(ctx, func(conn *farmConn) error {
					_, err := conn.ExecContext(ctx, writer)
					return err
				})
			})
			if err != nil {
				return err
			}
			requireJournalResearchJSON(t, wire["writer-during"], body.String())
			during, err = researchObserved(ctx, r, expected.Stamp)
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		err = b.withJournalResearch(ctx, p, false, jsvalue.Obj(), func(r *journalResearch) error {
			var err error
			fresh, err = researchObserved(ctx, r, expected.Stamp)
			if err != nil {
				return err
			}
			var body strings.Builder
			if err := r.writeJSON(ctx, expected.Stamp, func(chunk string) error {
				body.WriteString(chunk)
				return nil
			}); err != nil {
				return err
			}
			requireJournalResearchJSON(t, wire["writer-fresh"], body.String())
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		var counts bytes.Buffer
		if err := json.Compact(&counts, expected.WriterProof.Counts); err != nil {
			t.Fatal(err)
		}
		if during.hashes != expected.WriterProof.Before || fresh.hashes != expected.WriterProof.After ||
			!bytes.Equal(fresh.counts, counts.Bytes()) {
			t.Fatalf("writer old %+v fresh %+v rows %s, expected %+v", during.hashes, fresh.hashes, fresh.counts, expected.WriterProof)
		}
	})
}
