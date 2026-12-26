package main

import (
	"bytes"
	"context"
	"fmt"
	"log"
	"maps"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"osi-edge/internal/ingest"
)

const unlinkedCloudLogLine = "cloud MQTT: gateway is not linked, no connection started"

type syncLogBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncLogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncLogBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func captureStdLog(t *testing.T) *syncLogBuffer {
	t.Helper()
	var buf syncLogBuffer
	prev := log.Writer()
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(prev) })
	return &buf
}

func idleTimersForRunActive(t *testing.T) {
	t.Helper()
	saved := map[string]*edgeTimer{}
	maps.Copy(saved, timers)
	t.Cleanup(func() { clear(timers); maps.Copy(timers, saved) })
	for name, timer := range saved {
		timers[name] = &edgeTimer{
			period: time.Hour,
			boot:   time.Hour,
			next:   timer.next,
			fn:     func(*backend, context.Context) error { return nil },
		}
	}
}

func freeLoopbackAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close()
	return addr
}

func seedNodeRedCloudFiles(t *testing.T, root string) {
	t.Helper()
	dir := filepath.Join(root, "srv/node-red")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	flows := `[{"id":"` + cloudBrokerNodeID + `","clientid":"device_` + sdi12CloudPrevious + `"}]`
	creds := `{"` + cloudBrokerNodeID + `":{"user":"` + sdi12CloudPrevious + `","password":"synthetic-previous"}}`
	if err := os.WriteFile(filepath.Join(dir, "flows.json"), []byte(flows), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "flows_cred.json"), []byte(creds), 0o600); err != nil {
		t.Fatal(err)
	}
}

func runActiveUntilHTTPReady(t *testing.T, address string, beforeDial func() error) (stop func() error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	done := make(chan struct{})
	var runErr error
	go func() {
		defer close(done)
		runErr = runActive(ctx, beforeDial)
	}()
	var stopOnce sync.Once
	stop = func() error {
		stopOnce.Do(func() {
			cancel()
			<-done
		})
		return runErr
	}
	t.Cleanup(func() { _ = stop() })

	client := &http.Client{Timeout: 2 * time.Second}
	base := "http://" + address
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+systemFeaturesPath, nil)
		if err == nil {
			resp, err := client.Do(req)
			if err == nil {
				resp.Body.Close()
				if resp.StatusCode == http.StatusOK {
					return stop
				}
			}
		}
		select {
		case <-done:
			t.Fatalf("runActive ended before HTTP ready: %v", runErr)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("runActive HTTP did not become ready")
		}
	}
}

