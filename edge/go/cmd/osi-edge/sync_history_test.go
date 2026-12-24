package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"osi-edge/internal/jsvalue"
)

const historyFixtureSQL = `INSERT INTO devices(deveui,name,type_id,user_id,irrigation_zone_id,created_at,updated_at) VALUES('A840410000000001','sensor','DRAGINO_LSN50',1,1,'a','a');
INSERT INTO device_data(id,deveui,recorded_at,swt_1,swt_2,dendro_valid) VALUES(1,'A840410000000001','2026-01-01T12:00:00Z',9,NULL,NULL);
DELETE FROM sync_history_dirty_keys; DELETE FROM sync_outbox;`
const historyFirstKey = "DEVICE_DATA|" + jwrTestGateway + "|1"
const historyMismatch = `{"segments":[{"tableName":"device_data","segmentKey":"A840410000000001|2026-01-01","repairRequested":true}]}`
const historyMatched = `{"matched":true,"segments":[{"tableName":"device_data","segmentKey":"A840410000000001|2026-01-01","repairRequested":false,"mismatchFields":[]}]}`

func syncHistoryRig(t *testing.T) *cycleRig {
	t.Setenv("OSI_RADIO_CAPTURE_ENABLED", "0")
	h := refreshRig(t)
	h.b.historyExec(t, historyFixtureSQL)
	return h
}

func (h *cycleRig) historyTurn(manifest bool, tr http.RoundTripper) jsvalue.Value {
	h.t.Helper()
	result, err := h.b.runSyncHistory(h.t.Context(), tr, h.commandClock, jsvalue.Value{}, manifest)
	if err != nil {
		h.t.Fatal(err)
	}
	return result.patch
}

func (h *cycleRig) firstHistory(tr http.RoundTripper) jsvalue.Value {
	h.b.outboxDelivery.history.next = 0
	return h.historyTurn(false, tr)
}

func historyAnswer(phase string) cfTransport {
	return cycleAnswer(200, `{"phase":"`+phase+`","durableMirrorConfirmed":true,"ackedThroughId":1,"results":[{"status":"APPLIED","historyKey":"`+historyFirstKey+`"}]}`)
}

func (h *cycleRig) historyTail() {
	h.firstHistory(historyAnswer("shadow"))
	h.firstHistory(historyAnswer("backfill"))
	h.check("SELECT state FROM sync_history_cursors WHERE table_name='device_data'", "tail")
}

