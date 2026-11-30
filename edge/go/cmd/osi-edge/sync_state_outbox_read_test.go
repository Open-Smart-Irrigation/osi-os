package main

import (
	"encoding/json"
	"os"
	"testing"
	"time"

	"osi-edge/internal/jsvalue"
)

func TestSyncStateOutboxReadOracle(t *testing.T) {
	raw, err := os.ReadFile("testdata/sync-state-outbox-read.vectors.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixture struct {
		Now   time.Time
		DDL   string
		Cases []struct {
			Name      string
			SQL       string
			Want      json.RawMessage
			WantError string
		}
	}
	if err := json.Unmarshal(raw, &fixture); err != nil {
		t.Fatal(err)
	}
	for _, tc := range fixture.Cases {
		t.Run(tc.Name, func(t *testing.T) {
			db, err := openTestFarmDB("sqlite", ":memory:")
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			if _, err := db.Exec(fixture.DDL + tc.SQL + "\nPRAGMA query_only = ON;"); err != nil {
				t.Fatal(err)
			}

			fields, err := readSyncStateOutbox(t.Context(), db, fixture.Now)
			if tc.WantError != "" {
				if err == nil || zoneDBMessage(err) != tc.WantError || len(fields) != 0 {
					t.Fatalf("read = %v, %v, want %q and no fields", fields, err, tc.WantError)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			got, err := jsvalue.Stringify(jsvalue.Obj(fields...))
			if err != nil {
				t.Fatal(err)
			}
			want, err := jsvalue.Parse(tc.Want)
			if err != nil {
				t.Fatal(err)
			}
			wantJSON, err := jsvalue.Stringify(want)
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != string(wantJSON) {
				t.Fatalf("got  %s\nwant %s", got, wantJSON)
			}
		})
	}
}
