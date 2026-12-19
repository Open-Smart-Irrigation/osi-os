package main

// Item 5: REGISTER_DEVICE and SYNC_LINKED_AUTH from a stock poll, through
// cs-reg-cloud-fn's writers, Build Special Command ACK and Queue REST
// Command ACK. Synthetic only: a disposable database, recorded notices and
// a ChirpStack device service on 127.0.0.1.

import (
	"context"
	"net"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/chirpstack/chirpstack/api/go/v4/api"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"
)

const linkedUser = `INSERT INTO users(id,username,password_hash,created_at,user_uuid,cloud_user_id,server_username,server_offline_verifier,server_offline_verifier_version)
VALUES(50,'linked-farmer','x','a','u-linked',7,'farmer@example.org','old-verifier',1)`

const linkedRow = `SELECT json_array(server_username,server_offline_verifier,server_offline_verifier_version,auth_mode,cloud_user_id,last_auth_sync_status) FROM users WHERE id=50`

func linkedItem(id, version int, verifier string) string {
	return `{"commandId":` + strconv.Itoa(id) + `,"commandType":"SYNC_LINKED_AUTH","eventUuid":"la` + strconv.Itoa(id) + `","aggregateType":"USER","payload":{"localUserUuid":"u-linked","offlineVerifier":"` + verifier + `","offlineVerifierVersion":` + strconv.Itoa(version) + `,"serverUsername":"farmer@example.org","cloudUserId":7}}`
}

func specialAck(id, kind, key, result, status, reason string, version string) string {
	quoted := func(v string) string {
		if v == "" {
			return "null"
		}
		return `"` + v + `"`
	}
	event := map[string]string{"SYNC_LINKED_AUTH": "la", "REGISTER_DEVICE": "rd"}[kind] + id
	aggregate := map[string]string{"SYNC_LINKED_AUTH": `"USER"`, "REGISTER_DEVICE": `"DEVICE"`}[kind]
	return `{"commandId":` + id + `,"eventUuid":"` + event + `","aggregateType":` + aggregate + `,"aggregateKey":"` + key + `","commandType":"` + kind +
		`","status":"` + status + `","result":"` + result + `","appliedAt":"2026-01-02T12:00:00.000Z","requestedSyncVersion":` + version + `,"appliedSyncVersion":` + version +
		`,"duplicate":false,"reason":` + quoted(reason) + `,"detail":` + quoted(reason) + `}`
}

// SYNC_LINKED_AUTH stores the new verifier and answers APPLIED; a
// redelivery replays the answer without writing; an older version is
// STALE_IGNORED; an incomplete payload is FAILED_RETRYABLE (its text names
// neither invalid nor unsupported); an account change before the write
// stops it unanswered.
func TestSyncPendingStockLinkedAuth(t *testing.T) {
	d := newDispatchJobs(t)
	historyRun(t, d.b, linkedUser)
	key := "0016C001F1000001:u-linked"
	published := stockPoll(d.cycleRig, linkedItem(80, 2, "new-verifier"))
	applied := specialAck("80", "SYNC_LINKED_AUTH", key, "APPLIED", "ACKED", "", "2")
	d.check(pendingAck("80"), applied)
	d.check(linkedRow, `["farmer@example.org","new-verifier",2,"server",7,"up_to_date"]`)
	if len(published) != 1 || published[0] != "devices/"+jwrTestGateway+"/command_ack "+applied {
		t.Fatal(published)
	}

	historyRun(t, d.b, "UPDATE users SET server_offline_verifier='edited' WHERE id=50", "DELETE FROM command_ack_outbox")
	again := stockPoll(d.cycleRig, linkedItem(80, 2, "new-verifier"))
	d.check("SELECT server_offline_verifier FROM users WHERE id=50", "edited")
	if len(again) != 1 || again[0] != published[0] {
		t.Fatal(again)
	}

	stockPoll(d.cycleRig, linkedItem(81, 1, "older"))
	d.check(pendingAck("81"), specialAck("81", "SYNC_LINKED_AUTH", key, "APPLIED", "ACKED", "", "1"))
	d.check("SELECT server_offline_verifier||' '||last_auth_sync_status FROM users WHERE id=50", "edited stale_ignored")

	stockPoll(d.cycleRig, strings.Replace(linkedItem(82, 3, "x"), `"serverUsername":"farmer@example.org",`, "", 1))
	d.check(pendingAck("82"), specialAck("82", "SYNC_LINKED_AUTH", key, "FAILED_RETRYABLE", "FAILED_RETRYABLE", "SYNC_LINKED_AUTH payload is incomplete", "3"))

	poll := d.poll(cycleAnswer(200, "["+flagItem+","+linkedItem(83, 4, "after-relink")+"]"))
	d.b.cloudJobs.publish = func(topic string, payload []byte) error {
		if strings.Contains(string(payload), `"UPSERT_DEVICE_FLAGS"`) {
			d.b.fences.accountCommitted()
		}
		return nil
	}
	if err := d.b.dispatchPolled(t.Context(), poll, d.commandClock); err != nil {
		t.Fatal(err)
	}
	d.check("SELECT server_offline_verifier_version FROM users WHERE id=50", "2")
	d.check("SELECT count(*) FROM applied_commands WHERE command_id='83'", "0")
	d.check("SELECT count(*) FROM command_ack_outbox WHERE command_id='83'", "0")
}

