package main

// Peer binding of the cloud timers: account changes, follow-up flushes,
// diagnostics, the calibration branch and the bootstrap migration
// preflight. Every URL, token, EUI and payload is synthetic; the only
// network is IPv4 loopback inside the test.

import (
	"errors"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/eclipse/paho.golang/packets"

	"osi-edge/internal/cloudmqtt"
	"osi-edge/internal/jsvalue"
)

// mqttStandIn is a plain MQTT 5 broker on IPv4 loopback: CONNACK, PUBACK,
// PINGRESP. It records CONNECTs, open connections and published topics and
// payloads. onPublish, when set before the publishes it should see, is
// called with each publish on receipt, before the PUBACK.
type mqttStandIn struct {
	ln        net.Listener
	mu        sync.Mutex
	connects  int
	open      int
	topics    []string
	payloads  []string
	onPublish func(topic, payload string)
}

func newMQTTStandIn(t *testing.T) *mqttStandIn {
	t.Helper()
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	m := &mqttStandIn{ln: ln}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go m.serve(conn)
		}
	}()
	return m
}

func (m *mqttStandIn) serve(conn net.Conn) {
	defer conn.Close()
	m.mu.Lock()
	m.open++
	m.mu.Unlock()
	defer func() {
		m.mu.Lock()
		m.open--
		m.mu.Unlock()
	}()
	for {
		packet, err := packets.ReadPacket(conn)
		if err != nil {
			return
		}
		var reply *packets.ControlPacket
		switch p := packet.Content.(type) {
		case *packets.Connect:
			m.mu.Lock()
			m.connects++
			m.mu.Unlock()
			reply = packets.NewControlPacket(packets.CONNACK)
		case *packets.Publish:
			m.mu.Lock()
			m.topics = append(m.topics, p.Topic)
			m.payloads = append(m.payloads, string(p.Payload))
			hook := m.onPublish
			m.mu.Unlock()
			if hook != nil {
				hook(p.Topic, string(p.Payload))
			}
			if p.QoS == 1 {
				reply = packets.NewControlPacket(packets.PUBACK)
				reply.Content.(*packets.Puback).PacketID = p.PacketID
			}
		case *packets.Pingreq:
			reply = packets.NewControlPacket(packets.PINGRESP)
		case *packets.Disconnect:
			return
		}
		if reply != nil {
			if _, err := reply.WriteTo(conn); err != nil {
				return
			}
		}
	}
}

func (m *mqttStandIn) seen() (connects, open int, topics []string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.connects, m.open, slices.Clone(m.topics)
}

// published is each publish as "<topic> <payload>", in arrival order.
func (m *mqttStandIn) published() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]string, len(m.topics))
	for i, topic := range m.topics {
		out[i] = topic + " " + m.payloads[i]
	}
	return out
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for " + what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// A connected cloud MQTT client of a linked gateway: once the unlink
// commits, the heartbeat, a telemetry (Kiwi) publish and a valve status or
// ACK publish send nothing, the connection closes and nothing reconnects.
func TestCloudMQTTConnectedClientRetiredByUnlink(t *testing.T) {
	p := linkedProofRig(t)
	broker := newMQTTStandIn(t)
	var dials atomic.Int32
	client, err := cloudmqtt.Start(t.Context(), p.b.cloudDialGate(t.Context(), func() error { dials.Add(1); return nil }),
		"mqtt://"+broker.ln.Addr().String(), "fixture-client", "fixture-user", "fixture-broker", imagePath)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	p.b.cloud = client
	p.b.cloudJobs.publish = nil // the heartbeat uses the client
	telemetry := "devices/" + jwrTestGateway + "/telemetry"
	status := "devices/" + jwrTestGateway + "/status"
	ack := "devices/" + jwrTestGateway + "/command_ack"
	// Publishes are dropped until CONNACK; retry the probe until one lands.
	waitFor(t, "the connected client", func() bool {
		_ = p.b.cloud.Publish(telemetry, []byte(`{"probe":true}`))
		time.Sleep(20 * time.Millisecond)
		_, _, topics := broker.seen()
		return len(topics) > 0
	})
	p.tick("cloud-heartbeat")
	waitFor(t, "the heartbeat", func() bool {
		_, _, topics := broker.seen()
		return slices.Contains(topics, "devices/"+jwrTestGateway+"/heartbeat")
	})
	_, _, before := broker.seen()

	p.unlink(p.admin, 200)
	waitFor(t, "the closed connection", func() bool { _, open, _ := broker.seen(); return open == 0 })
	if err := p.b.cloud.Publish(telemetry, []byte(`{"after":true}`)); err != nil {
		t.Fatal(err)
	}
	if err := p.b.cloud.Publish(status, []byte(`{"after":true}`)); err != nil {
		t.Fatal(err)
	}
	if err := p.b.cloud.PublishAwait(t.Context(), ack, []byte(`{"after":true}`)); err != nil {
		t.Fatal(err)
	}
	p.tick("cloud-heartbeat")
	time.Sleep(100 * time.Millisecond)
	connects, _, after := broker.seen()
	if connects != 1 || dials.Load() != 1 || !slices.Equal(before, after) {
		t.Fatalf("connects=%d dials=%d topics before=%v after=%v", connects, dials.Load(), before, after)
	}
	t.Logf("unlink retired the connected MQTT client: %d publishes before, none after, 1 connection, no reconnect", len(before))
}

