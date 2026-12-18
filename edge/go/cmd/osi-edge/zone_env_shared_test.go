package main

// The OSI Server bundle refresh against a fake transport: no test here opens a
// connection. The link and token are synthetic.

import (
	"bytes"
	"errors"
	"log"
	"net/http"
	"strings"
	"testing"
	"time"
)

const (
	zoneSharedTestToken  = "synthetic-sync-token"
	zoneSharedTestCached = `{"zoneName":"Cached","water":{"waterNeededTodayMm":3}}`
	zoneSharedTestBundle = `[{"zoneUuid":"zone-env-other","summary":{"zoneName":"Other"}},
		{"zoneUuid":" zone-env-1 ","summary":{"zoneName":"Fetched","generatedAt":"2026-06-15T11:59:00Z",
		"water":{"observedAt":"2026-06-15T11:58:00Z","waterNeededTodayMm":9}}}]`
)

// zoneSharedTestBackend is zone 1 with a gateway, linked to server, with a fake
// transport that gives every request the same answer. The zone has no
// coordinates, so no weather request reaches the fake.
func zoneSharedTestBackend(t *testing.T, server string, status int, body string) (*backend, *zoneForecastFake) {
	t.Helper()
	b := zoneEnvTestBackend(t, "0")
	zoneEnvTestExec(t, b,
		`UPDATE irrigation_zones SET gateway_device_eui='0016c001f1000001' WHERE id=1`,
		`UPDATE users SET auth_mode='server', server_url='`+server+`',
			server_sync_token='`+zoneSharedTestToken+`' WHERE id=1`)
	fake := &zoneForecastFake{answer: func(*http.Request) (int, string, error) { return status, body, nil }}
	b.forecastHTTP = fake
	return b, fake
}

func zoneSharedTestCache(t *testing.T, b *backend, receivedAt string) {
	t.Helper()
	zoneEnvTestExec(t, b, `INSERT INTO zone_shared_environment(zone_uuid,zone_id,summary_json,shared_generated_at,
		shared_observed_at,last_received_at) VALUES('zone-env-1',1,'`+zoneSharedTestCached+`',
		'2026-06-15T07:00:00Z','2026-06-15T06:00:00Z','`+receivedAt+`')`)
}

// zoneSharedTestRow is the stored bundle as one string, "" for none.
func zoneSharedTestRow(t *testing.T, b *backend) string {
	t.Helper()
	var row string
	err := b.db.QueryRow(`SELECT COALESCE((SELECT zone_id||'|'||COALESCE(gateway_device_eui,'-')||'|'||
		COALESCE(shared_generated_at,'-')||'|'||COALESCE(shared_observed_at,'-')||'|'||last_received_at||'|'||summary_json
		FROM zone_shared_environment WHERE zone_uuid='zone-env-1'),'')`).Scan(&row)
	if err != nil {
		t.Fatal(err)
	}
	return row
}

func zoneSharedTestLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var output bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&output)
	t.Cleanup(func() { log.SetOutput(previous) })
	return &output
}