func TestSyncHistorySources(t *testing.T) {
	h := syncHistoryRig(t)
	h.b.historyExec(t, `INSERT INTO chameleon_readings(deveui,recorded_at) VALUES('A840410000000001','2026-01-01T12:00:00Z');
 INSERT INTO dendrometer_readings(deveui,recorded_at,position_um) VALUES('A840410000000001','2026-01-01T12:00:00Z',14);
 INSERT INTO dendrometer_daily(deveui,date,computed_at) VALUES('A840410000000001','2026-01-01','2026-01-01T12:00:00Z');
 INSERT INTO zone_daily_environment(zone_id,date,computed_at) VALUES(1,'2026-01-01','2026-01-01T12:00:00Z');
 INSERT INTO zone_daily_recommendations(zone_id,date,computed_at) VALUES(1,'2026-01-01','2026-01-01T12:00:00Z');
 INSERT INTO irrigation_events(user_id,irrigation_zone_id,action,event_uuid,created_at) VALUES(1,1,'test','event','2026-01-01T12:00:00Z');
 INSERT INTO valve_actuation_expectations(expectation_id,device_eui,zone_id,commanded_at,commanded_duration_seconds,expected_close_at,volume_source,created_at) VALUES('v','A840410000000001',1,'2026-01-01T12:00:00Z',60,'2026-01-01T12:01:00Z','unknown','2026-01-01T12:00:00Z'),('excluded','A840410000000001',1,'2026-01-01T12:00:00Z',-1,'','unknown','2026-01-01T12:00:00Z');
 INSERT INTO tensiomark_observations(deveui,recorded_at,received_at,raw_response,configuration_hash,configuration_json,disposition,normalized_json) VALUES('A840410000000001','2026-01-01T12:00:00Z','2026-01-01T12:00:00Z',CAST(x'410042' AS TEXT),'hash','{}','accepted','{}');`)
	h.refresh(cycleAnswer(200, refreshOK), jsvalue.Value{})
	for _, phase := range []string{"shadow", "backfill"} {
		for _, table := range diagnosticTables[1:] {
			called := false
			h.historyTurn(false, cfTransport(func(r *http.Request) (*http.Response, error) {
				called = true
				if r.URL.String() != cfServer+"/api/v1/sync/edge/history/batches" || r.Method != "POST" || r.Header.Get("X-OSI-History-Protocol") != "1" || r.Header.Get("Authorization") != "Bearer synthetic-rotated" {
					t.Fatal("batch headers")
				}
				b := cycleBody(t, r)
				rows := b.Get("rows").List
				if dispatchText(b.Get("phase")) != phase || dispatchText(b.Get("tableName")) != table || len(rows) != 1 {
					t.Fatalf("rotation %s %s rows=%d", phase, table, len(rows))
				}
				jwrWant(t, b, "250", "cursor", "batchSize")
				row := rows[0]
				if len(dispatchText(row.Get("payloadHash"))) != 64 || !row.Get("naturalKey").Truthy() {
					t.Fatal(table)
				}
				if table == "device_data" {
					jwrWant(t, row, `"43df58ebf5af308ea7dd47c4cb6db98691e2c4b8c2bae75252cd475d02e74685"`, "payloadHash")
				}
				if table == "tensiomark_observations" {
					jwrWant(t, row, `"410042"`, "payload", "raw_response_hex")
				}
				boundary := `"ackedThroughId":1`
				if high := b.Get("cursor").Get("snapshot_high_key"); high.Truthy() {
					if table == "valve_actuation_expectations" {
						high = row.Get("historyKey")
					}
					boundary = `"ackedThroughKey":` + rainJSON(high)
				}
				return cycleReply(200, `{"phase":"`+phase+`","durableMirrorConfirmed":true,`+boundary+`}`), nil
			}))
			if !called {
				t.Fatal("missing " + table)
			}
		}
	}
	h.check("SELECT count(*) FROM sync_history_cursors WHERE state='tail'", "9")
	h.check("SELECT last_acked_key FROM sync_history_cursors WHERE table_name='valve_actuation_expectations'", "v")
	h.check("SELECT count(*) FROM sync_history_segments WHERE canonical_row_count=1 AND syncable_row_count=1", "9")
	h.check("SELECT syncable_payload_hash FROM sync_history_segments WHERE table_name='device_data'", "3f852492eecb973b208a2328be7d01a5cc8aaf0c019551e9bee8dd571fd76a23")
	h.historyTurn(true, cfTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.String() != cfServer+"/api/v1/sync/edge/history/manifests" || len(cycleBody(t, r).Get("segments").List) != 9 {
			t.Fatal("manifest")
		}
		return cycleReply(200, historyMatched), nil
	}))
}

func TestSyncHistoryRepairRounds(t *testing.T) {
	h := syncHistoryRig(t)
	h.historyTail()
	for round := 1; round <= 3; round++ {
		for repeat := 0; repeat < 2; repeat++ {
			patch := h.historyTurn(true, cycleAnswer(200, historyMismatch))
			jwrWant(t, patch, fmt.Sprint(1-repeat), "lastHistoryManifestRepairCount")
			h.check("SELECT json_extract(value,'$.round') FROM app_settings WHERE key LIKE 'history_repair_segment:%'", fmt.Sprint(round))
		}
		jwrWant(t, h.state(), "1", "historyRepairPendingByTable", "device_data")
		h.firstHistory(historyAnswer("repair"))
		jwrWant(t, h.state(), "0", "historyRepairPendingByTable", "device_data")
		h.check("SELECT status FROM sync_history_dirty_keys", "done")
	}
	h.historyTurn(true, cycleAnswer(200, historyMismatch))
	h.check("SELECT json_extract(value,'$.unresolved') FROM app_settings WHERE key LIKE 'history_repair_segment:%'", "round_limit")
	jwrWant(t, h.state(), "1", "historyRepairUnresolvedByTable", "device_data")
	h.historyTurn(true, cycleAnswer(200, historyMatched))
	jwrWant(t, h.state(), "0", "historyRepairUnresolvedByTable", "device_data")
	h.check("SELECT count(*) FROM sync_outbox", "0")
}