// committed runs once per committed link or unlink, and not for a link
// the cloud never answered.
func TestAccountCommittedHook(t *testing.T) {
	h, _ := linkFixture(t)
	var calls int
	h.b.accountChanges.committed = func() { calls++ }
	h.b.accountChanges.link.transport = cfTransport(func(*http.Request) (*http.Response, error) {
		return nil, errors.New("synthetic refusal")
	})
	h.postAccount(linkInput, 502)
	if calls != 0 {
		t.Fatal("an unanswered link committed", calls)
	}
	h.unlink(h.admin, 200)
	if calls != 1 {
		t.Fatal("unlink", calls)
	}
}

// An account change that commits after a job read its peer, before its
// request: the gated transport refuses the request and the job's state
// patch is dropped. The link's own request is never refused by the gate.
func TestCloudSendFencedByAccountChange(t *testing.T) {
	p := linkedProofRig(t)
	p.seed("fenced-row")
	before := jwrJSON(t, p.b.cloudJobs.prior())
	gate := p.b.cloudJobs.transport
	var unlinked atomic.Bool
	p.b.cloudJobs.transport = cfTransport(func(r *http.Request) (*http.Response, error) {
		if unlinked.CompareAndSwap(false, true) {
			p.unlink(p.admin, 200) // commits between the peer read and RoundTrip
		}
		return gate.RoundTrip(r)
	})
	sent := p.cloud.count()
	p.tick("sync-outbox-flush")
	if !unlinked.Load() || p.cloud.count() != sent {
		t.Fatal("a request reached the cloud after the unlink", p.cloud.seen()[sent:])
	}
	p.check("SELECT count(*) FROM sync_outbox WHERE event_uuid='fenced-row' AND delivered_at IS NULL", "1")
	if got := jwrJSON(t, p.b.cloudJobs.prior()); got != before {
		t.Fatalf("a stale patch reached sync_state: %s", got)
	}
	t.Log("account change before RoundTrip: request refused, row pending, stale state patch dropped")
}

// A delivery that found the lease taken asks for one follow-up flush; it
// runs after the coalescing debounce, from the job that held the lease and
// from the outbox's own run.
func TestCloudOutboxFollowUp(t *testing.T) {
	var h *cycleRig
	var posts []time.Time
	var bodies []string
	h = jobRig(t, cfTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path != "/api/v1/sync/edge/events" {
			return cycleReply(200, `[]`), nil
		}
		posts = append(posts, time.Now())
		body := cycleBody(t, r)
		var results []string
		for _, event := range body.Get("events").List {
			id := event.Get("eventUuid").MustString()
			bodies = append(bodies, id)
			results = append(results, `{"eventUuid":"`+id+`","status":"APPLIED"}`)
			if id == "first" {
				h.seed("second") // a mutation lands mid-flush
				h.b.outboxDelivery.mu.Lock()
				h.b.outboxDelivery.follow = true // its flush found the lease taken
				h.b.outboxDelivery.mu.Unlock()
			}
		}
		return cycleReply(200, `{"results":[`+strings.Join(results, ",")+`]}`), nil
	}))
	h.seed("first")
	start := time.Now()
	if err := h.tick("sync-outbox-flush"); err != nil {
		t.Fatal(err)
	}
	if len(posts) != 2 || posts[1].Sub(posts[0]) < followDebounce || !slices.Equal(bodies, []string{"first", "second"}) {
		t.Fatalf("posts=%d bodies=%v after %v", len(posts), bodies, time.Since(start))
	}

	// Only the outbox owns its follow-up: another job neither takes nor
	// drains it, and the next successful outbox mark does.
	h.seed("third")
	d := &h.b.outboxDelivery
	d.mu.Lock()
	d.follow = true
	d.mu.Unlock()
	if err := h.tick("command-ack-flush"); err != nil {
		t.Fatal(err)
	}
	d.mu.Lock()
	kept := d.follow
	d.mu.Unlock()
	if !kept {
		t.Fatal("the ACK flush drained the outbox follow-up")
	}
	h.check("SELECT count(*) FROM sync_outbox WHERE event_uuid='third' AND delivered_at IS NULL", "1")
	if err := h.tick("sync-outbox-flush"); err != nil {
		t.Fatal(err)
	}
	h.check("SELECT count(*) FROM sync_outbox WHERE event_uuid='third' AND delivered_at IS NOT NULL", "1")
	d.mu.Lock()
	kept = d.follow
	d.mu.Unlock()
	if kept {
		t.Fatal("the outbox kept its drained follow-up")
	}
}

