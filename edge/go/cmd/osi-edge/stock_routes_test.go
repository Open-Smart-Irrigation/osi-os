package main

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"osi-edge/internal/ingest"
	"osi-edge/internal/jsvalue"
)

// liveGlobals replaces the fixed globals at each read, so the support
// snapshot follows the health writer instead of a copy taken at wiring.
func TestSupportLiveGlobals(t *testing.T) {
	g := supportFixture(t)
	rt := g.b.supportReads
	p := jsvalue.Property
	rt.globals = jsvalue.Obj(p("edge_health", jsvalue.Obj(p("cpu_temp_c", jsvalue.Num(99)))))
	reads := 0
	rt.liveGlobals = func() jsvalue.Value {
		reads++
		at := jsvalue.Num(float64(rt.now().UnixMilli() - 1000))
		return jsvalue.Obj(p("edge_health", jsvalue.Obj(p("at", at), p("cpu_temp_c", jsvalue.Num(51.5)), p("sync_linked", jsvalue.Bool(true)))),
			p("error_counts", jwoTestParse(t, `{"total":3,"last":{"at":"2026-01-02T03:04:05.000Z","src":"synthetic","message":"read failed"}}`)))
	}
	health := supportGET(t, g, supportPreviewPath, g.admin, 200).Get("diagnostics").Get("health")
	jwrWant(t, health, `{"source":"edge_health","edge_health_fresh":true,"schema_sig":null,"sync_linked":true,"sync_pending":null,"sync_oldest_age_s":null,"sync_rejected":null,"sync_dirty_pending":null,"disk_free_pct":null,"cpu_temp_c":51.5,"mem_percent":null,"fan_available":null,"error_counts":{"total":3,"last":{"at":"2026-01-02T03:04:05.000Z","src":"synthetic","message":"read failed"}}}`)
	if reads == 0 {
		t.Fatal("live globals not read")
	}
}

// The stock support env carries the allowlisted identity keys present in the
// process environment and nothing else.
func TestStockSupportEnv(t *testing.T) {
	t.Setenv("DEVICE_EUI", membershipGateway)
	t.Setenv("DEVICE_EUI_SOURCE", "concentrator")
	t.Setenv("DEVICE_EUI_CONFIDENCE", "high")
	t.Setenv("DEVICE_EUI_LAST_VERIFIED_AT", "2026-01-02T03:04:05.000Z")
	t.Setenv("DEVICE_MQTT_PASSWORD", "synthetic-secret")
	env := stockSupportEnv()
	for key, want := range map[string]string{"DEVICE_EUI": membershipGateway, "DEVICE_EUI_SOURCE": "concentrator",
		"DEVICE_EUI_CONFIDENCE": "high", "DEVICE_EUI_LAST_VERIFIED_AT": "2026-01-02T03:04:05.000Z"} {
		if env.Get(key).MustString() != want {
			t.Fatalf("%s = %s", key, valveJSON(env))
		}
	}
	if env.Get("DEVICE_MQTT_PASSWORD").Kind != jsvalue.Undefined {
		t.Fatal("secret copied")
	}
}

// The refresh goes to the current peer (calibrationPeer) with its stored
// token, and refreshTarget.current, read on the write connection inside the
// write transaction, must still hold before a late result is stored.
func TestChameleonRefreshPeer(t *testing.T) {
	const rotate = "UPDATE users SET server_sync_token='synthetic-rotated' WHERE id=1"
	const unlink = "UPDATE sync_link_state SET linked=0 WHERE peer_node='cloud'"
	for _, tc := range []struct {
		name, before, during string // statements before the request and while it runs
		reply                *http.Response
		status               int
		body                 string
		sent                 bool
		calibrated, misses   string
	}{
		{name: "unlinked", before: unlink, status: 503, body: `{"error":"sync not configured"}`, calibrated: "0", misses: "0"},
		{name: "calibrated same peer", reply: cycleReply(200, cpRow(cfMissing, 3, "")), status: 200, body: `{"status":"calibrated","sensor_id":"S-TEST-NEW"}`, sent: true, calibrated: "1", misses: "0"},
		{name: "calibrated after token change", during: rotate, reply: cycleReply(200, cpRow(cfMissing, 3, "")), status: 502, body: `{"error":"fetch failed: request failed"}`, sent: true, calibrated: "0", misses: "0"},
		{name: "calibrated after unlink", during: unlink, reply: cycleReply(200, cpRow(cfMissing, 3, "")), status: 502, body: `{"error":"fetch failed: request failed"}`, sent: true, calibrated: "0", misses: "0"},
		{name: "miss same peer", reply: cycleReply(404, ""), status: 200, body: `{"status":"unknown"}`, sent: true, calibrated: "0", misses: "1"},
		{name: "miss after token change", during: rotate, reply: cycleReply(404, ""), status: 502, body: `{"error":"fetch failed: request failed"}`, sent: true, calibrated: "0", misses: "0"},
		{name: "pending writes nothing", during: rotate, reply: cycleReply(503, ""), status: 200, body: `{"status":"pending","detail":"upstream unavailable"}`, sent: true, calibrated: "0", misses: "0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := crRig(t)
			t.Setenv("CLOUD_SERVER_URL", "https://env.invalid")
			t.Setenv("CLOUD_SYNC_TOKEN", "synthetic-env-token")
			if tc.before != "" {
				h.b.historyExec(t, tc.before)
			}
			sent := false
			h.b.chameleonRefresh.transport = cfTransport(func(r *http.Request) (*http.Response, error) {
				sent = true
				if r.URL.String() != cfServer+"/api/v1/sync/chameleon/calibrations/"+cfMissing || r.Header.Get("Authorization") != "Bearer "+cfToken {
					t.Fatal("request not bound to the peer:", r.URL.String())
				}
				if tc.during != "" {
					h.b.historyExec(t, tc.during)
				}
				return tc.reply, nil
			})
			jwrWant(t, crPost(h, tc.status), tc.body)
			if sent != tc.sent {
				t.Fatal("sent", sent)
			}
			h.check("SELECT count(*) FROM chameleon_calibrations", tc.calibrated)
			h.check("SELECT count(*) FROM chameleon_calibration_misses", tc.misses)
			if tc.calibrated == "0" {
				h.check("SELECT count(*) FROM chameleon_readings WHERE calibration_status IS NOT NULL", "0")
			}
		})
	}
}

