package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"log"
	"net"
	"os"
	"reflect"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf16"

	"osi-edge/internal/jsdate"
	"osi-edge/internal/jsvalue"

	"github.com/chirpstack/chirpstack/api/go/v4/api"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// actorInput carries the acting user in the command payload, where 0.9's
// Route Command reads it (sync-pending-split keeps the outer actorUserUuid
// only in the protected envelope).
var actorInput = strings.Replace(boundInput, `"payload":{`, `"payload":{"actor_user_uuid":"`+grantAdmin+`",`, 1)

// loopbackRadio is a ChirpStack device service on 127.0.0.1 for one test.
type loopbackRadio struct {
	mu     sync.Mutex
	frames [][]byte
	// expires is each frame's queue expiry, "" for a frame without one.
	expires []string
	lost    bool
	// reject is the gRPC description of an InvalidArgument refusal.
	reject string
	// during runs inside the enqueue call, before the reply.
	during func()
}

func (l *loopbackRadio) sent() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.frames)
}

func startLoopbackRadio(t *testing.T) *loopbackRadio {
	t.Helper()
	l := &loopbackRadio{}
	radio := &testValveRadio{enqueue: func(_ context.Context, request *api.EnqueueDeviceQueueItemRequest) (*api.EnqueueDeviceQueueItemResponse, error) {
		l.mu.Lock()
		defer l.mu.Unlock()
		item := request.GetQueueItem()
		if item.GetDevEui() != dispatchDevice {
			t.Errorf("frame for %s", item.GetDevEui())
		}
		l.frames = append(l.frames, append([]byte{byte(item.GetFPort())}, item.GetData()...))
		expires := ""
		if at := item.GetExpiresAt(); at != nil {
			expires = valveISO(at.AsTime())
		}
		l.expires = append(l.expires, expires)
		if l.during != nil {
			l.during()
		}
		if l.lost {
			return nil, status.Error(codes.DeadlineExceeded, "test response lost")
		}
		if l.reject != "" {
			return nil, status.Error(codes.InvalidArgument, l.reject)
		}
		return &api.EnqueueDeviceQueueItemResponse{Id: "6f1d1c2e-4b6a-4f7e-9c3a-2b1d0e9f8a7c"}, nil
	}}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := grpc.NewServer()
	api.RegisterDeviceServiceServer(server, radio)
	go server.Serve(listener)
	t.Cleanup(server.Stop)
	t.Setenv("CHIRPSTACK_API_URL", "http://"+listener.Addr().String())
	t.Setenv("CHIRPSTACK_API_KEY", "fixture-radio")
	t.Setenv("CHIRPSTACK_APP_ACTUATORS", "fixture-actuators")
	t.Setenv("OSI_CHIRPSTACK_GRPC_DEADLINE_MS", "")
	t.Setenv("DEVICE_EUI", jwrTestGateway)
	return l
}