// GET sync state reads the cloud timers' sync_state as Build Sync State
// reads flow sync_state.
func TestCloudSyncDiagnosticsState(t *testing.T) {
	h := jobRig(t, cfTransport(cycleUnexpected))
	p := jsvalue.Property
	h.b.cloudJobs.merge(jsvalue.Obj(
		p("lastOutboxDeliverySuccessAt", jsvalue.Str("2026-01-02T11:00:00.000Z")),
		p("lastOutboxBatchCount", jsvalue.Num(3)),
		p("lastPendingCommandPollSuccessAt", jsvalue.Str("2026-01-02T11:01:00.000Z")),
		p("lastPendingCommandCount", jsvalue.Num(1)),
		p("lastError", jsvalue.Obj(p("source", jsvalue.Str("outbox")), p("message", jsvalue.Str("synthetic")))),
		p("gatewayMigrationPaused", jsvalue.Bool(true)),
		p("gatewayMigrationPendingBootstrap", jsvalue.Num(1)),
		p("gatewayMigrationPreviousGatewayDeviceEuis", jsvalue.Arr(jsvalue.Str("0016C001F1000002"))),
		p("gatewayMigrationLastTo", jsvalue.Str(jwrTestGateway)),
		p("gatewayMigrationCandidateSources", jsvalue.Str("not a list")),
		p("updatedAt", jsvalue.Str("2026-01-02T11:02:00.000Z"))))
	state := h.state()
	for path, want := range map[string]string{
		"lastOutboxDeliverySuccessAt":               `"2026-01-02T11:00:00.000Z"`,
		"lastOutboxBatchCount":                      "3",
		"lastPendingCommandCount":                   "1",
		"lastError.message":                         `"synthetic"`,
		"gatewayIdentity.migrationPaused":           "true",
		"gatewayIdentity.migrationPending":          "true",
		"gatewayIdentity.migrationInProgress":       "false",
		"gatewayIdentity.previousGatewayDeviceEuis": `["0016C001F1000002"]`,
		"gatewayIdentity.lastMigratedFrom":          "null",
		"gatewayIdentity.lastMigratedTo":            `"` + jwrTestGateway + `"`,
		"migrationCandidateSources":                 "[]",
		"rejectedMigrationCandidates":               "[]",
		"updatedAt":                                 `"2026-01-02T11:02:00.000Z"`,
		"gatewayIdentity.currentEui":                `"` + jwrTestGateway + `"`,
		"lastPendingCommandPollSuccessAt":           `"2026-01-02T11:01:00.000Z"`,
		"gatewayIdentity.lastMigrationResult":       "null",
		"gatewayIdentity.restartPending":            "false",
	} {
		if got := jwrJSON(t, state, strings.Split(path, ".")...); got != want {
			t.Errorf("%s = %s, want %s", path, got, want)
		}
	}
}

const calibrationArray = "99887766554433AA"

// The calibration branch of the pending-command timer asks the current
// peer only, with its stored token, and applies an answer only while that
// peer is still current.
func TestCloudPendingCalibrationPeer(t *testing.T) {
	var h *cycleRig
	var lookups []string
	var during func()
	h = jobRig(t, cfTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/api/v1/sync/gateways/"+jwrTestGateway+"/pending-commands" {
			return cycleReply(200, `[]`), nil
		}
		if r.URL.Path != chameleonLookupPath {
			t.Errorf("unexpected request %s", r.URL.Path)
			return cycleReply(404, `{}`), nil
		}
		lookups = append(lookups, r.URL.Scheme+"://"+r.URL.Host+" "+r.Header.Get("Authorization"))
		if during != nil {
			during()
		}
		return cycleReply(200, `{"calibrations":[],"not_found":["`+calibrationArray+`"]}`), nil
	}))
	t.Setenv("CLOUD_SERVER_URL", "https://env.invalid")
	t.Setenv("CLOUD_SYNC_TOKEN", "synthetic-env-token")
	historyRun(t, h.b,
		`UPDATE users SET auth_mode='server',cloud_user_id=42 WHERE id=1`, // a linked server account
		`INSERT INTO devices(deveui,name,type_id,user_id,irrigation_zone_id,created_at,updated_at) VALUES('A840410000000001','sensor','DRAGINO_LSN50',1,1,'a','a')`,
		`INSERT INTO chameleon_readings(deveui,recorded_at,array_id) VALUES('A840410000000001','2026-01-01T00:00:00Z','`+calibrationArray+`')`)
	misses := "SELECT count(*) FROM chameleon_calibration_misses WHERE array_id='" + calibrationArray + "'"
	if err := h.tick("sync-pending-commands"); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(lookups, []string{"https://cloud.invalid Bearer synthetic-stored-token"}) {
		t.Fatal("lookup", lookups)
	}
	h.check(misses, "1")

	// A peer change while the lookup is in flight: the answer is dropped.
	for _, change := range []string{
		"UPDATE users SET server_sync_token='synthetic-rotated' WHERE id=1",
		"UPDATE sync_link_state SET linked=0 WHERE peer_node='cloud'",
	} {
		h.b.historyExec(t, "DELETE FROM chameleon_calibration_misses")
		h.b.historyExec(t, "UPDATE users SET server_sync_token='synthetic-stored-token' WHERE id=1")
		h.b.historyExec(t, "UPDATE sync_link_state SET linked=1 WHERE peer_node='cloud'")
		during = func() { h.b.historyExec(t, change) }
		lookups = nil
		if err := h.tick("sync-pending-commands"); err != nil {
			t.Fatal(err)
		}
		if len(lookups) != 1 {
			t.Fatal(change, lookups)
		}
		h.check(misses, "0")
	}

	// Unlinked: no lookup, although the environment names a server and token.
	during, lookups = nil, nil
	if err := h.tick("sync-pending-commands"); err != nil {
		t.Fatal(err)
	}
	if len(lookups) != 0 {
		t.Fatal("an unlinked gateway asked", lookups)
	}
}

