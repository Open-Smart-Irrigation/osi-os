package main

import "testing"

// A correction affects subsequent captures. The old uplink still carries
// the location revision available when it arrived.
func TestNetworkObservationsLocationSnapshot(t *testing.T) {
	f := newNetworkObservationsTest(t, "1")
	path := networkWritePath(networkWriteOwn, "installation-location")
	f.want("alice", "PUT", path, networkWriteLocationBody(1, 0, "46", ""), 201, "")
	f.capture("before", networkWriteOwn, radioTestTime)
	f.want("alice", "PUT", path, networkWriteLocationBody(2, 1, "47", `,"supersedesRevisionUuid":"`+networkWriteRevisionID(1)+`"`), 201, "")
	f.capture("after", networkWriteOwn, radioTestTime)

	// Use a single instant so that only the row ID breaks the tie.
	page := f.page("alice", "?from="+radioTestTime+"&to="+radioTestTime)
	if page.events() != "after before" {
		t.Fatalf("events = %q", page.events())
	}
	for i, row := range page.Rows {
		location, ok := f.object(row.Metadata)["device_location"].(map[string]any)
		if !ok || location["revision_uuid"] != networkWriteRevisionID(2-i) || location["latitude"] != float64(47-i) {
			t.Errorf("%s location = %v", row.EventID, location)
		}
	}
}

// A matching device and event ID from another installation must not consume
// a page slot, even when both rows are in the same valid store.
func TestNetworkObservationsInstallationIsolation(t *testing.T) {
	f := newNetworkObservationsTest(t, "1")
	f.capture("shared", networkWriteOwn, radioTestTime)
	result, err := f.b.radio.store.db.ExecContext(t.Context(), `INSERT INTO radio_uplinks
 (installation_uuid,deveui,recorded_at,deduplication_id,metadata_json)
 SELECT ?,deveui,recorded_at,deduplication_id,'{}' FROM radio_uplinks`, radioTestInstallation)
	if err != nil {
		t.Fatal(err)
	}
	if n, err := result.RowsAffected(); err != nil || n != 1 {
		t.Fatalf("foreign fixture rows: %d (%v)", n, err)
	}
	page := f.page("alice", networkObservationsTestDay+"&limit=1")
	if page.events() != "shared" || page.Rows[0].Metadata == "{}" || page.Truncated || page.NextOffset != nil {
		t.Fatalf("unexpected page: %+v", page)
	}
}
