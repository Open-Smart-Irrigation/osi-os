package main

// The cases of osi-radio-helper's fieldtester.test.js and the reply half of
// radio-capture-fn, with synthetic uplinks. Every frame here is what the pinned
// fieldtester.js returns for the same input.

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"net"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/chirpstack/chirpstack/api/go/v4/api"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"osi-edge/internal/jsvalue"
)

const (
	fieldTesterTestApp     = "synthetic-field-tester-app"
	fieldTesterTestQueueID = "d4e9ac79-94b1-4971-9495-96cf10c34122"
	fieldTesterReceipts    = `SELECT deveui, uplink_key, effect FROM uplink_effect_receipts`
	// sha256 of ["radio-reply",["id","one"]].
	fieldTesterTestKey = "8da1db073a29ed3698dcf63dd6d4d95f1bae0626fd8ff70663d822f8a3990147"
)

type fakeFieldTesterDownlink struct {
	eui     []string
	frames  []string
	expires []time.Duration // left at the call
	onCall  func() error
	closed  int
}

func (f *fakeFieldTesterDownlink) enqueue(_ context.Context, eui string, frame []byte, expires time.Time) error {
	f.eui = append(f.eui, eui)
	f.frames = append(f.frames, hex.EncodeToString(frame))
	f.expires = append(f.expires, time.Until(expires))
	if f.onCall != nil {
		return f.onCall()
	}
	return nil
}

func (f *fakeFieldTesterDownlink) close() error { f.closed++; return nil }

type fieldTesterHarness struct {
	*radioHarness
	sent   *fakeFieldTesterDownlink
	opened int
	logs   *bytes.Buffer
}

func newFieldTesterHarness(t *testing.T) *fieldTesterHarness {
	t.Helper()
	t.Setenv("CHIRPSTACK_APP_FIELD_TESTER", fieldTesterTestApp)
	h := &fieldTesterHarness{radioHarness: newRadioHarness(t), sent: &fakeFieldTesterDownlink{}, logs: &bytes.Buffer{}}
	h.radio.openDownlink = func() (fieldTesterDownlink, error) { h.opened++; return h.sent, nil }
	log.SetOutput(h.logs)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	return h
}

func (h *fieldTesterHarness) wantFrames(want ...string) {
	h.t.Helper()
	if got := strings.Join(h.sent.frames, " "); got != strings.Join(want, " ") {
		h.t.Fatalf("frames %q, want %q", got, want)
	}
}

func (h *fieldTesterHarness) wantReceipts(n int) {
	h.t.Helper()
	h.farmExpect(`SELECT COUNT(*) AS n FROM uplink_effect_receipts WHERE effect='radio-reply'`, fmt.Sprintf(`[{"n":%d}]`, n))
}

// fieldTesterBody is a standard field-test uplink of the tester application.
func fieldTesterBody(id string) string {
	return strings.Replace(radioBody(id, "a840410000000001", radioReceiver("0016c001f1000002", 1)),
		`"deviceInfo":{`, `"deviceInfo":{"applicationId":"`+fieldTesterTestApp+`",`, 1)
}