// A fresh cloud VALVE_COMMAND from a stock poll, with no recorders: the
// stock writer claims, reserves, sends one frame, audits and answers. A
// repeat is answered from the ledger and sends nothing.
func TestSyncPendingDispatchFreshValve(t *testing.T) {
	h := newBoundRig(t)
	t.Setenv("DEVICE_MQTT_PASSWORD", "fixture-broker")
	var published []string
	h.b.cloudJobs = &cloudJobs{clock: h.commandClock, publish: func(topic string, payload []byte) error {
		published = append(published, topic+" "+string(payload))
		return nil
	}}
	if h.b.recordValve != nil || h.b.recordPolicy != nil {
		t.Fatal("recorders set")
	}
	historyRun(t, h.b, "DELETE FROM applied_commands WHERE command_id='9'", "DELETE FROM valve_actuation_expectations WHERE command_id='9'",
		"DELETE FROM command_ack_outbox WHERE command_id='9'")
	radio := startLoopbackRadio(t)
	poll := h.poll(cycleAnswer(200, "["+actorInput+"]"))
	if err := h.b.dispatchPolled(t.Context(), poll, h.commandClock); err != nil {
		t.Fatal(err)
	}
	if radio.sent() != 1 || !bytes.Equal(radio.frames[0], []byte{2, 0x41, 5}) {
		t.Fatalf("frames %x, ledger %s, answer %s", radio.frames, jwrDB(t, h.b, "SELECT result_detail FROM applied_commands WHERE command_id='9'"),
			jwrDB(t, h.b, "SELECT payload_json FROM command_ack_outbox WHERE command_id='9'"))
	}
	h.check("SELECT expectation_id||' '||commanded_duration_seconds||' '||json_extract(transport_json,'$.phase') FROM valve_actuation_expectations WHERE command_id='9'", "9 300 ACCEPTED")
	h.check("SELECT result||' '||command_type||' '||effect_key||' '||originator FROM applied_commands WHERE command_id='9'",
		"APPLIED VALVE_COMMAND "+manualCloudKey+" "+grantAdmin)
	h.check("SELECT reason||' '||action||' '||duration_minutes FROM actuator_log WHERE deveui='"+dispatchDevice+"'", "osi_server_command OPEN_FOR_DURATION 5")
	h.check("SELECT json_extract(payload_json,'$.result')||' '||json_extract(payload_json,'$.commandType') FROM command_ack_outbox WHERE command_id='9' AND delivered_at IS NULL", "APPLIED VALVE_COMMAND")
	if len(published) != 3 || !strings.Contains(published[0], "/command_ack ") || !strings.Contains(published[1], "/status ") ||
		!strings.Contains(published[1], `"state":"OPEN"`) || !strings.Contains(published[2], "/command_ack ") {
		t.Fatal(published)
	}
	if err := h.b.dispatchPolled(t.Context(), poll, h.commandClock); err != nil {
		t.Fatal(err)
	}
	if radio.sent() != 1 || len(published) != 4 || !strings.Contains(published[3], `"result":"APPLIED"`) {
		t.Fatal("repeat delivery", radio.sent(), published)
	}
	h.check("SELECT count(*) FROM command_ack_outbox WHERE command_id='9' AND delivered_at IS NULL", "1")
}

// R1 at the cloud call site: a SET_STREGA_TIMED_ACTION open of 90 s from a
// stock poll is authorized as ceil(90/60)×60 = 120 s, so the encoded two
// minutes match and it is sent, as 0.9 sends it (a1 r1-cloud:80125, b1
// r1-cloud-actor:70052): one frame on port 2, bytes 41 02, an expectation
// of 120 s that carries the delivery's effect key, and an APPLIED answer.
func TestSyncPendingDispatchCloudTimedRounded(t *testing.T) {
	r := newSettingsRig(t)
	const id = 580
	got := r.deliver(settingsItem(id, "SET_STREGA_TIMED_ACTION", `"action":"OPEN","duration_seconds":90,"actor_user_uuid":"`+grantAdmin+`"`))
	if r.radio.sent() != 1 || !bytes.Equal(r.radio.frames[0], []byte{2, 0x41, 2}) {
		t.Fatalf("frames %x, published %v", r.radio.frames, got)
	}
	r.check("SELECT commanded_duration_seconds||' '||json_extract(transport_json,'$.phase') FROM valve_actuation_expectations WHERE command_id='580'", "120 ACCEPTED")
	// reserveValveCommandTx stores the delivery's effect key on the reservation.
	r.check("SELECT effect_key FROM valve_actuation_expectations WHERE command_id='580'", settingsKey("SET_STREGA_TIMED_ACTION", id))
	r.check("SELECT result||' '||effect_key FROM applied_commands WHERE command_id='580'", "APPLIED "+settingsKey("SET_STREGA_TIMED_ACTION", id))
	r.check("SELECT json_extract(payload_json,'$.result') FROM command_ack_outbox WHERE command_id='580' AND delivered_at IS NULL", "APPLIED")
	if len(got) != 3 || !strings.Contains(got[0], `"result":"APPLIED"`) || !strings.Contains(got[1], `"state":"OPEN"`) || got[2] != got[0] {
		t.Fatal(got)
	}
}

