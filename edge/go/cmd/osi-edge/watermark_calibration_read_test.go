package main

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

// The expected responses were measured at the device-response boundary of the
// pinned Node-RED flow using synthetic SQLite rows. For HEAD, the recorder sees
// the payload supplied by the handler before net/http suppresses it on the wire.
func TestWatermarkCalibrationReadSyntheticOracle(t *testing.T) {
	type request struct {
		Method string
		Path   string
		Auth   string
	}
	type result struct {
		status int
		body   string
	}
	want := map[string]result{
		"complete-calibration":                {200, `{"deveui":"F0000000000000A6","sync_version":1,"calibration":{"pullup_1_ohm":47000,"pulldown_1_ohm":46000,"series_fwd_1_ohm":120,"series_rev_1_ohm":110,"pullup_2_ohm":46800,"pulldown_2_ohm":47100,"series_fwd_2_ohm":130,"series_rev_2_ohm":125,"measured_at":"2026-01-01T09:00:00.000Z","method":"","worst_residual_pct":0,"notes":"Synthetic bench — Ω","updated_at":"2026-01-02T03:04:05.678Z"}}`},
		"deleted-device":                      {404, `{"message":"Device not found","code":"device_not_found","field":null,"current_sync_version":null}`},
		"disabled-account-before-eui":         {403, `{"message":"account disabled","code":null,"field":null,"current_sync_version":null}`},
		"enabled-account-malformed-eui":       {400, `{"message":"Invalid device EUI","code":"invalid_deveui","field":null,"current_sync_version":null}`},
		"expired-before-eui":                  {401, `{"message":"Token expired","code":null,"field":null,"current_sync_version":null}`},
		"foreign-owner":                       {404, `{"message":"Device not found","code":"device_not_found","field":null,"current_sync_version":null}`},
		"head-refused-before-auth":            {405, `{"message":"Method not allowed","code":"method_not_allowed","field":null,"current_sync_version":null}`},
		"ignored-token-suffix":                {200, `{"deveui":"F0000000000000A2","sync_version":0,"calibration":null}`},
		"invalid-signature":                   {401, `{"message":"Invalid token","code":null,"field":null,"current_sync_version":null}`},
		"legacy-nonfinite-id":                 {401, `{"message":"Unauthorized","code":"unauthorized","field":null,"current_sync_version":null}`},
		"malformed-eui":                       {400, `{"message":"Invalid device EUI","code":"invalid_deveui","field":null,"current_sync_version":null}`},
		"malformed-eui-before-legacy-user-id": {400, `{"message":"Invalid device EUI","code":"invalid_deveui","field":null,"current_sync_version":null}`},
		"missing-bearer-before-eui":           {401, `{"message":"Unauthorized","code":null,"field":null,"current_sync_version":null}`},
		"no-calibration":                      {200, `{"deveui":"F0000000000000A2","sync_version":0,"calibration":null}`},
		"scoped-deleted-device":               {404, `{"message":"Device not found","code":"device_not_found","field":null,"current_sync_version":null}`},
		"scoped-no-calibration":               {200, `{"deveui":"F0000000000000A2","sync_version":0,"calibration":null}`},
		"scoped-tombstone":                    {200, `{"deveui":"F0000000000000A3","sync_version":9,"calibration":null}`},
		"signature-space-before-suffix":       {401, `{"message":"Invalid token","code":null,"field":null,"current_sync_version":null}`},
		"signed-invalid-json":                 {500, `{"message":"Unexpected end of JSON input","code":null,"field":null,"current_sync_version":null}`},
		"signed-null":                         {500, `{"message":"Cannot read properties of null (reading 'exp')","code":null,"field":null,"current_sync_version":null}`},
		"stored-key-and-nullable-metadata":    {200, `{"deveui":"f0000000000000a1","sync_version":4,"calibration":{"pullup_1_ohm":47000.25,"pulldown_1_ohm":46000,"series_fwd_1_ohm":0,"series_rev_1_ohm":110,"pullup_2_ohm":46800,"pulldown_2_ohm":47100,"series_fwd_2_ohm":130.5,"series_rev_2_ohm":125,"measured_at":null,"method":null,"worst_residual_pct":null,"notes":null,"updated_at":"2026-01-02T03:04:05.678Z"}}`},
		"tombstoned-calibration":              {200, `{"deveui":"F0000000000000A3","sync_version":9,"calibration":null}`},
		"unknown-account-before-eui":          {500, `{"message":"resolveScope called without user_uuid","code":null,"field":null,"current_sync_version":null}`},
		"viewer-reads-foreign-unassigned":     {200, `{"deveui":"f0000000000000a1","sync_version":4,"calibration":{"pullup_1_ohm":47000.25,"pulldown_1_ohm":46000,"series_fwd_1_ohm":0,"series_rev_1_ohm":110,"pullup_2_ohm":46800,"pulldown_2_ohm":47100,"series_fwd_2_ohm":130.5,"series_rev_2_ohm":125,"measured_at":null,"method":null,"worst_residual_pct":null,"notes":null,"updated_at":"2026-01-02T03:04:05.678Z"}}`},
		"wrong-device-type":                   {404, `{"message":"Device not found","code":"device_not_found","field":null,"current_sync_version":null}`},
	}

	for _, mode := range []struct {
		name   string
		scoped string
		suffix string
	}{
		{"legacy", "0", ""},
		{"scoped", "1", "-scoped"},
	} {
		t.Run(mode.name, func(t *testing.T) {
			t.Setenv("AUTH_TOKEN_SECRET", "synthetic-smoke-secret")
			t.Setenv("OSI_SCOPED_ACCESS", mode.scoped)
			db, err := openDB(copySeed(t, t.TempDir()))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { db.Close() })
			b := &backend{db: db}
			var scenario struct {
				Steps []struct {
					ID   string
					SQL  string
					HTTP request
				}
			}
			path := filepath.Join("..", "..", "..", "harness", "scenarios", "wp12-watermark-calibration-read"+mode.suffix+".json")
			input, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal(input, &scenario); err != nil {
				t.Fatal(err)
			}
			for _, step := range scenario.Steps {
				if step.SQL != "" {
					if _, err := db.ExecContext(context.Background(), step.SQL); err != nil {
						t.Fatal(err)
					}
					continue
				}
				t.Run(step.ID, func(t *testing.T) {
					expected, ok := want[step.ID]
					if !ok {
						t.Fatal("missing oracle expectation")
					}
					r := httptest.NewRequest(step.HTTP.Method, step.HTTP.Path, nil)
					if step.HTTP.Auth != "" {
						r.Header.Set("Authorization", step.HTTP.Auth)
					}
					w := httptest.NewRecorder()
					b.ServeHTTP(w, r)
					if w.Code != expected.status {
						t.Fatalf("status = %d, want %d (body %s)", w.Code, expected.status, w.Body)
					}
					var gotBody, wantBody any
					if err := json.Unmarshal(w.Body.Bytes(), &gotBody); err != nil {
						t.Fatalf("response JSON: %v", err)
					}
					if err := json.Unmarshal([]byte(expected.body), &wantBody); err != nil {
						t.Fatalf("oracle JSON: %v", err)
					}
					if !reflect.DeepEqual(gotBody, wantBody) {
						t.Fatalf("body = %s, want %s", w.Body, expected.body)
					}
				})
			}
		})
	}
}