// Unlinked starts (empty or whitespace-only DEVICE_MQTT_PASSWORD) write the
// exact same osi-edge-cloud-connect.json snapshot as resolveCloudConnect,
// log once that no cloud connection is started, and never start the cloud MQTT
// reconnect loop or dial the cloud broker.
func TestRunActiveUnlinkedCloudMQTTNoStart(t *testing.T) {
	for _, tc := range []struct {
		name     string
		password string
	}{
		{name: "empty_password", password: ""},
		{name: "blank_password", password: " \t\n "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Compute reference bytes from resolveCloudConnect on an identical root.
			refRoot := t.TempDir()
			if err := os.MkdirAll(filepath.Join(refRoot, "data/db"), 0o700); err != nil {
				t.Fatal(err)
			}
			seedNodeRedCloudFiles(t, refRoot)
			t.Setenv("OSI_EDGE_DATA_ROOT", refRoot)
			if _, err := resolveCloudConnect(sdi12CloudGateway, tc.password); err != nil {
				t.Fatal(err)
			}
			wantState, err := os.ReadFile(filepath.Join(refRoot, "data/db/osi-edge-cloud-connect.json"))
			if err != nil {
				t.Fatal(err)
			}

			farmBootInject(t)
			root, _ := farmBootFixture(t, false)
			seedNodeRedCloudFiles(t, root)
			idleTimersForRunActive(t)

			localBroker := crashLoopBroker(t, true)
			cloudBroker := newSDI12CloudBroker(t)
			address := freeLoopbackAddr(t)
			for key, value := range map[string]string{
				"OSI_EDGE_HTTP_ADDR":   address,
				"OSI_EDGE_MQTT_URL":    localBroker,
				"OSI_CLOUD_BROKER_URL": "mqtt://" + cloudBroker.ln.Addr().String(),
				"DEVICE_EUI":           sdi12CloudGateway,
				"DEVICE_MQTT_PASSWORD": tc.password,
			} {
				t.Setenv(key, value)
			}

			logs := captureStdLog(t)
			var cloudDials atomic.Int32
			stop := runActiveUntilHTTPReady(t, address, func() error {
				if importDialer() == "cloud" {
					cloudDials.Add(1)
				}
				return nil
			})
			// Give any erroneously started autopaho client time to hit attempt 1.
			time.Sleep(300 * time.Millisecond)
			if err := stop(); err != nil {
				t.Fatalf("runActive = %v", err)
			}

			if n := cloudDials.Load(); n != 0 {
				t.Errorf("cloud beforeDial calls = %d, want 0 (cloudmqtt.Start must not run while unlinked)", n)
			}
			connects, _ := cloudBroker.seen(sdi12CloudTopic)
			if n := cloudBroker.accepted.Load(); n != 0 || len(connects) != 0 {
				t.Errorf("cloud broker accepted=%d connects=%v, want 0", n, connects)
			}

			logged := logs.String()
			if got := strings.Count(logged, unlinkedCloudLogLine); got != 1 {
				t.Errorf("unlinked start log count = %d, want 1\nlogs:\n%s", got, logged)
			}
			if got := strings.Count(logged, "cloud MQTT: connection failed"); got != 0 {
				t.Errorf("connection failed log count = %d, want 0\nlogs:\n%s", got, logged)
			}

			statePath := filepath.Join(root, "data/db/osi-edge-cloud-connect.json")
			info, err := os.Stat(statePath)
			if err != nil {
				t.Fatalf("stat connect state: %v", err)
			}
			if info.Mode().Perm() != 0o600 {
				t.Errorf("connect state mode = %o, want 600", info.Mode().Perm())
			}
			gotState, err := os.ReadFile(statePath)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(gotState, wantState) {
				t.Errorf("osi-edge-cloud-connect.json mismatch:\ngot:  %s\nwant: %s", gotState, wantState)
			}
		})
	}
}

// Linked start connects to the cloud broker as before and logs no unlinked line.
func TestRunActiveLinkedCloudMQTTConnects(t *testing.T) {
	farmBootInject(t)
	_, _ = farmBootFixture(t, false)
	idleTimersForRunActive(t)

	localBroker := crashLoopBroker(t, true)
	cloudBroker := newSDI12CloudBroker(t)
	address := freeLoopbackAddr(t)
	for key, value := range map[string]string{
		"OSI_EDGE_HTTP_ADDR":   address,
		"OSI_EDGE_MQTT_URL":    localBroker,
		"OSI_CLOUD_BROKER_URL": "mqtt://" + cloudBroker.ln.Addr().String(),
		"DEVICE_EUI":           sdi12CloudGateway,
		"DEVICE_MQTT_PASSWORD": "synthetic-mqtt-password",
	} {
		t.Setenv(key, value)
	}

	logs := captureStdLog(t)
	stop := runActiveUntilHTTPReady(t, address, func() error { return nil })
	waitFor(t, "linked cloud MQTT CONNECT", func() bool {
		connects, _ := cloudBroker.seen(sdi12CloudTopic)
		return len(connects) > 0
	})
	if err := stop(); err != nil {
		t.Fatalf("runActive = %v", err)
	}

	connects, _ := cloudBroker.seen(sdi12CloudTopic)
	wantConnect := "device_" + sdi12CloudGateway + " " + sdi12CloudGateway
	if len(connects) == 0 || connects[0] != wantConnect {
		t.Fatalf("cloud connects = %v, want %q", connects, wantConnect)
	}
	if got := strings.Count(logs.String(), unlinkedCloudLogLine); got != 0 {
		t.Fatalf("unexpected unlinked log on linked start:\n%s", logs.String())
	}
}