// The calibration branch of the pending-command timer stores a returned
// calibration: the waiting reading is calibrated and, on this linked gateway,
// marked for the history correction.
func TestCloudPendingCalibrationApplied(t *testing.T) {
	var lookups int
	h := jobRig(t, cfTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/api/v1/sync/gateways/"+jwrTestGateway+"/pending-commands" {
			return cycleReply(200, `[]`), nil
		}
		if r.URL.Path != chameleonLookupPath {
			t.Errorf("unexpected request %s", r.URL.Path)
			return cycleReply(404, `{}`), nil
		}
		lookups++
		return cycleReply(200, `{"calibrations":[`+cpRow(calibrationArray, 2, "")+`]}`), nil
	}))
	historyRun(t, h.b,
		`UPDATE users SET auth_mode='server',cloud_user_id=42 WHERE id=1`,
		`INSERT INTO devices(deveui,name,type_id,user_id,irrigation_zone_id,created_at,updated_at) VALUES('A840410000000001','sensor','DRAGINO_LSN50',1,1,'a','a')`,
		`INSERT INTO chameleon_readings(deveui,recorded_at,array_id) VALUES('A840410000000001','2026-01-01T00:00:00Z','`+calibrationArray+`')`)
	h.b.historyExec(t, "DELETE FROM sync_history_dirty_keys")
	if err := h.tick("sync-pending-commands"); err != nil {
		t.Fatal(err)
	}
	if lookups != 1 {
		t.Fatal("lookups", lookups)
	}
	h.check("SELECT count(*) FROM chameleon_calibrations WHERE array_id='"+calibrationArray+"'", "1")
	h.check("SELECT group_concat(calibration_status) FROM chameleon_readings WHERE array_id='"+calibrationArray+"'", "calibrated")
	h.check("SELECT count(*) FROM sync_history_dirty_keys WHERE table_name='chameleon_readings'", "1")
}

// The heartbeat state is readable as stored, for the support snapshot.
func TestHeartbeatSnapshot(t *testing.T) {
	var s heartbeatState
	if _, _, ok := s.snapshot(); ok {
		t.Fatal("a snapshot before the first sample")
	}
	h := hbSample()
	s.store(h, "", heartbeatErrors{}, hbNow.Add(-time.Hour), hbNow)
	at, fields, ok := s.snapshot()
	if !ok || at != float64(hbNow.Add(-time.Hour).UnixMilli()) || jwrJSON(t, fields["schema_sig"]) != `"0123456789abcdef"` {
		t.Fatal("snapshot", at, ok)
	}
	fields["schema_sig"] = jsvalue.Nil()
	if _, again, _ := s.snapshot(); jwrJSON(t, again["schema_sig"]) != `"0123456789abcdef"` {
		t.Fatal("the snapshot shares its fields")
	}
}

const rolloverFrom = "0016C001F1000002" // the gateway's previous EUI

// bootstrapRig is a linked gateway with the account adapter (unlinkFixture),
// the cloud timers over tr and one zone stored under from.
func bootstrapRig(t *testing.T, tr http.RoundTripper, from string) *cycleRig {
	t.Helper()
	h, _ := unlinkFixture(t)
	historyRun(t, h.b, "UPDATE irrigation_zones SET gateway_device_eui='"+from+"' WHERE id=1", "DELETE FROM sync_outbox")
	h.b.cloudJobs = &cloudJobs{transport: tr, clock: func() time.Time { return h.now }}
	return h
}

const bootstrapZoneGateway = "SELECT gateway_device_eui FROM irrigation_zones WHERE id=1"

