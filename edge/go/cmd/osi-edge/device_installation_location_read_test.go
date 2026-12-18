package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"osi-edge/internal/auth"
	"osi-edge/internal/jsvalue"
)

// Exercise the normal router with the same synthetic SQL and requests as the
// scoped and legacy harness scenarios. The expected responses were read from
// the pinned network-api-handler and its helpers.
func TestDeviceInstallationLocationRead(t *testing.T) {
	const secret = "synthetic-location-test"
	type expectation struct {
		status    int
		body      string
		revisions []int
		current   int
		count     int
		refused   bool // by the sign-in gate, before the route
	}
	legacy := map[string]expectation{
		"no-bearer-before-eui":                     {status: 401, body: `{"error":"Unauthorized"}`},
		"invalid-bearer-before-eui":                {status: 401, body: `{"error":"Invalid token"}`},
		"invalid-eui":                              {status: 400, body: `{"error":"invalid device EUI"}`},
		"normalized-eui":                           {status: 200, current: 3},
		"encoded-slash-eui":                        {status: 400, body: `{"error":"invalid device EUI"}`},
		"path-case":                                {status: 404, body: `{"error":"network API route not found"}`},
		"trailing-slash":                           {status: 404, body: `{"error":"network API route not found"}`},
		"head-authenticated":                       {status: 405},
		"current-no-as-of-query":                   {status: 200, current: 3},
		"history-order-and-installation":           {status: 200, revisions: []int{4, 3, 2, 6, 1}},
		"history-fixed-cap":                        {status: 200, count: 200},
		"unknown":                                  {status: 200, body: `{"device_eui":"A100000000000002","source":"unknown"}`},
		"empty-history":                            {status: 200, body: `[]`},
		"foreign-gateway":                          {status: 403, body: `{"error":"device belongs to another gateway"}`},
		"archived-device":                          {status: 404, body: `{"error":"device not found"}`},
		"missing-device":                           {status: 404, body: `{"error":"device not found"}`},
		"current-excludes-even-future-superseders": {status: 200, current: 6},
		"inactive-installation":                    {status: 503, body: `{"error":"active installation unavailable"}`},
		"disabled-before-identity":                 {refused: true},
	}
	scoped := map[string]expectation{
		"known-out-of-scope":           {status: 403, body: `{"error":"forbidden"}`},
		"zoneless-nonweather":          {status: 403, body: `{"error":"forbidden"}`},
		"weather-exception":            {status: 200, body: `{"device_eui":"A100000000000005","source":"unknown"}`},
		"foreign-gateway-before-scope": {status: 403, body: `{"error":"device belongs to another gateway"}`},
		"viewer-granted-current":       {status: 200, current: 3},
		"viewer-granted-history":       {status: 200, revisions: []int{4, 3, 2, 6, 1}},
		"revoked-fresh":                {status: 403, body: `{"error":"forbidden"}`},
		"owned-zone":                   {status: 200, current: 3},
		"disabled-weather":             {refused: true},
	}

	for _, mode := range []struct {
		name, env string
		want      map[string]expectation
	}{
		{"legacy", "0", legacy},
		{"scoped", "1", scoped},
	} {
		t.Run(mode.name, func(t *testing.T) {
			t.Setenv("OSI_SCOPED_ACCESS", mode.env)
			t.Setenv("AUTH_TOKEN_SECRET", secret)
			db, err := openDB(copySeed(t, t.TempDir()))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { db.Close() })
			b := &backend{db: db}
			ctx := context.Background()
			if _, err := db.ExecContext(ctx, `INSERT INTO users(id,username,password_hash,created_at,role,user_uuid)
				VALUES(1,'farmer','synthetic-unused','2026-01-01T00:00:00.000Z','admin','10000000-0000-4000-8000-000000000099')`); err != nil {
				t.Fatal(err)
			}
			token, err := auth.Issue(secret, jsvalue.Num(1), jsvalue.Str("farmer"), jsvalue.Obj(), time.Now().UnixMilli())
			if err != nil {
				t.Fatal(err)
			}

			path := filepath.Join("..", "..", "..", "harness", "scenarios", "device-installation-location-read-"+mode.name+".json")
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			var scenario struct {
				Steps []struct {
					ID, SQL string
					HTTP    struct {
						Method, Path, Auth string
						Headers            map[string]string
					}
				}
			}
			if err := json.Unmarshal(data, &scenario); err != nil {
				t.Fatal(err)
			}
			checked := 0
			for _, step := range scenario.Steps {
				if step.SQL != "" {
					if _, err := db.ExecContext(ctx, step.SQL); err != nil {
						t.Fatalf("%s: %v", step.ID, err)
					}
					continue
				}
				if step.ID == "register" || step.ID == "login" {
					continue
				}
				want, ok := mode.want[step.ID]
				if !ok {
					t.Fatalf("missing expectation for %s", step.ID)
				}
				checked++
				t.Run(step.ID, func(t *testing.T) {
					r := httptest.NewRequest(step.HTTP.Method, step.HTTP.Path, nil)
					if step.HTTP.Auth == "token" {
						r.Header.Set("Authorization", "Bearer "+token)
					}
					for key, value := range step.HTTP.Headers {
						r.Header.Set(key, value)
					}
					w := httptest.NewRecorder()
					b.ServeHTTP(w, r)
					if want.refused {
						checkSignInRefusal(t, w)
						return
					}
					if w.Code != want.status {
						t.Fatalf("status = %d, want %d, body = %.400q", w.Code, want.status, w.Body.String())
					}
					if w.Header().Get("Content-Type") != "application/json; charset=utf-8" || w.Header().Get("Access-Control-Allow-Origin") != "" {
						t.Fatalf("unexpected response headers: %v", w.Header())
					}
					switch {
					case want.body != "":
						if got := w.Body.String(); got != want.body {
							t.Fatalf("body = %.300q, want %q", got, want.body)
						}
					case want.current != 0:
						checkDeviceInstallationLocationCurrent(t, w.Body.Bytes(), want.current)
					case want.revisions != nil || want.count != 0:
						checkDeviceInstallationLocationHistory(t, w.Body.Bytes(), want.revisions, want.count)
					case step.HTTP.Method != http.MethodHead:
						t.Fatal("unverified response body")
					}
				})
			}
			if checked != len(mode.want) {
				t.Fatalf("checked %d requests, want %d", checked, len(mode.want))
			}
		})
	}
}