// A lost enqueue reply leaves the owner unresolved. The delivery is answered
// FAILED_RETRYABLE. A repeat while that answer waits for the ACK flush stops
// with no new answer; once it is delivered, a repeat is answered
// transport_pending. The frame is never sent again.
func TestSyncPendingDispatchUncertainValve(t *testing.T) {
	h := newBoundRig(t)
	t.Setenv("DEVICE_MQTT_PASSWORD", "fixture-broker")
	h.b.cloudJobs = &cloudJobs{clock: h.commandClock, publish: func(string, []byte) error { return nil }}
	historyRun(t, h.b, "DELETE FROM applied_commands WHERE command_id='9'", "DELETE FROM valve_actuation_expectations WHERE command_id='9'",
		"DELETE FROM command_ack_outbox WHERE command_id='9'")
	radio := startLoopbackRadio(t)
	radio.lost = true
	poll := h.poll(cycleAnswer(200, "["+actorInput+"]"))
	if err := h.b.dispatchPolled(t.Context(), poll, h.commandClock); err != nil {
		t.Fatal(err)
	}
	h.check("SELECT result FROM applied_commands WHERE command_id='9'", "UNKNOWN")
	h.check("SELECT json_extract(payload_json,'$.result')||' '||json_extract(payload_json,'$.reason') FROM command_ack_outbox WHERE command_id='9' AND delivered_at IS NULL",
		"FAILED_RETRYABLE test response lost")
	waiting := transportSnapshot(t, h.b, true)
	if err := h.b.dispatchPolled(t.Context(), poll, h.commandClock); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(waiting, transportSnapshot(t, h.b, true)) {
		t.Fatal("repeat changed state while the answer waits")
	}
	historyRun(t, h.b, "UPDATE command_ack_outbox SET delivered_at='2026-01-01T12:02:30.000Z' WHERE command_id='9'")
	for i := 0; i < 2; i++ {
		if err := h.b.dispatchPolled(t.Context(), poll, h.commandClock); err != nil {
			t.Fatal(err)
		}
	}
	if radio.sent() != 1 {
		t.Fatal("uncertain frame sent again", radio.sent())
	}
	h.check("SELECT json_extract(payload_json,'$.result')||' '||json_extract(payload_json,'$.reason') FROM command_ack_outbox WHERE command_id='9' AND delivered_at IS NULL",
		"FAILED_RETRYABLE transport_pending")
}

// Refusals. UC512 has no dispatcher on a gateway: Route Command output 3
// (command-ingress.js:264) feeds the cloud guard and Queue REST Command ACK,
// so the raw refusal is published before the durable answer. A VALVE_COMMAND
// that is not a timed open is refused earlier by Reject Indefinite Open,
// which feeds Queue REST Command ACK only (its route twin at
// command-ingress.js:75 is unreachable behind it). On this scoped gateway a
// timed open without an actor in its payload is refused scope_actor_required
// by write-strega-expectation, durable answer only. None sends a frame. A
// UC512 redelivery replays the durable answer alone.
func TestSyncPendingDispatchValveRefusals(t *testing.T) {
	uc512 := strings.Replace(boundInput, `"commandType":"VALVE_COMMAND"`, `"commandType":"UC512_OPEN_FOR_DURATION"`, 1)
	const correlation = `{"commandId":9,"eventUuid":"abcdef01-2345-6789-abcd-0123456789ab","aggregateType":"DEVICE","aggregateKey":"new","commandType":`
	for _, c := range []struct{ input, want, raw string }{
		{strings.Replace(actorInput, `"action":"OPEN_FOR_DURATION"`, `"action":"CLOSE"`, 1), "REJECTED_PERMANENT valve_action_not_allowed", ""},
		{uc512, "REJECTED_PERMANENT no_dispatcher_on_gateway",
			correlation + `"UC512_OPEN_FOR_DURATION","result":"REJECTED_PERMANENT","reason":"no_dispatcher_on_gateway","appliedSyncVersion":null}`},
		{boundInput, "REJECTED_PERMANENT scope_actor_required", ""},
	} {
		h := newBoundRig(t)
		t.Setenv("DEVICE_MQTT_PASSWORD", "fixture-broker")
		var published []string
		h.b.cloudJobs = &cloudJobs{clock: h.commandClock, publish: func(topic string, payload []byte) error {
			published = append(published, topic+" "+string(payload))
			return nil
		}}
		historyRun(t, h.b, "DELETE FROM applied_commands WHERE command_id='9'", "DELETE FROM valve_actuation_expectations WHERE command_id='9'",
			"DELETE FROM command_ack_outbox WHERE command_id='9'")
		radio := startLoopbackRadio(t)
		poll := h.poll(cycleAnswer(200, "["+c.input+"]"))
		if err := h.b.dispatchPolled(t.Context(), poll, h.commandClock); err != nil {
			t.Fatal(err)
		}
		durable := jwrDB(t, h.b, "SELECT payload_json FROM command_ack_outbox WHERE command_id='9' AND delivered_at IS NULL")
		topic := "devices/" + jwrTestGateway + "/command_ack "
		want := []string{topic + durable}
		if c.raw != "" {
			want = []string{topic + c.raw, topic + durable}
		}
		if radio.sent() != 0 || !reflect.DeepEqual(published, want) {
			t.Fatal("refusal sent a frame or wrong notices", published)
		}
		h.check("SELECT result||' '||json_extract(result_detail,'$.reason') FROM applied_commands WHERE command_id='9'", c.want)
		h.check("SELECT json_extract(payload_json,'$.result')||' '||json_extract(payload_json,'$.reason') FROM command_ack_outbox WHERE command_id='9' AND delivered_at IS NULL", c.want)
		h.check("SELECT count(*) FROM valve_actuation_expectations WHERE command_id='9'", "0")
		if c.input == uc512 {
			published = nil
			if err := h.b.dispatchPolled(t.Context(), poll, h.commandClock); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(published, []string{topic + durable}) {
				t.Fatal("UC512 redelivery", published)
			}
		}
	}
}