// registryRadio is a ChirpStack device service on 127.0.0.1 holding
// devices and keys in memory.
type registryRadio struct {
	api.UnimplementedDeviceServiceServer
	mu      sync.Mutex
	devices map[string]*api.Device
	keys    map[string]*api.DeviceKeys
	calls   []string
	// afterKeys runs inside CreateKeys, before the reply.
	afterKeys func()
}

func (r *registryRadio) record(call string) {
	r.mu.Lock()
	r.calls = append(r.calls, call)
	r.mu.Unlock()
}

func (r *registryRadio) took() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := r.calls
	r.calls = nil
	return out
}

func (r *registryRadio) Get(_ context.Context, q *api.GetDeviceRequest) (*api.GetDeviceResponse, error) {
	r.record("get " + q.GetDevEui())
	r.mu.Lock()
	defer r.mu.Unlock()
	if device, ok := r.devices[q.GetDevEui()]; ok {
		return &api.GetDeviceResponse{Device: device}, nil
	}
	return nil, status.Error(codes.NotFound, "not found")
}

func (r *registryRadio) Create(_ context.Context, q *api.CreateDeviceRequest) (*emptypb.Empty, error) {
	r.record("create " + q.GetDevice().GetDevEui() + " " + q.GetDevice().GetApplicationId() + " " + q.GetDevice().GetDeviceProfileId())
	r.mu.Lock()
	defer r.mu.Unlock()
	r.devices[q.GetDevice().GetDevEui()] = q.GetDevice()
	return &emptypb.Empty{}, nil
}

func (r *registryRadio) GetKeys(_ context.Context, q *api.GetDeviceKeysRequest) (*api.GetDeviceKeysResponse, error) {
	r.record("getKeys " + q.GetDevEui())
	r.mu.Lock()
	defer r.mu.Unlock()
	if keys, ok := r.keys[q.GetDevEui()]; ok {
		return &api.GetDeviceKeysResponse{DeviceKeys: keys}, nil
	}
	return nil, status.Error(codes.NotFound, "not found")
}

func (r *registryRadio) CreateKeys(_ context.Context, q *api.CreateDeviceKeysRequest) (*emptypb.Empty, error) {
	r.record("createKeys " + q.GetDeviceKeys().GetDevEui())
	r.mu.Lock()
	r.keys[q.GetDeviceKeys().GetDevEui()] = q.GetDeviceKeys()
	hook := r.afterKeys
	r.mu.Unlock()
	if hook != nil {
		hook()
	}
	return &emptypb.Empty{}, nil
}

func (r *registryRadio) Delete(_ context.Context, q *api.DeleteDeviceRequest) (*emptypb.Empty, error) {
	r.record("delete " + q.GetDevEui())
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.devices, q.GetDevEui())
	delete(r.keys, q.GetDevEui())
	return &emptypb.Empty{}, nil
}

func startRegistryRadio(t *testing.T) *registryRadio {
	t.Helper()
	r := &registryRadio{devices: map[string]*api.Device{}, keys: map[string]*api.DeviceKeys{}}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := grpc.NewServer()
	api.RegisterDeviceServiceServer(server, r)
	go server.Serve(listener)
	t.Cleanup(server.Stop)
	t.Setenv("CHIRPSTACK_API_URL", "http://"+listener.Addr().String())
	t.Setenv("CHIRPSTACK_API_KEY", "fixture-radio")
	t.Setenv("CHIRPSTACK_APP_SENSORS", "fixture-sensors")
	t.Setenv("CHIRPSTACK_PROFILE_KIWI", "fixture-kiwi")
	t.Setenv("OSI_CHIRPSTACK_GRPC_DEADLINE_MS", "")
	t.Setenv("OSI_SCOPED_ACCESS", "")
	t.Setenv("DEVICE_EUI", jwrTestGateway)
	return r
}

const registerKey = "00112233445566778899AABBCCDDEEFF"

func registerItem(id int, eui, extra string) string {
	return `{"commandId":` + strconv.Itoa(id) + `,"commandType":"REGISTER_DEVICE","eventUuid":"rd` + strconv.Itoa(id) + `","aggregateType":"DEVICE","payload":{"devEui":"` + eui +
		`","deviceType":"KIWI_SENSOR","appKey":"` + registerKey + `","userUuid":"u-linked","name":"Kiwi one"` + extra + `}}`
}

