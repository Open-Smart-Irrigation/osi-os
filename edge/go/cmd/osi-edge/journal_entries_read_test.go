package main

import (
	"context"
	"fmt"
	"os"
	"testing"

	"osi-edge/internal/jsvalue"
)

func TestJournalEntriesSnapshotCacheBoundary(t *testing.T) {
	db := openSnapshotFixture(t)
	b := &backend{db: db}
	t.Setenv("OSI_SCOPED_ACCESS", "1")
	t.Setenv("AUTH_TOKEN_SECRET", historyTestSecret)
	t.Setenv("DEVICE_EUI", "0016C001F1000001")
	t.Setenv("DEVICE_EUI_CONFIDENCE", "authoritative")
	auth := historySignedToken(`{"userId":5101,"username":"snapshot-fixture","exp":4102444800000}`)
	ctx := context.Background()
	principal, problem := b.journalPrincipal(ctx, auth)
	if problem != nil {
		t.Fatal(problem)
	}
	selection, err := parseJournalEntrySelection(jsvalue.Obj())
	if err != nil {
		t.Fatal(err)
	}
	uuid := storedOf(snapshotActor)
	err = db.withReadSnapshot(ctx, func(q farmReadQueries) error {
		reader := &invalidatedSnapshotScope{farmReadQueries: q, invalidate: func(load int) error {
			if load == 1 {
				if _, err := db.ExecContext(ctx, "UPDATE users SET disabled_at='2026-06-02T07:00:00.000Z' WHERE id=5101"); err != nil {
					return err
				}
				b.invalidateScope(uuid)
			}
			return nil
		}}
		page, err := b.listJournalEntries(ctx, reader, principal, true, selection)
		if err != nil {
			return err
		}
		if reader.loads != 2 || len(page.Get("entries").List) != 3 {
			return fmt.Errorf("old snapshot returned %d rows after %d loads", len(page.Get("entries").List), reader.loads)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	// The committed change invalidates once. The subsequent calls share the same
	// backend and perform ordinary cache lookups without a fixture cache reset.
	entries := journalReadRequest(b, "GET", journalEntriesPath, auth)
	catalog := journalReadRequest(b, "GET", journalCatalogPath, auth)
	t.Logf("WP15-CACHE first=200 next-entries=%d next-catalog=%d", entries.Code, catalog.Code)
	checkSignInRefusal(t, entries)
	checkSignInRefusal(t, catalog)
	// Behind the gate, the old snapshot must not have entered the shared cache.
	const denied = `{"error":"forbidden","message":"Account is disabled","details":null}`
	checkJournalHTTP(t, routeBehindGate(b, openJournal((*backend).serveJournalEntries), journalEntriesPath, auth, nil), 403, denied)
	checkJournalHTTP(t, routeBehindGate(b, openJournal((*backend).serveJournalCatalog), journalCatalogPath, auth, nil), 403, denied)
}

func TestJournalEntriesAdmission(t *testing.T) {
	b := &backend{}
	t.Setenv("OSI_EDGE_DATA_ROOT", t.TempDir())
	t.Setenv("AUTH_TOKEN_SECRET", "")
	t.Setenv("JWT_SECRET", "")
	t.Setenv("DEVICE_EUI_CONFIDENCE", "provisional")
	auth := historySignedToken(`{"iat":4102444800000,"userId":5101,"username":"snapshot-fixture","exp":4102444800000}`)
	checkJournalHTTP(t, historyRequest(b, "GET", journalEntriesPath, ""), 401, `{"error":"unauthorized","message":"Unauthorized","details":null}`)
	checkJournalHTTP(t, historyRequest(b, "GET", journalEntriesPath, auth), 503, `{"error":"auth_unavailable","message":"Journal authentication is unavailable","details":null}`)
	t.Setenv("AUTH_TOKEN_SECRET", historyTestSecret)
	// The signed session reaches the gate's account check, so seed an enabled account.
	b.db = openSnapshotFixture(t)
	checkJournalHTTP(t, journalReadRequest(b, "GET", journalEntriesPath, auth), 503, `{"error":"gateway_identity_unavailable","message":"Gateway identity is not ready","details":null}`)
	if _, err := os.Stat(imagePath("/data/db/osi_auth_token_secret")); !os.IsNotExist(err) {
		t.Fatalf("secret lookup changed the fixture: %v", err)
	}
}

func TestJournalEntriesAggregateSize(t *testing.T) {
	// 5e-324 canonicalizes with two digits after expansion of Node's
	// toExponential(1) spelling, while the wire keeps the original number.
	if got := journalFixedNumberSize(5e-324); got != 327 {
		t.Fatalf("expanded subnormal length = %d, want 327", got)
	}
	for _, n := range []struct {
		number float64
		size   int
	}{{1e21, 22}, {-1e21, 23}, {1e-7, 9}, {12.345, 6}} {
		if got := journalFixedNumberSize(n.number); got != n.size {
			t.Fatalf("number %g length = %d, want %d", n.number, got, n.size)
		}
	}
}