func TestSyncHistoryCorrectionFence(t *testing.T) {
	h := syncHistoryRig(t)
	h.historyTail()
	h.b.historyExec(t, "UPDATE device_data SET swt_1=10 WHERE id=1")
	h.firstHistory(cfTransport(func(r *http.Request) (*http.Response, error) {
		jwrWant(t, cycleBody(t, r), `"correction"`, "phase")
		h.b.historyExec(t, "UPDATE device_data SET swt_1=12 WHERE id=1")
		return historyAnswer("correction")(r)
	}))
	h.check("SELECT count(*) FROM sync_history_dirty_keys WHERE status='pending'", "1")
	h.firstHistory(historyAnswer("correction"))
	h.check("SELECT count(*) FROM sync_history_dirty_keys WHERE status='done'", "1")
	h.check("SELECT count(*) FROM sync_outbox", "0")
}

func TestSyncHistoryFailures(t *testing.T) {
	for _, tr := range []cfTransport{cycleAnswer(401, "{}"), cycleAnswer(403, "{}"), cycleAnswer(503, "{}"), cycleAnswer(200, "{"), cycleAnswer(200, "{}"), func(*http.Request) (*http.Response, error) { return nil, errors.New("synthetic") }} {
		h := syncHistoryRig(t)
		h.historyTail()
		h.historyTurn(true, cycleAnswer(200, historyMismatch))
		h.firstHistory(tr)
		h.check("SELECT next_attempt_at FROM sync_history_cursors WHERE table_name='device_data'", "2026-01-02T12:00:02.000Z")
		h.firstHistory(cfTransport(cycleUnexpected))
		h.historyTurn(true, tr)
		h.check("SELECT status FROM sync_history_dirty_keys", "pending")
		h.check("SELECT count(*) FROM sync_history_quarantine", "0")
	}
}

// 0.9 recomputes the segments of a batch from a Set, so sync_history_segments
// gets its rows in record order. Any other order depends on chance.
func TestSyncHistorySegmentOrder(t *testing.T) {
	h := syncHistoryRig(t)
	h.b.historyExec(t, `INSERT INTO device_data(id,deveui,recorded_at,swt_1) VALUES
 (2,'A840410000000001','2025-12-30T12:00:00Z',1),(3,'A840410000000001','2026-01-02T08:00:00Z',1),(4,'A840410000000001','2025-12-28T12:00:00Z',1),
 (5,'A840410000000001','2026-01-01T13:00:00Z',1),(6,'A840410000000001','2025-12-31T12:00:00Z',1),(7,'A840410000000001','2025-12-29T12:00:00Z',1);
 DELETE FROM sync_history_dirty_keys; DELETE FROM sync_outbox;`)
	answer := func(phase string) cfTransport {
		return cycleAnswer(200, `{"phase":"`+phase+`","durableMirrorConfirmed":true,"ackedThroughId":7}`)
	}
	h.firstHistory(answer("shadow"))
	for range 50 {
		h.firstHistory(answer("backfill"))
		h.check("SELECT group_concat(substr(segment_key,18)) FROM (SELECT segment_key FROM sync_history_segments ORDER BY rowid)",
			"2026-01-01,2025-12-30,2026-01-02,2025-12-28,2025-12-31,2025-12-29")
		h.b.historyExec(t, `DELETE FROM sync_history_segments;
 UPDATE sync_history_cursors SET state='backfill',last_acked_id=NULL,backfill_completed_at=NULL WHERE table_name='device_data'`)
	}
}

