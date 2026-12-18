package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"osi-edge/internal/jsvalue"
)

func TestSyncRuntimeStatusReadsLiveDatabase(t *testing.T) {
	path := copySeed(t, t.TempDir())
	db, err := openDB(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	ctx := t.Context()
	if _, err := db.ExecContext(ctx, `
		INSERT INTO sync_cursor(peer_node,last_full_backfill_at,last_event_at)
		VALUES ('cloud','2026-11-30T16:00:00.000Z','2026-11-30T17:00:00.000Z');
		PRAGMA query_only=ON;`); err != nil {
		t.Fatal(err)
	}

	status, err := db.readSyncRuntimeStatus(ctx, time.Date(2026, 11, 30, 18, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	outbox := jsvalue.Obj(status.outbox...)
	if got := outbox.Get("pendingOutboxCount"); got.MustNumber() != 0 {
		t.Fatalf("pending count = %v, want 0", got)
	}
	if got := outbox.Get("lastBootstrapSuccessAt").MustString(); got != "2026-11-30T16:00:00.000Z" {
		t.Fatalf("bootstrap cursor = %q", got)
	}
	if got := outbox.Get("lastMirroredEventAt").MustString(); got != "2026-11-30T17:00:00.000Z" {
		t.Fatalf("event cursor = %q", got)
	}
	health := status.dbHealth
	if health.DBPath != path || health.InitializedAt == nil || health.LastPragmaAt == nil ||
		*health.InitializedAt != *health.LastPragmaAt ||
		health.JournalMode == nil || *health.JournalMode != "wal" ||
		health.Synchronous == nil || *health.Synchronous != 1 ||
		health.QuickCheck != "ok" || len(health.QuickCheckDetail) != 0 || health.LastError != nil {
		t.Fatalf("unexpected SQLite health: %+v", health)
	}
	if _, err := time.Parse(time.RFC3339Nano, *health.InitializedAt); err != nil {
		t.Fatalf("invalid initialization timestamp: %v", err)
	}

	res := httptest.NewRecorder()
	(&backend{db: db}).ServeHTTP(res, httptest.NewRequest("GET", "/api/sync/state", nil))
	if res.Code != http.StatusUnauthorized {
		t.Fatalf("public sync state = %d, want unauthorized 401", res.Code)
	}
}

func TestSyncRuntimeStatusKeepsFailedObservationsExplicit(t *testing.T) {
	db, err := openDB(copySeed(t, t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	if _, err := db.readSyncRuntimeStatus(ctx, time.Now()); !errors.Is(err, context.Canceled) {
		t.Fatalf("outbox observation error = %v, want canceled", err)
	}
	health := db.readSyncDBHealth(ctx)
	if health.Synchronous == nil || *health.Synchronous != 1 || health.LastError != nil || health.QuickCheck != "error" ||
		len(health.QuickCheckDetail) != 1 || health.QuickCheckDetail[0] != "context canceled" {
		t.Fatalf("failed health observation: %+v", health)
	}
}

func TestSyncRuntimeStatusReportsQuickCheckFailure(t *testing.T) {
	db, err := openDB(copySeed(t, t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	health := db.readSyncDBHealth(t.Context())
	if health.QuickCheck != "error" || len(health.QuickCheckDetail) != 1 ||
		health.LastError == nil || health.LastError.Message != health.QuickCheckDetail[0] ||
		health.Synchronous == nil || *health.Synchronous != 1 {
		t.Fatalf("quick check failure = %+v", health)
	}
	if _, err := time.Parse(time.RFC3339Nano, health.LastError.At); err != nil {
		t.Fatalf("invalid last error timestamp: %v", err)
	}
}