func TestZoneSharedRequestSelectionAndUpsert(t *testing.T) {
	b, fake := zoneSharedTestBackend(t, "https://cloud.invalid/base/", 200, zoneSharedTestBundle)
	answer := fake.answer
	fake.answer = func(r *http.Request) (int, string, error) {
		deadline, ok := r.Context().Deadline()
		if left := time.Until(deadline); !ok || left > 5*time.Second || left < 4*time.Second {
			t.Errorf("request deadline %v (%v), want 5s", left, ok)
		}
		return answer(r)
	}
	zoneSharedTestCache(t, b, "2026-06-15T08:00:00Z")

	zoneEnvTestWant(t, zoneEnvTestSummary(t, b), map[string]string{
		"display.mode":               `"shared_server"`,
		"display.sourceLabel":        `"OSI Server"`,
		"display.sharedGeneratedAt":  `"2026-06-15T11:59:00Z"`,
		"display.sharedObservedAt":   `"2026-06-15T06:00:00Z"`,
		"display.lastReceivedAt":     `"2026-06-15T12:00:00.000Z"`,
		"display.fallbackReason":     "null",
		"display.fallbackReasonCode": "null",
		"zoneName":                   `"Fetched"`,
	})
	if len(fake.requests) != 1 {
		t.Fatalf("requests = %d, want 1", len(fake.requests))
	}
	request := fake.requests[0]
	want := "https://cloud.invalid/base/api/v1/sync/gateways/0016C001F1000001/environment-bundles?zoneUuid=zone-env-1"
	if request.Method != "GET" || request.URL.String() != want {
		t.Errorf("request %s %s, want GET %s", request.Method, request.URL, want)
	}
	if got := request.Header.Get("Authorization"); got != "Bearer "+zoneSharedTestToken {
		t.Error("authorization header is not the sync token")
	}
	stored := `1|0016c001f1000001|2026-06-15T11:59:00Z|2026-06-15T11:58:00Z|2026-06-15T12:00:00.000Z|` +
		`{"zoneName":"Fetched","generatedAt":"2026-06-15T11:59:00Z",` +
		`"water":{"observedAt":"2026-06-15T11:58:00Z","waterNeededTodayMm":9}}`
	if got := zoneSharedTestRow(t, b); got != stored {
		t.Errorf("stored %s, want %s", got, stored)
	}
	// The stored bundle is current: no second request.
	zoneEnvTestWant(t, zoneEnvTestSummary(t, b), map[string]string{"display.mode": `"shared_server"`, "zoneName": `"Fetched"`})
	if len(fake.requests) != 1 {
		t.Errorf("requests after a fresh cache = %d, want 1", len(fake.requests))
	}
}

func TestZoneSharedFirstEntryAndStoredTimes(t *testing.T) {
	b, _ := zoneSharedTestBackend(t, "https://cloud.invalid", 200,
		`[{"zoneUuid":"zone-env-other","summary":{"zoneName":"First","display":{"sharedObservedAt":" "},
		"local":{"observedAt":"2026-06-15T10:00:00Z"}}},{"zoneUuid":"zone-env-3","summary":{"zoneName":"Second"}}]`)
	zoneEnvTestWant(t, zoneEnvTestSummary(t, b), map[string]string{
		"zoneName":                  `"First"`,
		"display.mode":              `"shared_server"`,
		"display.sharedGeneratedAt": `"2026-06-15T12:00:00.000Z"`,
		"display.sharedObservedAt":  "null",
	})
	want := `1|0016c001f1000001|2026-06-15T12:00:00.000Z|2026-06-15T10:00:00Z|2026-06-15T12:00:00.000Z|`
	if got := zoneSharedTestRow(t, b); !strings.HasPrefix(got, want) {
		t.Errorf("stored %s, want prefix %s", got, want)
	}
}

func TestZoneSharedFreshAndStaleBoundaries(t *testing.T) {
	for _, c := range []struct {
		receivedAt, mode, name string
		requests               int
	}{
		{"2026-06-15T11:55:00.000Z", `"shared_server"`, `"Cached"`, 0},
		{"2026-06-15T11:54:59.999Z", `"shared_server_stale"`, `"Cached"`, 1},
		{"2026-06-15T09:00:00.000Z", `"shared_server_stale"`, `"Cached"`, 1},
		{"2026-06-15T08:59:59.999Z", `"local_fallback"`, `"Field"`, 1},
		{"not a time", `"local_fallback"`, `"Field"`, 1},
	} {
		t.Run(c.receivedAt, func(t *testing.T) {
			zoneSharedTestLog(t)
			b, fake := zoneSharedTestBackend(t, "https://cloud.invalid", 503, "")
			zoneSharedTestCache(t, b, c.receivedAt)
			before := zoneSharedTestRow(t, b)
			zoneEnvTestWant(t, zoneEnvTestSummary(t, b), map[string]string{"display.mode": c.mode, "zoneName": c.name})
			if len(fake.requests) != c.requests {
				t.Errorf("requests = %d, want %d", len(fake.requests), c.requests)
			}
			if after := zoneSharedTestRow(t, b); after != before {
				t.Errorf("row changed: %s", after)
			}
		})
	}
}