// A genuine EUI rollover: the link row and the installation still name the
// previous EUI. Bootstrap migrates, records the history and sends the
// bootstrap for the current EUI, as 0.9 does. The captured link context
// still names the previous EUI, so even the cloud's success is refused
// locally as stale: no cursor or token change, the migration stays pending
// and paused, and the next bootstrap retries without migrating again.
func TestTimerBootstrapRollover(t *testing.T) {
	var bodies []jsvalue.Value
	h := bootstrapRig(t, cfTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path != bootstrapPath {
			t.Errorf("unexpected request %s", r.URL.Path)
			return cycleReply(404, `{}`), nil
		}
		bodies = append(bodies, cycleBody(t, r))
		return cycleReply(200, `{"success":true,"token":"fixture-rotated","gatewayMigration":{"migrated":true}}`), nil
	}), rolloverFrom)
	historyRun(t, h.b,
		"UPDATE sync_link_state SET gateway_device_eui='"+rolloverFrom+"' WHERE peer_node='cloud'",
		"UPDATE installation_identity SET current_gateway_device_eui='"+rolloverFrom+"'")
	const untouched = "SELECT coalesce((SELECT last_full_backfill_at FROM sync_cursor WHERE peer_node='cloud'),'none')||' '||(SELECT group_concat(coalesce(server_sync_token,''),',') FROM users)"
	before := jwrDB(t, h.b, untouched)
	for run := 1; run <= 2; run++ {
		if err := h.tick("sync-bootstrap"); err != nil {
			t.Fatal(err)
		}
		h.check(bootstrapZoneGateway, jwrTestGateway)
		h.check("SELECT current_gateway_device_eui||' '||previous_gateway_device_euis_json FROM installation_identity", jwrTestGateway+` ["`+rolloverFrom+`"]`)
		h.check("SELECT gateway_device_eui FROM sync_link_state WHERE peer_node='cloud'", rolloverFrom)
		h.check(untouched, before)
		if len(bodies) != run || bodies[run-1].Get("gatewayDeviceEui").MustString() != jwrTestGateway || !strings.Contains(jwrJSON(t, bodies[run-1]), rolloverFrom) {
			t.Fatal("bootstrap body", run, len(bodies))
		}
		state := h.b.cloudJobs.prior()
		jwrWant(t, state, "true", "gatewayMigrationPendingBootstrap")
		jwrWant(t, state, "true", "gatewayMigrationPaused")
		jwrWant(t, state, `"migrated"`, "gatewayMigrationLastResult", "status")
		jwrWant(t, state, `["`+rolloverFrom+`"]`, "gatewayMigrationPreviousGatewayDeviceEuis")
		jwrWant(t, state, "409", "lastError", "statusCode")
		jwrWant(t, state, `"Bootstrap response context is stale"`, "lastError", "message")
		jwrWant(t, state, `"bootstrap"`, "lastError", "source")
		if state.Get("lastBootstrapSuccessAt").Kind != jsvalue.Undefined {
			t.Fatal("a refused bootstrap recorded success", jwrJSON(t, state))
		}
		h.now = h.now.Add(3 * time.Minute)
	}
	t.Log("rollover: bootstrap sent for the current EUI twice, both 2xx answers refused locally as stale 409; cursor, token and link unchanged; migration pending and paused")
}

// Controls for the rollover: a failed bootstrap is a failure, not a stale
// context; a peer that changes during the request is stale; a link to an
// EUI the installation never had sends nothing. None writes a cursor or
// token or clears the migration.
func TestTimerBootstrapRolloverControls(t *testing.T) {
	const untouched = "SELECT coalesce((SELECT last_full_backfill_at FROM sync_cursor WHERE peer_node='cloud'),'none')||' '||(SELECT group_concat(coalesce(server_sync_token,''),',') FROM users)"
	rollover := func(t *testing.T, tr http.RoundTripper) (*cycleRig, string) {
		h := bootstrapRig(t, tr, rolloverFrom)
		historyRun(t, h.b,
			"UPDATE sync_link_state SET gateway_device_eui='"+rolloverFrom+"' WHERE peer_node='cloud'",
			"UPDATE installation_identity SET current_gateway_device_eui='"+rolloverFrom+"'")
		return h, jwrDB(t, h.b, untouched)
	}
	pending := func(t *testing.T, h *cycleRig) {
		t.Helper()
		state := h.b.cloudJobs.prior()
		jwrWant(t, state, "true", "gatewayMigrationPendingBootstrap")
		jwrWant(t, state, "true", "gatewayMigrationPaused")
	}
	t.Run("failed", func(t *testing.T) {
		var sent int
		h, before := rollover(t, cfTransport(func(r *http.Request) (*http.Response, error) {
			sent++
			return cycleReply(503, `{"success":false}`), nil
		}))
		if err := h.tick("sync-bootstrap"); err != nil {
			t.Fatal(err)
		}
		pending(t, h)
		jwrWant(t, h.b.cloudJobs.prior(), "503", "lastError", "statusCode")
		jwrWant(t, h.b.cloudJobs.prior(), `"Bootstrap sync failed"`, "lastError", "message")
		h.check(untouched, before)
		if sent != 1 {
			t.Fatal("sent", sent)
		}
	})
	t.Run("stale peer", func(t *testing.T) {
		var h *cycleRig
		h, before := rollover(t, cfTransport(func(r *http.Request) (*http.Response, error) {
			h.b.historyExec(t, "UPDATE sync_link_state SET cloud_user_id='43' WHERE peer_node='cloud'")
			return cycleReply(200, `{"success":true,"token":"fixture-rotated"}`), nil
		}))
		if err := h.tick("sync-bootstrap"); err != nil {
			t.Fatal(err)
		}
		pending(t, h)
		jwrWant(t, h.b.cloudJobs.prior(), "409", "lastError", "statusCode")
		h.check(untouched, before)
	})
	t.Run("unknown previous EUI", func(t *testing.T) {
		h, before := rollover(t, cfTransport(cycleUnexpected))
		historyRun(t, h.b, "UPDATE sync_link_state SET gateway_device_eui='0016C001F1000003' WHERE peer_node='cloud'")
		if err := h.tick("sync-bootstrap"); err != nil {
			t.Fatal(err)
		}
		h.check(untouched, before)
		if h.b.cloudJobs.prior().Get("lastBootstrapSuccessAt").Kind != jsvalue.Undefined {
			t.Fatal("bootstrapped")
		}
	})
}