// restartBackend closes the database file and reopens it under a new
// backend, as a process restart does. Only durable state survives.
func restartBackend(h *cycleRig) *[]string {
	h.t.Helper()
	path := h.b.db.path
	if err := h.b.db.Close(); err != nil {
		h.t.Fatal(err)
	}
	db, err := openDB(path)
	if err != nil {
		h.t.Fatal(err)
	}
	h.t.Cleanup(func() { db.Close() })
	h.grantFixture.b = &backend{db: db}
	return capture(h)
}

func capture(h *cycleRig) *[]string {
	published := &[]string{}
	h.b.cloudJobs = &cloudJobs{clock: h.commandClock, publish: func(topic string, payload []byte) error {
		*published = append(*published, topic+" "+string(payload))
		return nil
	}}
	return published
}

func freshValveRig(t *testing.T) (*boundRig, *loopbackRadio, *[]string) {
	h := newBoundRig(t)
	t.Setenv("DEVICE_MQTT_PASSWORD", "fixture-broker")
	published := capture(h.cycleRig)
	historyRun(t, h.b, "DELETE FROM applied_commands WHERE command_id='9'", "DELETE FROM valve_actuation_expectations WHERE command_id='9'",
		"DELETE FROM command_ack_outbox WHERE command_id='9'")
	return h, startLoopbackRadio(t), published
}

func (h *boundRig) dispatchFresh(input string) {
	h.t.Helper()
	if err := h.b.dispatchPolled(h.t.Context(), h.poll(cycleAnswer(200, "["+input+"]")), h.commandClock); err != nil {
		h.t.Fatal(err)
	}
}

// acceptedNine is 0.9's durable answer for an accepted cloud open: the
// IN_PROGRESS owner detail (dispatch.js:1308-1313) with result, status,
// transportPhase and error set after the send (live-transport.js:331-341),
// replayed as stored (ledger replayAck, a complete terminal ACK).
const acceptedNine = `{"commandId":"9","commandType":"VALVE_COMMAND","status":"ACKED","result":"APPLIED","duplicate":false,"reason":"transport_pending","transportPhase":"ACCEPTED","error":null}`

const ackNine = "SELECT json_extract(payload_json,'$.result')||' '||coalesce(json_extract(payload_json,'$.reason'),'') FROM command_ack_outbox WHERE command_id='9' AND delivered_at IS NULL"

