package main

import (
	"context"
	"fmt"
	"net"
	"strings"
	"sync"
	"testing"

	"github.com/chirpstack/chirpstack/api/go/v4/api"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"

	"osi-edge/internal/jsvalue"
)

// stockRadio is a synthetic ChirpStack device service. It records the queue
// reads, flushes and enqueues the stock valve settings routes make.
type stockRadio struct {
	api.UnimplementedDeviceServiceServer
	mu      sync.Mutex
	calls   []string
	flush   error
	enqueue error
	queued  int
	// onEnqueue, when set, runs after each accepted enqueue with its count,
	// while the sender waits for the reply.
	onEnqueue func(int)
	// onFlush, when set, runs during each flush.
	onFlush func()
	// queue is what GetQueue reports; read, when set, is its error instead.
	queue []*api.DeviceQueueItem
	read  error
	// frames is every enqueue as sent: device EUI, fPort, bytes, confirmed.
	frames []string
}

func (r *stockRadio) note(call string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, call)
}

// refuse arms the flush and enqueue errors the next calls return.
func (r *stockRadio) refuse(flush, enqueue error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.flush, r.enqueue = flush, enqueue
}

func (r *stockRadio) take() []string {
	calls, _ := r.takeAll()
	return calls
}

// takeAll returns and clears the calls and the enqueued frames.
func (r *stockRadio) takeAll() ([]string, []string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	calls, frames := r.calls, r.frames
	r.calls, r.frames = nil, nil
	return calls, frames
}

func (r *stockRadio) GetQueue(_ context.Context, q *api.GetDeviceQueueItemsRequest) (*api.GetDeviceQueueItemsResponse, error) {
	r.note("get " + strings.ToUpper(q.GetDevEui()))
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.read != nil {
		return nil, r.read
	}
	return &api.GetDeviceQueueItemsResponse{Result: r.queue}, nil
}

func (r *stockRadio) FlushQueue(_ context.Context, q *api.FlushDeviceQueueRequest) (*emptypb.Empty, error) {
	r.note("flush " + strings.ToUpper(q.GetDevEui()))
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.onFlush != nil {
		r.onFlush()
	}
	if r.flush != nil {
		return nil, r.flush
	}
	return &emptypb.Empty{}, nil
}

func (r *stockRadio) Enqueue(_ context.Context, q *api.EnqueueDeviceQueueItemRequest) (*api.EnqueueDeviceQueueItemResponse, error) {
	item := q.GetQueueItem()
	r.note(fmt.Sprintf("enqueue %d %x", item.GetFPort(), item.GetData()))
	r.mu.Lock()
	defer r.mu.Unlock()
	r.frames = append(r.frames, fmt.Sprintf("%s %d %x confirmed=%t", item.GetDevEui(), item.GetFPort(), item.GetData(), item.GetConfirmed()))
	if r.enqueue != nil {
		return nil, r.enqueue
	}
	r.queued++
	if r.onEnqueue != nil {
		r.onEnqueue(r.queued)
	}
	return &api.EnqueueDeviceQueueItemResponse{Id: fmt.Sprintf("00000000-0000-4000-8000-%012d", r.queued)}, nil
}

// newStockEditRig is an edit rig without a recorder: the valve routes reach
// the synthetic radio on loopback, as the stock backend reaches ChirpStack.
func newStockEditRig(t *testing.T, sql ...string) (*editRig, *stockRadio) {
	t.Helper()
	h := newEditRig(t, "", sql...)
	h.b.recordValve = nil
	return h, startStockRadio(t)
}

// startStockRadio serves a synthetic ChirpStack device service on loopback
// and points the ChirpStack environment of the test at it.
func startStockRadio(t *testing.T) *stockRadio {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("CHIRPSTACK_APP_ACTUATORS", "synthetic-actuators")
	t.Setenv("CHIRPSTACK_API_URL", "http://"+listener.Addr().String())
	t.Setenv("CHIRPSTACK_API_KEY", "synthetic")
	radio := &stockRadio{}
	server := grpc.NewServer()
	api.RegisterDeviceServiceServer(server, radio)
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)
	return radio
}