func checkDeviceInstallationLocationCurrent(t *testing.T, body []byte, revision int) {
	t.Helper()
	var row map[string]any
	if err := json.Unmarshal(body, &row); err != nil {
		t.Fatal(err)
	}
	aliases := map[string]string{
		"deviceEui": "device_eui", "installationUuid": "installation_uuid",
		"gatewayEui": "source_gateway_device_eui", "revisionUuid": "revision_uuid", "revisionNo": "revision_no",
	}
	for alias, column := range aliases {
		if value, ok := row[alias]; !ok || value != row[column] {
			t.Fatalf("alias %q = %v, column %q = %v", alias, value, column, row[column])
		}
	}
	value, hasAltitude := row["altitude_m"]
	if len(row) != 24 || !hasAltitude || value != nil || row["revision_no"] != float64(revision) ||
		row["device_eui"] != "A100000000000001" || row["installation_uuid"] != "10000000-0000-4000-8000-000000000001" {
		t.Fatalf("unexpected revision: %s", body)
	}
}

func checkDeviceInstallationLocationHistory(t *testing.T, body []byte, want []int, count int) {
	t.Helper()
	var rows []map[string]any
	if err := json.Unmarshal(body, &rows); err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		want = make([]int, count)
		for i := range want {
			want[i] = count + 1 - i
		}
	}
	var got []int
	for _, row := range rows {
		revision, numeric := row["revision_no"].(float64)
		if len(row) != 19 || !numeric || row["installation_uuid"] != "10000000-0000-4000-8000-000000000001" {
			t.Fatalf("unexpected history row: %v", row)
		}
		got = append(got, int(revision))
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("revision order = %v, want %v", got, want)
	}
}
