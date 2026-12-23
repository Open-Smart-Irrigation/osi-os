package main

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

type journalJSONTestWriter struct {
	journalCSVWire
	beforeWrite func()
}

func (w *journalJSONTestWriter) Write(data []byte) (int, error) {
	w.beforeWrite()
	return w.journalCSVWire.Write(data)
}

func (w *journalJSONTestWriter) SetWriteDeadline(deadline time.Time) error {
	if !deadline.IsZero() {
		deadline = time.Now().Add(40 * time.Millisecond)
	}
	return w.journalCSVWire.SetWriteDeadline(deadline)
}

func TestJournalResearchStreamReleasesSnapshot(t *testing.T) {
	db := journalCSVFixture(t)
	b := &backend{db: db}
	t.Setenv("AUTH_TOKEN_SECRET", historyTestSecret)
	t.Setenv("DEVICE_EUI", "0016C001F1000001")
	t.Setenv("DEVICE_EUI_CONFIDENCE", "authoritative")
	t.Setenv("OSI_SCOPED_ACCESS", "0")
	for _, path := range []string{journalResearchJSONPath, journalResearchPackagePath} {
		for _, cause := range []string{"request-cancelled", "write-deadline", "disconnect"} {
			t.Run(strings.TrimPrefix(path, "/api/journal/")+"/"+cause, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				req := httptest.NewRequest("GET", path, nil).WithContext(ctx)
				req.Header.Set("Authorization", historySignedToken(`{"iat":4102444800000,"userId":5101,"username":"snapshot-fixture","exp":4102444800000}`))

				rec := httptest.NewRecorder()
				w := &journalJSONTestWriter{journalCSVWire: journalCSVWire{ResponseWriter: rec}}
				var peer net.Conn
				if cause != "request-cancelled" {
					var socket net.Conn
					socket, peer = net.Pipe()
					defer socket.Close()
					defer peer.Close()
					w.socket = socket
				}
				w.beforeWrite = func() {
					if len(w.writes) != 0 {
						t.Fatal("a second chunk reached the writer")
					}
					if _, err := db.ExecContext(ctx, "UPDATE journal_entries SET note=? WHERE user_id=5101", cause); err != nil {
						t.Fatal(err)
					}
					switch cause {
					case "request-cancelled":
						cancel()
					case "disconnect":
						peer.Close()
					}
				}

				func() {
					defer func() {
						if got := recover(); got != http.ErrAbortHandler {
							t.Errorf("stream abort = %v", got)
						}
					}()
					serveJournalRead(b, w, req)
				}()
				if rec.Code != http.StatusOK || len(w.writes) != 1 {
					t.Fatalf("stream status=%d writes=%v", rec.Code, w.writes)
				}
				if cause == "request-cancelled" {
					body := rec.Body.String()
					if path == journalResearchJSONPath && !strings.HasSuffix(body, `,"entries":[`) {
						t.Fatal("a cancelled JSON stream emitted bytes beyond the prefix")
					}
					if path == journalResearchPackagePath &&
						(len(body) != 30+len("entries.csv") || !strings.HasPrefix(body, "PK\x03\x04")) {
						t.Fatal("a cancelled ZIP stream emitted bytes beyond the local header")
					}
				} else if rec.Body.Len() != 0 {
					t.Fatal("a failed socket write emitted a second response")
				}

				checkCtx, stop := context.WithTimeout(context.Background(), 3*time.Second)
				defer stop()
				var busy, frames, checkpointed int
				if err := db.QueryRowContext(checkCtx, "PRAGMA wal_checkpoint(TRUNCATE)").Scan(&busy, &frames, &checkpointed); err != nil || busy != 0 {
					t.Fatalf("after stream abort: checkpoint busy=%d err=%v", busy, err)
				}
			})
		}
	}
}