const transportPrivate = "?token=PRIVATE user:PRIVATE@host Authorization: Bearer PRIVATE <html>PRIVATE\nPRIVATE"

// The log line is one of a fixed set of texts, whatever the error holds.
func TestSyncHistoryNoAnswerLog(t *testing.T) {
	// A peer that is not an HTTP server: net/http puts its first line in the error.
	garbled := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		conn, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		_, _ = conn.Write([]byte("PRIVATE\r\n\r\n"))
	}))
	defer garbled.Close()
	secure := httptest.NewUnstartedServer(http.NotFoundHandler())
	secure.Config.ErrorLog = log.New(io.Discard, "", 0)
	secure.StartTLS()
	defer secure.Close()
	fail := func(err error) cfTransport {
		return func(*http.Request) (*http.Response, error) { return nil, err }
	}
	to := func(transport http.RoundTripper, target string) cfTransport {
		return func(r *http.Request) (*http.Response, error) {
			r = r.Clone(r.Context())
			r.URL, _ = url.Parse(target)
			return transport.RoundTrip(r)
		}
	}
	otherHost := secure.Client().Transport.(*http.Transport).Clone()
	otherHost.TLSClientConfig.ServerName = "private.invalid"
	cases := []struct {
		name string
		tr   cfTransport
		want string // "" when the cloud did answer
	}{
		{"unknown", fail(errors.New(transportPrivate)), "transport error"},
		{"empty", fail(errors.New("")), "transport error"},
		{"garbled", to(http.DefaultTransport, garbled.URL), "transport error"},
		{"untrusted", to(http.DefaultTransport, secure.URL), "certificate not signed by a trusted root"},
		{"other host", to(otherHost, secure.URL), "certificate does not match the host name"},
		{"no answer", func(*http.Request) (*http.Response, error) { return nil, nil }, errCloudReplyClosed.Error()},
		{"too long", cycleAnswer(200, strings.Repeat("PRIVATE ", 1<<18)), errCloudReplyTooLong.Error()},
		{"refused", cycleAnswer(503, `{"message":"PRIVATE"}`), ""},
	}
	for _, kind := range []struct {
		err  error
		want string
	}{
		{errCloudURLInvalid, "Invalid URL"},
		{errCloudURLParts, "Cloud REST URL with user, query or fragment refused"},
		{errCloudProtocol, "Unsupported cloud REST protocol"},
		{errCloudScheme, errCloudScheme.Error()},
		{errAccountPending, errAccountPending.Error()},
		{errGatewayUnlinked, errGatewayUnlinked.Error()},
		{&net.DNSError{Err: transportPrivate, Name: transportPrivate, Server: transportPrivate}, "host name lookup failed"},
		{&net.DNSError{Err: transportPrivate, IsTimeout: true}, "host name lookup failed"},
		{x509.CertificateInvalidError{Reason: x509.Expired, Detail: transportPrivate}, "certificate expired or not yet valid"},
		{x509.CertificateInvalidError{Reason: x509.NotAuthorizedToSign, Detail: transportPrivate}, "certificate invalid"},
		{&tls.CertificateVerificationError{Err: errors.New(transportPrivate)}, "certificate invalid"},
		{tls.RecordHeaderError{Msg: transportPrivate}, "no TLS answer"},
		{context.Canceled, "request canceled"},
		{context.DeadlineExceeded, "request timed out"},
		{cloudTimeoutError(transportPrivate), "request timed out"},
		{os.ErrDeadlineExceeded, "request timed out"},
		{syscall.ETIMEDOUT, "request timed out"},
		{syscall.ECONNREFUSED, "connection refused"},
		{syscall.ECONNRESET, "connection reset"},
		{syscall.EPIPE, "connection reset"},
		{syscall.ENETUNREACH, "network unreachable"},
		{syscall.EHOSTUNREACH, "network unreachable"},
		{io.EOF, "connection closed before an answer"},
		{io.ErrUnexpectedEOF, "connection closed before an answer"},
	} {
		wrapped := fmt.Errorf("%s: %w", transportPrivate, kind.err)
		cases = append(cases, struct {
			name string
			tr   cfTransport
			want string
		}{fmt.Sprintf("%T %s", kind.err, kind.want), fail(wrapped), kind.want})
		for _, err := range []error{
			kind.err,
			&url.Error{Op: transportPrivate, URL: "https://host/" + transportPrivate, Err: kind.err},
			&url.Error{Op: "Post", URL: transportPrivate, Err: &net.OpError{Op: "dial", Net: transportPrivate, Err: wrapped}},
			errors.Join(errors.New(transportPrivate), wrapped),
		} {
			if got := syncTransportErrorText(err); got != kind.want {
				t.Errorf("%T: %q, want %q", kind.err, got, kind.want)
			}
		}
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := syncHistoryRig(t)
			h.historyTail()
			messages := quietLog(t)
			for _, part := range []struct {
				path     string
				manifest bool
			}{{"batches", false}, {"manifests", true}} {
				messages.Reset()
				if part.manifest {
					h.historyTurn(true, tc.tr)
				} else {
					h.b.historyExec(t, "UPDATE device_data SET swt_1=swt_1+1")
					h.firstHistory(tc.tr)
				}
				h.check("SELECT last_error FROM sync_history_cursors WHERE table_name='device_data'", "History batch delivery failed")
				got := messages.String()
				if tc.want == "" {
					if got != "" {
						t.Fatalf("%s: log %q", part.path, got)
					}
					continue
				}
				// The log package puts "date time " in front.
				line := strings.SplitN(got, " ", 3)
				if len(line) != 3 || line[2] != "History "+part.path+" delivery failed: "+tc.want+"\n" {
					t.Fatalf("%s: log %q, want %q", part.path, got, tc.want)
				}
				for _, private := range []string{"PRIVATE", "Bearer", "token=", "<html>", "private.invalid", "127.0.0.1", cfToken, cfServer} {
					if strings.Contains(got, private) {
						t.Fatalf("%s: log holds %q", part.path, private)
					}
				}
			}
		})
	}
}

