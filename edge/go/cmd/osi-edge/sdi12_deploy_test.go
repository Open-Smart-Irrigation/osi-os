package main

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/chirpstack/chirpstack/api/go/v4/api"
	"github.com/eclipse/paho.mqtt.golang/packets"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"osi-edge/internal/ingest"
	"osi-edge/internal/jsvalue"
)

// sdi12TestRadio is a loopback ChirpStack DeviceService: GetQueue answers
// queue (or getQueueErr), Enqueue accepts frames until failEnqueueAt.
type sdi12TestRadio struct {
	api.UnimplementedDeviceServiceServer
	mu            sync.Mutex
	queue         []*api.DeviceQueueItem
	getQueueErr   error
	failEnqueueAt int // 1-based Enqueue call that fails; 0 never
	getQueues     int
	enqueued      []*api.DeviceQueueItem
	enqueueCalls  int
	queueID       func(n int) string // the id of the nth accepted item; nil: a UUID
}

func (f *sdi12TestRadio) GetQueue(_ context.Context, request *api.GetDeviceQueueItemsRequest) (*api.GetDeviceQueueItemsResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.getQueues++
	if request.GetDevEui() != sdi12TestEUI {
		return nil, status.Error(codes.NotFound, "synthetic: unknown device")
	}
	if f.getQueueErr != nil {
		return nil, f.getQueueErr
	}
	return &api.GetDeviceQueueItemsResponse{TotalCount: uint32(len(f.queue)), Result: f.queue}, nil
}

func (f *sdi12TestRadio) Enqueue(_ context.Context, request *api.EnqueueDeviceQueueItemRequest) (*api.EnqueueDeviceQueueItemResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.enqueueCalls++
	if f.enqueueCalls == f.failEnqueueAt {
		return nil, status.Error(codes.Unavailable, "synthetic enqueue failure")
	}
	f.enqueued = append(f.enqueued, request.GetQueueItem())
	if f.queueID != nil {
		return &api.EnqueueDeviceQueueItemResponse{Id: f.queueID(len(f.enqueued))}, nil
	}
	return &api.EnqueueDeviceQueueItemResponse{Id: sdi12TestQueueID(len(f.enqueued))}, nil
}

func sdi12TestQueueID(n int) string { return fmt.Sprintf("00000000-0000-4000-8000-%012d", n) }

// calls counts every RPC the radio answered.
func (f *sdi12TestRadio) calls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.getQueues + f.enqueueCalls
}

func (f *sdi12TestRadio) set(change func(*sdi12TestRadio)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	change(f)
}

// frames is the hex of every accepted item from index from, each checked as
// a confirmed FPort 2 downlink to the test probe.
func (f *sdi12TestRadio) frames(t *testing.T, from int) []string {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, item := range f.enqueued[from:] {
		if item.GetDevEui() != sdi12TestEUI || item.GetFPort() != 2 || !item.GetConfirmed() {
			t.Fatalf("queued item %v", item)
		}
		out = append(out, strings.ToUpper(hex.EncodeToString(item.GetData())))
	}
	return out
}

func newSDI12TestRadio(t *testing.T) *sdi12TestRadio {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	radio := &sdi12TestRadio{}
	server := grpc.NewServer()
	api.RegisterDeviceServiceServer(server, radio)
	done := make(chan error, 1)
	go func() { done <- server.Serve(listener) }()
	t.Cleanup(func() {
		server.Stop()
		if err := <-done; err != nil {
			t.Errorf("test radio: %v", err)
		}
	})
	t.Setenv("CHIRPSTACK_API_URL", "http://"+listener.Addr().String())
	t.Setenv("CHIRPSTACK_API_KEY", "synthetic")
	t.Setenv("OSI_CHIRPSTACK_GRPC_DEADLINE_MS", "")
	return radio
}

// sdi12LayoutB is the test layout with the deepest sensor moved: a second,
// distinct valid layout.
func sdi12LayoutB() string {
	return strings.Replace(sdi12TestLayout(), `"depth_cm":100`, `"depth_cm":120`, 1)
}

func sdi12ConfigBody(t *testing.T, layout string) string {
	t.Helper()
	var body map[string]any
	if err := json.Unmarshal([]byte(layout), &body); err != nil {
		t.Fatal(err)
	}
	delete(body, "version")
	body["probe_profile"] = "SENTEK_ENVIROSCAN"
	out, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	return string(out)
}

func sdi12RecipeHex(t *testing.T, layout string) []string {
	t.Helper()
	canonical, ok := sdi12Canonicalize(jsvalue.Str(layout))
	if !ok {
		t.Fatal("layout refused")
	}
	var out []string
	for _, frame := range canonical.recipe.Get("frames").List {
		out = append(out, frame.Get("hex").MustString())
	}
	return out
}

// deployment is status, queued ids, error code, desired version, drained and
// deadline set.
func (r *sdi12Rig) deployment() string {
	r.t.Helper()
	return r.text(`SELECT status||' '||COALESCE(json_array_length(queue_item_ids_json),'-')||' '||COALESCE(last_error_code,'-')||' '||
		desired_version||' '||(queue_drained_at IS NOT NULL)||' '||(commissioning_deadline_at IS NOT NULL) FROM sdi12_recipe_deployments`)
}

// effects is every SDI-12 commissioning row a route may write.
func (r *sdi12Rig) effects() string {
	r.t.Helper()
	return strings.Join([]string{
		r.text(`SELECT COALESCE(sdi12_probe_profile,'-')||'|'||COALESCE(sdi12_probe_status,'-')||'|'||COALESCE(sdi12_channel_layout_json,'-')||'|'||
			COALESCE(chirpstack_app_id,'-')||'|'||COALESCE(sync_version,'-')||'|'||updated_at FROM devices WHERE deveui=?`, sdi12TestEUI),
		r.text(`SELECT COALESCE(group_concat(status||'|'||desired_version||'|'||desired_layout_hash||'|'||COALESCE(queue_item_ids_json,'-')||'|'||
			COALESCE(commissioning_deadline_at,'-')||'|'||COALESCE(last_error_code,'-')||'|'||updated_at,';'),'') FROM sdi12_recipe_deployments`),
		r.text(`SELECT COALESCE(group_concat(stage||'|'||COALESCE(discovered_address,'-')||'|'||updated_at,';'),'') FROM sdi12_identify_attempts`),
	}, "\n")
}