// A failed bootstrap leaves the migration pending and paused: the outbox
// and the poll wait, the next bootstrap retries without migrating again, and
// its success resumes delivery. A failed migration writes nothing and is
// retried by the next run.
func TestTimerBootstrapRetry(t *testing.T) {
	var paths []string
	answer := 503
	h := bootstrapRig(t, cfTransport(func(r *http.Request) (*http.Response, error) {
		paths = append(paths, r.URL.Path)
		switch r.URL.Path {
		case bootstrapPath:
			return cycleReply(answer, bootstrapOK), nil
		case cyclePath:
			return cycleReply(200, `{"results":[{"eventUuid":"after","status":"APPLIED"}]}`), nil
		}
		return cycleReply(200, `[]`), nil
	}), rolloverFrom)
	h.b.historyExec(t, "CREATE TEMP TRIGGER synthetic_migration_fault BEFORE UPDATE OF gateway_device_eui ON irrigation_zones BEGIN SELECT RAISE(ABORT,'synthetic'); END")
	if err := h.tick("sync-bootstrap"); err == nil {
		t.Fatal("the failed migration was not reported")
	}
	h.check(bootstrapZoneGateway, rolloverFrom)
	state := h.b.cloudJobs.prior()
	jwrWant(t, state, `"failed"`, "gatewayMigrationLastResult", "status")
	jwrWant(t, state, `"bootstrap"`, "gatewayMigrationLastResult", "trigger")
	jwrWant(t, state, `"Gateway migration failed"`, "lastError", "message")
	if len(paths) != 0 {
		t.Fatal("a failed migration sent", paths)
	}
	h.b.historyExec(t, "DROP TRIGGER temp.synthetic_migration_fault")

	if err := h.tick("sync-bootstrap"); err != nil {
		t.Fatal(err)
	}
	h.check(bootstrapZoneGateway, jwrTestGateway)
	state = h.b.cloudJobs.prior()
	jwrWant(t, state, "true", "gatewayMigrationPendingBootstrap")
	jwrWant(t, state, "true", "gatewayMigrationPaused")
	jwrWant(t, state, "503", "lastError", "statusCode")
	h.seed("after")
	for _, name := range []string{"sync-outbox-flush", "sync-pending-commands"} {
		if err := h.tick(name); err != nil {
			t.Fatal(err)
		}
	}
	if !slices.Equal(paths, []string{bootstrapPath}) {
		t.Fatal("a paused migration sent", paths)
	}

	answer = 200
	h.now = h.now.Add(3 * time.Minute)
	if err := h.tick("sync-bootstrap"); err != nil {
		t.Fatal(err)
	}
	state = h.b.cloudJobs.prior()
	jwrWant(t, state, "false", "gatewayMigrationPendingBootstrap")
	jwrWant(t, state, "false", "gatewayMigrationPaused")
	jwrWant(t, state, "null", "lastError")
	if err := h.tick("sync-outbox-flush"); err != nil {
		t.Fatal(err)
	}
	h.check("SELECT count(*) FROM sync_outbox WHERE event_uuid='after' AND delivered_at IS NOT NULL", "1")
	if !slices.Equal(paths, []string{bootstrapPath, bootstrapPath, cyclePath}) {
		t.Fatal("paths", paths)
	}
}

// An unlinked gateway runs no preflight: nothing migrates, nothing is
// sent and sync_state stays empty.
func TestTimerBootstrapUnlinkedNoWrite(t *testing.T) {
	h := bootstrapRig(t, cfTransport(cycleUnexpected), rolloverFrom)
	h.b.historyExec(t, "UPDATE sync_link_state SET linked=0 WHERE peer_node='cloud'")
	installation := jwrDB(t, h.b, "SELECT current_gateway_device_eui||previous_gateway_device_euis_json||updated_at FROM installation_identity")
	if err := h.tick("sync-bootstrap"); err != nil {
		t.Fatal(err)
	}
	h.check(bootstrapZoneGateway, rolloverFrom)
	h.check("SELECT current_gateway_device_eui||previous_gateway_device_euis_json||updated_at FROM installation_identity", installation)
	jwrWant(t, h.b.cloudJobs.prior(), "{}")
}