// The timer of syncJSONExchange replaces the transport error with its own.
func TestSyncHistoryTimeoutLog(t *testing.T) {
	t.Setenv("OSI_CLOUD_REST_TIMEOUT_MS", "1000")
	h := syncHistoryRig(t)
	messages := quietLog(t)
	h.firstHistory(cfTransport(func(r *http.Request) (*http.Response, error) {
		<-r.Context().Done()
		return nil, errors.New(transportPrivate)
	}))
	if got := messages.String(); !strings.HasSuffix(got, " History batches delivery failed: request timed out\n") || strings.Contains(got, "PRIVATE") {
		t.Fatalf("log %q", got)
	}
}

func TestSyncHistoryGates(t *testing.T) {
	h := syncHistoryRig(t)
	h.historyTurn(false, nil)
	t.Setenv("DEVICE_EUI_CONFIDENCE", "provisional")
	h.historyTurn(false, cfTransport(cycleUnexpected))
	t.Setenv("DEVICE_EUI_CONFIDENCE", "verified")
	marker := imagePath(statsRestartPath)
	if err := os.MkdirAll(filepath.Dir(marker), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(marker, []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	h.historyTurn(false, cfTransport(cycleUnexpected))
	h.check("SELECT count(*) FROM sync_history_cursors", "0")
	t.Setenv("OSI_EDGE_DATA_ROOT", t.TempDir())
	h.historyTail()
	for _, manifest := range []bool{false, true} {
		h.b.historyExec(t, "UPDATE device_data SET swt_1=swt_1+1 WHERE id=1")
		h.b.outboxDelivery.history.next = 0
		// History takes no delivery lease (0.9's sync-history-build and
		// -mark never read outboxFlushInFlightAt); the relink alone fences
		// the mark.
		h.historyTurn(manifest, cfTransport(func(r *http.Request) (*http.Response, error) {
			h.b.historyExec(t, "UPDATE sync_link_state SET linked=0")
			if manifest {
				return cycleReply(200, historyMismatch), nil
			}
			return historyAnswer("correction")(r)
		}))
		h.b.historyExec(t, "UPDATE sync_link_state SET linked=1")
		h.check("SELECT count(*) FROM sync_history_dirty_keys WHERE status='done' OR change_kind='repair'", "0")
		h.check("SELECT count(*) FROM app_settings WHERE key LIKE 'history_repair_segment:%'", "0")
	}
}

func TestSyncHistoryRollback(t *testing.T) {
	h := syncHistoryRig(t)
	h.firstHistory(historyAnswer("shadow"))
	h.b.historyExec(t, `CREATE TRIGGER broken BEFORE INSERT ON sync_history_segments BEGIN SELECT raise(ABORT,'stop'); END`)
	h.b.outboxDelivery.history.next = 0
	if _, err := h.b.runSyncHistory(t.Context(), historyAnswer("backfill"), h.commandClock, jsvalue.Value{}, false); err == nil {
		t.Fatal("mark committed")
	}
	h.check("SELECT count(*) FROM sync_history_cursors WHERE last_acked_id IS NOT NULL", "0")
	h.b.historyExec(t, "DROP TRIGGER broken")
	h.firstHistory(historyAnswer("backfill"))
	h.b.historyExec(t, `CREATE TRIGGER broken BEFORE INSERT ON app_settings WHEN NEW.key LIKE 'history_repair_segment:%' BEGIN SELECT raise(ABORT,'stop'); END`)
	if _, err := h.b.runSyncHistory(t.Context(), cycleAnswer(200, historyMismatch), h.commandClock, jsvalue.Value{}, true); err == nil {
		t.Fatal("repair committed")
	}
	h.check("SELECT count(*) FROM sync_history_dirty_keys", "0")
}

func TestSyncHistoryBudgets(t *testing.T) {
	h := syncHistoryRig(t)
	h.historyTail()
	for i := 0; i < 3; i++ {
		expired := false
		ticks := 0
		clock := func() time.Time {
			if expired {
				ticks++
				if ticks >= 7 {
					return h.now.Add(3 * time.Second)
				}
			}
			return h.now
		}
		_, err := h.b.runSyncHistory(t.Context(), cfTransport(func(*http.Request) (*http.Response, error) {
			expired = true
			return cycleReply(200, historyMismatch), nil
		}), clock, jsvalue.Value{}, true)
		if err != nil {
			t.Fatal(err)
		}
	}
	h.check("SELECT count(*) FROM sync_history_dirty_keys", "0")
	h.check("SELECT json_extract(value,'$.unresolved') FROM app_settings WHERE key LIKE 'history_repair_segment:%'", "work_deadline")
	h.historyTurn(true, cycleAnswer(200, historyMatched))
	h.b.historyExec(t, `WITH RECURSIVE n(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM n WHERE i<2000)
 INSERT INTO sync_history_dirty_keys(peer_node,table_name,row_key,changed_at) SELECT 'cloud','device_data','busy'||i,'a' FROM n`)
	jwrWant(t, h.historyTurn(true, cycleAnswer(200, historyMismatch)), "1", "lastHistoryManifestRepairSkipped")
}

func TestSyncHistoryPageLimit(t *testing.T) {
	h := syncHistoryRig(t)
	h.b.historyExec(t, `WITH RECURSIVE n(i) AS (VALUES(2) UNION ALL SELECT i+1 FROM n WHERE i<=251)
 INSERT INTO device_data(id,deveui,recorded_at) SELECT i,'A840410000000001',strftime('%Y-%m-%dT%H:%M:%fZ','2026-01-01','+'||i||' seconds') FROM n`)
	h.firstHistory(cfTransport(func(r *http.Request) (*http.Response, error) {
		if len(cycleBody(t, r).Get("rows").List) != 250 {
			t.Fatal("batch cap")
		}
		return cycleReply(200, `{"phase":"shadow","durableMirrorConfirmed":true,"ackedThroughId":250}`), nil
	}))
	h.firstHistory(cfTransport(func(r *http.Request) (*http.Response, error) {
		if len(cycleBody(t, r).Get("rows").List) != 2 {
			t.Fatal("page boundary")
		}
		return cycleReply(200, `{"phase":"shadow","durableMirrorConfirmed":true,"ackedThroughId":252}`), nil
	}))
	var answer []string
	for i := 0; i < 501; i++ {
		key := fmt.Sprintf("owner%03d|2026-01-01", i)
		h.b.historyExec(t, fmt.Sprintf("INSERT INTO sync_history_segments(peer_node,table_name,segment_key,hash_version,canonical_row_count,syncable_row_count,syncable_payload_hash,computed_at) VALUES('cloud','device_data','%s',1,0,0,'hash','a')", key))
		answer = append(answer, fmt.Sprintf(`{"tableName":"device_data","segmentKey":"%s","repairRequested":false,"mismatchFields":[]}`, key))
	}
	for i, n := range []int{500, 1} {
		h.historyTurn(true, cfTransport(func(r *http.Request) (*http.Response, error) {
			if len(cycleBody(t, r).Get("segments").List) != n {
				t.Fatal("manifest page")
			}
			return cycleReply(200, `{"segments":[`+strings.Join(answer[500*i:500*i+n], ",")+`]}`), nil
		}))
	}
	h.check("SELECT count(*) FROM app_settings WHERE key LIKE 'history_repair_segment:%'", "33")
}

func TestSyncHistoryTailFairness(t *testing.T) {
	h := syncHistoryRig(t)
	h.historyTail()
	h.historyTurn(true, cycleAnswer(200, historyMismatch))
	h.firstHistory(cycleAnswer(200, `{"phase":"repair","durableMirrorConfirmed":true,"ackedThroughId":99,"results":[]}`))
	h.check("SELECT last_acked_id FROM sync_history_cursors WHERE table_name='device_data'", "1")
	h.b.historyExec(t, "INSERT INTO device_data(id,deveui,recorded_at) VALUES(2,'A840410000000001','2026-01-01T13:00:00Z')")
	h.firstHistory(cfTransport(func(r *http.Request) (*http.Response, error) {
		jwrWant(t, cycleBody(t, r), `"tail"`, "phase")
		return cycleReply(200, `{"phase":"tail","durableMirrorConfirmed":true,"ackedThroughId":2}`), nil
	}))
	h.check("SELECT last_acked_id FROM sync_history_cursors WHERE table_name='device_data'", "2")
	h.firstHistory(historyAnswer("repair"))
	h.check("SELECT status FROM sync_history_dirty_keys WHERE row_key='"+historyFirstKey+"'", "done")
	h.check("SELECT last_acked_id FROM sync_history_cursors WHERE table_name='device_data'", "2")
}

func TestSyncHistoryPermanentRow(t *testing.T) {
	h := syncHistoryRig(t)
	h.historyTail()
	h.historyTurn(true, cycleAnswer(200, historyMismatch))
	for i := 0; i < 3; i++ {
		h.firstHistory(cycleAnswer(200, `{"phase":"repair","durableMirrorConfirmed":true,"results":[{"historyKey":"`+historyFirstKey+`","status":"REJECTED_PERMANENT","reason":"hash_mismatch"}]}`))
		h.now = h.now.Add(301 * time.Second)
	}
	h.check("SELECT status FROM sync_history_dirty_keys WHERE attempts=3", "rejected")
	h.check("SELECT count(*) FROM sync_history_cursors WHERE next_attempt_at IS NOT NULL", "0")
}