const registeredRow = `SELECT json_array(name,type_id,user_id,gateway_device_eui,chirpstack_app_id,deleted_at) FROM devices WHERE deveui=`

// REGISTER_DEVICE provisions ChirpStack and claims the device for the
// mapped principal, then answers APPLIED. A redelivery replays the answer
// and calls nothing. Validation failures whose text says invalid or
// unsupported are REJECTED_PERMANENT and touch nothing; an unknown
// principal is a retryable claim failure.
func TestSyncPendingStockRegister(t *testing.T) {
	d := newDispatchJobs(t)
	radio := startRegistryRadio(t)
	historyRun(t, d.b, linkedUser)
	const eui = "A840410000000009"
	published := stockPoll(d.cycleRig, registerItem(90, strings.ToLower(eui), ""))
	applied := specialAck("90", "REGISTER_DEVICE", eui, "APPLIED", "ACKED", "", "null")
	d.check(pendingAck("90"), applied)
	d.check(registeredRow+"'"+eui+"'", `["Kiwi one","KIWI_SENSOR",50,"`+jwrTestGateway+`","fixture-sensors",null]`)
	if calls := strings.Join(radio.took(), "|"); calls != "get "+eui+"|create "+eui+" fixture-sensors fixture-kiwi|getKeys "+eui+"|createKeys "+eui {
		t.Fatal(calls)
	}
	if len(published) != 1 || published[0] != "devices/"+jwrTestGateway+"/command_ack "+applied {
		t.Fatal(published)
	}

	historyRun(t, d.b, "DELETE FROM command_ack_outbox")
	again := stockPoll(d.cycleRig, registerItem(90, eui, ""))
	if calls := radio.took(); len(calls) != 0 || len(again) != 1 || again[0] != published[0] {
		t.Fatal(calls, again)
	}

	for _, tc := range []struct {
		id                     int
		item                   string
		result, status, reason string
	}{
		{91, strings.Replace(registerItem(91, "A84041000000000A", ""), registerKey, "ZZ", 1), "REJECTED_PERMANENT", "NACKED", "Missing or invalid AppKey in REGISTER_DEVICE command"},
		{92, strings.Replace(registerItem(92, "A84041000000000B", ""), "KIWI_SENSOR", "UNKNOWN_KIND", 1), "REJECTED_PERMANENT", "NACKED", "Unsupported device type or missing ChirpStack application/profile mapping"},
		{93, strings.Replace(registerItem(93, "A84041000000000C", ""), "u-linked", "u-unknown", 1), "FAILED_RETRYABLE", "FAILED_RETRYABLE", "REGISTER_DEVICE principal is not mapped to a local user"},
	} {
		stockPoll(d.cycleRig, tc.item)
		key := map[int]string{91: "A84041000000000A", 92: "A84041000000000B", 93: "A84041000000000C"}[tc.id]
		d.check(pendingAck(strconv.Itoa(tc.id)), specialAck(strconv.Itoa(tc.id), "REGISTER_DEVICE", key, tc.result, tc.status, tc.reason, "null"))
		d.check("SELECT count(*) FROM devices WHERE deveui='"+key+"'", "0")
	}
	if calls := radio.took(); len(calls) != 0 {
		t.Fatal(calls)
	}
}

// An account change while ChirpStack provisions: the claim transaction
// refuses, the device this command created in ChirpStack is deleted, and
// nothing is stored or answered. A change in progress before provisioning
// stops the command before ChirpStack is called.
func TestSyncPendingRegisterPeerChange(t *testing.T) {
	d := newDispatchJobs(t)
	radio := startRegistryRadio(t)
	historyRun(t, d.b, linkedUser)
	const eui = "A84041000000000D"
	radio.afterKeys = func() { d.b.fences.accountCommitted() }
	published := stockPoll(d.cycleRig, registerItem(94, eui, ""))
	if calls := strings.Join(radio.took(), "|"); calls != "get "+eui+"|create "+eui+" fixture-sensors fixture-kiwi|getKeys "+eui+"|createKeys "+eui+"|delete "+eui {
		t.Fatal(calls)
	}
	d.check("SELECT count(*) FROM devices WHERE deveui='"+eui+"'", "0")
	d.check("SELECT count(*) FROM applied_commands", "0")
	d.check("SELECT count(*) FROM command_ack_outbox", "0")
	if len(published) != 0 {
		t.Fatal(published)
	}

	radio.afterKeys = nil
	d.b.accountChanges = &accountChanges{}
	d.b.accountChanges.active.Store(true)
	stockPoll(d.cycleRig, registerItem(95, eui, ""))
	if calls := radio.took(); len(calls) != 0 {
		t.Fatal(calls)
	}
	d.check("SELECT count(*) FROM command_ack_outbox", "0")
}