// wireStockRoutes runs after wireCloud: the refresh binds the cloud jobs'
// transport and the stock clock; without the cloud jobs it stays closed.
func TestWireStockChameleon(t *testing.T) {
	b := &backend{}
	wireStockRoutes(b)
	if b.chameleonRefresh != nil {
		t.Fatal("refresh bound without the cloud jobs")
	}
	transport := &http.Transport{} // comparable; never used to send
	b = &backend{cloudJobs: &cloudJobs{transport: transport, clock: time.Now}}
	wireStockRoutes(b)
	if a := b.chameleonRefresh; !a.enabled() || a.transport != transport {
		t.Fatal("refresh not bound to the cloud transport")
	}
}

// The support snapshot reads edge_health from the heartbeat's stored sample,
// with its own sample time, and error_counts from the error counter; the
// heartbeat carries the same counts and is degraded once one is recorded.
func TestStockGlobalsHealth(t *testing.T) {
	g := supportFixture(t)
	now := g.b.supportReads.now()
	g.b.cloudJobs = &cloudJobs{clock: func() time.Time { return now }}
	g.b.supportReads.liveGlobals = g.b.stockGlobals
	health := func() jsvalue.Value {
		return supportGET(t, g, supportPreviewPath, g.admin, 200).Get("diagnostics").Get("health")
	}
	jwrWant(t, health(), `{"source":"edge_health","edge_health_fresh":false,"schema_sig":null,"sync_linked":null,"sync_pending":null,"sync_oldest_age_s":null,"sync_rejected":null,"sync_dirty_pending":null,"disk_free_pct":null,"cpu_temp_c":null,"mem_percent":null,"fan_available":null,"error_counts":{"total":null,"last":null}}`)

	sample := gatherEdgeHealth(t.Context(), nil, now, jsvalue.Nil())
	sample["sync_pending"], sample["sync_linked"] = jsvalue.Num(4), jsvalue.Bool(true)
	g.b.cloudJobs.heartbeat.store(sample, "", g.b.errorCounts.heartbeat(), now.Add(-time.Minute), now)
	got := health()
	jwrWant(t, got.Get("edge_health_fresh"), "true")
	jwrWant(t, got.Get("sync_pending"), "4")
	jwrWant(t, got.Get("sync_linked"), "true")

	g.b.errorCounts.record("sync-outbox-flush", errors.New("synthetic store failure"), now)
	errs := g.b.errorCounts.heartbeat()
	if total, last := errs.fields(); total.Num != 1 || last.Num != float64(now.UnixMilli()) {
		t.Fatal("heartbeat error meta", valveJSON(total), valveJSON(last))
	}
	sample = gatherEdgeHealth(t.Context(), nil, now, errs.total)
	if sample["health_state"].MustString() != "degraded" && readPayloadState() == "" {
		t.Fatal("a counted error left the gather", sample["health_state"].MustString())
	}
	g.b.cloudJobs.heartbeat.store(sample, "", errs, now, now)
	at, fields, _ := g.b.cloudJobs.heartbeat.snapshot()
	if at != float64(now.UnixMilli()) || fields["errors_total"].Num != 1 || fields["errors_last_at"].Num != float64(now.UnixMilli()) {
		t.Fatal("edge_health error meta", at, valveJSON(fields["errors_total"]), valveJSON(fields["errors_last_at"]))
	}
	hb := g.b.cloudJobs.heartbeat.heartbeatHealth(now)
	jwrWant(t, hb.Get("errors_total"), "1")
	got = health()
	jwrWant(t, got.Get("error_counts").Get("total"), "1")
	jwrWant(t, got.Get("error_counts").Get("last").Get("src"), `"sync-outbox-flush"`)

	// The overlay of a database state carries the same counts.
	g.b.cloudJobs.heartbeat.overlayDatabaseState("database_damaged", errs, now)
	_, fields, _ = g.b.cloudJobs.heartbeat.snapshot()
	if fields["errors_total"].Num != 1 || fields["health_state"].MustString() != "database_damaged" {
		t.Fatal("overlay", valveJSON(fields["errors_total"]), valveJSON(fields["health_state"]))
	}
}