func TestValveSettingsStockWeekly(t *testing.T) {
	h, radio := newStockEditRig(t, editWeekly)
	if v := h.call(t, "PUT", editPath, `{"label":"Morning"}`, 200); v.Get("pushes_queued").Num != 8 {
		t.Fatal(valveJSON(v))
	}
	// The snapshot flushes the queue and stays pending for the valve tick.
	if calls := radio.take(); strings.Join(calls, ",") != "get "+membershipValve+",flush "+membershipValve {
		t.Fatal(calls)
	}
	membershipRead(t, h.b, "SELECT count(*) FROM valve_schedule_pushes WHERE purpose<>'CLOCK_SYNC' AND state='QUEUED'", "8")
	membershipRead(t, h.b, "SELECT count(*) FROM app_settings WHERE key='"+pendingValvePlan+membershipValve+"'", "1")
	h.call(t, "PUT", "settings", `{"flow_rate_lpm":6}`, 200)
	if calls := radio.take(); len(calls) != 0 {
		t.Fatal(calls)
	}
}

func TestValveSettingsStockFlushFailure(t *testing.T) {
	h, radio := newStockEditRig(t, editWeekly)
	radio.refuse(status.Error(codes.Unavailable, "synthetic outage"), nil)
	v := h.call(t, "POST", "scheduler-status", editPause, 503)
	if v.Get("error").MustString() != "transport_uncertain" {
		t.Fatal(valveJSON(v))
	}
	if calls := radio.take(); strings.Join(calls, ",") != "get "+membershipValve+",flush "+membershipValve {
		t.Fatal(calls)
	}
	// As in 0.9 the snapshot is committed; the 503 reports the queue state.
	membershipRead(t, h.b, "SELECT scheduler_status FROM valve_settings", "DEACTIVATED")
	membershipRead(t, h.b, "SELECT count(*) FROM valve_schedule_pushes WHERE purpose<>'CLOCK_SYNC' AND state='QUEUED'", "8")
}

func TestValveSettingsStockConditional(t *testing.T) {
	h, radio := newStockEditRig(t, membershipSWTPolicy, strings.Replace(membershipSchedule, "'conditional'", "'"+editID+"'", 1))
	h.call(t, "PUT", editPath, `{"label":"revised"}`, 200)
	stockClearCalls(t, radio)
	membershipRead(t, h.b, "SELECT json_extract(conditional_control_json,'$.readiness.state') FROM valve_settings", "PENDING")

	// A conditional valve sends its status at once and never flushes.
	h.call(t, "POST", "scheduler-status", editPause, 202)
	if calls := radio.take(); strings.Join(calls, ",") != "enqueue 21 32" {
		t.Fatal(calls)
	}
	membershipRead(t, h.b, "SELECT json_extract(transport_json,'$.phase') FROM valve_schedule_pushes WHERE purpose='SCHEDULER_STATUS' AND state='QUEUED'", "ACCEPTED")

	radio.refuse(nil, status.Error(codes.InvalidArgument, "synthetic refusal"))
	v := h.call(t, "POST", "scheduler-status", `{"status":"skip_today"}`, 503)
	details := v.Get("details")
	if v.Get("error").MustString() == "" || details.Get("accepted").Kind != jsvalue.Boolean || details.Get("accepted").Bool || details.Get("push_id").MustString() == "" {
		t.Fatal(valveJSON(v))
	}
	if calls := radio.take(); strings.Join(calls, ",") != "enqueue 21 31" {
		t.Fatal(calls)
	}
	membershipRead(t, h.b, "SELECT scheduler_status FROM valve_settings", "SKIP_TODAY")
}