func (r *sdi12Rig) expectCall(method, path, bearer, body string, status int, response string) {
	r.t.Helper()
	got, text := r.call(method, path, bearer, body)
	if got != status || response != "" && text != response {
		r.t.Fatalf("%s %s = %d %s, want %d %s", method, path, got, text, status, response)
	}
}

const sdi12DeployFailed = `{"message":"SDI-12 recipe deployment failed","code":"`

// Apply queues the 16 frames, the poll waits for them to leave the device
// queue, and a restart keeps the deployment.
func TestSDI12RecipeApplyAndDrain(t *testing.T) {
	t.Setenv("OSI_SCOPED_ACCESS", "0")
	radio := newSDI12TestRadio(t)
	r := sdi12NewRig(t)
	owner := sdi12ProfileTestBearer(t, 1, "owner", 0)
	base := "/api/devices/" + sdi12TestEUI + "/sdi12/"
	r.expectCall("PUT", base+"config", owner, sdi12ConfigBody(t, sdi12TestLayout()), 200, "")
	r.expect("SELECT 1 FROM sdi12_recipe_deployments", "1")
	if got := r.deployment(); got != "not_applied - - 1 0 0" {
		t.Fatalf("after config: %s", got)
	}

	status, body := r.call("POST", base+"recipe/apply", owner, "")
	if status != 202 || !strings.Contains(body, `"status":"queued"`) {
		t.Fatalf("apply = %d %s", status, body)
	}
	if got, want := strings.Join(radio.frames(t, 0), " "), strings.Join(sdi12RecipeHex(t, sdi12TestLayout()), " "); got != want {
		t.Fatalf("queued frames\n got %s\nwant %s", got, want)
	}
	if got := r.deployment(); got != "queued 16 - 1 0 1" {
		t.Fatalf("after apply: %s", got)
	}
	calls := radio.calls()
	r.expectCall("POST", base+"recipe/apply", owner, "", 409, sdi12DeployFailed+`deployment_in_progress"}`)
	r.expectCall("PUT", base+"config", owner, sdi12ConfigBody(t, sdi12LayoutB()), 409, "")
	if radio.calls() != calls {
		t.Fatal("a refused apply reached ChirpStack")
	}

	// One queued frame is still on the device queue: nothing changes.
	radio.set(func(f *sdi12TestRadio) {
		f.queue = []*api.DeviceQueueItem{{Id: sdi12TestQueueID(16), DevEui: sdi12TestEUI}}
	})
	if err := r.b.sdi12PollDeployments(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := r.deployment(); got != "queued 16 - 1 0 1" {
		t.Fatalf("pending queue: %s", got)
	}
	// A foreign item is not ours; after a restart the queue counts as drained.
	radio.set(func(f *sdi12TestRadio) {
		f.queue = []*api.DeviceQueueItem{{Id: sdi12TestQueueID(99), DevEui: sdi12TestEUI}}
	})
	r.restart()
	if err := r.b.sdi12PollDeployments(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := r.deployment(); got != "queued 16 - 1 1 1" {
		t.Fatalf("drained: %s", got)
	}
	calls = radio.calls()
	if err := r.b.sdi12PollDeployments(t.Context()); err != nil || radio.calls() != calls {
		t.Fatalf("a drained deployment was polled again (%v)", err)
	}
}

// Preflight and enqueue failures: nothing queued leaves not_applied, a
// partial enqueue leaves degraded with its ids, and a degraded deployment
// keeps its state on a later preflight refusal.
func TestSDI12RecipeApplyFailures(t *testing.T) {
	t.Setenv("OSI_SCOPED_ACCESS", "0")
	radio := newSDI12TestRadio(t)
	r := sdi12NewRig(t)
	owner := sdi12ProfileTestBearer(t, 1, "owner", 0)
	base := "/api/devices/" + sdi12TestEUI + "/sdi12/"
	r.expectCall("PUT", base+"config", owner, sdi12ConfigBody(t, sdi12TestLayout()), 200, "")
	apply := func(status int, code string) {
		t.Helper()
		r.expectCall("POST", base+"recipe/apply", owner, "", status, sdi12DeployFailed+code+`"}`)
	}

	radio.set(func(f *sdi12TestRadio) {
		f.queue = []*api.DeviceQueueItem{{Id: sdi12TestQueueID(77), DevEui: sdi12TestEUI}}
	})
	apply(409, "device_queue_not_empty")
	if got := r.deployment(); got != "not_applied - device_queue_not_empty 1 0 0" {
		t.Fatalf("busy queue: %s", got)
	}

	radio.set(func(f *sdi12TestRadio) { f.queue, f.getQueueErr = nil, status.Error(codes.Unavailable, "synthetic") })
	apply(500, "chirpstack_unknown")
	if got := r.deployment(); got != "not_applied - chirpstack_unknown 1 0 0" {
		t.Fatalf("queue read failure: %s", got)
	}
	if radio.frames(t, 0) != nil {
		t.Fatal("a preflight failure enqueued frames")
	}

	radio.set(func(f *sdi12TestRadio) { f.getQueueErr, f.failEnqueueAt = nil, 5 })
	apply(500, "chirpstack_unknown")
	if got := r.deployment(); got != "degraded 4 chirpstack_unknown 1 0 1" {
		t.Fatalf("partial enqueue: %s", got)
	}
	r.expect("SELECT queue_item_ids_json FROM sdi12_recipe_deployments",
		`["`+sdi12TestQueueID(1)+`","`+sdi12TestQueueID(2)+`","`+sdi12TestQueueID(3)+`","`+sdi12TestQueueID(4)+`"]`)
	if got, want := strings.Join(radio.frames(t, 0), " "), strings.Join(sdi12RecipeHex(t, sdi12TestLayout())[:4], " "); got != want {
		t.Fatalf("partial frames %s, want %s", got, want)
	}

	before := r.effects()
	radio.set(func(f *sdi12TestRadio) {
		f.queue = []*api.DeviceQueueItem{{Id: sdi12TestQueueID(1), DevEui: sdi12TestEUI}}
	})
	apply(409, "device_queue_not_empty")
	if r.effects() != before {
		t.Fatalf("a degraded deployment changed on a preflight refusal:\n%s\n%s", before, r.effects())
	}
	// The poll never reads the queue of a degraded deployment.
	calls := radio.calls()
	if err := r.b.sdi12PollDeployments(t.Context()); err != nil || radio.calls() != calls {
		t.Fatalf("degraded deployment polled (%v)", err)
	}
}

// Deadlines: an interrupted claim and an undelivered queue degrade at the
// deadline; a queue read failure leaves the row for the next poll.
func TestSDI12RecipePollDeadlines(t *testing.T) {
	radio := newSDI12TestRadio(t)
	r := sdi12NewRig(t)
	canonical, _ := sdi12Canonicalize(jsvalue.Str(sdi12TestLayout()))
	seed := func(status string, ids any, deadline string) {
		t.Helper()
		r.exec("DELETE FROM sdi12_recipe_deployments")
		r.exec(`INSERT INTO sdi12_recipe_deployments(deveui,desired_version,desired_layout_hash,desired_recipe_json,status,queue_item_ids_json,queued_at,commissioning_deadline_at,updated_at)
			VALUES (?,1,?,?,?,?,'2026-10-28T10:00:00.000Z',?,'2026-10-28T10:00:00.000Z')`,
			sdi12TestEUI, canonical.hash, sdi12JSON(canonical.recipe), status, ids, deadline)
	}
	past, future := sdi12ISO(time.Now().Add(-time.Minute)), sdi12ISO(time.Now().Add(time.Hour))
	ids := `["` + sdi12TestQueueID(1) + `"]`
	radio.set(func(f *sdi12TestRadio) { f.queue = []*api.DeviceQueueItem{{Id: sdi12TestQueueID(1)}} })

	seed("queueing", nil, future)
	calls := radio.calls()
	if err := r.b.sdi12PollDeployments(t.Context()); err != nil || r.deployment() != "queueing - - 1 0 1" || radio.calls() != calls {
		t.Fatalf("queueing before its deadline: %s (%v)", r.deployment(), err)
	}
	seed("queueing", nil, past)
	if err := r.b.sdi12PollDeployments(t.Context()); err != nil || r.deployment() != "degraded - queueing_interrupted 1 0 1" || radio.calls() != calls {
		t.Fatalf("interrupted claim: %s (%v)", r.deployment(), err)
	}
	seed("queued", ids, future)
	if err := r.b.sdi12PollDeployments(t.Context()); err != nil || r.deployment() != "queued 1 - 1 0 1" {
		t.Fatalf("undelivered before the deadline: %s (%v)", r.deployment(), err)
	}
	seed("queued", ids, past)
	if err := r.b.sdi12PollDeployments(t.Context()); err != nil || r.deployment() != "degraded 1 queue_delivery_timeout 1 0 1" {
		t.Fatalf("undelivered at the deadline: %s (%v)", r.deployment(), err)
	}
	seed("queued", ids, past)
	radio.set(func(f *sdi12TestRadio) { f.getQueueErr = status.Error(codes.Unavailable, "synthetic") })
	err := r.b.sdi12PollDeployments(t.Context())
	if code := func() string { _, c := sdi12ProblemOf(err); return c }(); code != "chirpstack_unknown" || r.deployment() != "queued 1 - 1 0 1" {
		t.Fatalf("queue read failure: %s (%v)", r.deployment(), err)
	}
	// The timer itself only logs.
	if err := r.b.sdi12RecipePoll(t.Context()); err != nil {
		t.Fatal(err)
	}
}

// Rollback re-queues the last compatible recipe and restores its layout; a
// failure before any frame is queued restores the previous deployment.
func TestSDI12RecipeRollback(t *testing.T) {
	t.Setenv("OSI_SCOPED_ACCESS", "0")
	radio := newSDI12TestRadio(t)
	r := sdi12NewRig(t)
	owner := sdi12ProfileTestBearer(t, 1, "owner", 0)
	base := "/api/devices/" + sdi12TestEUI + "/sdi12/"
	r.exec("DELETE FROM sdi12_recipe_deployments")
	r.expectCall("POST", base+"recipe/rollback", owner, "", 409, sdi12DeployFailed+`compatible_recipe_unavailable"}`)
	if radio.calls() != 0 {
		t.Fatal("a refused rollback reached ChirpStack")
	}

	// Layout A was observed compatible; layout B is the saved one.
	r.expectCall("PUT", base+"config", owner, sdi12ConfigBody(t, sdi12TestLayout()), 200, "")
	compatible := r.text("SELECT sdi12_channel_layout_json FROM devices")
	r.exec(`UPDATE sdi12_recipe_deployments SET status='observed_compatible', compatible_recipe_json=desired_recipe_json,
		compatible_layout_json=?, compatible_at='2026-10-28T11:00:00.000Z'`, compatible)
	r.expectCall("PUT", base+"config", owner, sdi12ConfigBody(t, sdi12LayoutB()), 200, "")
	if got := r.deployment(); got != "not_applied - - 2 0 0" {
		t.Fatalf("layout B saved: %s", got)
	}

	before := r.effects()
	radio.set(func(f *sdi12TestRadio) { f.getQueueErr = status.Error(codes.Unavailable, "synthetic") })
	r.expectCall("POST", base+"recipe/rollback", owner, "", 500, sdi12DeployFailed+`chirpstack_unknown"}`)
	radio.set(func(f *sdi12TestRadio) {
		f.getQueueErr, f.queue = nil, []*api.DeviceQueueItem{{Id: sdi12TestQueueID(50)}}
	})
	r.expectCall("POST", base+"recipe/rollback", owner, "", 409, sdi12DeployFailed+`device_queue_not_empty"}`)
	radio.set(func(f *sdi12TestRadio) { f.queue, f.failEnqueueAt = nil, 1 })
	r.expectCall("POST", base+"recipe/rollback", owner, "", 500, sdi12DeployFailed+`chirpstack_unknown"}`)
	if r.effects() != before {
		t.Fatalf("a rollback that queued nothing changed the deployment:\n%s\n%s", before, r.effects())
	}

	radio.set(func(f *sdi12TestRadio) { f.failEnqueueAt = 0 })
	from := len(radio.frames(t, 0))
	status, body := r.call("POST", base+"recipe/rollback", owner, "")
	if status != 202 || !strings.Contains(body, `"status":"queued"`) {
		t.Fatalf("rollback = %d %s", status, body)
	}
	if got, want := strings.Join(radio.frames(t, from), " "), strings.Join(sdi12RecipeHex(t, sdi12TestLayout()), " "); got != want {
		t.Fatalf("rollback frames\n got %s\nwant %s", got, want)
	}
	if got := r.deployment(); got != "queued 16 - 3 0 1" {
		t.Fatalf("after rollback: %s", got)
	}
	r.expect("SELECT sdi12_probe_status||' '||(sdi12_channel_layout_json=compatible_layout_json)||' '||(desired_layout_hash=(SELECT desired_layout_hash FROM sdi12_recipe_deployments)) FROM devices, sdi12_recipe_deployments",
		"manual 1 1")
	calls := radio.calls()
	r.expectCall("POST", base+"recipe/rollback", owner, "", 409, sdi12DeployFailed+`deployment_in_progress"}`)
	if radio.calls() != calls {
		t.Fatal("a rollback in progress reached ChirpStack")
	}
}

// sdi12NonUUIDItem is a ChirpStack queue id that is not a UUID.
func sdi12NonUUIDItem(n int) string { return fmt.Sprintf("synthetic-item-%d", n) }

// sdi12NonUUIDIDs is the stored JSON of items from..to.
func sdi12NonUUIDIDs(from, to int) string {
	var ids []string
	for n := from; n <= to; n++ {
		ids = append(ids, `"`+sdi12NonUUIDItem(n)+`"`)
	}
	return "[" + strings.Join(ids, ",") + "]"
}

// sdi12NonUUIDReply answers the nth item of this call with a padded non-UUID
// id, and with a blank id at call blank (0: never).
func sdi12NonUUIDReply(radio *sdi12TestRadio, blank int) {
	from := len(radio.enqueued)
	radio.queueID = func(n int) string {
		if n-from == blank {
			return "  "
		}
		return " " + sdi12NonUUIDItem(n-from) + "\t"
	}
}

// Apply accepts any trimmed nonempty queue id, as the 0.9 helper does: the
// ids are stored trimmed and the poll matches them. A blank id after accepted
// ones leaves a degraded deployment with those ids.
func TestSDI12RecipeApplyNonUUIDQueueIDs(t *testing.T) {
	t.Setenv("OSI_SCOPED_ACCESS", "0")
	radio := newSDI12TestRadio(t)
	r := sdi12NewRig(t)
	owner := sdi12ProfileTestBearer(t, 1, "owner", 0)
	base := "/api/devices/" + sdi12TestEUI + "/sdi12/"
	r.expectCall("PUT", base+"config", owner, sdi12ConfigBody(t, sdi12TestLayout()), 200, "")

	radio.set(func(f *sdi12TestRadio) { sdi12NonUUIDReply(f, 0) })
	status, body := r.call("POST", base+"recipe/apply", owner, "")
	if status != 202 || !strings.Contains(body, `"status":"queued"`) {
		t.Fatalf("apply = %d %s", status, body)
	}
	if got := r.deployment(); got != "queued 16 - 1 0 1" {
		t.Fatalf("after apply: %s", got)
	}
	r.expect("SELECT queue_item_ids_json FROM sdi12_recipe_deployments", sdi12NonUUIDIDs(1, 16))
	radio.set(func(f *sdi12TestRadio) {
		f.queue = []*api.DeviceQueueItem{{Id: " " + sdi12NonUUIDItem(16) + " ", DevEui: sdi12TestEUI}}
	})
	if err := r.b.sdi12PollDeployments(t.Context()); err != nil || r.deployment() != "queued 16 - 1 0 1" {
		t.Fatalf("pending non-UUID item: %s (%v)", r.deployment(), err)
	}
	radio.set(func(f *sdi12TestRadio) { f.queue = nil })
	if err := r.b.sdi12PollDeployments(t.Context()); err != nil || r.deployment() != "queued 16 - 1 1 1" {
		t.Fatalf("drained: %s (%v)", r.deployment(), err)
	}

	r.exec(`UPDATE sdi12_recipe_deployments SET status='observed_compatible', compatible_recipe_json=desired_recipe_json,
		compatible_layout_json=(SELECT sdi12_channel_layout_json FROM devices), compatible_at='2026-10-28T11:00:00.000Z'`)
	r.expectCall("PUT", base+"config", owner, sdi12ConfigBody(t, sdi12LayoutB()), 200, "")
	from := len(radio.frames(t, 0))
	radio.set(func(f *sdi12TestRadio) { sdi12NonUUIDReply(f, 5) })
	r.expectCall("POST", base+"recipe/apply", owner, "", 500, sdi12DeployFailed+`chirpstack_unknown"}`)
	if got := r.deployment(); got != "degraded 4 chirpstack_unknown 2 0 1" {
		t.Fatalf("blank fifth id: %s", got)
	}
	r.expect("SELECT queue_item_ids_json FROM sdi12_recipe_deployments", sdi12NonUUIDIDs(1, 4))
	if got := len(radio.frames(t, from)); got != 5 {
		t.Fatalf("frames sent up to the blank id: %d", got)
	}
}

// Rollback accepts the same ids: a blank third id leaves a degraded
// deployment with the first two; a full rollback stores all sixteen trimmed.
func TestSDI12RecipeRollbackNonUUIDQueueIDs(t *testing.T) {
	t.Setenv("OSI_SCOPED_ACCESS", "0")
	for _, blank := range []int{3, 0} {
		radio := newSDI12TestRadio(t)
		r := sdi12NewRig(t)
		owner := sdi12ProfileTestBearer(t, 1, "owner", 0)
		base := "/api/devices/" + sdi12TestEUI + "/sdi12/"
		r.expectCall("PUT", base+"config", owner, sdi12ConfigBody(t, sdi12TestLayout()), 200, "")
		r.exec(`UPDATE sdi12_recipe_deployments SET status='observed_compatible', compatible_recipe_json=desired_recipe_json,
			compatible_layout_json=(SELECT sdi12_channel_layout_json FROM devices), compatible_at='2026-10-28T11:00:00.000Z'`)
		r.expectCall("PUT", base+"config", owner, sdi12ConfigBody(t, sdi12LayoutB()), 200, "")

		radio.set(func(f *sdi12TestRadio) { sdi12NonUUIDReply(f, blank) })
		if blank != 0 {
			r.expectCall("POST", base+"recipe/rollback", owner, "", 500, sdi12DeployFailed+`chirpstack_unknown"}`)
			if got := r.deployment(); got != "degraded 2 chirpstack_unknown 3 0 1" {
				t.Fatalf("blank third id: %s", got)
			}
			r.expect("SELECT queue_item_ids_json FROM sdi12_recipe_deployments", sdi12NonUUIDIDs(1, 2))
			continue
		}
		status, body := r.call("POST", base+"recipe/rollback", owner, "")
		if status != 202 || !strings.Contains(body, `"status":"queued"`) {
			t.Fatalf("rollback = %d %s", status, body)
		}
		if got, want := strings.Join(radio.frames(t, 0), " "), strings.Join(sdi12RecipeHex(t, sdi12TestLayout()), " "); got != want {
			t.Fatalf("rollback frames\n got %s\nwant %s", got, want)
		}
		if got := r.deployment(); got != "queued 16 - 3 0 1" {
			t.Fatalf("after rollback: %s", got)
		}
		r.expect("SELECT queue_item_ids_json FROM sdi12_recipe_deployments", sdi12NonUUIDIDs(1, 16))
	}
}

// An invalid layout is refused before any write, and a stored layout that no
// longer validates blocks apply before ChirpStack.
func TestSDI12InvalidLayout(t *testing.T) {
	t.Setenv("OSI_SCOPED_ACCESS", "0")
	radio := newSDI12TestRadio(t)
	r := sdi12NewRig(t)
	owner := sdi12ProfileTestBearer(t, 1, "owner", 0)
	base := "/api/devices/" + sdi12TestEUI + "/sdi12/"
	before := r.effects()
	for _, body := range []string{
		`{"probe_profile":"SENTEK_ENVIROSCAN","address":"0","sensors":[]}`,
		`{"probe_profile":"SENTEK_ENVIROSCAN","address":"00","sensors":[{"channel":1,"response_position":1,"depth_cm":10,"type":"ENVIROSCAN"}]}`,
		`{"probe_profile":"SENTEK_ENVIROSCAN","address":"0","sensors":[{"channel":1,"response_position":1,"depth_cm":10,"type":"ENVIROSCAN"},{"channel":1,"response_position":2,"depth_cm":20,"type":"ENVIROSCAN"}]}`,
		`{"probe_profile":"SENTEK_ENVIROSCAN","address":"0"}`,
		`{"probe_profile":"TENSIOMARK","address":"0","sensors":[]}`,
	} {
		if status, text := r.call("PUT", base+"config", owner, body); status != 400 {
			t.Errorf("%s = %d %s", body, status, text)
		}
	}
	if r.effects() != before {
		t.Fatalf("an invalid layout was written:\n%s\n%s", before, r.effects())
	}

	r.expectCall("PUT", base+"config", owner, sdi12ConfigBody(t, sdi12TestLayout()), 200, "")
	r.exec(`UPDATE devices SET sdi12_channel_layout_json='{"version":1,"address":"0","sensors":[]}'`)
	before = r.effects()
	r.expectCall("POST", base+"recipe/apply", owner, "", 400, sdi12DeployFailed+`invalid_layout"}`)
	if r.effects() != before || radio.calls() != 0 {
		t.Fatal("an invalid stored layout reached the deployment or ChirpStack")
	}
}

// An Identify reply no profile matches stores the identity as unmatched; a
// reply without a pending Identify changes nothing.
func TestSDI12IdentifyReplyUnmatched(t *testing.T) {
	r := sdi12NewRig(t)
	r.exec("UPDATE devices SET sdi12_probe_profile=NULL, sdi12_channel_layout_json=NULL, sdi12_probe_status='pending_identify'")
	r.exec(`INSERT INTO sdi12_identify_attempts(deveui,stage,discovered_address,requested_at,updated_at)
		VALUES (?,'identifying','0','2026-10-28T09:00:00.000Z','2026-10-28T09:00:00.000Z')`, sdi12TestEUI)
	const reply = "013ACME    XEPI  100"
	r.mustSend(sdi12TestEnvelope(1, 100, map[string]any{"datas_sum": reply}, []byte(reply)))
	r.expect("SELECT sdi12_probe_status||' '||COALESCE(sdi12_probe_profile,'null')||' '||sdi12_identity FROM devices", "unmatched null "+reply)
	r.expect("SELECT stage||' '||updated_at FROM sdi12_identify_attempts", "identifying 2026-10-28T10:00:00.123Z")
	before := r.effects()
	r.mustSend(sdi12TestEnvelope(2, 100, map[string]any{"datas_sum": "013SENTEK  XEPI  100"}, []byte("013SENTEK  XEPI  100")))
	r.expect("SELECT sdi12_probe_status||' '||COALESCE(sdi12_probe_profile,'null') FROM devices", "unmatched null")
	if after := r.effects(); strings.Split(after, "\n")[0] != strings.Split(before, "\n")[0] {
		t.Fatalf("a reply without a pending Identify changed the device:\n%s\n%s", before, after)
	}
}

// sdi12LocalBroker accepts the local MQTT connection and answers CONNECT
// and the uplink SUBSCRIBE.
func sdi12LocalBroker(t *testing.T) (*ingest.Service, net.Conn) {
	t.Helper()
	service := ingest.New()
	return service, sdi12StartLocal(t, service)
}

// sdi12StartLocal starts service, with its handlers registered, against a
// loopback stand-in of the local ChirpStack broker and returns the broker's
// end of the connection once the client is subscribed.
func sdi12StartLocal(t *testing.T, service *ingest.Service) net.Conn {
	t.Helper()
	listener, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })
	if err := service.Start(t.Context(), "tcp://"+listener.Addr().String(), "nodered", func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	if err := listener.SetDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	conn, err := listener.AcceptTCP()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	if err := conn.SetDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := packets.ReadPacket(conn); err != nil {
		t.Fatal(err)
	}
	if err := packets.NewControlPacket(packets.Connack).Write(conn); err != nil {
		t.Fatal(err)
	}
	packet, err := packets.ReadPacket(conn)
	subscribe, ok := packet.(*packets.SubscribePacket)
	if err != nil || !ok {
		t.Fatalf("expected SUBSCRIBE: %v %v", packet, err)
	}
	suback := packets.NewControlPacket(packets.Suback).(*packets.SubackPacket)
	suback.MessageID, suback.ReturnCodes = subscribe.MessageID, []byte{1}
	if err := suback.Write(conn); err != nil {
		t.Fatal(err)
	}
	select {
	case <-service.Ready():
	case <-time.After(3 * time.Second):
		t.Fatal("local client never became ready")
	}
	return conn
}

func sdi12ExpectDownlink(t *testing.T, conn net.Conn, data string) {
	t.Helper()
	if err := conn.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	packet, err := packets.ReadPacket(conn)
	publish, ok := packet.(*packets.PublishPacket)
	want := `{"devEui":"a840410000000001","confirmed":false,"fPort":2,"data":"` + data + `"}`
	if err != nil || !ok || publish.TopicName != "application/app-1/device/a840410000000001/command/down" ||
		string(publish.Payload) != want || publish.Qos != 0 || publish.Retain || publish.Dup {
		t.Fatalf("downlink %v (%v), want QoS 0 non-retained %s", packet, err, want)
	}
}

func sdi12ExpectQuiet(t *testing.T, conn net.Conn) {
	t.Helper()
	if err := conn.SetReadDeadline(time.Now().Add(150 * time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	var timeout net.Error
	if packet, err := packets.ReadPacket(conn); !errors.As(err, &timeout) || !timeout.Timeout() {
		t.Fatalf("unexpected packet %v (%v)", packet, err)
	}
}

// The Identify downlinks go to the local ChirpStack broker as QoS 0,
// non-retained PUBLISH on application/<app>/device/<eui>/command/down. With
// the client stopped, Identify still records its attempt and sends nothing,
// as the pinned Node-RED mqtt out drops a publish while disconnected.
func TestSDI12IdentifyDownlink(t *testing.T) {
	t.Setenv("OSI_SCOPED_ACCESS", "0")
	r := sdi12NewRig(t)
	r.exec("UPDATE devices SET sdi12_probe_status=NULL, sdi12_probe_profile=NULL, sdi12_channel_layout_json=NULL, chirpstack_app_id='app-1'")
	service, conn := sdi12LocalBroker(t)
	r.b.ingest = service
	owner := sdi12ProfileTestBearer(t, 1, "owner", 0)
	path := "/api/devices/" + sdi12TestEUI + "/sdi12/identify"

	r.expectCall("POST", path, owner, "", 202, `{"status":"pending_identify"}`)
	sdi12ExpectDownlink(t, conn, "qAI/IQEBAA==") // ?!
	sdi12ExpectQuiet(t, conn)
	r.mustSend(sdi12TestEnvelope(1, 100, map[string]any{"datas_sum": "0\r\n"}, []byte("0\r\n")))
	sdi12ExpectDownlink(t, conn, "qAMwSSEBAQA=") // 0I!
	sdi12ExpectQuiet(t, conn)
	r.expect("SELECT stage||' '||discovered_address FROM sdi12_identify_attempts", "identifying 0")
	// A refused Identify sends nothing.
	r.expectCall("POST", "/api/devices/A840410000000002/sdi12/identify", owner, "", 404, "")
	sdi12ExpectQuiet(t, conn)

	service.Stop()
	if err := conn.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	// Stop closes the connection, with or without a DISCONNECT first.
	if packet, err := packets.ReadPacket(conn); err == nil {
		if _, ok := packet.(*packets.DisconnectPacket); !ok {
			t.Fatalf("stop sent %v, want DISCONNECT", packet)
		}
	} else if !errors.Is(err, io.EOF) {
		t.Fatal(err)
	}
	r.expectCall("POST", path, owner, "", 202, `{"status":"pending_identify"}`)
	r.expect("SELECT stage||' '||COALESCE(discovered_address,'null') FROM sdi12_identify_attempts", "discovering null")
	r.expect("SELECT sdi12_probe_status FROM devices", "pending_identify")
	if err := conn.SetReadDeadline(time.Now().Add(150 * time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	var timeout net.Error
	if packet, err := packets.ReadPacket(conn); !errors.Is(err, io.EOF) && !(errors.As(err, &timeout) && timeout.Timeout()) {
		t.Fatalf("a stopped client sent %v (%v)", packet, err)
	}
}

// The device-config scope guard covers config, Identify, apply and rollback:
// anonymous, other-owner or out-of-scope and read-only callers are refused
// with no database or radio effect; the owner reaches each action.
func TestSDI12CommissioningScope(t *testing.T) {
	for _, mode := range []string{"0", "1"} {
		t.Run("scoped="+mode, func(t *testing.T) {
			t.Setenv("OSI_SCOPED_ACCESS", mode)
			radio := newSDI12TestRadio(t)
			r := sdi12NewRig(t)
			r.exec(`UPDATE users SET role='admin', user_uuid='sdi-owner' WHERE id=1`)
			r.exec(`INSERT INTO users(id,username,password_hash,created_at,role,user_uuid) VALUES
				(2,'other','synthetic-unused','2026-01-01','admin','sdi-other'),
				(3,'viewer','synthetic-unused','2026-01-01','viewer','sdi-viewer')`)
			r.exec(`INSERT INTO irrigation_zones(id,user_id,name,zone_uuid,gateway_device_eui,timezone,sync_version,updated_at)
				VALUES (1,1,'Probe zone','sdi-zone-1','0016C001F1000001','UTC',1,'2026-01-01')`)
			r.exec(`INSERT INTO user_zone_assignments(assignment_uuid,user_uuid,zone_uuid,created_at) VALUES ('sdi-a1','sdi-viewer','sdi-zone-1','2026-01-01')`)
			r.exec(`UPDATE devices SET irrigation_zone_id=1, chirpstack_app_id='app-1'`)
			canonA, _ := sdi12Canonicalize(jsvalue.Str(sdi12TestLayout()))
			canonB, _ := sdi12Canonicalize(jsvalue.Str(sdi12LayoutB()))
			// Layout B is saved and not applied; layout A is the compatible pair.
			reset := func() {
				r.exec("DELETE FROM sdi12_identify_attempts")
				r.exec("DELETE FROM sdi12_recipe_deployments")
				r.exec(`UPDATE devices SET sdi12_probe_profile='SENTEK_ENVIROSCAN', sdi12_probe_status='manual', sdi12_channel_layout_json=?`, sdi12JSON(canonB.layout))
				r.exec(`INSERT INTO sdi12_recipe_deployments(deveui,desired_version,desired_layout_hash,desired_recipe_json,status,
					compatible_recipe_json,compatible_layout_json,compatible_at,updated_at)
					VALUES (?,2,?,?,'not_applied',?,?,'2026-10-28T11:00:00.000Z','2026-10-28T11:00:00.000Z')`,
					sdi12TestEUI, canonB.hash, sdi12JSON(canonB.recipe), sdi12JSON(canonA.recipe), sdi12JSON(canonA.layout))
			}
			callers := map[string]string{
				"anonymous": "",
				"other":     sdi12ProfileTestBearer(t, 2, "other", 0),
				"viewer":    sdi12ProfileTestBearer(t, 3, "viewer", 0),
			}
			refused := map[string]int{"anonymous": 401, "other": 404, "viewer": 404}
			if mode == "1" {
				refused["viewer"] = 403
			}
			owner := sdi12ProfileTestBearer(t, 1, "owner", 0)
			base := "/api/devices/" + sdi12TestEUI + "/sdi12/"
			for _, route := range []struct {
				method, suffix, body string
				status               int
				check                func()
			}{
				{"PUT", "config", sdi12ConfigBody(t, sdi12TestLayout()), 200, func() {
					r.expect("SELECT sdi12_channel_layout_json FROM devices", sdi12JSON(canonA.layout))
					r.expect("SELECT status||' '||desired_version FROM sdi12_recipe_deployments", "not_applied 3")
				}},
				{"POST", "identify", "", 202, func() {
					r.expect("SELECT stage FROM sdi12_identify_attempts", "identifying")
					r.expect("SELECT sdi12_probe_status FROM devices", "pending_identify")
				}},
				{"POST", "recipe/apply", "", 202, func() {
					r.expect("SELECT status||' '||desired_version||' '||desired_layout_hash FROM sdi12_recipe_deployments", "queued 2 "+canonB.hash)
				}},
				{"POST", "recipe/rollback", "", 202, func() {
					r.expect("SELECT status||' '||desired_version||' '||desired_layout_hash FROM sdi12_recipe_deployments", "queued 3 "+canonA.hash)
					r.expect("SELECT sdi12_channel_layout_json FROM devices", sdi12JSON(canonA.layout))
				}},
			} {
				t.Run(route.suffix, func(t *testing.T) {
					reset()
					for name, bearer := range callers {
						want := refused[name]
						if name == "viewer" && strings.HasPrefix(route.suffix, "recipe/") {
							want = 403 // the legacy account check of apply and rollback
						}
						before, calls := r.effects(), radio.calls()
						if status, text := r.call(route.method, base+route.suffix, bearer, route.body); status != want {
							t.Errorf("%s = %d %s, want %d", name, status, text, want)
						}
						if r.effects() != before || radio.calls() != calls {
							t.Errorf("%s refusal had effects:\n%s\n%s (radio calls %d -> %d)", name, before, r.effects(), calls, radio.calls())
						}
					}
					from, calls := len(radio.frames(t, 0)), radio.calls()
					if status, text := r.call(route.method, base+route.suffix, owner, route.body); status != route.status {
						t.Fatalf("owner = %d %s, want %d", status, text, route.status)
					}
					route.check()
					queued := len(radio.frames(t, from))
					if strings.HasPrefix(route.suffix, "recipe/") != (queued == 16 && radio.calls() == calls+17) {
						t.Errorf("owner %s queued %d frames in %d calls", route.suffix, queued, radio.calls()-calls)
					}
				})
			}
		})
	}
}

// sdi12RecipeReset saves layout B unapplied with layout A as the compatible
// pair, so that apply queues version 2 and rollback version 3.
func sdi12RecipeReset(t *testing.T, r *sdi12Rig) {
	t.Helper()
	canonA, _ := sdi12Canonicalize(jsvalue.Str(sdi12TestLayout()))
	canonB, _ := sdi12Canonicalize(jsvalue.Str(sdi12LayoutB()))
	r.exec("DELETE FROM sdi12_recipe_deployments")
	r.exec(`UPDATE devices SET sdi12_probe_profile='SENTEK_ENVIROSCAN', sdi12_probe_status='manual', sdi12_channel_layout_json=? WHERE deveui=?`,
		sdi12JSON(canonB.layout), sdi12TestEUI)
	r.exec(`INSERT INTO sdi12_recipe_deployments(deveui,desired_version,desired_layout_hash,desired_recipe_json,status,
		compatible_recipe_json,compatible_layout_json,compatible_at,updated_at)
		VALUES (?,2,?,?,'not_applied',?,?,'2026-10-28T11:00:00.000Z','2026-10-28T11:00:00.000Z')`,
		sdi12TestEUI, canonB.hash, sdi12JSON(canonB.recipe), sdi12JSON(canonA.recipe), sdi12JSON(canonA.layout))
}

// Legacy mode: apply and rollback check the path, the bearer, the DevEUI, the
// route and the body, then the account (401 without a user_uuid, 403 when
// disabled or a viewer), then the owner's device (404) and its type (409).
// The config route has no account check. A missing account or one with a
// disabled_at timestamp is already refused by the sign-in gate (401); an empty
// disabled_at passes the gate and reaches the route's check.
func TestSDI12RecipeLegacyAccount(t *testing.T) {
	t.Setenv("OSI_SCOPED_ACCESS", "0")
	radio := newSDI12TestRadio(t)
	r := sdi12NewRig(t)
	r.exec(`INSERT INTO users(id,username,password_hash,created_at,role,user_uuid,disabled_at) VALUES
		(2,'nouuid','synthetic-unused','2026-01-01','admin',NULL,NULL),
		(3,'blankuuid','synthetic-unused','2026-01-01','admin','',NULL),
		(4,'disabled','synthetic-unused','2026-01-01','admin','u-disabled','2026-01-02'),
		(5,'blankdisabled','synthetic-unused','2026-01-01','researcher','u-blankdisabled',''),
		(6,'viewer','synthetic-unused','2026-01-01','viewer','u-viewer',NULL),
		(7,'admin','synthetic-unused','2026-01-01','admin','u-admin',NULL)`)
	// The insert trigger fills a blank user_uuid; a later update keeps it blank.
	r.exec(`UPDATE users SET user_uuid=NULL WHERE id=2`)
	r.exec(`UPDATE users SET user_uuid='' WHERE id=3`)
	r.exec(`INSERT INTO devices(deveui,name,type_id,user_id,created_at,updated_at) VALUES
		('A840410000000002','Kiwi','KIWI_SENSOR',1,'2026-01-01','2026-01-01'),
		('A840410000000003','Viewer probe','DRAGINO_SDI12',6,'2026-01-01','2026-01-01')`)
	bearer := func(id float64, name string) string { return sdi12ProfileTestBearer(t, id, name, 0) }
	const (
		unauthorized = `{"message":"Unauthorized"}`
		forbidden    = `{"message":"Forbidden"}`
		notFound     = `{"message":"Device not found"}`
	)
	for _, action := range []string{"recipe/apply", "recipe/rollback"} {
		t.Run(action, func(t *testing.T) {
			sdi12RecipeReset(t, r)
			base := "/api/devices/" + sdi12TestEUI + "/sdi12/" + action
			before, calls := r.effects(), radio.calls()
			for _, c := range []struct {
				name, path, bearer, body string
				status                   int
				response                 string
			}{
				{"route before bearer", "/api/devices/A8404100000000%301/sdi12/" + action, "", "", 404, `{"message":"Device config route not found"}`},
				{"no bearer", base, "", "", 401, unauthorized},
				{"body before account", base, bearer(1, "nouuid"), `{"x":1}`, 400, `{"message":"Apply and Rollback require an empty body"}`},
				{"no account (sign-in gate)", base, bearer(9, "ghost"), "", 401, unauthorized},
				{"username mismatch", base, bearer(1, "nouuid"), "", 401, unauthorized},
				{"null user_uuid", base, bearer(2, "nouuid"), "", 401, unauthorized},
				{"empty user_uuid", base, bearer(3, "blankuuid"), "", 401, unauthorized},
				{"disabled (sign-in gate)", base, bearer(4, "disabled"), "", 401, unauthorized},
				{"empty disabled_at", base, bearer(5, "blankdisabled"), "", 403, forbidden},
				{"viewer before device", base, bearer(6, "viewer"), "", 403, forbidden},
				{"viewer on own device", "/api/devices/A840410000000003/sdi12/" + action, bearer(6, "viewer"), "", 403, forbidden},
				{"viewer on missing device", "/api/devices/A840410000000009/sdi12/" + action, bearer(6, "viewer"), "", 403, forbidden},
				{"admin without the device", base, bearer(7, "admin"), "", 404, notFound},
				{"wrong type", "/api/devices/A840410000000002/sdi12/" + action, bearer(1, "owner"), "", 409, `{"message":"Device is not a DRAGINO_SDI12 soil node"}`},
			} {
				if status, text := r.call("POST", c.path, c.bearer, c.body); status != c.status || text != c.response {
					t.Errorf("%s = %d %s, want %d %s", c.name, status, text, c.status, c.response)
				}
			}
			if r.effects() != before || radio.calls() != calls {
				t.Fatalf("a refusal had effects:\n%s\n%s (radio calls %d -> %d)", before, r.effects(), calls, radio.calls())
			}
			status, text := r.call("POST", base, bearer(1, "owner"), "")
			if status != 202 || !strings.Contains(text, `"status":"queued"`) {
				t.Fatalf("researcher owner = %d %s", status, text)
			}
		})
	}
	// Config is not role-checked: the viewer reaches the owner lookup.
	r.expectCall("PUT", "/api/devices/"+sdi12TestEUI+"/sdi12/config", bearer(6, "viewer"), sdi12ConfigBody(t, sdi12TestLayout()), 404, `{"message":"Device not found"}`)
	r.expectCall("PUT", "/api/devices/A840410000000003/sdi12/config", bearer(6, "viewer"), sdi12ConfigBody(t, sdi12TestLayout()), 200, "")
}

// Scoped mode: an SDI-12 probe in no zone is open for apply and rollback to
// any enabled admin and to its owner when the owner's role may write, as for
// config; Identify keeps the ordinary zone rule.
func TestSDI12RecipeUnzonedScope(t *testing.T) {
	t.Setenv("OSI_SCOPED_ACCESS", "1")
	radio := newSDI12TestRadio(t)
	r := sdi12NewRig(t)
	r.exec(`UPDATE users SET role='researcher', user_uuid='sdi-owner' WHERE id=1`)
	r.exec(`INSERT INTO users(id,username,password_hash,created_at,role,user_uuid,disabled_at) VALUES
		(2,'admin','synthetic-unused','2026-01-01','admin','sdi-admin',NULL),
		(3,'other','synthetic-unused','2026-01-01','researcher','sdi-other',NULL),
		(4,'viewer','synthetic-unused','2026-01-01','viewer','sdi-viewer',NULL),
		(5,'offadmin','synthetic-unused','2026-01-01','admin','sdi-offadmin','2026-01-02')`)
	r.exec(`UPDATE devices SET irrigation_zone_id=NULL, chirpstack_app_id='app-1'`)
	bearer := func(id float64, name string) string { return sdi12ProfileTestBearer(t, id, name, 0) }
	for _, action := range []string{"recipe/apply", "recipe/rollback"} {
		t.Run(action, func(t *testing.T) {
			path := "/api/devices/" + sdi12TestEUI + "/sdi12/" + action
			for _, who := range []struct {
				bearer string
				status int
			}{{"", 401}, {bearer(3, "other"), 404}, {bearer(4, "viewer"), 403}, {bearer(5, "offadmin"), 401}} {
				sdi12RecipeReset(t, r)
				before, calls := r.effects(), radio.calls()
				if status, text := r.call("POST", path, who.bearer, ""); status != who.status {
					t.Errorf("refused caller = %d %s, want %d", status, text, who.status)
				}
				if r.effects() != before || radio.calls() != calls {
					t.Errorf("a refusal had effects")
				}
			}
			for _, who := range []string{bearer(1, "owner"), bearer(2, "admin")} {
				sdi12RecipeReset(t, r)
				if status, text := r.call("POST", path, who, ""); status != 202 || !strings.Contains(text, `"status":"queued"`) {
					t.Errorf("unzoned access = %d %s, want 202", status, text)
				}
			}
		})
	}
	sdi12RecipeReset(t, r)
	r.expectCall("POST", "/api/devices/"+sdi12TestEUI+"/sdi12/identify", bearer(1, "owner"), "", 404, `{"message":"Device not found"}`)
	r.expectCall("PUT", "/api/devices/"+sdi12TestEUI+"/sdi12/config", bearer(1, "owner"), sdi12ConfigBody(t, sdi12TestLayout()), 200, "")
}