// An accepted open survives a restart: the redelivery after the database is
// reopened under a new backend replays the durable answer and sends nothing.
func TestSyncPendingDispatchValveRestartAccepted(t *testing.T) {
	h, radio, _ := freshValveRig(t)
	h.dispatchFresh(actorInput)
	if radio.sent() != 1 {
		t.Fatal("first send", radio.sent())
	}
	ledger := jwrDB(t, h.b, "SELECT result_detail FROM applied_commands WHERE command_id='9'")
	if ledger != acceptedNine {
		t.Fatal("stored answer", ledger)
	}
	h.check("SELECT payload_json FROM command_ack_outbox WHERE command_id='9' AND delivered_at IS NULL", acceptedNine)
	published := restartBackend(h.cycleRig)
	h.dispatchFresh(actorInput)
	if radio.sent() != 1 || len(*published) != 1 || !strings.Contains((*published)[0], `"result":"APPLIED"`) {
		t.Fatal("replay after restart", radio.sent(), *published)
	}
	h.check("SELECT result_detail FROM applied_commands WHERE command_id='9'", ledger)
	// The exact redelivery replays the stored answer byte for byte, durable
	// and on the wire (osi-command-ledger/index.js:186-190).
	h.check("SELECT payload_json FROM command_ack_outbox WHERE command_id='9' AND delivered_at IS NULL", acceptedNine)
	if (*published)[0] != "devices/"+jwrTestGateway+"/command_ack "+acceptedNine {
		t.Fatal(*published)
	}
	h.check("SELECT count(*) FROM actuator_log WHERE deveui='"+dispatchDevice+"'", "1")
	h.check("SELECT count(*) FROM valve_actuation_expectations WHERE command_id='9'", "1")
}

// An uncertain send survives a restart unresolved: the redelivery is
// answered FAILED_RETRYABLE transport_pending and the frame is not resent.
func TestSyncPendingDispatchValveRestartUncertain(t *testing.T) {
	h, radio, _ := freshValveRig(t)
	radio.lost = true
	h.dispatchFresh(actorInput)
	h.check("SELECT result FROM applied_commands WHERE command_id='9'", "UNKNOWN")
	historyRun(t, h.b, "UPDATE command_ack_outbox SET delivered_at='2026-01-01T12:02:30.000Z' WHERE command_id='9'")
	published := restartBackend(h.cycleRig)
	radio.lost = false
	for i := 0; i < 2; i++ {
		h.dispatchFresh(actorInput)
	}
	if radio.sent() != 1 {
		t.Fatal("uncertain frame resent after restart", radio.sent())
	}
	h.check("SELECT result IN ('UNKNOWN','FAILED_RETRYABLE') FROM applied_commands WHERE command_id='9'", "1")
	h.check(ackNine, "FAILED_RETRYABLE transport_pending")
	if len(*published) != 2 || !strings.Contains((*published)[1], "transport_pending") {
		t.Fatal(*published)
	}
}

// crashRejectedGoSHA256 pins testdata/crash-rejected-go.json: one capture
// of the Go writer's record in the crash state below, which
// bound-parity.cjs feeds unchanged to the 0.9 ledger.
const crashRejectedGoSHA256 = "a755fb4874324214b818eff2f05821698125b931905f694ab7ef2a5bb9267671"