// A job's state patch merges only in the account epoch it began in. The
// check and the merge are one step under the state mutex, so a commit lands
// either before it (patch dropped) or after it (patch already merged).
func TestCloudStalePatchDropped(t *testing.T) {
	p := jsvalue.Property
	patch := jsvalue.Obj(p("lastError", jsvalue.Str("from the old peer")))

	j := &cloudJobs{}
	_, epoch := j.begin()
	j.accountCommitted()
	if j.mergeAt(epoch, patch) {
		t.Fatal("a patch from before the commit merged")
	}
	jwrWant(t, j.prior(), "{}")
	_, epoch = j.begin()
	if !j.mergeAt(epoch, patch) {
		t.Fatal("a current patch was dropped")
	}
	j.accountCommitted() // after the merge: the merged patch stays
	jwrWant(t, j.prior(), `{"lastError":"from the old peer"}`)

	// The commit lands while the worker runs: neither its patch nor its
	// follow-up survives.
	h := jobRig(t, cfTransport(cycleUnexpected))
	follow, _, err := h.b.syncJob(func(j *cloudJobs, prior jsvalue.Value) (outboxResult, error) {
		j.accountCommitted()
		return outboxResult{patch: patch, followUp: true}, nil
	})
	if err != nil || follow {
		t.Fatal("stale follow-up", follow, err)
	}
	jwrWant(t, h.b.cloudJobs.prior(), "{}")
	t.Log("stale patch: dropped when the account change commits before the merge, kept when after")
}

// A follow-up asked for before an account change commits never starts a
// flush: it is refused before its wait, and dropped when the commit lands
// during the wait.
func TestCloudFollowUpDroppedByAccountChange(t *testing.T) {
	var posts atomic.Int32
	h := jobRig(t, cfTransport(func(r *http.Request) (*http.Response, error) {
		posts.Add(1)
		return cycleReply(200, `{"results":[]}`), nil
	}))
	h.seed("held-row")
	j := h.b.cloudJobs

	_, epoch := j.begin()
	j.accountCommitted()
	if h.b.followUpWait(t.Context(), epoch) {
		t.Fatal("a stale follow-up waited")
	}
	j.mu.Lock()
	waiting := j.following
	j.mu.Unlock()
	if waiting {
		t.Fatal("a stale follow-up holds the coalescing slot")
	}

	done := make(chan error, 1)
	go func() {
		done <- h.b.syncTick(t.Context(), func(*cloudJobs, jsvalue.Value) (outboxResult, error) {
			return outboxResult{followUp: true}, nil
		})
	}()
	waitFor(t, "the follow-up wait", func() bool {
		j.mu.Lock()
		defer j.mu.Unlock()
		return j.following
	})
	j.accountCommitted()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if n := posts.Load(); n != 0 {
		t.Fatal("the dropped follow-up flushed", n)
	}
	h.check("SELECT count(*) FROM sync_outbox WHERE event_uuid='held-row' AND delivered_at IS NULL", "1")

	// The same follow-up without a commit flushes the row.
	if err := h.b.syncTick(t.Context(), func(*cloudJobs, jsvalue.Value) (outboxResult, error) {
		return outboxResult{followUp: true}, nil
	}); err != nil {
		t.Fatal(err)
	}
	if posts.Load() == 0 {
		t.Fatal("a current follow-up did not flush")
	}
	t.Log("follow-up: refused before its wait and dropped during it once an account change commits")
}

