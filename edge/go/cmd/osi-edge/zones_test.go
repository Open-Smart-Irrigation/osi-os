package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"osi-edge/internal/auth"
	"osi-edge/internal/jsvalue"
)

func TestZoneConfigOutboxPayloadMatchesCassette(t *testing.T) {
	for _, example := range []struct {
		mode, flag, timezone string
	}{
		{"unscoped", "0", "Europe/Zurich"},
		{"scoped", "1", "UTC"},
	} {
		t.Run(example.mode, func(t *testing.T) {
			// Raw payload_json from zones/zone-config-ok, including SQLite's
			// trailing .0 on integral REAL values and the nested key order.
			want := readFixture(t, "testdata/zone-config-outbox-"+example.mode+".json")
			fixedIDs, err := jsvalue.Parse(want)
			if err != nil {
				t.Fatal(err)
			}
			const secret = "synthetic-zone-test-secret"
			t.Setenv("AUTH_TOKEN_SECRET", secret)
			t.Setenv("OSI_SCOPED_ACCESS", example.flag)
			db, err := openDB(copySeed(t, t.TempDir()))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()

			ctx := context.Background()
			exec := func(statement string, args ...any) {
				t.Helper()
				if _, err := db.ExecContext(ctx, statement, args...); err != nil {
					t.Fatal(err)
				}
			}
			gateway := fixedIDs.Get("gateway_device_eui").ToString()
			exec(`INSERT INTO users(id,username,password_hash,created_at,user_uuid)
				VALUES(1,'farmer','synthetic-unused','2026-11-23T00:00:00.000Z',?)`, fixedIDs.Get("user").Get("user_uuid").ToString())
			exec(`INSERT INTO irrigation_zones(id,user_id,name,zone_uuid,gateway_device_eui,timezone,sync_version,notes)
				VALUES(1,1,'Field A prime',?,?,?,3,'Unlinked')`, fixedIDs.Get("zone_uuid").ToString(), gateway, example.timezone)
			exec(`INSERT INTO sync_link_state(peer_node,linked,gateway_device_eui,updated_at)
				VALUES('cloud',1,?,'2026-11-23T00:00:00.000Z')
				ON CONFLICT(peer_node) DO UPDATE SET linked=1,gateway_device_eui=excluded.gateway_device_eui`, gateway)

			token, err := auth.Issue(secret, jsvalue.Num(1), jsvalue.Str("farmer"), jsvalue.Obj(), time.Now().UnixMilli())
			if err != nil {
				t.Fatal(err)
			}
			b := &backend{db: db}
			for _, update := range []struct {
				kind string
				body string
				want []byte
			}{
				{
					"outbox",
					`{"cropType":"apple","variety":"Gala","soilType":"loam","irrigationMethod":"drip","areaM2":2500.5,
					"irrigationEfficiencyPct":85,"schedulingMode":"local","weatherSource":"open_meteo","phenologicalStage":"mid_season",
					"stageStartedOn":"2026-03-15","notes":"North block"}`,
					want,
				},
				{
					"precision",
					`{"areaM2":"1.2345678901234567","irrigationEfficiencyPct":85.00000000000001}`,
					readFixture(t, "testdata/zone-config-precision-"+example.mode+".json"),
				},
			} {
				req := httptest.NewRequest(http.MethodPut, "/api/irrigation-zones/1/config", strings.NewReader(update.body))
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("Authorization", "Bearer "+token)
				res := httptest.NewRecorder()
				b.ServeHTTP(res, req)
				if res.Code != http.StatusOK {
					t.Fatalf("%s PUT config status = %d, body = %q", update.kind, res.Code, res.Body)
				}

				var got string
				if err := db.QueryRowContext(ctx, `SELECT payload_json FROM sync_outbox
					WHERE aggregate_type='ZONE' AND op='ZONE_CONFIG_UPSERTED' ORDER BY rowid DESC LIMIT 1`).Scan(&got); err != nil {
					t.Fatal(err)
				}
				if got != string(update.want) {
					t.Fatalf("%s stored payload differs from Node-RED\n got: %s\nwant: %s", update.kind, got, update.want)
				}
			}
		})
	}
}

func TestZoneStageDateUsesLocalDay(t *testing.T) {
	now := time.Date(2026, time.January, 2, 2, 0, 0, 0, time.UTC)
	for _, example := range []struct{ tz, date string }{
		{"america/port_of_spain", "2026-01-01"},
		{"-0330", "2026-01-01"},
		{"No/Such_Zone", "2026-01-02"},
	} {
		if got := now.In(zoneLocation(example.tz)).Format(time.DateOnly); got != example.date {
			t.Errorf("zone-local date in %q = %s, want %s", example.tz, got, example.date)
		}
	}
}