func TestFieldTesterReplyFrame(t *testing.T) {
	const at = `{"latitude":46.5,"longitude":6.5}`
	receiver := func(rssi, position string) string { return `{"rssi":` + rssi + `,"position":` + position + `}` }
	near, half := `{"latitude":46.5,"longitude":6.5}`, `{"latitude":46.5045,"longitude":6.5}`
	for _, c := range []struct{ name, count, device, receivers, want string }{
		{"RSSI offset and 250 m steps", "4", at, receiver("-93", half) + "," + receiver("-40", near), "046ba0010202"},
		{"unknown gateway position", "260", at, receiver("-100", "null"), "046464000001"},
		{"counter 255", "255", at, receiver("-90", "null"), "ff6e6e000001"},
		{"counter 256", "256", at, receiver("-90", "null"), "006e6e000001"},
		{"32 km cap and RSSI floor", "1", at, receiver("-210", `{"latitude":47.5,"longitude":6.5}`), "010000808001"},
		{"RSSI ceiling", "1", at, receiver("100", "null"), "01ffff000001"},
		{"unknown tester position", "1", "null", receiver("-80", near), "017878000001"},
		{"one known position", "2", at, receiver("-93", half) + "," + receiver("-70", "null"), "026b82020202"},
		{"text coordinate", "3", at, receiver("-93", half) + "," + receiver("-70", `{"latitude":"bad","longitude":6.5}`), "036b82020202"},
		{"halves round up", "7", at, receiver("-93.5", "null") + "," + receiver("-120.5", "null"), "07506b000002"},
		{"no usable RSSI", "9", at, receiver("null", "null") + "," + receiver(`"-90"`, "null"), "090000000002"},
		{"no counter", "null", at, receiver("-90", "null"), "006e6e000001"},
		{"text counter", `"33"`, at, receiver("-90", "null"), "216e6e000001"},
		{"negative counter", "-1", at, receiver("-90", "null"), "ff6e6e000001"},
		{"counter above 32 bits", "4294967551", at, receiver("-90", "null"), "ff6e6e000001"},
		{"255 receivers at most", "1", at, strings.Repeat(receiver("-90", "null")+",", 299) + receiver("-90", "null"), "016e6e0000ff"},
		{"no receivers", "1", at, "", ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			input, err := jsvalue.Parse([]byte(`{"count":` + c.count + `,"device":` + c.device + `,"receivers":[` + c.receivers + `]}`))
			if err != nil {
				t.Fatal(err)
			}
			var receivers []radioCaptureReceiver
			for _, item := range input.Get("receivers").List {
				receivers = append(receivers, radioCaptureReceiver{rssi: item.Get("rssi"), receiverLocation: item.Get("position")})
			}
			if got := hex.EncodeToString(fieldTesterReply(input.Get("count"), receivers, input.Get("device"))); got != c.want {
				t.Fatalf("frame %s, want %s", got, c.want)
			}
		})
	}
}

func TestFieldTesterFrameKind(t *testing.T) {
	for _, c := range []struct {
		port   jsvalue.Value
		length int
		want   fieldTesterKind
	}{
		{jsvalue.Num(1), 10, fieldTesterStandard},
		{jsvalue.Num(1), 9, fieldTesterNone}, {jsvalue.Num(1), 11, fieldTesterNone}, {jsvalue.Num(1), 0, fieldTesterNone},
		{jsvalue.Num(0), 0, fieldTesterNone}, {jsvalue.Num(0), 10, fieldTesterNone},
		{jsvalue.Num(11), 11, fieldTesterExtended}, {jsvalue.Num(11), 5, fieldTesterExtended},
		{jsvalue.Num(2), 6, fieldTesterNone}, {jsvalue.Num(12), 8, fieldTesterNone}, {jsvalue.Num(99), 10, fieldTesterNone},
		{jsvalue.Str("1"), 10, fieldTesterNone}, {jsvalue.Nil(), 10, fieldTesterNone}, {jsvalue.Value{}, 10, fieldTesterNone},
	} {
		data := jsvalue.Str(base64.StdEncoding.EncodeToString(make([]byte, c.length)))
		if got := fieldTesterFrameKind(c.port, data); got != c.want {
			t.Errorf("port %+v, %d bytes: %d, want %d", c.port, c.length, got, c.want)
		}
	}
	for _, data := range []jsvalue.Value{{}, jsvalue.Nil(), jsvalue.Num(7), jsvalue.Bool(true), jsvalue.Obj()} {
		if got := fieldTesterFrameKind(jsvalue.Num(1), data); got != fieldTesterNone {
			t.Errorf("data %+v: %d", data, got)
		}
	}
}

