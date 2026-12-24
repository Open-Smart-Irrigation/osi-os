package main

import (
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// TestJournalV2ReplicationAbsent proves the rul.0003 boundary:
//  1. No timer named "journal-v2-replication" is registered in osi-edge (and tick rejects it).
//  2. No production Go source file under edge/go/ references /api/v2/journal or journal-v2-replication.
//  3. Running every registered cloud HTTP timer on a linked gateway with existing journal_entries rows
//     makes zero requests to /api/v2/journal and leaves existing journal rows untouched.
func TestJournalV2ReplicationAbsent(t *testing.T) {
	if _, exists := timers["journal-v2-replication"]; exists {
		t.Fatal("timer journal-v2-replication must not be registered (rul.0003)")
	}
	for _, name := range cloudTimers {
		if name == "journal-v2-replication" {
			t.Fatal("cloudTimers must not contain journal-v2-replication (rul.0003)")
		}
	}

	// Static check across all non-test Go source files in edge/go.
	goRoot := filepath.Join("..", "..")
	err := filepath.WalkDir(goRoot, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		text := string(raw)
		if strings.Contains(text, "/api/v2/journal") {
			t.Errorf("%s references /api/v2/journal (forbidden by rul.0003)", path)
		}
		if strings.Contains(text, "journal-v2-replication") {
			t.Errorf("%s references journal-v2-replication (forbidden by rul.0003)", path)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk edge/go: %v", err)
	}

	// Runtime check: linked gateway with pre-existing journal rows makes zero
	// /api/v2/journal calls and leaves stored journal rows untouched.
	var mu sync.Mutex
	var paths []string
	h := jobRig(t, cfTransport(func(r *http.Request) (*http.Response, error) {
		mu.Lock()
		paths = append(paths, r.URL.Path)
		mu.Unlock()
		return cycleReply(200, `{"ok":true,"commands":[],"results":[]}`), nil
	}))
	if err := h.tick("journal-v2-replication"); err == nil {
		t.Fatal("tick(journal-v2-replication) must fail as unknown timer")
	}

	h.b.historyExec(t, `INSERT OR IGNORE INTO journal_vocab(code, kind, labels_json, sort_order, active, created_at)
		VALUES ('synthetic_obs', 'activity', '{"en":"Observation"}', 1, 1, '2026-01-01T08:00:00.000Z')`)
	h.b.historyExec(t, `INSERT INTO journal_entries(
		entry_uuid, owner_user_uuid, user_id, author_principal_uuid,
		activity_code, template_code, template_version, layout_code, layout_version, catalog_version,
		occurred_start, occurred_timezone, occurred_utc_offset_minutes, recorded_at, origin, status,
		note, created_at, updated_at
	) VALUES (
		'11111111-1111-4111-8111-111111111111',
		'`+grantAdmin+`', 1, '`+grantAdmin+`',
		'synthetic_obs', 'tpl', 1, 'lay', 1, 1,
		'2026-01-01T08:00:00.000Z', 'UTC', 0, '2026-01-01T08:00:00.000Z', 'edge-ui', 'final',
		'pre-existing card note', '2026-01-01T08:00:00.000Z', '2026-01-01T08:00:00.000Z'
	)`)

	h.seed("a")
	for _, name := range cloudTimers {
		if name == "cloud-heartbeat" {
			continue
		}
		_ = h.tick(name)
	}

	mu.Lock()
	if len(paths) == 0 {
		t.Fatal("expected at least one cloud sync request so the transport is proven active")
	}
	t.Logf("observed cloud sync paths: %v", paths)
	for _, p := range paths {
		if strings.Contains(p, "/api/v2/journal") {
			t.Errorf("unexpected cloud request to %s (forbidden by rul.0003)", p)
		}
	}
	mu.Unlock()

	var count int
	var note string
	if err := h.b.db.QueryRowContext(t.Context(),
		`SELECT COUNT(*), MAX(note) FROM journal_entries WHERE entry_uuid='11111111-1111-4111-8111-111111111111'`,
	).Scan(&count, &note); err != nil {
		t.Fatalf("query journal_entries: %v", err)
	}
	if count != 1 || note != "pre-existing card note" {
		t.Fatalf("existing journal_entries row changed: count=%d note=%q", count, note)
	}
}
