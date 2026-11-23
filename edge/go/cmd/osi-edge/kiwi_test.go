package main

import (
	"context"
	"database/sql"
	"testing"

	"osi-edge/internal/ingest"
)

func TestKiwiIngestProfileAndDurableKey(t *testing.T) {
	t.Setenv("CHIRPSTACK_PROFILE_KIWI", "configured-kiwi")
	t.Setenv("CHIRPSTACK_APP_FIELD_TESTER", "field-test")
	b := testKiwiBackend(t)
	first := &kiwiIngest{}
	restarted := &kiwiIngest{}

	deliveries := []struct {
		description string
		handler     *kiwiIngest
		body        string
	}{
		{"unknown profile", first, `{"deviceInfo":{"devEui":"sample","deviceProfileName":"SDI12"},"object":{"input5_frequency":485}}`},
		{"Clover profile", first, `{"deviceInfo":{"devEui":"sample","deviceProfileName":"CLOVER"},"object":{"input5_frequency":485}}`},
		{"field tester app", first, `{"deviceInfo":{"devEui":"sample","deviceProfileName":"KIWI","applicationId":"Field-Test"},"object":{"input5_frequency":485}}`},
		{"legacy alias and configured profile", first, `{"deduplicationId":"x","deviceInfo":{"devEui":" sample ","deviceProfileId":"configured-kiwi"},"time":"2025-01-02T03:04:05.123456789+02:00","fPort":99,"object":{"watermark1_frequency":"","input5_frequency":"485","input6_frequency":6431}}`},
		{"repeat in memory", first, `{"deduplicationId":"x","devEui":"sample","deviceProfileName":"KIWI","object":{"input5_frequency":6500}}`},
		{"repeat after restart", restarted, `{"deduplicationId":"x","devEui":"sample","deviceProfileName":"KIWI","object":{"input5_frequency":6500}}`},
	}
	for _, delivery := range deliveries {
		err := delivery.handler.handle(b, context.Background(), ingest.Uplink{Payload: []byte(delivery.body)})
		if err != nil {
			t.Fatalf("%s: %v", delivery.description, err)
		}
	}
	var count int
	if err := b.db.QueryRow("SELECT count(*) FROM device_data").Scan(&count); err != nil || count != 1 {
		t.Fatalf("device_data count = %d, err = %v", count, err)
	}
	var canonical1, legacy1, canonical2, legacy2 float64
	var stamp string
	if err := b.db.QueryRow("SELECT swt_1, swt_wm1, swt_2, swt_wm2, recorded_at FROM device_data").
		Scan(&canonical1, &legacy1, &canonical2, &legacy2, &stamp); err != nil {
		t.Fatal(err)
	}
	if canonical1 != 100 || legacy1 != 100 || canonical2 != 0 || legacy2 != 0 || stamp != "2025-01-02T01:04:05.123Z" {
		t.Errorf("got SWT %v/%v and %v/%v at %s", canonical1, legacy1, canonical2, legacy2, stamp)
	}
}

func testKiwiBackend(t *testing.T) *backend {
	t.Helper()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	db.SetMaxOpenConns(1)
	_, err = db.Exec(`
		PRAGMA foreign_keys = ON;
		CREATE TABLE devices (deveui TEXT PRIMARY KEY);
		CREATE TABLE device_data (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			deveui TEXT NOT NULL REFERENCES devices(deveui),
			swt_wm1 REAL, swt_wm2 REAL, swt_1 REAL, swt_2 REAL, light_lux REAL,
			ambient_temperature REAL, relative_humidity REAL, recorded_at TEXT, uplink_key TEXT
		);
		CREATE UNIQUE INDEX device_data_key ON device_data (deveui, uplink_key) WHERE uplink_key IS NOT NULL;
		INSERT INTO devices (deveui) VALUES ('SAMPLE');
	`)
	if err != nil {
		t.Fatal(err)
	}
	return &backend{db: db}
}