// The stock clock is the wall clock outside the trace build.
func TestChameleonRefreshClock(t *testing.T) {
	h := crRig(t)
	h.b.chameleonRefresh.now = chameleonRefreshClock
	h.b.chameleonRefresh.transport = cfTransport(func(*http.Request) (*http.Response, error) { return cycleReply(404, ""), nil })
	start := time.Now().Add(-time.Second)
	jwrWant(t, crPost(h, 200), `{"status":"unknown"}`)
	var raw string
	if err := h.b.db.QueryRow("SELECT last_tried FROM chameleon_calibration_misses").Scan(&raw); err != nil {
		t.Fatal(err)
	}
	at, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil || at.Before(start) || at.After(time.Now().Add(time.Second)) {
		t.Fatal("miss stamp", raw, err)
	}
}

// error_counts is filled from the errors the timer runner already receives
// (a returned error, a thrown JS error, a panic) and from the ingest
// worker's handler errors; the support snapshot reads it live. Before the
// first error the global is absent, as in Node-RED.
func TestErrorCountsBoundaries(t *testing.T) {
	g := supportFixture(t)
	rt := g.b.supportReads
	rt.liveGlobals = g.b.errorCounts.globals
	health := func() jsvalue.Value {
		return supportGET(t, g, supportPreviewPath, g.admin, 200).Get("diagnostics").Get("health").Get("error_counts")
	}
	jwrWant(t, health(), `{"total":null,"last":null}`)

	const name = "test-error-counts"
	var fail func() error
	registerTimer(name, time.Hour, 0, func(*backend, context.Context) error { return fail() })
	t.Cleanup(func() { delete(timers, name) })

	fail = func() error { return nil }
	if err := g.b.tick(t.Context(), name); err != nil {
		t.Fatal(err)
	}
	if g.b.errorCounts.value().Kind != jsvalue.Undefined {
		t.Fatal("a tick without an error counted")
	}
	long := strings.Repeat("é", 100) + strings.Repeat("😀", 20)
	fail = func() error { return errors.New(long) }
	if err := g.b.tick(t.Context(), name); err == nil {
		t.Fatal("timer error not returned")
	}
	last := g.b.errorCounts.value().Get("last")
	if got := last.Get("message").MustString(); got != strings.Repeat("é", 100)+strings.Repeat("😀", 10) || last.Get("src").MustString() != name {
		t.Fatal(valveJSON(last))
	}
	fail = func() error { panic(&jsvalue.JSError{Name: "TypeError", Message: "synthetic thrown"}) }
	if err := g.b.tick(t.Context(), name); err != nil {
		t.Fatal(err)
	}
	fail = func() error { panic("synthetic panic") }
	if err := g.b.tick(t.Context(), name); err == nil {
		t.Fatal("timer panic not returned")
	}
	counts := g.b.errorCounts.value()
	if counts.Get("total").Num != 3 || counts.Get("last").Get("message").MustString() != "timer test-error-counts panic: synthetic panic" ||
		counts.Get("last").Get("at").Kind != jsvalue.Number {
		t.Fatal(valveJSON(counts))
	}
	summary := health()
	jwrWant(t, summary.Get("total"), "3")
	jwrWant(t, summary.Get("last").Get("src"), `"test-error-counts"`)

	// The stock wiring binds the ingest worker's handler errors.
	b := &backend{ingest: ingest.New()}
	wireStockRoutes(b)
	b.ingest.OnError("kiwi", errors.New("synthetic ingest failure"))
	got := b.supportReads.global("error_counts")
	if got.Get("total").Num != 1 || got.Get("last").Get("src").MustString() != "kiwi" || got.Get("last").Get("message").MustString() != "synthetic ingest failure" {
		t.Fatal(valveJSON(got))
	}
}
