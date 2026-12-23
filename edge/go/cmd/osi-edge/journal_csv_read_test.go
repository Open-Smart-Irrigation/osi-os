package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"osi-edge/internal/jsvalue"
)

func journalCSVFixture(t *testing.T) *farmDB {
	t.Helper()
	db, err := openDB(copySeed(t, t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	var fixture struct {
		Steps []struct{ ID, SQL string }
	}
	if err := json.Unmarshal(readFixture(t, "../../../harness/scenarios/wp15-journal-csv.json"), &fixture); err != nil {
		t.Fatal(err)
	}
	for _, step := range fixture.Steps {
		if step.ID == "seed-width-cases" {
			break
		}
		if step.SQL != "" {
			if _, err := db.ExecContext(context.Background(), step.SQL); err != nil {
				t.Fatal(err)
			}
		}
	}
	return db
}

func TestJournalCSVWriterDuringExport(t *testing.T) {
	db := journalCSVFixture(t)
	b := &backend{db: db}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	sel, err := parseJournalEntrySelection(jsvalue.Obj())
	if err != nil {
		t.Fatal(err)
	}
	actor := storedOf(snapshotActor)
	p := journalReadPrincipal{actor: snapshotActor, owner: actor, userID: 5101, gateway: "0016C001F1000001"}
	write := string(readFixture(t, "../../../harness/fixtures/wp15-csv-snapshot-writer.sql"))
	var traces [2][32]byte
	for i := range traces {
		var out bytes.Buffer
		started := false
		err := db.withReadSnapshot(ctx, func(q farmReadQueries) error {
			return b.exportJournalCSV(ctx, q, p, false, sel, func() error { return nil }, func(text string) error {
				out.WriteString(text)
				if i == 0 && !started {
					started = true
					return db.withImmediateTx(ctx, func(conn *farmConn) error {
						_, err := conn.ExecContext(ctx, write)
						return err
					})
				}
				return nil
			})
		})
		if err != nil {
			t.Fatal(err)
		}
		for _, marker := range []string{"committed-during-export", "new-column-cell", "value.9.attr.observation_text.status"} {
			if strings.Contains(out.String(), marker) != (i == 1) {
				t.Fatalf("export %d, inconsistent snapshot marker %q", i, marker)
			}
		}
		traces[i] = sha256.Sum256(out.Bytes())
	}
	t.Logf("WP15-CSV-SNAPSHOT old=%x fresh=%x", traces[0], traces[1])
}

type journalCSVWire struct {
	http.ResponseWriter
	socket net.Conn
	writes []int
}

func (w *journalCSVWire) SetWriteDeadline(deadline time.Time) error {
	if w.socket != nil {
		return w.socket.SetWriteDeadline(deadline)
	}
	return nil
}
func (w *journalCSVWire) FlushError() error { return nil }
func (w *journalCSVWire) Write(p []byte) (int, error) {
	w.writes = append(w.writes, len(p))
	if w.socket != nil {
		return w.socket.Write(p)
	}
	return w.ResponseWriter.Write(p)
}

func TestJournalCSVWriteChunks(t *testing.T) {
	rec := httptest.NewRecorder()
	w := &journalCSVWire{ResponseWriter: rec}
	want := strings.Repeat("漢", 24000)
	if err := writeJournalExportChunks(context.Background(), w, time.Second, want); err != nil {
		t.Fatal(err)
	}
	if len(w.writes) != 2 || w.writes[0] != 65536 || rec.Body.String() != want {
		t.Fatalf("chunk boundaries %v or incorrect body", w.writes)
	}
}

func TestJournalCSVStreamDeadlineAndSnapshotCleanup(t *testing.T) {
	db := journalCSVFixture(t)
	b := &backend{db: db}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	sel, err := parseJournalEntrySelection(jsvalue.Obj())
	if err != nil {
		t.Fatal(err)
	}
	actor := storedOf(snapshotActor)
	p := journalReadPrincipal{actor: snapshotActor, owner: actor, userID: 5101, gateway: "0016C001F1000001"}

	socket, peer := net.Pipe()
	defer socket.Close()
	defer peer.Close()
	w := &journalCSVWire{ResponseWriter: httptest.NewRecorder(), socket: socket}
	err = db.withReadSnapshot(ctx, func(q farmReadQueries) error {
		return b.exportJournalCSV(ctx, q, p, false, sel, func() error {
			_, err := db.ExecContext(ctx, "UPDATE journal_entries SET note='after-header' WHERE user_id=5101")
			return err
		}, func(data string) error {
			return writeJournalExportChunks(ctx, w, 40*time.Millisecond, data)
		})
	})
	if !errors.Is(err, os.ErrDeadlineExceeded) || len(w.writes) != 1 {
		t.Fatalf("blocking writer = %v, writes = %v", err, w.writes)
	}
	var busy, frames, checkpointed int
	if err := db.QueryRowContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE)").Scan(&busy, &frames, &checkpointed); err != nil || busy != 0 {
		t.Fatalf("after failed stream: checkpoint busy=%d err=%v", busy, err)
	}
}

func TestJournalCSVHTTPAbortReleasesSnapshot(t *testing.T) {
	db := journalCSVFixture(t)
	b := &backend{db: db}
	t.Setenv("AUTH_TOKEN_SECRET", historyTestSecret)
	t.Setenv("DEVICE_EUI", "0016C001F1000001")
	t.Setenv("DEVICE_EUI_CONFIDENCE", "authoritative")
	t.Setenv("OSI_SCOPED_ACCESS", "0")
	req := httptest.NewRequest("GET", "/api/journal/export.csv", nil)
	req.Header.Set("Authorization", historySignedToken(`{"iat":4102444800000,"userId":5101,"username":"snapshot-fixture","exp":4102444800000}`))
	socket, peer := net.Pipe()
	defer socket.Close()
	peer.Close()
	rec := httptest.NewRecorder()
	w := &journalCSVWire{ResponseWriter: rec, socket: socket}
	func() {
		defer func() {
			if got := recover(); got != http.ErrAbortHandler {
				t.Errorf("disconnect recovered as %v", got)
			}
		}()
		serveJournalRead(b, w, req)
	}()
	if rec.Code != 200 || rec.Body.Len() != 0 || len(w.writes) > 1 {
		t.Fatalf("published error response: status=%d body=%q writes=%v", rec.Code, rec.Body, w.writes)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := db.ExecContext(ctx, "UPDATE journal_entries SET note='after-disconnect' WHERE user_id=5101"); err != nil {
		t.Fatal(err)
	}
	var busy, frames, checkpointed int
	if err := db.QueryRowContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE)").Scan(&busy, &frames, &checkpointed); err != nil || busy != 0 {
		t.Fatalf("after disconnect: checkpoint busy=%d err=%v", busy, err)
	}
}