// Unlinked gateway restarted with linked credentials (the restart path after
// account-link commits UCI) connects to the cloud broker on the restarted process.
func TestRunActiveUnlinkedToLinkedRestartConnects(t *testing.T) {
	farmBootInject(t)
	root, _ := farmBootFixture(t, false)
	idleTimersForRunActive(t)

	localBroker := crashLoopBroker(t, true)
	cloudBroker := newSDI12CloudBroker(t)
	for key, value := range map[string]string{
		"OSI_EDGE_MQTT_URL":    localBroker,
		"OSI_CLOUD_BROKER_URL": "mqtt://" + cloudBroker.ln.Addr().String(),
		"DEVICE_EUI":           sdi12CloudGateway,
		"DEVICE_MQTT_PASSWORD": "",
	} {
		t.Setenv(key, value)
	}

	// Phase 1: started unlinked -> no cloud client, one unlinked log line.
	logs1 := captureStdLog(t)
	addr1 := freeLoopbackAddr(t)
	t.Setenv("OSI_EDGE_HTTP_ADDR", addr1)
	var phase1CloudDials atomic.Int32
	stop1 := runActiveUntilHTTPReady(t, addr1, func() error {
		if importDialer() == "cloud" {
			phase1CloudDials.Add(1)
		}
		return nil
	})
	time.Sleep(250 * time.Millisecond)
	if err := stop1(); err != nil {
		t.Fatalf("phase 1 runActive = %v", err)
	}
	if phase1CloudDials.Load() != 0 || cloudBroker.accepted.Load() != 0 {
		t.Fatalf("phase 1 unexpectedly dialed cloud: dials=%d accepted=%d", phase1CloudDials.Load(), cloudBroker.accepted.Load())
	}
	if got := strings.Count(logs1.String(), unlinkedCloudLogLine); got != 1 {
		t.Fatalf("phase 1 unlinked log count = %d, want 1", got)
	}

	// Phase 2: restarted after account-link with DEVICE_MQTT_PASSWORD set -> connects.
	logs2 := captureStdLog(t)
	addr2 := freeLoopbackAddr(t)
	t.Setenv("OSI_EDGE_HTTP_ADDR", addr2)
	t.Setenv("DEVICE_MQTT_PASSWORD", "synthetic-linked-password")
	stop2 := runActiveUntilHTTPReady(t, addr2, func() error { return nil })
	waitFor(t, "restarted linked cloud MQTT CONNECT", func() bool {
		connects, _ := cloudBroker.seen(sdi12CloudTopic)
		return len(connects) > 0
	})
	if err := stop2(); err != nil {
		t.Fatalf("phase 2 runActive = %v", err)
	}

	connects, _ := cloudBroker.seen(sdi12CloudTopic)
	wantConnect := "device_" + sdi12CloudGateway + " " + sdi12CloudGateway
	if len(connects) == 0 || connects[0] != wantConnect {
		t.Fatalf("phase 2 connects = %v, want %q", connects, wantConnect)
	}
	if got := strings.Count(logs2.String(), unlinkedCloudLogLine); got != 0 {
		t.Fatalf("phase 2 logged unlinked line after link:\n%s", logs2.String())
	}
	gotState, err := os.ReadFile(filepath.Join(root, "data/db/osi-edge-cloud-connect.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(gotState), `"password":"synthetic-linked-password"`) {
		t.Fatalf("phase 2 did not persist linked credentials in connect state: %s", gotState)
	}
}

// Support report visibility on an unlinked gateway with b.cloud == nil:
// (a) a malformed uplink and (b) an LSN50 uplink hitting a database read error
// are still logged and counted in error_counts by the storage handlers, while
// "kiwi telemetry" does not add a second error entry.
func TestUnlinkedNilCloudUplinkErrorsStillLoggedAndCounted(t *testing.T) {
	t.Setenv("DEVICE_MQTT_PASSWORD", "")
	t.Setenv("DEVICE_EUI", sdi12CloudGateway)

	g := supportFixture(t)
	if g.b.cloud != nil {
		t.Fatal("fixture unexpectedly had non-nil cloud client")
	}
	service := ingest.New()
	kiwi := &kiwiIngest{}
	lsn50 := &lsn50DendroIngest{}
	service.Handle("kiwi", func(ctx context.Context, u ingest.Uplink) error { return kiwi.handle(g.b, ctx, u) })
	service.Handle("lsn50", func(ctx context.Context, u ingest.Uplink) error { return lsn50.handle(g.b, ctx, u) })
	service.HandleOnReceipt("kiwi telemetry", g.b.publishKiwiTelemetry)
	g.b.ingest = service
	wireStockRoutes(g.b)

	logs := captureStdLog(t)
	local := sdi12StartLocal(t, service)
	t.Cleanup(service.Stop)

	// (a) Malformed uplink payload. Wait for receipt and drain the ordered
	// dispatcher so both storage handlers (kiwi and lsn50) finish before
	// sampling the baseline for (b).
	lsn50TelemetryPublish(t, local, lsn50TelemetryEUI, "{not valid json")
	waitFor(t, "malformed uplink logged by kiwi handler", func() bool {
		counts := g.b.errorCounts.value()
		return counts.Kind != 0 && counts.Get("total").Num >= 1 && strings.Contains(logs.String(), "ingest kiwi: parse uplink:")
	})
	service.Settle()
	if strings.Contains(logs.String(), "ingest kiwi telemetry:") {
		t.Fatalf("kiwi telemetry unexpectedly logged on b.cloud == nil:\n%s", logs.String())
	}
	afterMalformed := g.b.errorCounts.value().Get("total").Num
	preview1 := supportGET(t, g, supportPreviewPath, g.admin, 200).Get("diagnostics").Get("health").Get("error_counts")
	if preview1.Get("total").Num != afterMalformed || preview1.Get("total").Num < 1 {
		t.Fatalf("support preview mismatch after malformed uplink: %s (settled total=%v)", valveJSON(preview1), afterMalformed)
	}
	if src := preview1.Get("last").Get("src").MustString(); src == "kiwi telemetry" {
		t.Fatalf("support preview attributed error to kiwi telemetry: %s", valveJSON(preview1))
	}

	// (b) LSN50 uplink encountering a database read error on devices.
	if _, err := g.b.db.ExecContext(t.Context(), "PRAGMA legacy_alter_table = ON; PRAGMA foreign_keys = OFF; ALTER TABLE devices RENAME TO devices_broken;"); err != nil {
		t.Fatalf("break devices table: %v", err)
	}
	if err := local.SetDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	lsn50Body := fmt.Sprintf(
		`{"deviceInfo":{"devEui":"%s","deviceProfileName":"OSI LSN50"},"time":"2026-10-28T10:00:00Z","fPort":2,"data":"%s"}`,
		lsn50TelemetryEUI, lsn50TelemetryFrame(1000, 2000),
	)
	lsn50TelemetryPublish(t, local, lsn50TelemetryEUI, lsn50Body)
	waitFor(t, "lsn50 DB read error logged and counted", func() bool {
		counts := g.b.errorCounts.value()
		return counts.Get("total").Num > afterMalformed &&
			counts.Get("last").Get("src").MustString() == "lsn50" &&
			strings.Contains(logs.String(), "ingest lsn50: rolled back:")
	})
	service.Settle()
	if _, err := g.b.db.ExecContext(t.Context(), "ALTER TABLE devices_broken RENAME TO devices; PRAGMA foreign_keys = ON; PRAGMA legacy_alter_table = OFF;"); err != nil {
		t.Fatalf("restore devices table: %v", err)
	}

	logged := logs.String()
	if !strings.Contains(logged, "ingest lsn50: rolled back:") {
		t.Fatalf("missing lsn50 DB read error log:\n%s", logged)
	}
	if strings.Contains(logged, "ingest kiwi telemetry:") {
		t.Fatalf("kiwi telemetry unexpectedly logged on LSN50 DB read error:\n%s", logged)
	}
	settledAfterLSN50 := g.b.errorCounts.value().Get("total").Num
	preview2 := supportGET(t, g, supportPreviewPath, g.admin, 200).Get("diagnostics").Get("health").Get("error_counts")
	if preview2.Get("total").Num != settledAfterLSN50 || preview2.Get("total").Num <= afterMalformed || preview2.Get("last").Get("src").MustString() != "lsn50" {
		t.Fatalf("support preview missed lsn50 DB read error: %s (baseline=%v settled=%v)", valveJSON(preview2), afterMalformed, settledAfterLSN50)
	}
}