func TestCloudLegacyLink(t *testing.T) {
	for _, tc := range []struct{ name, change string }{
		{"null", "gateway_device_eui=NULL"}, {"empty", "gateway_device_eui=''"},
		{"whitespace", "gateway_device_eui=' '||char(9)"},
		{"missing UUID", "installation_uuid=NULL"}, {"empty UUID", "installation_uuid=''"},
		{"both missing", "installation_uuid=NULL,gateway_device_eui=NULL"},
		{"legacy user UUID", "installation_uuid=NULL,cloud_user_id='synthetic-user-uuid'"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var paths []string
			h := bootstrapRig(t, cfTransport(func(r *http.Request) (*http.Response, error) {
				paths = append(paths, r.URL.Path)
				switch r.URL.Path {
				case bootstrapPath:
					if cycleBody(t, r).Get("gatewayDeviceEui").MustString() != jwrTestGateway {
						t.Fatal("bootstrap did not use the installation gateway")
					}
					return cycleReply(200, `{"success":true,"supportedSyncCapabilities":["conditional_irrigation_v1"]}`), nil
				case cyclePath:
					return cycleReply(200, `{"results":[{"eventUuid":"legacy","status":"APPLIED"}],"supportedSyncCapabilities":["conditional_irrigation_v1"]}`), nil
				}
				t.Fatalf("unexpected path %s", r.URL.Path)
				return nil, nil
			}), jwrTestGateway)
			if tc.name == "legacy user UUID" {
				h.b.historyExec(t, "UPDATE users SET cloud_user_id=NULL")
			}
			historyRun(t, h.b, "UPDATE sync_link_state SET "+tc.change+" WHERE peer_node='cloud'",
				`UPDATE sync_link_state SET peer_capabilities_json='["conditional_irrigation_v1"]',peer_capabilities_context_json=json_object('server_url',server_url,'cloud_user_id',cloud_user_id,'gateway_device_eui','`+jwrTestGateway+`','installation_uuid',installation_uuid) WHERE peer_node='cloud'`,
				`CREATE TEMP TRIGGER forbid_link_repair BEFORE UPDATE ON sync_link_state BEGIN SELECT RAISE(ABORT,'link write'); END`)
			const stored = "SELECT quote(gateway_device_eui)||quote(installation_uuid) FROM sync_link_state WHERE peer_node='cloud'"
			before := jwrDB(t, h.b, stored)
			ctx := t.Context()
			p, err := readOutboxPeer(ctx, h.b.db)
			if err != nil || p.gateway != jwrTestGateway || p.installation != grantAdmin || !p.legacyLink || p.supportsConditional() || !h.b.cloudLinked() {
				t.Fatal("ordinary peer not available or conditional support inferred", err)
			}
			target, err := readBootstrapTarget(ctx, h.b.db)
			if err != nil || target.peer != p || target.rollover {
				t.Fatal("bootstrap did not use the same ordinary peer", err)
			}
			h.seed("legacy")
			for _, job := range []string{"sync-bootstrap", "sync-outbox-flush"} {
				if err := h.tick(job); err != nil {
					t.Fatal(err)
				}
				if h.b.outboxDelivery.observed != (outboxPeer{}) || h.b.outboxDelivery.conditional(p) {
					t.Fatal("capabilities captured on legacy link", job)
				}
			}
			if !slices.Equal(paths, []string{bootstrapPath, cyclePath}) {
				t.Fatal(paths)
			}
			h.check("SELECT count(*) FROM sync_cursor WHERE peer_node='cloud' AND last_full_backfill_at IS NOT NULL", "1")
			h.check("SELECT count(*) FROM sync_outbox WHERE event_uuid='legacy' AND delivered_at IS NOT NULL", "1")
			h.check(stored, before)
		})
	}
}

func TestCloudLegacyLinkRefusals(t *testing.T) {
	for _, tc := range []struct{ name, change string }{
		{"nonempty mismatch", "UPDATE sync_link_state SET gateway_device_eui='" + rolloverFrom + "'"},
		{"missing UUID with wrong EUI", "UPDATE sync_link_state SET installation_uuid=NULL,gateway_device_eui='" + rolloverFrom + "'"},
		{"missing UUID with other cloud user", "UPDATE sync_link_state SET installation_uuid=NULL,cloud_user_id='43'"},
		{"other UUID", "UPDATE sync_link_state SET installation_uuid='other'"},
		{"inactive", "UPDATE installation_identity SET recovery_state='BLOCKED', recovery_operation_uuid='synthetic'"},
		{"different installation gateway", "UPDATE installation_identity SET current_gateway_device_eui='" + rolloverFrom + "'"},
		{"unlinked", "UPDATE sync_link_state SET linked=0"},
		{"other server", "UPDATE sync_link_state SET server_url='https://other.invalid'"},
		{"missing cloud user", "UPDATE sync_link_state SET cloud_user_id=NULL"},
		{"other cloud user", "UPDATE sync_link_state SET cloud_user_id='43'"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := bootstrapRig(t, cfTransport(cycleUnexpected), jwrTestGateway)
			historyRun(t, h.b, "UPDATE sync_link_state SET gateway_device_eui=NULL", tc.change)
			ctx := t.Context()
			p, err := readOutboxPeer(ctx, h.b.db)
			if err != nil || p != (outboxPeer{}) || !h.b.cloudLinked() {
				t.Fatal("expected HTTP refusal and independent MQTT permission", err)
			}
			target, err := readBootstrapTarget(ctx, h.b.db)
			if err != nil || target.peer != (outboxPeer{}) {
				t.Fatal("bootstrap accepted invalid peer", err)
			}
		})
	}
}

func TestTimerBootstrapLinkedLocalAccount(t *testing.T) {
	sent := 0
	h := bootstrapRig(t, cfTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path != bootstrapPath {
			t.Fatalf("unexpected path %s", r.URL.Path)
		}
		sent++
		return cycleReply(200, `{"success":true,"token":"fixture-rotated"}`), nil
	}), jwrTestGateway)
	h.b.historyExec(t, "UPDATE users SET auth_mode='local'")
	if err := h.tick("sync-bootstrap"); err != nil {
		t.Fatal(err)
	}
	if sent != 1 {
		t.Fatal("bootstrap requests", sent)
	}
	h.check("SELECT count(*) FROM users WHERE auth_mode='local' AND server_sync_token='fixture-rotated'", "1")
	if target, err := readRefreshTarget(t.Context(), h.b.db); err != nil || target.peer.server != "" {
		t.Fatal("non-bootstrap reader accepted a local account", err)
	}
}