func TestZoneSharedEmptyAnswerIsNotFailure(t *testing.T) {
	for _, body := range []string{"[]", "", "null", `{"summary":{}}`, `[{"zoneUuid":"zone-env-1"}]`,
		`[{"zoneUuid":"zone-env-1","summary":null}]`, `[null]`} {
		t.Run(body, func(t *testing.T) {
			b, fake := zoneSharedTestBackend(t, "https://cloud.invalid", 200, body)
			zoneSharedTestCache(t, b, "2026-06-15T11:30:00Z")
			before := zoneSharedTestRow(t, b)
			zoneEnvTestWant(t, zoneEnvTestSummary(t, b), map[string]string{
				"display.mode":               `"local_fallback"`,
				"display.sourceLabel":        `"Local fallback"`,
				"display.fallbackReason":     "null",
				"display.fallbackReasonCode": "null",
				"display.lastReceivedAt":     `"2026-06-15T11:30:00Z"`,
				"zoneName":                   `"Field"`,
				"drift":                      "null",
			})
			if len(fake.requests) != 1 || zoneSharedTestRow(t, b) != before {
				t.Errorf("requests = %d, row %s", len(fake.requests), zoneSharedTestRow(t, b))
			}
		})
	}
}

func TestZoneSharedRequestFailureUsesCache(t *testing.T) {
	for name, answer := range map[string]func(*http.Request) (int, string, error){
		"status":   func(*http.Request) (int, string, error) { return 500, zoneSharedTestToken, nil },
		"redirect": func(*http.Request) (int, string, error) { return 302, "", nil },
		"json":     func(*http.Request) (int, string, error) { return 200, "[" + zoneSharedTestToken, nil },
		"size":     func(*http.Request) (int, string, error) { return 200, strings.Repeat(" ", zoneForecastMaxBody+1), nil },
		"transport": func(*http.Request) (int, string, error) {
			return 0, "", errors.New("dial failed with " + zoneSharedTestToken)
		},
	} {
		t.Run(name, func(t *testing.T) {
			output := zoneSharedTestLog(t)
			b, fake := zoneSharedTestBackend(t, "https://cloud.invalid", 200, "")
			fake.answer = answer
			zoneSharedTestCache(t, b, "2026-06-15T11:30:00Z")
			zoneEnvTestWant(t, zoneEnvTestSummary(t, b), map[string]string{
				"display.mode":               `"shared_server_stale"`,
				"display.fallbackReason":     `"Using last synced OSI Server values."`,
				"display.fallbackReasonCode": `"using_last_synced"`,
				"display.lastReceivedAt":     `"2026-06-15T11:30:00Z"`,
				"zoneName":                   `"Cached"`,
			})
			if len(fake.requests) != 1 {
				t.Errorf("requests = %d, want 1", len(fake.requests))
			}
			if text := output.String(); !strings.Contains(text, "shared bundle failed") || strings.Contains(text, zoneSharedTestToken) {
				t.Errorf("log: %q", text)
			}
		})
	}
}

func TestZoneSharedEndpointRule(t *testing.T) {
	for server, requests := range map[string]int{
		"https:///missing-host":          0,
		"https:opaque":                   0,
		"https://cloud.invalid":          1,
		"http://localhost:8080":          1,
		"http://LocalHost":               1,
		"http://127.9.0.1":               1,
		"http://[::1]:8080":              1,
		"http://cloud.invalid":           0,
		"http://192.0.2.1":               0,
		"http://127.0.0.1.cloud.invalid": 0,
		"http://127.0.0.1@cloud.invalid": 0,
		"http://[::ffff:127.0.0.1]":      0,
		"ws://localhost":                 0,
		"cloud.invalid":                  0,
		"https://cloud.invalid/%zz":      0,
	} {
		t.Run(strings.ReplaceAll(server, "/", "_"), func(t *testing.T) {
			zoneSharedTestLog(t)
			b, fake := zoneSharedTestBackend(t, server, 200, "[]")
			zoneSharedTestCache(t, b, "2026-06-15T11:30:00Z")
			mode := `"shared_server_stale"`
			if requests == 1 {
				mode = `"local_fallback"`
			}
			zoneEnvTestWant(t, zoneEnvTestSummary(t, b), map[string]string{"display.mode": mode})
			if len(fake.requests) != requests {
				t.Errorf("requests = %d, want %d", len(fake.requests), requests)
			}
		})
	}
}