func TestFieldTesterReplyOncePerUplink(t *testing.T) {
	h := newFieldTesterHarness(t)
	daStatements(t, h.b, `INSERT INTO gateway_locations(gateway_device_eui,latitude,longitude,source,status,sync_version,updated_at)
		VALUES ('0016C001F1000002',46.5045,6.5,'static','fix',0,'2026-02-01T00:00:00Z')`)
	h.sent.onCall = func() error {
		// The claim is committed and no farming.db connection is held.
		h.wantReceipts(1)
		return nil
	}
	h.mustDeliver(fieldTesterBody("one"))
	h.wantFrames("046b6b020201")
	if h.sent.eui[0] != radioTestTester {
		t.Fatalf("EUI %q", h.sent.eui[0])
	}
	if left := h.sent.expires[0]; left <= 0 || left > 700*time.Millisecond {
		t.Fatalf("expires in %s", left)
	}
	h.farmExpect(fieldTesterReceipts, `[{"deveui":"`+radioTestTester+`","uplink_key":"`+fieldTesterTestKey+`","effect":"radio-reply"}]`)

	// A repeat, also after a restart, is captured again but not answered.
	h.mustDeliver(fieldTesterBody("one"))
	reopened := h.radio.openDownlink
	h.restart()
	h.radio.openDownlink = reopened
	h.mustDeliver(fieldTesterBody("one"))
	h.wantFrames("046b6b020201")

	h.sent.onCall = nil
	h.mustDeliver(fieldTesterBody("two"))
	h.wantFrames("046b6b020201", "046b6b020201")
	h.wantReceipts(2)
	h.expect(radioTestCount, `[{"n":2}]`)
	// The receipts are in farming.db; radio.db has no table for them.
	h.expect(`SELECT COUNT(*) AS n FROM sqlite_master WHERE name='uplink_effect_receipts'`, `[{"n":0}]`)
	if h.logs.Len() != 0 {
		t.Fatalf("logged %s", h.logs)
	}
}

func TestFieldTesterReplyWithoutIdentity(t *testing.T) {
	h := newFieldTesterHarness(t)
	body := strings.Replace(fieldTesterBody("x"), `"deduplicationId":"x","time":"`+radioTestTime+`",`, "", 1)
	h.mustDeliver(body)
	h.mustDeliver(body)
	h.wantFrames("046b6b000001", "046b6b000001")
	h.wantReceipts(0)
	h.expect(radioTestCount, `[{"n":2}]`)
	if h.opened != 1 {
		t.Fatalf("%d clients", h.opened)
	}
}

func TestFieldTesterReplySkips(t *testing.T) {
	body := fieldTesterBody("skip")
	for _, c := range []struct{ name, app, setup, body, log string }{
		{name: "other device type", body: strings.Replace(body, "a840410000000001", radioTestKiwi, 1)},
		{name: "unregistered device", body: strings.Replace(body, "a840410000000001", "A840410000000009", 1)},
		{name: "deleted tester", setup: `UPDATE devices SET deleted_at='2026-09-01' WHERE type_id='RAK10701_FIELD_TESTER'`},
		{name: "valve on the tester application", setup: `UPDATE devices SET type_id='STREGA_VALVE' WHERE type_id='RAK10701_FIELD_TESTER'`},
		{name: "application unset", app: " "},
		{name: "other application", app: "another-app"},
		{name: "uplink without application", body: strings.Replace(body, `"applicationId":"`+fieldTesterTestApp+`",`, "", 1)},
		{name: "MAC command port", body: strings.Replace(body, `"fPort":1`, `"fPort":0`, 1)},
		{name: "short frame", body: strings.Replace(body, radioTestFrame, "AQID", 1)},
		{name: "no receivers", body: strings.Replace(body, radioReceiver("0016c001f1000002", 1), "", 1)},
		{name: "data is not text", body: strings.Replace(body, `"`+radioTestFrame+`"`, "7", 1)},
		{name: "extended frame", body: strings.Replace(body, `"fPort":1`, `"fPort":11`, 1), log: "extended-format uplink (fPort 11) is not implemented"},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newFieldTesterHarness(t)
			if c.app != "" {
				t.Setenv("CHIRPSTACK_APP_FIELD_TESTER", c.app)
			}
			if c.setup != "" {
				daStatements(t, h.b, c.setup)
			}
			if c.body == "" {
				c.body = body
			}
			h.mustDeliver(c.body)
			h.wantFrames()
			h.wantReceipts(0)
			// The observation is captured all the same.
			h.expect(radioTestCount, `[{"n":1}]`)
			if h.opened != 0 || h.radio.state != "active" {
				t.Fatalf("%d clients, state %q", h.opened, h.radio.state)
			}
			if logged := h.logs.String(); c.log == "" && logged != "" || !strings.Contains(logged, c.log) {
				t.Fatalf("logged %q, want %q", logged, c.log)
			}
		})
	}
	t.Run("capture off", func(t *testing.T) {
		h := newFieldTesterHarness(t)
		t.Setenv("OSI_RADIO_CAPTURE_ENABLED", "0")
		h.mustDeliver(body)
		h.wantFrames()
		h.wantReceipts(0)
	})
	t.Run("application compared trimmed and lower case", func(t *testing.T) {
		h := newFieldTesterHarness(t)
		t.Setenv("CHIRPSTACK_APP_FIELD_TESTER", " Synthetic-Field-Tester-APP\t")
		h.mustDeliver(strings.Replace(body, fieldTesterTestApp, "SYNTHETIC-field-tester-app ", 1))
		h.wantFrames("046b6b000001")
	})
}

