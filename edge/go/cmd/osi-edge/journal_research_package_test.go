package main

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"osi-edge/internal/jsvalue"
)

func TestJournalResearchPackageOracle(t *testing.T) {
	var oracle struct {
		Stamp   journalResearchStamp
		Vectors []struct {
			ID, Gateway  string
			Scoped       bool
			Actor, Error int
			Filters      json.RawMessage
		}
	}
	if err := json.Unmarshal(readFixture(t, "testdata/wp15-journal-research.json"), &oracle); err != nil {
		t.Fatal(err)
	}
	var wire map[string]journalResearchJSONWire
	if err := json.Unmarshal(readFixture(t, "testdata/wp15-journal-research-package.json"), &wire); err != nil {
		t.Fatal(err)
	}
	dump := os.Getenv("OSI_TEST_JOURNAL_PACKAGE_DIR")
	db := journalCSVFixture(t)
	b := &backend{db: db}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := db.ExecContext(ctx, string(readFixture(t, "../../../harness/fixtures/wp15-journal-research.sql"))); err != nil {
		t.Fatal(err)
	}
	project := func(stamp journalResearchStamp, p journalReadPrincipal, scoped bool,
		filters jsvalue.Value, change func() error) (string, error) {
		var body strings.Builder
		err := b.withJournalResearch(ctx, p, scoped, filters, func(r *journalResearch) error {
			return r.writePackage(ctx, stamp, func(chunk string) error {
				first := body.Len() == 0
				body.WriteString(chunk)
				if first && change != nil {
					return change()
				}
				return nil
			})
		})
		return body.String(), err
	}
	verify := func(t *testing.T, id, body string) {
		t.Helper()
		if len(body) != wire[id].Bytes || journalResearchSHA([]byte(body)) != wire[id].SHA256 {
			t.Errorf("archive got length=%d sha256=%s, want %+v", len(body), journalResearchSHA([]byte(body)), wire[id])
		}
		if dump != "" {
			if err := os.WriteFile(filepath.Join(dump, id+".zip"), []byte(body), 0600); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, vector := range oracle.Vectors {
		t.Run(vector.ID, func(t *testing.T) {
			gateway := vector.Gateway
			if gateway == "" {
				gateway = "0016C001F1000001"
			}
			id := fmt.Sprintf("51010000-0000-4000-8000-%012d", vector.Actor)
			p := journalReadPrincipal{actor: id, owner: storedOf(id), gateway: gateway, userID: float64(5100 + vector.Actor)}
			filters, err := jsvalue.Parse(vector.Filters)
			if err != nil {
				t.Fatal(err)
			}
			body, err := project(oracle.Stamp, p, vector.Scoped, filters, nil)
			if vector.Error != 0 {
				var problem *journalReadProblem
				if !errors.As(err, &problem) || problem.status != vector.Error || body != "" {
					t.Fatalf("expected pre-header %d, got err=%v body=%d bytes", vector.Error, err, len(body))
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			verify(t, vector.ID, body)
		})
	}
	p := journalReadPrincipal{actor: snapshotActor, owner: storedOf(snapshotActor), gateway: "0016C001F1000001", userID: 5101}
	t.Run("writer", func(t *testing.T) {
		change := string(readFixture(t, "../../../harness/fixtures/wp15-research-writer.sql"))
		body, err := project(oracle.Stamp, p, false, jsvalue.Obj(), func() error {
			return db.withImmediateTx(ctx, func(conn *farmConn) error {
				_, err := conn.ExecContext(ctx, change)
				return err
			})
		})
		if err != nil {
			t.Fatal(err)
		}
		verify(t, "writer-during", body)
		body, err = project(oracle.Stamp, p, false, jsvalue.Obj(), nil)
		if err != nil {
			t.Fatal(err)
		}
		verify(t, "writer-fresh", body)
	})
	t.Run("large-row", func(t *testing.T) {
		const id = "51030000-0000-4000-8000-000000001001"
		_, err := db.ExecContext(ctx, "UPDATE journal_entries SET note=? WHERE entry_uuid=?", " ="+strings.Repeat("漢", 24000), id)
		if err != nil {
			t.Fatal(err)
		}
		stamp := oracle.Stamp
		stamp.GeneratedAt = "2026-07-12T09:14:59.999Z"
		body, err := project(stamp, p, false,
			jsvalue.Obj(jsvalue.Property("entry_uuid", jsvalue.Str(id))), nil)
		if err != nil {
			t.Fatal(err)
		}
		verify(t, "large-row", body)
	})
}

func TestJournalResearchZIPDirectoryBoundary(t *testing.T) {
	var body strings.Builder
	generated := time.Date(2026, 7, 12, 9, 14, 59, 0, time.UTC)
	write := func(chunk string) error {
		body.WriteString(chunk)
		return nil
	}
	archive, err := newJournalStoredZIP(generated, write)
	if err != nil {
		t.Fatal(err)
	}
	// Simulate bytes already sent. Only the tail needs to be retained.
	archive.offset = math.MaxUint32
	archive.members = []journalZIPMember{{name: "entries.csv", offset: math.MaxUint32 - 64}}
	if err := archive.finish(); err != nil {
		t.Fatal(err)
	}
	end := []byte(body.String()[body.Len()-22:])
	if got := binary.LittleEndian.Uint32(end[16:]); got != math.MaxUint32 {
		t.Fatalf("directory offset = %d", got)
	}
	if err := archive.finish(); !errors.Is(err, errJournalZIPSize) {
		t.Fatalf("unrepresentable directory start returned %v", err)
	}
	if _, err := newJournalStoredZIP(generated.AddDate(82, 0, 0), write); err == nil {
		t.Fatal("unrepresentable DOS year accepted")
	}
}