func TestZoneSharedNoTransportOrLink(t *testing.T) {
	for name, c := range map[string]struct {
		statement, mode string
		transport       bool
	}{
		"nil transport": {"", `"shared_server_stale"`, false},
		"local account": {`UPDATE users SET auth_mode='local' WHERE id=1`, `"unlinked_local"`, true},
		"no token":      {`UPDATE users SET server_sync_token=' ' WHERE id=1`, `"unlinked_local"`, true},
		"no server":     {`UPDATE users SET server_url='/' WHERE id=1`, `"unlinked_local"`, true},
		"no gateway":    {`UPDATE irrigation_zones SET gateway_device_eui=NULL WHERE id=1`, `"unlinked_local"`, true},
	} {
		t.Run(name, func(t *testing.T) {
			b, fake := zoneSharedTestBackend(t, "https://cloud.invalid", 200, zoneSharedTestBundle)
			zoneSharedTestCache(t, b, "2026-06-15T11:30:00Z")
			if c.statement != "" {
				zoneEnvTestExec(t, b, c.statement)
			}
			if !c.transport {
				b.forecastHTTP = nil
			}
			before := zoneSharedTestRow(t, b)
			zoneEnvTestWant(t, zoneEnvTestSummary(t, b), map[string]string{"display.mode": c.mode})
			if len(fake.requests) != 0 || zoneSharedTestRow(t, b) != before {
				t.Errorf("requests = %d, row %s", len(fake.requests), zoneSharedTestRow(t, b))
			}
		})
	}
}

func TestZoneSharedCacheWriteFailure(t *testing.T) {
	for name, c := range map[string]struct {
		receivedAt string // "" for no cached row
		want       map[string]string
	}{
		"usable cache wins": {"2026-06-15T11:30:00Z", map[string]string{
			"display.mode": `"shared_server_stale"`, "display.fallbackReasonCode": `"using_last_synced"`,
			"display.lastReceivedAt": `"2026-06-15T11:30:00Z"`, "zoneName": `"Cached"`,
		}},
		"expired cache": {"2026-06-15T08:00:00Z", map[string]string{
			"display.mode":               `"shared_server"`,
			"display.fallbackReason":     `"Using local fallback because the OSI Server bundle is unavailable."`,
			"display.fallbackReasonCode": "null",
			"display.lastReceivedAt":     `"2026-06-15T08:00:00Z"`,
			"zoneName":                   `"Fetched"`,
		}},
		"no cache": {"", map[string]string{
			"display.mode":           `"shared_server"`,
			"display.fallbackReason": `"Using local fallback because the OSI Server bundle is unavailable."`,
			"display.lastReceivedAt": `"2026-06-15T12:00:00.000Z"`,
			"zoneName":               `"Fetched"`,
		}},
	} {
		t.Run(name, func(t *testing.T) {
			output := zoneSharedTestLog(t)
			b, _ := zoneSharedTestBackend(t, "https://cloud.invalid", 200, zoneSharedTestBundle)
			if c.receivedAt != "" {
				zoneSharedTestCache(t, b, c.receivedAt)
			}
			before := zoneSharedTestRow(t, b)
			// farmDB keeps one connection for this isolated fixture.
			zoneEnvTestExec(t, b, "PRAGMA query_only = ON")
			zoneEnvTestWant(t, zoneEnvTestSummary(t, b), c.want)
			if zoneSharedTestRow(t, b) != before || !strings.Contains(output.String(), "shared bundle cache write failed") {
				t.Errorf("row %s, log %q", zoneSharedTestRow(t, b), output.String())
			}
		})
	}
}

func TestZoneSharedNonObjectSummaryIsNotStored(t *testing.T) {
	b, _ := zoneSharedTestBackend(t, "https://cloud.invalid", 200, `[{"zoneUuid":"zone-env-1","summary":"text"}]`)
	zoneEnvTestWant(t, zoneEnvTestSummary(t, b), map[string]string{
		"display.mode":           `"shared_server"`,
		"display.sourceLabel":    `"Local fallback"`,
		"display.lastReceivedAt": `"2026-06-15T12:00:00.000Z"`,
		"zoneName":               `"Field"`,
	})
	if row := zoneSharedTestRow(t, b); row != "" {
		t.Errorf("stored %s", row)
	}
}