func TestFieldTesterReplyFailureKeepsCapture(t *testing.T) {
	captured := func(h *fieldTesterHarness, n int, reason string) {
		h.t.Helper()
		h.expect(radioTestCount, fmt.Sprintf(`[{"n":%d}]`, n))
		if h.radio.state != "active" || h.radio.reason != "" {
			h.t.Fatalf("state %q %q", h.radio.state, h.radio.reason)
		}
		if !strings.Contains(h.logs.String(), "field tester reply not queued: "+reason) {
			h.t.Fatalf("logged %q", h.logs)
		}
	}
	t.Run("enqueue", func(t *testing.T) {
		h := newFieldTesterHarness(t)
		h.sent.onCall = func() error { return errors.New("synthetic refusal") }
		h.mustDeliver(fieldTesterBody("retry"))
		captured(h, 1, "synthetic refusal")
		h.wantReceipts(0)
		if h.sent.closed != 1 {
			t.Fatalf("client closed %d times", h.sent.closed)
		}
		// The redelivery is answered, through a new client.
		h.sent.onCall = nil
		h.mustDeliver(fieldTesterBody("retry"))
		h.wantFrames("046b6b000001", "046b6b000001")
		h.wantReceipts(1)
		if h.opened != 2 {
			t.Fatalf("%d clients", h.opened)
		}
	})
	t.Run("claim", func(t *testing.T) {
		h := newFieldTesterHarness(t)
		daStatements(t, h.b, `CREATE TRIGGER fault_claim BEFORE INSERT ON uplink_effect_receipts
			BEGIN SELECT RAISE(ABORT,'synthetic fault'); END`)
		h.mustDeliver(fieldTesterBody("claim"))
		captured(h, 1, "")
		h.wantFrames()
	})
	t.Run("client", func(t *testing.T) {
		h := newFieldTesterHarness(t)
		h.radio.openDownlink = nil
		t.Setenv("CHIRPSTACK_API_URL", "")
		h.mustDeliver(fieldTesterBody("client"))
		captured(h, 1, "CHIRPSTACK_API_URL is required")
		h.wantReceipts(0)
	})
	t.Run("counter that cannot convert", func(t *testing.T) {
		h := newFieldTesterHarness(t)
		body := strings.Replace(fieldTesterBody("counter"), `"fCnt":4`, `"fCnt":{"valueOf":1,"toString":1}`, 1)
		if err := h.deliver(body); err == nil || !strings.Contains(err.Error(), "invalid numeric metadata") {
			t.Fatalf("error %v", err)
		}
		h.wantFrames()
		h.wantReceipts(0)
	})
}

// The reply comes before the recovery gate and the store.
func TestFieldTesterReplySurvivesPausedCapture(t *testing.T) {
	for _, c := range []struct{ name, statement, want string }{
		{"recovery", `UPDATE installation_identity SET recovery_state='BLOCKED', recovery_operation_uuid='op'`, "installation recovery prevents"},
		{"store", `INSERT INTO radio_store_identity(singleton_id,radio_store_uuid,installation_uuid,state,created_at,updated_at)
			VALUES (1,'synthetic-store','` + radioTestInstallation + `','ACTIVE','2026-01-01','2026-01-01')`, "radio store file missing"},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newFieldTesterHarness(t)
			daStatements(t, h.b, c.statement)
			if err := h.deliver(fieldTesterBody("paused")); err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("error %v", err)
			}
			h.wantFrames("046b6b000001")
			h.wantReceipts(1)
			if h.radio.state != "paused" {
				t.Fatalf("state %q", h.radio.state)
			}
		})
	}
	t.Run("unreadable uplink", func(t *testing.T) {
		h := newFieldTesterHarness(t)
		if err := h.deliver(strings.Replace(fieldTesterBody("x"), `"rxInfo":[`, `"rxInfo":[null,`, 1)); err == nil {
			t.Fatal("no error")
		}
		h.wantFrames()
	})
}

