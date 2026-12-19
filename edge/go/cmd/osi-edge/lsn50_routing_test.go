package main

// The routing of a modeless LSN50 frame. Read Device Config reads the device
// row once and Apply Config branches on that row (de8abaa0), so a frame falls
// into one branch whatever the configured mode does meanwhile.

import (
	"context"
	"fmt"
	"testing"
	"time"

	"osi-edge/internal/ingest"
)

// While another writer flips the configured mode between MOD1 and MOD9, every
// modeless uplink through the handler stores exactly one row in one of the two
// modes; none is dropped between a mode read and the write.
func TestLSN50ModeFlipStoresEveryUplink(t *testing.T) {
	ctx := context.Background()
	h := newLSN50Harness(t, "UTC", false)
	h.exec("UPDATE devices SET device_mode=1")
	handler := &lsn50DendroIngest{}
	stop, flipped := make(chan struct{}), make(chan error, 1)
	go func() {
		for mode := 1; ; mode = 10 - mode {
			select {
			case <-stop:
				flipped <- nil
				return
			default:
			}
			if _, err := h.b.db.ExecContext(ctx, `UPDATE devices SET device_mode = ? WHERE deveui = ?`, mode, lsn50EUI); err != nil {
				flipped <- err
				return
			}
		}
	}()
	const uplinks = 300
	now := time.Date(2026, 10, 8, 12, 0, 0, 0, time.UTC)
	for i := range uplinks {
		at := now.Add(-time.Duration(uplinks-i) * time.Second).Format(time.RFC3339)
		body := `{"deviceInfo":{"devEui":"` + lsn50EUI + `","deviceProfileName":"TestLSN50 profile"},"time":"` + at +
			`","fPort":2,"object":{"BatV":3.1},"deduplicationId":"` + fmt.Sprintf("flip-%d", i) + `"}`
		if err := handler.ingestAt(h.b, ctx, ingest.Uplink{Payload: []byte(body)}, now); err != nil {
			close(stop)
			t.Fatalf("uplink %d: %v", i, err)
		}
	}
	close(stop)
	if err := <-flipped; err != nil {
		t.Fatal(err)
	}
	h.rows(`SELECT COUNT(*) AS n, COUNT(DISTINCT uplink_key) AS keys, SUM(lsn50_mode_code NOT IN (1, 9)) AS other
		FROM device_data`, fmt.Sprintf(`[{"n":%d,"keys":%d,"other":0}]`, uplinks, uplinks))
}