// UC512 control stays held: every valve settings route refuses a UC512
// before any write or radio call.
func TestValveSettingsStockRefusesUC512(t *testing.T) {
	const uc512 = "A840410000000006"
	h, radio := newStockEditRig(t, `INSERT INTO devices(deveui,name,type_id,user_id,irrigation_zone_id,gateway_device_eui,created_at,updated_at)
		VALUES('`+uc512+`','Controller','MILESIGHT_UC512',1,11,'0016C001F1000001','2026-01-01','2026-01-01')`)
	for _, tc := range []struct{ method, path, body string }{
		{"PUT", "settings", `{"strega_generation":"GEN2"}`}, {"POST", "scheduler-status", editPause},
		{"PUT", "schedules/" + editID, `{"label":"x"}`}, {"DELETE", "schedules/" + editID, ""},
	} {
		w := membershipCall(h.b, tc.method, "/api/valves/"+uc512+"/"+tc.path, h.token, tc.body)
		membershipExpect(t, w, 409, "")
		if v, err := jsvalue.Parse(w.Body.Bytes()); err != nil || v.Get("error").MustString() != "not_a_valve" {
			t.Fatalf("%s %s: %s", tc.method, tc.path, w.Body.String())
		}
	}
	if calls := radio.take(); len(calls) != 0 {
		t.Fatal(calls)
	}
	membershipRead(t, h.b, "SELECT count(*) FROM valve_schedule_pushes", "0")
	membershipRead(t, h.b, "SELECT count(*) FROM valve_settings", "0")
}

// wireStockRoutes opens the local routes of this batch and nothing else;
// Chameleon refresh waits for the shared cloud transport.
func TestWireStockRoutes(t *testing.T) {
	b := membershipBackend(t, "", membershipLinked)
	served := []struct{ method, path string }{
		{"GET", "/download-sensordata"},
		{"GET", "/api/v1/devices/" + membershipValve + "/today-liters"},
		{"POST", recoveryPath},
		{"PUT", "/api/devices/" + membershipSensor + "/watermark/calibration"},
		{"DELETE", "/api/devices/" + membershipSensor + "/watermark/calibration"},
		{"GET", supportPath},
		{"GET", supportPreviewPath},
		{"POST", supportPath},
	}
	closed := []struct{ method, path string }{
		{"GET", "/download-fieldtest"},
		{"POST", "/api/devices/" + membershipSensor + chameleonRefreshSuffix},
		{"POST", forcePath},
	}
	// The valve settings and policy routes are in the stock catalog itself.
	catalog := []struct{ method, path string }{
		{"PUT", "/api/irrigation-zones/11/irrigation-policy"},
		{"GET", "/api/irrigation-zones/11/irrigation-policy"},
		{"GET", "/api/irrigation-zones/11/irrigation-policy/decisions"},
		{"POST", "/api/irrigation-zones/11/irrigation-policy/pause"},
		{"POST", "/api/irrigation-zones/11/irrigation-policy/retry-valve"},
	}
	for _, r := range append(served, closed...) {
		membershipExpect(t, membershipCall(b, r.method, r.path, "", ""), 404, "")
	}
	for _, r := range catalog {
		membershipExpect(t, membershipCall(b, r.method, r.path, "", ""), 401, "")
	}
	wireStockRoutes(b)
	// A handler answers; the router's own miss is Express's final 404 page.
	if w := membershipCall(b, "GET", "/api/synthetic-unregistered", "", ""); !routerMiss(w, "GET", "/api/synthetic-unregistered") {
		t.Fatalf("router miss = %d %q", w.Code, w.Body.String())
	}
	for _, r := range served {
		if w := membershipCall(b, r.method, r.path, "", ""); routerMiss(w, r.method, r.path) {
			t.Fatalf("%s %s not served", r.method, r.path)
		}
	}
	for _, r := range closed {
		membershipExpect(t, membershipCall(b, r.method, r.path, "", ""), 404, "")
	}
	for _, r := range catalog {
		membershipExpect(t, membershipCall(b, r.method, r.path, "", ""), 401, "")
	}
	if !b.supportReads.canFile() || b.fieldTestCSV || b.recordValve != nil || b.forceSync != nil || b.chameleonRefresh != nil {
		t.Fatal("unexpected stock wiring")
	}
	env := b.supportReads.env
	if env.Get("DEVICE_EUI").MustString() != membershipGateway || env.Get("DEVICE_MQTT_PASSWORD").Kind != jsvalue.Undefined {
		t.Fatal(valveJSON(env))
	}
}