// The production client against a loopback ChirpStack stand-in.
func TestFieldTesterReplyChirpStackRequest(t *testing.T) {
	h := newFieldTesterHarness(t)
	h.radio.openDownlink = nil
	var answer func(context.Context) (*api.EnqueueDeviceQueueItemResponse, error)
	var request *api.EnqueueDeviceQueueItemRequest
	var token []string
	calls := 0
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := grpc.NewServer()
	api.RegisterDeviceServiceServer(server, &testValveRadio{enqueue: func(ctx context.Context, r *api.EnqueueDeviceQueueItemRequest) (*api.EnqueueDeviceQueueItemResponse, error) {
		calls++
		request = r
		incoming, _ := metadata.FromIncomingContext(ctx)
		token = incoming.Get("authorization")
		return answer(ctx)
	}})
	go server.Serve(listener)
	t.Cleanup(server.Stop)
	t.Setenv("CHIRPSTACK_API_URL", "http://"+listener.Addr().String())
	t.Setenv("CHIRPSTACK_API_KEY", "synthetic-first")
	accept := func(id string) func(context.Context) (*api.EnqueueDeviceQueueItemResponse, error) {
		return func(context.Context) (*api.EnqueueDeviceQueueItemResponse, error) {
			return &api.EnqueueDeviceQueueItemResponse{Id: id}, nil
		}
	}

	answer = accept(fieldTesterTestQueueID)
	before := time.Now()
	h.mustDeliver(fieldTesterBody("sent"))
	after := time.Now()
	item := request.GetQueueItem()
	if item.GetDevEui() != radioTestTester || item.GetFPort() != 2 || item.GetConfirmed() || request.GetFlushQueue() ||
		hex.EncodeToString(item.GetData()) != "046b6b000001" || len(token) != 1 || token[0] != "Bearer synthetic-first" {
		t.Fatalf("request %v, token %q", request, token)
	}
	if expires := item.GetExpiresAt().AsTime(); expires.Before(before.Add(699*time.Millisecond)) || expires.After(after.Add(700*time.Millisecond)) {
		t.Fatalf("expires %s, sent between %s and %s", expires, before, after)
	}
	h.wantReceipts(1)

	for _, c := range []struct {
		name, want string
		answer     func(context.Context) (*api.EnqueueDeviceQueueItemResponse, error)
	}{
		{"refused", "synthetic outage", func(context.Context) (*api.EnqueueDeviceQueueItemResponse, error) {
			return nil, status.Error(codes.Unavailable, "synthetic outage")
		}},
		{"malformed queue id", "enqueue returned an invalid queue id", accept("bogus")},
		{"silent", "", func(ctx context.Context) (*api.EnqueueDeviceQueueItemResponse, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		}},
	} {
		h.logs.Reset()
		answer = c.answer
		started, seen := time.Now(), calls
		h.mustDeliver(fieldTesterBody(c.name))
		// A silent ChirpStack holds the history lane no longer than the reply lives.
		if took := time.Since(started); took > 5*time.Second {
			t.Fatalf("%s: %s", c.name, took)
		}
		if calls != seen+1 || !strings.Contains(h.logs.String(), "field tester reply not queued: "+c.want) {
			t.Fatalf("%s: %d calls, logged %q", c.name, calls-seen, h.logs)
		}
		h.wantReceipts(1)
	}
	h.expect(radioTestCount, `[{"n":4}]`)

	// The client after a failure reads the rotated key.
	t.Setenv("CHIRPSTACK_API_KEY", "synthetic-second")
	answer = accept(" " + strings.ToUpper(fieldTesterTestQueueID) + " ")
	h.mustDeliver(fieldTesterBody("silent"))
	if len(token) != 1 || token[0] != "Bearer synthetic-second" {
		t.Fatalf("token %q", token)
	}
	h.wantReceipts(2)
	h.expect(radioTestCount, `[{"n":4}]`)
}

func TestFieldTesterDownlinkRefusesBadEUI(t *testing.T) {
	err := fieldTesterRadio{}.enqueue(t.Context(), "nope", []byte{1}, time.Now().Add(time.Second))
	if err == nil || !strings.Contains(err.Error(), "DevEUI must be") {
		t.Fatalf("error %v", err)
	}
}