var crashISO = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}\.\d{3}Z$`)

// crashNormalize masks the writer's wall-clock stamps and the attempt
// receipt's boot_id and uptime_ms. Stored JSON text is compared parsed,
// with its key order.
func crashNormalize(v jsvalue.Value, receipt bool) jsvalue.Value {
	switch v.Kind {
	case jsvalue.String:
		s := v.MustString()
		if crashISO.MatchString(s) {
			return jsvalue.Str("<iso-ms>")
		}
		if p, err := jsvalue.Parse([]byte(s)); err == nil && (p.Kind == jsvalue.Object || p.Kind == jsvalue.Array) {
			return jsvalue.Obj(jsvalue.Property("<json>", crashNormalize(p, false)))
		}
	case jsvalue.Array:
		out := jsvalue.Arr()
		for _, item := range v.List {
			out.List = append(out.List, crashNormalize(item, false))
		}
		return out
	case jsvalue.Object:
		out := jsvalue.Obj()
		for _, f := range v.Fields {
			name := string(utf16.Decode(f.Key))
			value := crashNormalize(f.Value, name == "attempt_receipt")
			switch {
			case receipt && name == "boot_id" && f.Value.Kind == jsvalue.String:
				value = jsvalue.Str("<boot-id>")
			case receipt && name == "uptime_ms" && f.Value.Kind == jsvalue.Number:
				value = jsvalue.Str("<uint>")
			}
			out.Fields = append(out.Fields, jsvalue.Field{Key: f.Key, Value: value})
		}
		return out
	}
	return v
}

// crashRows reads every column of the rows for command 9 as stored.
func crashRows(t *testing.T, b *backend, table string) jsvalue.Value {
	t.Helper()
	rows, err := b.db.QueryContext(t.Context(), "SELECT * FROM "+table+" WHERE command_id='9' ORDER BY rowid")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		t.Fatal(err)
	}
	out := jsvalue.Arr()
	for rows.Next() {
		values := make([]any, len(cols))
		args := make([]any, len(cols))
		for i := range values {
			args[i] = &values[i]
		}
		if err := rows.Scan(args...); err != nil {
			t.Fatal(err)
		}
		row := jsvalue.Obj()
		for i, col := range cols {
			var v jsvalue.Value
			switch x := values[i].(type) {
			case nil:
				v = jsvalue.Nil()
			case int64:
				v = jsvalue.Num(float64(x))
			case float64:
				v = jsvalue.Num(x)
			case string:
				v = jsvalue.Str(x)
			default:
				t.Fatalf("%s.%s stored as %T", table, col, x)
			}
			row.Fields = append(row.Fields, jsvalue.Property(col, v))
		}
		out.List = append(out.List, row)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// payloads returns the published bodies without their topics.
func payloads(t *testing.T, published []string) []string {
	t.Helper()
	var out []string
	for _, p := range published {
		topic, body, ok := strings.Cut(p, " ")
		if !ok || topic != "devices/"+jwrTestGateway+"/command_ack" {
			t.Fatal("published", p)
		}
		out = append(out, body)
	}
	return out
}

// A STREGA enqueue refused before acceptance, with the ledger settle lost
// (S5.4). The temp trigger fails the REJECTED_PERMANENT settle after the
// expectation records the refusal, leaving the owner IN_PROGRESS. After a
// restart, two redeliveries recover the rejection from that evidence, as
// 0.9's provenRejection does, and nothing is resent. V1 and V3 are the
// handled failure: the landed first answer (a keyless FAILED_RETRYABLE, or
// the stored IN_PROGRESS detail when the gRPC text says "invalid") differs
// from 0.9's FAILED error ACK (live-transport.js:433-459), a named
// difference on the C3 list (R4). V2 is the crash state: no answer at all.
func TestSyncPendingDispatchRejectedCrashWindow(t *testing.T) {
	for _, variant := range []string{"V1 delivered", "V2 crash", "V3 invalid"} {
		t.Run(variant, func(t *testing.T) {
			h, radio, published := freshValveRig(t)
			// The pinned capture carries attempt_trusted_at: it was taken
			// with a trusted runtime clock at the claim.
			newClockRig(t).trusted()
			var logs bytes.Buffer
			saved := log.Writer()
			log.SetOutput(&logs)
			defer log.SetOutput(saved)
			radio.reject = "test rejected"
			if variant == "V3 invalid" {
				radio.reject = "invalid fPort"
			}
			historyRun(t, h.b, "CREATE TEMP TRIGGER crash_window BEFORE UPDATE OF result ON applied_commands WHEN NEW.result='REJECTED_PERMANENT' BEGIN SELECT RAISE(ABORT,'crash window'); END")
			h.dispatchFresh(actorInput)

			// First answer. "test rejected" holds none of the words
			// classifyQueueResult reads (sync_ack_queue.go:51-55), so the
			// landed answer is the keyless FAILED_RETRYABLE with the gRPC
			// text and no transportPhase. V3's "invalid" makes it the stored
			// IN_PROGRESS detail.
			h.check("SELECT count(*) FROM command_ack_outbox WHERE command_id='9' AND delivered_at IS NULL", "1")
			first := jwoTestParse(t, jwrDB(t, h.b, "SELECT payload_json FROM command_ack_outbox WHERE command_id='9' AND delivered_at IS NULL"))
			if variant == "V3 invalid" {
				if rainJSON(first) != jwrDB(t, h.b, "SELECT result_detail FROM applied_commands WHERE command_id='9'") ||
					!stationString(first.Get("status"), "PENDING") || !stationString(first.Get("result"), "IN_PROGRESS") ||
					first.Get("commandId").Kind != jsvalue.String || first.Get("eventUuid").Kind != jsvalue.Undefined {
					t.Fatal("first answer", rainJSON(first))
				}
			} else if !stationString(first.Get("result"), "FAILED_RETRYABLE") || !stationString(first.Get("reason"), "test rejected") ||
				!stationString(first.Get("detail"), "test rejected") || first.Get("transportPhase").Kind != jsvalue.Undefined ||
				first.Get("effectKey").Kind != jsvalue.Undefined {
				t.Fatal("first answer", rainJSON(first))
			}
			if got := payloads(t, *published); len(got) != 1 || got[0] != rainJSON(first) || radio.sent() != 1 {
				t.Fatal("first publish", got, radio.sent())
			}

			// Durable evidence. IN_PROGRESS proves the trigger fired.
			h.check("SELECT count(*) FROM applied_commands", "1")
			h.check("SELECT result||' '||command_type||' '||device_eui||' '||effect_key||' '||originator FROM applied_commands WHERE command_id='9'",
				"IN_PROGRESS VALVE_COMMAND "+dispatchDevice+" "+manualCloudKey+" "+grantAdmin)
			h.check("SELECT count(*) FROM valve_actuation_expectations WHERE command_id='9'", "1")
			h.check("SELECT effect_key||' '||reconciliation_state||' '||(observed_open_at IS NULL AND observed_close_at IS NULL) FROM valve_actuation_expectations WHERE command_id='9'",
				manualCloudKey+" PENDING_OBSERVATION 1")
			h.check(`SELECT typeof(device_eui) IN ('text','null') AND typeof(effect_key) IN ('text','null') AND typeof(reconciliation_state) IN ('text','null')
 AND typeof(observed_open_at) IN ('text','null') AND typeof(observed_close_at) IN ('text','null') AND typeof(transport_json) IN ('text','null') FROM valve_actuation_expectations WHERE command_id='9'`, "1")
			transport := jwoTestParse(t, jwrDB(t, h.b, "SELECT transport_json FROM valve_actuation_expectations WHERE command_id='9'"))
			failedAt := transport.Get("failed_at")
			if !stationString(transport.Get("phase"), "enqueue_rejected") || !stationString(transport.Get("failure_code"), "enqueue_rejected") || failedAt.Kind != jsvalue.String {
				t.Fatal("evidence", rainJSON(transport))
			}
			if at, ok := jsdate.Parse(failedAt.MustString(), time.UTC); !ok || jsdate.ISOString(at) != failedAt.MustString() {
				t.Fatal("failed_at", failedAt.MustString())
			}
			for _, name := range []string{"queue_id", "accepted_at", "unknown_at", "accepted"} {
				if transport.Get(name).Kind != jsvalue.Undefined {
					t.Fatal("acceptance marker", name, rainJSON(transport))
				}
			}
			evidence := transportTables(t, h.b, true, "valve_actuation_expectations")

			// Shape check against the pinned capture (S5.5).
			live := jsvalue.Obj(jsvalue.Property("command", jwoTestParse(t, actorInput)), jsvalue.Property("before", jsvalue.Obj(
				jsvalue.Property("applied_commands", crashRows(t, h.b, "applied_commands")),
				jsvalue.Property("valve_actuation_expectations", crashRows(t, h.b, "valve_actuation_expectations")),
				jsvalue.Property("command_ack_outbox", jsvalue.Arr()))))
			fixture, err := os.ReadFile("testdata/crash-rejected-go.json")
			if err != nil {
				t.Fatalf("%v; capture:\n%s", err, rainJSON(live))
			}
			if sum := sha256.Sum256(fixture); hex.EncodeToString(sum[:]) != crashRejectedGoSHA256 {
				t.Fatalf("fixture hash %x; capture:\n%s", sum, rainJSON(live))
			}
			if got, want := rainJSON(crashNormalize(live, false)), rainJSON(crashNormalize(jwoTestParse(t, strings.TrimSuffix(string(fixture), "\n")), false)); got != want {
				t.Fatalf("writer shape changed\nlive    %s\nfixture %s", got, want)
			}

			// Interim redelivery: the first answer is still undelivered.
			tables := transportSnapshot(t, h.b, true)
			logs.Reset()
			h.dispatchFresh(actorInput)
			if !reflect.DeepEqual(tables, transportSnapshot(t, h.b, true)) || len(*published) != 1 || radio.sent() != 1 {
				t.Fatal("interim redelivery changed state", *published, radio.sent())
			}
			if !strings.Contains(logs.String(), "foreign pending answer") {
				t.Fatal("interim stop", logs.String())
			}

			switch variant {
			case "V2 crash":
				historyRun(t, h.b, "DELETE FROM command_ack_outbox WHERE command_id='9'")
			default:
				historyRun(t, h.b, "UPDATE command_ack_outbox SET delivered_at='2026-01-01T12:02:30.000Z' WHERE command_id='9'")
			}
			published = restartBackend(h.cycleRig)
			radio.reject = ""
			for range 2 {
				h.dispatchFresh(actorInput)
			}
			got := payloads(t, *published)
			if len(got) != 2 || got[0] != got[1] || radio.sent() != 1 {
				t.Fatal("redeliveries", got, radio.sent())
			}
			ack := jwoTestParse(t, got[0])
			if !stationString(ack.Get("result"), "REJECTED_PERMANENT") || !stationString(ack.Get("status"), "NACKED") ||
				!stationString(ack.Get("transportPhase"), "enqueue_rejected") || !stationString(ack.Get("detail"), "STREGA enqueue failed before acceptance") ||
				!stationString(ack.Get("reason"), "transport_pending") {
				t.Fatal("recovered answer", got[0])
			}
			h.check("SELECT count(*) FROM command_ack_outbox WHERE command_id='9' AND delivered_at IS NULL", "1")
			h.check("SELECT payload_json FROM command_ack_outbox WHERE command_id='9' AND delivered_at IS NULL", got[0])
			h.check("SELECT result||' '||last_error FROM applied_commands WHERE command_id='9'", "REJECTED_PERMANENT transport_pending")
			h.check("SELECT result_detail FROM applied_commands WHERE command_id='9'", got[0])
			if !reflect.DeepEqual(evidence, transportTables(t, h.b, true, "valve_actuation_expectations")) {
				t.Fatal("evidence changed")
			}
			// recordValveAcceptance runs only on ACCEPTED (valve_transport.go:511-517).
			h.check("SELECT count(*) FROM actuator_log WHERE deveui='"+dispatchDevice+"'", "0")
		})
	}
}

// The actor's access is read at admission, after the poll: an actor
// demoted between the poll and the dispatch is refused and nothing is sent.
func TestSyncPendingDispatchValveActorChanged(t *testing.T) {
	h, radio, published := freshValveRig(t)
	poll := h.poll(cycleAnswer(200, "["+actorInput+"]"))
	historyRun(t, h.b, "UPDATE users SET role='viewer' WHERE user_uuid='"+grantAdmin+"'")
	if err := h.b.dispatchPolled(t.Context(), poll, h.commandClock); err != nil {
		t.Fatal(err)
	}
	if radio.sent() != 0 || len(*published) != 1 {
		t.Fatal("demoted actor sent", radio.sent(), *published)
	}
	h.check(ackNine, "REJECTED_PERMANENT scope_denied")
	h.check("SELECT count(*) FROM valve_actuation_expectations WHERE command_id='9'", "0")
}

// A relink while the frame is on the radio: the claim and the radio
// outcome stay local, but no answer is queued or published for the old
// account, and a redelivery to the new account sends nothing.
func TestSyncPendingDispatchValveCrossAccount(t *testing.T) {
	h, radio, published := freshValveRig(t)
	radio.during = func() {
		historyRun(t, h.b, "UPDATE users SET server_linked_at='2026-06-01',server_sync_token='synthetic-other' WHERE id=1")
		h.b.fences.accountCommitted()
	}
	h.dispatchFresh(actorInput)
	if radio.sent() != 1 || len(*published) != 0 {
		t.Fatal("cross-account answer", radio.sent(), *published)
	}
	h.check("SELECT count(*) FROM command_ack_outbox WHERE command_id='9'", "0")
	h.check("SELECT expectation_id||' '||json_extract(transport_json,'$.phase') FROM valve_actuation_expectations WHERE command_id='9'", "9 ACCEPTED")
	radio.during = nil
	h.dispatchFresh(actorInput)
	if radio.sent() != 1 {
		t.Fatal("resent to the new account", radio.sent())
	}
}
