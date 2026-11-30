package syncdbhealth

import (
	"encoding/json"
	"errors"
	"testing"
)

func TestProject(t *testing.T) {
	off := 0
	// Expected wire objects come from the pinned Node-RED projection and helper.
	// The unsupported case catches a fallback that reports an unrun check as ok.
	tests := []struct {
		name     string
		snapshot Snapshot
		check    *QuickCheckResult
		want     string
	}{
		{
			name:     "unsupported",
			snapshot: Snapshot{},
			check:    nil,
			want:     `{"dbPath":"/data/db/farming.db","initializedAt":null,"lastPragmaAt":null,"journalMode":null,"synchronous":null,"quickCheck":"unavailable","quickCheckDetail":[],"lastError":null}`,
		},
		{
			name:     "completed_empty",
			snapshot: Snapshot{},
			check:    &QuickCheckResult{},
			want:     `{"dbPath":"/data/db/farming.db","initializedAt":null,"lastPragmaAt":null,"journalMode":null,"synchronous":null,"quickCheck":"ok","quickCheckDetail":[],"lastError":null}`,
		},
		{
			name:     "mixed_case_ok",
			snapshot: Snapshot{},
			check:    &QuickCheckResult{Rows: []string{"", "", "oK"}},
			want:     `{"dbPath":"/data/db/farming.db","initializedAt":null,"lastPragmaAt":null,"journalMode":null,"synchronous":null,"quickCheck":"ok","quickCheckDetail":[],"lastError":null}`,
		},
		{
			name:     "duplicate_ok",
			snapshot: Snapshot{},
			check:    &QuickCheckResult{Rows: []string{"ok", "OK"}},
			want:     `{"dbPath":"/data/db/farming.db","initializedAt":null,"lastPragmaAt":null,"journalMode":null,"synchronous":null,"quickCheck":"issues","quickCheckDetail":["ok","OK"],"lastError":null}`,
		},
		{
			name:     "padded_ok",
			snapshot: Snapshot{},
			check:    &QuickCheckResult{Rows: []string{"ok "}},
			want:     `{"dbPath":"/data/db/farming.db","initializedAt":null,"lastPragmaAt":null,"journalMode":null,"synchronous":null,"quickCheck":"issues","quickCheckDetail":["ok "],"lastError":null}`,
		},
		{
			name:     "issues",
			snapshot: Snapshot{},
			check:    &QuickCheckResult{Rows: []string{"page 7", "", "page 2", "page 7"}},
			want:     `{"dbPath":"/data/db/farming.db","initializedAt":null,"lastPragmaAt":null,"journalMode":null,"synchronous":null,"quickCheck":"issues","quickCheckDetail":["page 7","page 2","page 7"],"lastError":null}`,
		},
		{
			name:     "failed_query",
			snapshot: Snapshot{},
			check:    &QuickCheckResult{Rows: []string{"partial result"}, Err: errors.New("synthetic query failure")},
			want:     `{"dbPath":"/data/db/farming.db","initializedAt":null,"lastPragmaAt":null,"journalMode":null,"synchronous":null,"quickCheck":"error","quickCheckDetail":["synthetic query failure"],"lastError":null}`,
		},
		{
			name:     "empty_error_message",
			snapshot: Snapshot{},
			check:    &QuickCheckResult{Err: errors.New("")},
			want:     `{"dbPath":"/data/db/farming.db","initializedAt":null,"lastPragmaAt":null,"journalMode":null,"synchronous":null,"quickCheck":"error","quickCheckDetail":["Error"],"lastError":null}`,
		},
		{
			name: "observed_health",
			snapshot: Snapshot{
				DBPath:        "/fixture/farming.db",
				InitializedAt: "2000-01-01T00:00:00.000Z",
				LastPragmaAt:  "2000-01-01T00:00:01.000Z",
				JournalMode:   "wal",
				Synchronous:   &off,
				LastError:     &DatabaseError{At: "2000-01-01T00:00:02.000Z", Message: "synthetic helper failure"},
			},
			check: &QuickCheckResult{Rows: []string{"ok"}},
			want:  `{"dbPath":"/fixture/farming.db","initializedAt":"2000-01-01T00:00:00.000Z","lastPragmaAt":"2000-01-01T00:00:01.000Z","journalMode":"wal","synchronous":0,"quickCheck":"ok","quickCheckDetail":[],"lastError":{"at":"2000-01-01T00:00:02.000Z","message":"synthetic helper failure"}}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			wire, err := json.Marshal(Project(tt.snapshot, tt.check))
			if err != nil {
				t.Fatal(err)
			}
			if got := string(wire); got != tt.want {
				t.Errorf("got %s\nwant %s", got, tt.want)
			}
		})
	}
}
