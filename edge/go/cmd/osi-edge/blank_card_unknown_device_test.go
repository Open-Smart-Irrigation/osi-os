package main

// CTO point 4 of the 1.0 relink assessment: a blank 1.0 card (the shipped
// seed, one linked account, no devices and no zones) receives commands that
// were queued for the gateway's old card. The rig is synthetic: a disposable
// copy of the seed, a loopback ChirpStack device service that would accept
// every frame, a loopback stand-in of the local broker and recorded notices.
//
// Each command is delivered through the production poll and dispatcher in
// both wire shapes the server has. Both protocols send the same fields
// (EdgeSyncService.PendingCommandResponse); a protocol 1 delivery has no
// lease. The "without effect key" shapes are rows from before those keys.

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math/big"
	"net"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/chirpstack/chirpstack/api/go/v4/api"
	"github.com/eclipse/paho.mqtt.golang/packets"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"

	"osi-edge/internal/jsvalue"
)

const (
	blankLeased = "protocol 2"
	blankUnheld = "protocol 1"
	blankOld    = "protocol 1 without effect key"
	// The Go edge always polls with protocol 2, so an old row arrives leased.
	blankOldLeased = "protocol 2 without effect key"

	blankSchedule = "55555555-5555-4555-8555-555555555555"
)

type blankCard struct {
	*cycleRig
	local     net.Conn
	published []string

	mu     sync.Mutex
	calls  []string // every ChirpStack call, with its frame for an enqueue
	refuse error    // the enqueue answer, nil to accept
}

func newBlankCard(t *testing.T, scoped string) *blankCard {
	t.Helper()
	cfEnv(t)
	t.Setenv("OSI_EDGE_DATA_ROOT", t.TempDir())
	b, admin := jwrTestBackend(t, scoped,
		"UPDATE users SET role='admin',user_uuid='"+grantAdmin+"',auth_mode='server',server_url='https://cloud.invalid/',server_sync_token='synthetic-stored-token' WHERE id=1",
		"UPDATE scoped_access_emit SET enabled="+scoped+" WHERE id=1",
		`INSERT INTO installation_identity(singleton_id,installation_uuid,current_gateway_device_eui,created_at,updated_at) VALUES(1,'`+grantAdmin+`','`+jwrTestGateway+`','a','a')`,
		`INSERT INTO sync_link_state(peer_node,linked,server_url,cloud_user_id,gateway_device_eui,installation_uuid,updated_at)
 VALUES('cloud',1,'https://cloud.invalid','42','`+jwrTestGateway+`','`+grantAdmin+`','a')`)
	h := &cycleRig{grantFixture{b: b, admin: admin}, t, time.Date(2026, 1, 1, 12, 2, 0, 0, time.UTC)}
	ownerAccount(t, h, "42", ownerLinked)
	c := &blankCard{cycleRig: h}

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := grpc.NewServer(grpc.UnknownServiceHandler(func(_ any, stream grpc.ServerStream) error {
		method, _ := grpc.MethodFromServerStream(stream)
		c.called(method)
		return status.Error(codes.Unimplemented, "synthetic")
	}), grpc.UnaryInterceptor(func(ctx context.Context, request any, info *grpc.UnaryServerInfo, next grpc.UnaryHandler) (any, error) {
		call := info.FullMethod[strings.LastIndexByte(info.FullMethod, '/')+1:]
		if e, ok := request.(*api.EnqueueDeviceQueueItemRequest); ok {
			call += fmt.Sprintf(" %s port %d % x", e.GetQueueItem().GetDevEui(), e.GetQueueItem().GetFPort(), e.GetQueueItem().GetData())
		}
		c.called(call)
		return next(ctx, request)
	}))
	api.RegisterDeviceServiceServer(server, &testValveRadio{enqueue: func(context.Context, *api.EnqueueDeviceQueueItemRequest) (*api.EnqueueDeviceQueueItemResponse, error) {
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.refuse != nil {
			return nil, c.refuse
		}
		return &api.EnqueueDeviceQueueItemResponse{Id: "6f1d1c2e-4b6a-4f7e-9c3a-2b1d0e9f8a7c"}, nil
	}})
	go server.Serve(listener)
	t.Cleanup(server.Stop)
	for name, value := range map[string]string{
		"CHIRPSTACK_API_URL": "http://" + listener.Addr().String(), "CHIRPSTACK_API_KEY": "fixture-radio",
		"CHIRPSTACK_APP_ACTUATORS": "fixture-actuators", "CHIRPSTACK_APP_SENSORS": sensorApp,
		"OSI_CHIRPSTACK_GRPC_DEADLINE_MS": "", "LSN50_COMMAND_FPORT": "", "DEVICE_MQTT_PASSWORD": "fixture-broker",
	} {
		t.Setenv(name, value)
	}
	service, conn := sdi12LocalBroker(t)
	t.Cleanup(service.Stop)
	b.ingest, c.local = service, conn
	b.cloudJobs = &cloudJobs{clock: h.commandClock, publish: func(topic string, payload []byte) error {
		c.published = append(c.published, topic+" "+string(payload))
		return nil
	}}
	h.check("SELECT (SELECT count(*) FROM devices)||' '||(SELECT count(*) FROM irrigation_zones)||' '||(SELECT count(*) FROM sync_link_state WHERE linked=1)", "0 0 1")
	return c
}

func (c *blankCard) called(call string) {
	c.mu.Lock()
	c.calls = append(c.calls, call)
	c.mu.Unlock()
}

func (c *blankCard) radio() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.calls)
}

// downlinks returns the frames published to the local broker so far. A
// marker published last ends the read, so nothing waits for a timeout.
func (c *blankCard) downlinks() (found []string) {
	c.t.Helper()
	const marker = "blank-card/end"
	if err := c.b.ingest.Publish(marker, []byte("end")); err != nil {
		c.t.Fatal(err)
	}
	if err := c.local.SetReadDeadline(time.Now().Add(10 * time.Second)); err != nil {
		c.t.Fatal(err)
	}
	for {
		packet, err := packets.ReadPacket(c.local)
		if err != nil {
			c.t.Fatal(err)
		}
		if p, ok := packet.(*packets.PublishPacket); ok {
			if p.TopicName == marker {
				return found
			}
			found = append(found, p.TopicName+" "+string(p.Payload))
		}
	}
}

// contents is every row of every table except the two that hold the answer.
func (c *blankCard) contents() map[string]string {
	c.t.Helper()
	ctx := context.Background()
	tables, err := queryValues(ctx, c.b.db, "SELECT name FROM sqlite_master WHERE type='table' AND name NOT LIKE 'sqlite_%' AND name NOT IN ('applied_commands','command_ack_outbox')")
	if err != nil {
		c.t.Fatal(err)
	}
	all := map[string]string{}
	for _, table := range tables {
		name := table.Get("name").MustString()
		rows, err := queryValues(ctx, c.b.db, `SELECT * FROM "`+name+`"`)
		if err != nil {
			c.t.Fatal(name, err)
		}
		var text []string
		for _, row := range rows {
			text = append(text, rainJSON(row))
		}
		all[name] = strings.Join(text, "\n")
	}
	return all
}

func changedTables(before, after map[string]string) (names []string) {
	for _, name := range slices.Sorted(maps.Keys(after)) {
		if before[name] != after[name] {
			names = append(names, name)
		}
	}
	return names
}

func (c *blankCard) deliver(raw string) {
	c.t.Helper()
	poll := c.poll(cycleAnswer(200, `{"protocol":"2","commands":[`+raw+`]}`))
	if len(poll.normal) != 1 || poll.peer.gateway != jwrTestGateway {
		c.t.Fatal("unverified poll")
	}
	if err := c.b.dispatchPolled(c.t.Context(), poll, c.commandClock); err != nil {
		c.t.Fatal(err)
	}
}

// blankLease is the lease part of a delivery, null under protocol 1.
func blankLease(shape string) string {
	if strings.HasPrefix(shape, blankLeased) {
		return `"leaseGrantedAt":"2026-01-01T12:01:00.000Z","leaseExpiresAt":"2026-01-01T12:06:00.000Z","leasedToGateway":"` + jwrTestGateway + `","status":"LEASED"`
	}
	return `"leaseGrantedAt":null,"leaseExpiresAt":null,"leasedToGateway":null,"status":"SENT"`
}

// blankItem is one server delivery (PendingCommandResponse).
func blankItem(shape, kind, key, payload string) string {
	expires, keyed := "null", "null"
	if key != "" && shape != blankOld && shape != blankOldLeased {
		keyed = `"` + key + `"`
		payload += `,"effect_key":"` + key + `"`
		if !strings.HasPrefix(key, "config:") {
			expires = `"` + ownerExpiry + `"`
		}
	}
	return fmt.Sprintf(`{"commandId":9,"eventUuid":%q,"commandType":%q,"aggregateType":"DEVICE","aggregateKey":%q,"appliedSyncVersion":7,"actorUserUuid":%q,"payload":{%s},"effectKey":%s,"expiresAt":%s,"createdAt":"2026-01-01T11:59:00.000Z",%s}`,
		ownerEvent, kind, dispatchDevice, grantAdmin, payload, keyed, expires, blankLease(shape))
}

// answer is the queued ACK as "RESULT reason". A writer that only sends the
// notice reads "notice RESULT", and no answer at all reads "".
func (c *blankCard) answer() string {
	c.t.Helper()
	rows, err := queryValues(context.Background(), c.b.db, "SELECT json_extract(payload_json,'$.result')||' '||coalesce(json_extract(payload_json,'$.reason'),json_extract(payload_json,'$.error'),json_extract(payload_json,'$.code'),'') answer FROM command_ack_outbox")
	if err != nil || len(rows) > 1 {
		c.t.Fatal("answers", len(rows), err)
	}
	if len(rows) == 1 {
		return strings.TrimSpace(rows[0].Get("answer").MustString())
	}
	for _, notice := range c.published {
		topic, body, _ := strings.Cut(notice, " ")
		if v, err := jsvalue.Parse([]byte(body)); err == nil && strings.HasSuffix(topic, "/command_ack") {
			return strings.TrimSpace("notice " + v.Get("result").MustString() + " " + jsOr(v.Get("reason"), jsvalue.Str("")).MustString())
		}
	}
	return ""
}

// untouched fails when the delivery sent anything or left a row anywhere
// but in the command ledger and the ACK queue.
func (c *blankCard) untouched(before map[string]string) {
	c.t.Helper()
	for _, table := range []string{"valve_schedules", "devices", "actuator_log", "valve_schedule_pushes", "irrigation_occurrences", "valve_actuation_expectations", "valve_settings"} {
		if rows := jwrDB(c.t, c.b, "SELECT count(*) FROM "+table); rows != "0" {
			c.t.Errorf("%s holds %s rows", table, rows)
		}
	}
	if changed := changedTables(before, c.contents()); len(changed) != 0 {
		c.t.Errorf("changed tables: %v", changed)
	}
	if calls := c.radio(); len(calls) != 0 {
		c.t.Errorf("ChirpStack calls: %v", calls)
	}
	if frames := c.downlinks(); len(frames) != 0 {
		c.t.Errorf("sensor downlinks: %v", frames)
	}
}

// blankCase is one command for a device or zone the card does not know. The
// answers are per delivery shape; keyed kinds are also delivered as rows
// from before the effect keys, answered with old.
type blankCase struct {
	name, kind, key, payload string
	leased, unheld, old      string
}

func (x blankCase) run(t *testing.T, check func(c *blankCard, want string)) {
	shapes := []struct{ name, want string }{{blankLeased, x.leased}, {blankUnheld, x.unheld}}
	if x.key != "" {
		shapes = append(shapes, struct{ name, want string }{blankOldLeased, x.old}, struct{ name, want string }{blankOld, x.old})
	}
	for _, scoped := range []string{"0", "1"} {
		for _, shape := range shapes {
			t.Run(x.name+"/scoped="+scoped+"/"+shape.name, func(t *testing.T) {
				c := newBlankCard(t, scoped)
				before := c.contents()
				c.deliver(blankItem(shape.name, x.kind, x.key, x.payload))
				if check != nil {
					check(c, shape.want)
					return
				}
				if got := c.answer(); got != shape.want {
					t.Errorf("answer %q, want %q", got, shape.want)
				}
				c.untouched(before)
			})
		}
	}
}

func blankAction(setting string) string {
	return "action:" + dispatchDevice + ":" + setting + ":" + ownerEvent
}

func blankConfig(kind string) string {
	version, _ := new(big.Int).SetString(strings.ReplaceAll(ownerEvent, "-", ""), 16)
	return "config:" + dispatchDevice + ":" + boundSetting(kind) + ":" + version.String()
}

const (
	blankSnake = `"device_eui":"` + dispatchDevice + `"`
	blankCamel = `"deviceEui":"` + dispatchDevice + `"`
	blankZone  = `"zoneUuid":"` + jwrZoneA + `"`
	blankHere  = `,"gatewayDeviceEui":"` + jwrTestGateway + `"`
	blankActor = `,"actor_user_uuid":"` + grantAdmin + `"`

	blankNoDevice = "REJECTED_PERMANENT device_not_found"
	blankNoZone   = "REJECTED_PERMANENT zone_not_found"
	blankNoPolicy = "REJECTED_PERMANENT irrigation zone was not found"
	blankUnknown  = "REJECTED_PERMANENT unknown_command_type"
	blankLater    = "FAILED_RETRYABLE not_found"
)

// Commands that are refused, or stopped without an answer, before any row
// or frame. An empty answer is a delivery the bound guard stops: no effect,
// and nothing tells the cloud.
func TestBlankCardRefusesUnknownDevice(t *testing.T) {
	for _, x := range []blankCase{
		{"VALVE_COMMAND close", "VALVE_COMMAND", manualCloudKey, blankSnake + `,"action":"CLOSE"`,
			"REJECTED_PERMANENT valve_action_not_allowed", "REJECTED_PERMANENT valve_action_not_allowed", "REJECTED_PERMANENT valve_action_not_allowed"},
		{"VALVE_COMMAND open without duration", "VALVE_COMMAND", manualCloudKey, blankSnake + `,"action":"OPEN_FOR_DURATION"`,
			"REJECTED_PERMANENT missing_or_invalid_duration", "REJECTED_PERMANENT missing_or_invalid_duration", "REJECTED_PERMANENT missing_or_invalid_duration"},
		{"OPEN", "OPEN", manualCloudKey, blankSnake,
			"REJECTED_PERMANENT indefinite_open_not_allowed", "REJECTED_PERMANENT indefinite_open_not_allowed", "REJECTED_PERMANENT indefinite_open_not_allowed"},
		{"UC512_OPEN_FOR_DURATION", "UC512_OPEN_FOR_DURATION", manualCloudKey, blankSnake + `,"duration_seconds":300`,
			"REJECTED_PERMANENT no_dispatcher_on_gateway", "REJECTED_PERMANENT no_dispatcher_on_gateway", "REJECTED_PERMANENT no_dispatcher_on_gateway"},
		{"CANCEL_VALVE_ACTUATION", "CANCEL_VALVE_ACTUATION", manualCloudKey, blankSnake, blankLater, "", ""},
		{"CANCEL_VALVE_COMMAND", "CANCEL_VALVE_COMMAND", "", blankSnake, blankUnknown, blankUnknown, ""},
		{"UPSERT_VALVE_SCHEDULE weekly", "UPSERT_VALVE_SCHEDULE", "", blankSnake + blankWeekly, blankNoDevice, blankNoDevice, ""},
		{"UPSERT_VALVE_SCHEDULE once", "UPSERT_VALVE_SCHEDULE", "", blankSnake + `,"schedule_uuid":"` + blankSchedule + `","kind":"ONCE","fire_at":"2026-01-01T13:00:00Z","duration_minutes":10,"timezone":"Africa/Kampala","enabled":true`, blankNoDevice, blankNoDevice, ""},
		{"UPSERT_VALVE_SCHEDULE deleted", "UPSERT_VALVE_SCHEDULE", "", blankSnake + `,"schedule_uuid":"` + blankSchedule + `","deleted_at":"2026-01-01T11:00:00Z"`, blankNoDevice, blankNoDevice, ""},
		{"DELETE_VALVE_SCHEDULE", "DELETE_VALVE_SCHEDULE", "", blankSnake + `,"schedule_uuid":"` + blankSchedule + `"`, blankNoDevice, blankNoDevice, ""},
		{"RESEND_VALVE_PLAN", "RESEND_VALVE_PLAN", "", blankSnake, blankNoDevice, blankNoDevice, ""},
		{"SET_VALVE_SCHEDULER_STATUS", "SET_VALVE_SCHEDULER_STATUS", "", blankSnake + `,"status":"ACTIVE"`, blankNoDevice, blankNoDevice, ""},
		{"UPSERT_VALVE_SETTINGS", "UPSERT_VALVE_SETTINGS", "", blankSnake + `,"strega_generation":"GEN2"`, blankNoDevice, blankNoDevice, ""},
		{"UPDATE_DEVICE_SETTINGS", "UPDATE_DEVICE_SETTINGS", "", blankSnake, blankUnknown, blankUnknown, ""},
		{"UPSERT_POLICY", "UPSERT_POLICY", "", blankSnake, blankUnknown, blankUnknown, ""},
		{"SET_STREGA_INTERVAL", "SET_STREGA_INTERVAL", blankConfig("SET_STREGA_INTERVAL"), blankCamel + `,"closedIntervalMinutes":10,"openIntervalMinutes":2`, blankNoDevice, "", ""},
		{"SET_STREGA_MAGNET_MODE", "SET_STREGA_MAGNET_MODE", blankConfig("SET_STREGA_MAGNET_MODE"), blankCamel + `,"enabled":true`, blankNoDevice, "", ""},
		{"SET_STREGA_PARTIAL_OPENING", stregaPartialKind, blankAction("partial_opening"), blankCamel + `,"action":"OPEN","percentage":50`, blankNoDevice, "", ""},
		{"SET_STREGA_FLUSHING", stregaFlushingKind, blankAction("flushing"), blankCamel + `,"returnPosition":"CLOSE","percentage":50`, blankNoDevice, "", ""},
		{"SET_STREGA_MODEL", "SET_STREGA_MODEL", blankConfig("SET_STREGA_MODEL"), blankCamel + `,"stregaModel":"MOTORIZED"`, blankNoDevice, "", ""},
		{"SET_SDI12_IDENTIFY", sdi12IdentifyKind, "", blankCamel, blankNoDevice, blankNoDevice, ""},
		{"UPSERT_DEVICE_FLAGS", deviceFlagsKind, "", blankCamel + `,"tempEnabled":true`, blankNoDevice, blankNoDevice, ""},
		{"REBOOT_DEVICE", "REBOOT_DEVICE", "", blankCamel, "", "", ""},
		{"UNCLAIM_DEVICE", "UNCLAIM_DEVICE", "", blankCamel + blankHere, blankNoDevice, blankNoDevice, ""},
		{"ASSIGN_DEVICE_TO_ZONE", "ASSIGN_DEVICE_TO_ZONE", "", blankCamel + "," + blankZone + blankHere, blankNoDevice, blankNoDevice, ""},
		{"REMOVE_DEVICE_FROM_ZONE", "REMOVE_DEVICE_FROM_ZONE", "", blankCamel + "," + blankZone + blankHere, blankNoDevice, blankNoDevice, ""},
		{"UPDATE_SCHEDULE", "UPDATE_SCHEDULE", "", blankZone + `,"thresholdKpa":40,"enabled":true`, blankNoZone, blankNoZone, ""},
		{"UPSERT_SCHEDULE", "UPSERT_SCHEDULE", "", blankZone + `,"thresholdKpa":40,"enabled":true`, blankNoZone, blankNoZone, ""},
		{"UPSERT_IRRIGATION_POLICY", upsertCommandType, "", blankZone + blankHere + `,"schedules":[]`, blankNoPolicy, blankNoPolicy, ""},
		{"PAUSE_IRRIGATION_POLICY", pauseCommandType, "", blankZone + blankHere, blankNoPolicy, blankNoPolicy, ""},
		{"RETRY_IRRIGATION_VALVE", retryCommandType, "", blankZone + blankHere + "," + blankCamel, blankNoPolicy, blankNoPolicy, ""},
	} {
		x.run(t, nil)
	}
}

const blankWeekly = `,"schedule_uuid":"` + blankSchedule + `","kind":"WEEKLY","weekdays_mask":127,"start_time":"06:00","duration_minutes":10,"timezone":"Africa/Kampala","enabled":true`

// The exact-base commands carry their own identity and effect key, so the
// contract fixtures are delivered with either lease shape.
func TestBlankCardRefusesExactBaseCommands(t *testing.T) {
	for _, x := range []struct{ name, item, want, scoped string }{
		{"SET_WATERMARK_CALIBRATION", wmMessage(9, wmSet, 0), blankNoDevice, ""},
		{"DELETE_WATERMARK_CALIBRATION", wmMessage(9, wmDelete, 1), blankNoDevice, ""},
		{"SET_CHAMELEON_CONFIG", wmMessage(9, wmChameleon, 1), blankNoDevice, ""},
		{"UPSERT_DEVICE_SOIL_DEPTHS", wmMessage(9, wmDepths, 1), blankNoDevice, ""},
		{"UPSERT_DEVICE_INSTALLATION_LOCATION", revisionMsg(9, revisionLocation, 1, 0), "REJECTED_PERMANENT device does not exist", "REJECTED_PERMANENT device not found"},
		{"UPSERT_DEVICE_RADIO_CONFIGURATION", revisionMsg(9, revisionRadio, 1, 0), "REJECTED_PERMANENT device does not exist", "REJECTED_PERMANENT device not found"},
		{"UPSERT_DEVICE_NAME", dispatchName(9, true, grantAdmin, "Old valve"), "REJECTED_PERMANENT not_found", ""},
		{"UPSERT_ZONE_NAME", dispatchName(9, false, grantAdmin, "Old zone"), "REJECTED_PERMANENT not_found", ""},
		{"UPSERT_USER_ZONE_ASSIGNMENT", dispatchAssignment(9, "zone", false), "REJECTED_PERMANENT Scoped user not found", ""},
		{"UPSERT_USER_PLOT_ASSIGNMENT", dispatchAssignment(9, "plot", false), "REJECTED_PERMANENT Scoped user not found", ""},
		{"REPLACE_WEATHER_STATION_ZONES", stationMsg(9, 1, jwrZoneA), "notice REJECTED_PERMANENT unknown_command_type", ""},
		{"UPSERT_ZONE base 1", syncZoneExact(9, "UPSERT_ZONE", jwrZoneA, 1, ""), "CONFLICT base_sync_version conflict: expected 0", ""},
		{"DELETE_ZONE base 0", syncZoneExact(9, "DELETE_ZONE", jwrZoneA, 0, ""), "REJECTED_PERMANENT Zone is not present locally", ""},
		{"Terra zone configuration", syncZoneTerra(9, grantAdmin), "NACKED zone is not present locally", ""},
	} {
		for _, scoped := range []string{"0", "1"} {
			want := x.want
			if scoped == "1" && x.scoped != "" {
				want = x.scoped
			}
			for _, shape := range []string{blankLeased, blankUnheld} {
				t.Run(x.name+"/scoped="+scoped+"/"+shape, func(t *testing.T) {
					c := newBlankCard(t, scoped)
					before := c.contents()
					c.deliver("{" + blankLease(shape) + "," + x.item[1:])
					if got := c.answer(); got != want {
						t.Errorf("answer %q, want %q", got, want)
					}
					c.untouched(before)
				})
			}
		}
	}
}

// The old zone commands name no device and stay as in 0.9: they answer
// success although no zone exists. No row is written and nothing is sent.
func TestBlankCardOldZoneCommandsUnchanged(t *testing.T) {
	stranger := `,"name":"Old","user":{"userUuid":"` + grantUser + `"}`
	for _, x := range []blankCase{
		{"UPSERT_ZONE of another owner", "UPSERT_ZONE", "", blankZone + stranger + blankHere, "APPLIED", "APPLIED", ""},
		{"UPSERT_ZONE_CONFIG", "UPSERT_ZONE_CONFIG", "", blankZone + `,"cropType":"apple"`, "APPLIED", "APPLIED", ""},
		{"UPSERT_ZONE_LOCATION", "UPSERT_ZONE_LOCATION", "", blankZone + `,"latitude":1,"longitude":2`, "APPLIED", "APPLIED", ""},
		{"DELETE_ZONE", "DELETE_ZONE", "", blankZone, "APPLIED", "APPLIED", ""},
	} {
		x.run(t, nil)
	}
}

// An old UPSERT_ZONE of the linked owner is an upsert: it creates the zone.
// The other tables of the task stay empty and nothing is sent.
func TestBlankCardOldZoneIsCreated(t *testing.T) {
	x := blankCase{name: "UPSERT_ZONE", kind: "UPSERT_ZONE", payload: blankZone + `,"name":"Old","user":{"userUuid":"` + grantAdmin + `"}` + blankHere, leased: "APPLIED", unheld: "APPLIED"}
	x.run(t, func(c *blankCard, want string) {
		if got := c.answer(); got != want {
			c.t.Errorf("answer %q, want %q", got, want)
		}
		c.check("SELECT count(*)||' '||(SELECT count(*) FROM devices)||' '||(SELECT count(*) FROM valve_schedules) FROM irrigation_zones WHERE zone_uuid='"+jwrZoneA+"'", "1 0 0")
		if calls, frames := c.radio(), c.downlinks(); len(calls)+len(frames) != 0 {
			c.t.Error(calls, frames)
		}
	})
}

// A refusal is terminal. When a valve with that EUI is registered on the new
// card afterwards, the same delivery is answered from the ledger and the old
// plan is not stored.
func TestBlankCardRefusedScheduleStaysRefused(t *testing.T) {
	c := newBlankCard(t, "0")
	item := blankItem(blankLeased, "UPSERT_VALVE_SCHEDULE", "", blankSnake+blankWeekly)
	c.deliver(item)
	if got := c.answer(); got != blankNoDevice {
		t.Fatal(got)
	}
	c.check("SELECT result||' '||device_eui FROM applied_commands", "REJECTED_PERMANENT "+dispatchDevice)
	c.addDevice(valveType)
	historyRun(t, c.b, "DELETE FROM command_ack_outbox")
	c.deliver(item)
	if got := c.answer(); got != blankNoDevice {
		t.Fatal(got)
	}
	c.check("SELECT count(*) FROM valve_schedules", "0")
}

// addDevice puts dispatchDevice on the card.
func (c *blankCard) addDevice(kind string) {
	c.t.Helper()
	historyRun(c.t, c.b, "INSERT INTO devices(deveui,name,type_id,user_id,gateway_device_eui,created_at,updated_at) VALUES('"+dispatchDevice+"','Device','"+kind+"',1,'"+jwrTestGateway+"','a','a')")
}

// An old REGISTER_DEVICE is the one command whose purpose is an unknown
// device: it provisions ChirpStack and creates the device. No schedule,
// actuation or downlink follows from it.
func TestBlankCardOldRegistrationCreatesDevice(t *testing.T) {
	for _, scoped := range []string{"0", "1"} {
		c := newBlankCard(t, scoped)
		registry := startRegistryRadio(t)
		before := c.contents()
		c.deliver("{" + blankLease(blankLeased) + "," + strings.Replace(registerItem(9, dispatchDevice, ""), "u-linked", grantAdmin, 1)[1:])
		if got := c.answer(); got != "APPLIED" {
			t.Error(got)
		}
		if changed := changedTables(before, c.contents()); !slices.Equal(changed, []string{"devices"}) {
			t.Error(changed)
		}
		if calls := registry.took(); len(calls) != 4 || !strings.HasPrefix(calls[1], "create "+dispatchDevice) {
			t.Error(calls)
		}
		if frames := c.downlinks(); len(frames) != 0 {
			t.Error(frames)
		}
	}
}

// blankValves are the four valve commands that use the radio writer.
var blankValves = []struct{ kind, key, payload string }{
	{"VALVE_COMMAND", manualCloudKey, blankSnake + `,"action":"OPEN_FOR_DURATION","duration_seconds":300`},
	{valveOpen, manualCloudKey, blankSnake + `,"duration_seconds":300`},
	{"SET_STREGA_TIMED_ACTION", blankAction("timed_action"), blankSnake + `,"action":"OPEN","duration_seconds":300`},
	{valveClose, manualCloudKey, blankSnake},
}

// Every delivery without a lease or an effect key stops without an answer,
// known device or not. Under scoped access an unknown device is answered
// before the scope gate, with or without an actor.
func TestBlankCardValveCommandsThatStop(t *testing.T) {
	for _, x := range blankValves {
		for _, scoped := range []string{"0", "1"} {
			for _, shape := range []string{blankUnheld, blankOldLeased, blankOld} {
				t.Run(x.kind+"/scoped="+scoped+"/"+shape, func(t *testing.T) {
					c := newBlankCard(t, scoped)
					before := c.contents()
					c.deliver(blankItem(shape, x.kind, x.key, x.payload))
					if got := c.answer(); got != "" {
						t.Error(got)
					}
					c.untouched(before)
				})
			}
		}
		if x.kind == valveClose {
			continue
		}
		for name, actor := range map[string]string{"no actor": "", "actor": blankActor} {
			t.Run(x.kind+"/scoped=1/"+name, func(t *testing.T) {
				c := newBlankCard(t, "1")
				before := c.contents()
				c.deliver(blankItem(blankLeased, x.kind, x.key, x.payload+actor))
				if got := c.answer(); got != blankNoDevice {
					t.Errorf("answer %q", got)
				}
				c.untouched(before)
			})
		}
	}
}

const blankExpiry = `"expiresAt":"` + ownerExpiry + `"`

// An open past its expiry is answered EXPIRED before any row or frame.
func TestBlankCardExpiredOpens(t *testing.T) {
	for _, x := range blankValves {
		if x.kind == valveClose {
			continue
		}
		for _, scoped := range []string{"0", "1"} {
			t.Run(x.kind+"/scoped="+scoped, func(t *testing.T) {
				c := newBlankCard(t, scoped)
				before := c.contents()
				c.deliver(strings.Replace(blankItem(blankLeased, x.kind, x.key, x.payload+blankActor), blankExpiry, `"expiresAt":"2026-01-01T12:00:00.000Z"`, 1))
				if got := c.answer(); got != "EXPIRED effect_expired" {
					t.Error(got)
				}
				c.untouched(before)
			})
		}
	}
}

// Timed opens for an unknown valve are refused in both access modes, before
// the scope gate, the reservation and ChirpStack.
func TestBlankCardTimedOpenRefused(t *testing.T) {
	for _, x := range blankValves {
		if x.kind == valveClose {
			continue
		}
		for _, scoped := range []string{"0", "1"} {
			item := blankItem(blankLeased, x.kind, x.key, x.payload)
			t.Run(x.kind+"/scoped="+scoped+"/unexpired", func(t *testing.T) { blankRefused(t, scoped, item) })
			t.Run(x.kind+"/scoped="+scoped+"/no expiry", func(t *testing.T) {
				blankRefused(t, scoped, strings.Replace(item, blankExpiry, `"expiresAt":null`, 1))
			})
		}
	}
}

// CLOSE is not refused: a valve removed from the farm can still be open and
// known to ChirpStack. Unknown, soft-deleted or of another type, in both
// access modes and past its expiry, it takes the ordinary path. It answers
// APPLIED only when ChirpStack accepts the frame. A device ChirpStack does
// not know stays a retryable failure with no log row.
func TestBlankCardCloseIsSent(t *testing.T) {
	item := blankItem(blankLeased, valveClose, manualCloudKey, blankSnake)
	expired := strings.Replace(item, blankExpiry, `"expiresAt":"2026-01-01T12:00:00.000Z"`, 1)
	for _, scoped := range []string{"0", "1"} {
		for _, x := range []struct {
			name, item, device string
			refuse             error
			want, rows         string
		}{
			{"unexpired", item, "", nil, "APPLIED", "1 1"},
			{"no expiry", strings.Replace(item, blankExpiry, `"expiresAt":null`, 1), "", nil, "APPLIED", "1 1"},
			{"expired", expired, "", nil, "APPLIED", "1 1"},
			{"soft-deleted", item, valveType, nil, "APPLIED", "1 1"},
			{"other type", item, "KIWI_SENSOR", nil, "APPLIED", "1 1"},
			{"unknown to ChirpStack", item, "", status.Error(codes.NotFound, "synthetic"), "FAILED_RETRYABLE synthetic", "1 0"},
		} {
			t.Run("scoped="+scoped+"/"+x.name, func(t *testing.T) {
				c := newBlankCard(t, scoped)
				c.refuse = x.refuse
				if x.device != "" {
					c.addDevice(x.device)
				}
				if x.name == "soft-deleted" {
					historyRun(t, c.b, "UPDATE devices SET deleted_at='past'")
				}
				c.deliver(x.item)
				if got := c.answer(); got != x.want {
					t.Errorf("answer %q, want %q", got, x.want)
				}
				if calls := c.radio(); !slices.Equal(calls, []string{"Enqueue " + dispatchDevice + " port 1 30"}) {
					t.Error(calls)
				}
				c.check("SELECT (SELECT count(*) FROM valve_actuation_expectations)||' '||(SELECT count(*) FROM actuator_log)", x.rows)
			})
		}
	}
}

// blankSensors are the six sensor settings that publish a local downlink.
var blankSensors = []struct{ kind, fields string }{
	{"SET_LSN50_MODE", `,"mode":"MOD3"`},
	{"SET_LSN50_INTERVAL", `,"intervalMinutes":20`},
	{"SET_LSN50_INTERRUPT_MODE", `,"interruptMode":1`},
	{"SET_LSN50_5V_WARMUP", `,"milliseconds":500`},
	{"SET_KIWI_INTERVAL", `,"intervalMinutes":20`},
	{"ENABLE_KIWI_TEMP_HUMIDITY", `,"intervalMinutes":20`},
}

func TestBlankCardSensorSettingRefused(t *testing.T) {
	for _, x := range blankSensors {
		for _, scoped := range []string{"0", "1"} {
			t.Run(x.kind+"/scoped="+scoped, func(t *testing.T) {
				blankRefused(t, scoped, blankItem(blankLeased, x.kind, blankConfig(x.kind), blankCamel+x.fields))
			})
		}
	}
}

func blankRefused(t *testing.T, scoped, item string) {
	t.Helper()
	c := newBlankCard(t, scoped)
	before := c.contents()
	c.deliver(item)
	if got := c.answer(); got != blankNoDevice {
		t.Errorf("answer %q for a device this gateway does not have", got)
	}
	c.untouched(before)
}

// refusedKinds is every command refused for an unknown device, with a type
// it does not apply to; UPSERT_DEVICE_FLAGS applies to every type.
func refusedKinds() (all []struct{ kind, item, wrong string }) {
	add := func(kind, key, payload, wrong string) {
		all = append(all, struct{ kind, item, wrong string }{kind, blankItem(blankLeased, kind, key, payload), wrong})
	}
	for _, x := range blankValves {
		if x.kind != valveClose {
			add(x.kind, x.key, x.payload, "KIWI_SENSOR")
		}
	}
	for _, x := range blankSensors {
		add(x.kind, blankConfig(x.kind), blankCamel+x.fields, valveType)
	}
	add(stregaIntervalKind, blankConfig(stregaIntervalKind), blankCamel+`,"closedIntervalMinutes":10`, "KIWI_SENSOR")
	add(stregaMagnetKind, blankConfig(stregaMagnetKind), blankCamel+`,"enabled":true`, "KIWI_SENSOR")
	add(stregaPartialKind, blankAction("partial_opening"), blankCamel+`,"action":"OPEN","percentage":50`, "KIWI_SENSOR")
	add(stregaFlushingKind, blankAction("flushing"), blankCamel+`,"returnPosition":"CLOSE","percentage":50`, "KIWI_SENSOR")
	add(stregaModelKind, blankConfig(stregaModelKind), blankCamel+`,"stregaModel":"MOTORIZED"`, "KIWI_SENSOR")
	add("UPSERT_VALVE_SCHEDULE", "", blankSnake+blankWeekly, "KIWI_SENSOR")
	add("DELETE_VALVE_SCHEDULE", "", blankSnake+`,"schedule_uuid":"`+blankSchedule+`"`, "KIWI_SENSOR")
	add("RESEND_VALVE_PLAN", "", blankSnake, "KIWI_SENSOR")
	add("SET_VALVE_SCHEDULER_STATUS", "", blankSnake+`,"status":"ACTIVE"`, "KIWI_SENSOR")
	add("UPSERT_VALVE_SETTINGS", "", blankSnake+`,"strega_generation":"GEN2"`, "KIWI_SENSOR")
	add(sdi12IdentifyKind, "", blankCamel, "DRAGINO_LSN50")
	add(deviceFlagsKind, "", blankCamel+`,"tempEnabled":true`, "")
	return all
}

// A soft-deleted device and a device of another type count as unknown. The
// refusal is replayed by its command ID, also once a fitting device exists.
func TestBlankCardRemovedOrOtherDevice(t *testing.T) {
	for _, x := range refusedKinds() {
		right := commandDeviceTypes(x.kind)
		if right == nil {
			right = []string{"DRAGINO_LSN50"}
		}
		for _, scoped := range []string{"0", "1"} {
			for _, state := range []string{"soft-deleted", "other type"} {
				if state == "other type" && x.wrong == "" {
					continue
				}
				t.Run(x.kind+"/scoped="+scoped+"/"+state, func(t *testing.T) {
					c := newBlankCard(t, scoped)
					if state == "soft-deleted" {
						c.addDevice(right[0])
						historyRun(t, c.b, "UPDATE devices SET deleted_at='past'")
					} else {
						c.addDevice(x.wrong)
					}
					quiet := func(before map[string]string) {
						t.Helper()
						if got := c.answer(); got != blankNoDevice {
							t.Errorf("answer %q", got)
						}
						if changed := changedTables(before, c.contents()); len(changed) != 0 {
							t.Errorf("changed tables: %v", changed)
						}
						if calls, frames := c.radio(), c.downlinks(); len(calls)+len(frames) != 0 {
							t.Error(calls, frames)
						}
					}
					before := c.contents()
					c.deliver(x.item)
					quiet(before)
					historyRun(t, c.b, "DELETE FROM command_ack_outbox", "UPDATE devices SET deleted_at=NULL,type_id='"+right[0]+"'")
					before = c.contents()
					c.deliver(x.item)
					quiet(before)
					c.check("SELECT count(*) FROM applied_commands WHERE result='REJECTED_PERMANENT' AND command_type='"+x.kind+"'", "1")
				})
			}
		}
	}
}

// An unknown device is answered first: another fault in the command or a
// missing ChirpStack application does not turn it into a retryable answer.
func TestBlankCardUnknownDeviceAnsweredFirst(t *testing.T) {
	for _, x := range []struct{ name, env, item string }{
		{"model", "", blankItem(blankLeased, stregaModelKind, blankConfig(stregaModelKind), blankCamel+`,"stregaModel":"GEN2"`)},
		{"partial opening", "", blankItem(blankLeased, stregaPartialKind, blankAction("partial_opening"), blankCamel+`,"action":"OPEN"`)},
		{"flushing without application", "CHIRPSTACK_APP_ACTUATORS", blankItem(blankLeased, stregaFlushingKind, blankAction("flushing"), blankCamel+`,"returnPosition":"CLOSE","percentage":50`)},
		{"open without application", "CHIRPSTACK_APP_ACTUATORS", blankItem(blankLeased, valveOpen, manualCloudKey, blankSnake+`,"duration_seconds":300`)},
		{"interval without application", "CHIRPSTACK_APP_SENSORS", blankItem(blankLeased, "SET_LSN50_INTERVAL", blankConfig("SET_LSN50_INTERVAL"), blankCamel)},
		{"schedule", "", blankItem(blankLeased, "UPSERT_VALVE_SCHEDULE", "", blankSnake+`,"kind":"DAILY"`)},
		{"scheduler status", "", blankItem(blankLeased, "SET_VALVE_SCHEDULER_STATUS", "", blankSnake+`,"status":"PAUSED"`)},
	} {
		t.Run(x.name, func(t *testing.T) {
			c := newBlankCard(t, "0")
			if x.env != "" {
				t.Setenv(x.env, "")
			}
			before := c.contents()
			c.deliver(x.item)
			if got := c.answer(); got != blankNoDevice {
				t.Errorf("answer %q", got)
			}
			c.untouched(before)
		})
	}
}

// A removal that commits while the command waits for the valve writer is
// seen: the lookup in front of the effect runs under that writer.
func TestBlankCardRemovalDuringWriterWait(t *testing.T) {
	for _, x := range refusedKinds() {
		if !slices.Equal(commandDeviceTypes(x.kind), []string{valveType}) || x.kind == stregaModelKind {
			continue
		}
		t.Run(x.kind, func(t *testing.T) {
			c := newBlankCard(t, "0")
			c.addDevice(valveType)
			if x.kind == "DELETE_VALVE_SCHEDULE" {
				historyRun(t, c.b, "INSERT INTO valve_schedules(schedule_uuid,device_eui,kind,fire_at,duration_minutes,timezone,once_state) VALUES('"+blankSchedule+"','"+dispatchDevice+"','ONCE','2030-01-01T12:00:00.000Z',20,'UTC','PENDING')")
			}
			unlock, err := c.b.valves.lock(t.Context(), dispatchDevice, "")
			if err != nil {
				t.Fatal(err)
			}
			done := make(chan struct{})
			poll := c.poll(cycleAnswer(200, `{"protocol":"2","commands":[`+x.item+`]}`))
			go func() {
				defer close(done)
				if err := c.b.dispatchPolled(t.Context(), poll, c.commandClock); err != nil {
					t.Error(err)
				}
			}()
			waitFor(t, "the command at the valve writer", func() bool {
				c.b.valves.mu.Lock()
				defer c.b.valves.mu.Unlock()
				q := c.b.valves.queues[dispatchDevice]
				return q != nil && q.Len() == 2
			})
			historyRun(t, c.b, "UPDATE devices SET deleted_at='past'")
			before := c.contents()
			unlock()
			<-done
			if got := c.answer(); got != blankNoDevice {
				t.Errorf("answer %q", got)
			}
			if changed, calls := changedTables(before, c.contents()), c.radio(); len(changed)+len(calls) != 0 {
				t.Error(changed, calls)
			}
		})
	}
}

// The sensor settings and the model look the device up in the transaction
// that holds their effect; the writers are called past the first lookup.
func TestBlankCardLookupInsideEffect(t *testing.T) {
	c := newBlankCard(t, "0")
	c.addDevice(valveType)
	historyRun(t, c.b, "UPDATE devices SET deleted_at='past'")
	before := c.contents()
	peer := dispatchPeer{gateway: jwrTestGateway}
	for _, x := range blankSensors {
		cmd := jwoTestParse(t, `{"commandId":9,`+blankCamel+x.fields+`}`)
		if err := c.b.sendCloudSensorSetting(t.Context(), peer, cmd, x.kind, boundDelivery{device: dispatchDevice}, c.commandClock); !errors.Is(err, errCommandDeviceUnknown) {
			t.Error(x.kind, err)
		}
	}
	model := jwoTestParse(t, `{"commandId":9,"commandType":"SET_STREGA_MODEL",`+blankCamel+`,"stregaModel":"MOTORIZED"}`)
	if err := c.b.applyStregaModel(t.Context(), peer, model); !errors.Is(err, errCommandDeviceUnknown) {
		t.Error(err)
	}
	if changed, frames := changedTables(before, c.contents()), c.downlinks(); len(changed)+len(frames)+len(c.published) != 0 {
		t.Error(changed, frames, c.published)
	}
}

// The Identify trigger waits for a removal that already holds the write
// gate, then finds no device. The answer was given while the device existed.
func TestBlankCardIdentifyDuringRemoval(t *testing.T) {
	c := newBlankCard(t, "0")
	c.addDevice("DRAGINO_SDI12")
	historyRun(t, c.b, "UPDATE devices SET chirpstack_app_id='"+sensorApp+"'")
	c.b.writes.RLock()
	answered, done := make(chan struct{}), make(chan error, 1)
	go func() {
		done <- c.b.applySdi12Identify(t.Context(), jwoTestParse(t, `{"commandId":9,"commandType":"SET_SDI12_IDENTIFY",`+blankCamel+`}`),
			deviceFlagsAdapter{gateway: jwrTestGateway, now: c.commandClock, record: func(jsvalue.Value) { close(answered) }})
	}()
	<-answered
	time.Sleep(50 * time.Millisecond)
	c.check("SELECT count(*) FROM sdi12_identify_attempts", "0")
	historyRun(t, c.b, "UPDATE devices SET deleted_at='past'")
	c.b.writes.RUnlock()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	c.check("SELECT count(*) FROM sdi12_identify_attempts", "0")
	if frames := c.downlinks(); len(frames) != 0 {
		t.Error(frames)
	}
}

// claimingRadio serves a registration and the plan writer in one poll.
type claimingRadio struct {
	*registryRadio
	queue *stockRadio
}

func (r claimingRadio) GetQueue(ctx context.Context, q *api.GetDeviceQueueItemsRequest) (*api.GetDeviceQueueItemsResponse, error) {
	return r.queue.GetQueue(ctx, q)
}
func (r claimingRadio) FlushQueue(ctx context.Context, q *api.FlushDeviceQueueRequest) (*emptypb.Empty, error) {
	return r.queue.FlushQueue(ctx, q)
}
func (r claimingRadio) Enqueue(ctx context.Context, q *api.EnqueueDeviceQueueItemRequest) (*api.EnqueueDeviceQueueItemResponse, error) {
	return r.queue.Enqueue(ctx, q)
}

// Commands of one poll run in cloud order, and each looks the device up when
// its turn comes: a schedule behind its valve's registration is stored, one
// in front of it is refused.
func TestBlankCardRegisterThenScheduleInOnePoll(t *testing.T) {
	register := "{" + blankLease(blankLeased) + "," + strings.NewReplacer("u-linked", grantAdmin, "KIWI_SENSOR", valveType).Replace(registerItem(8, dispatchDevice, ""))[1:]
	schedule := blankItem(blankLeased, "UPSERT_VALVE_SCHEDULE", "", blankSnake+blankWeekly)
	const answers = "SELECT group_concat(command_id||':'||result||':'||coalesce(json_extract(result_detail,'$.reason'),'-'),' ') FROM (SELECT * FROM applied_commands ORDER BY CAST(command_id AS INTEGER))"
	for _, scoped := range []string{"0", "1"} {
		for _, x := range []struct{ name, commands, answers, stored string }{
			{"registered first", register + "," + schedule, "8:APPLIED:- 9:APPLIED:-", dispatchDevice + " WEEKLY 1 06:00"},
			{"schedule first", schedule + "," + register, "8:APPLIED:- 9:REJECTED_PERMANENT:device_not_found", ""},
		} {
			t.Run("scoped="+scoped+"/"+x.name, func(t *testing.T) {
				c := newBlankCard(t, scoped)
				listener, err := net.Listen("tcp", "127.0.0.1:0")
				if err != nil {
					t.Fatal(err)
				}
				radio := claimingRadio{&registryRadio{devices: map[string]*api.Device{}, keys: map[string]*api.DeviceKeys{}}, &stockRadio{}}
				server := grpc.NewServer()
				api.RegisterDeviceServiceServer(server, radio)
				go server.Serve(listener)
				t.Cleanup(server.Stop)
				t.Setenv("CHIRPSTACK_API_URL", "http://"+listener.Addr().String())
				t.Setenv("CHIRPSTACK_PROFILE_STREGA", "fixture-strega")
				poll := c.poll(cycleAnswer(200, `{"protocol":"2","commands":[`+x.commands+`]}`))
				if len(poll.normal) != 2 {
					t.Fatal("poll split")
				}
				if err := c.b.dispatchPolled(t.Context(), poll, c.commandClock); err != nil {
					t.Fatal(err)
				}
				c.check(answers, x.answers)
				c.check("SELECT deveui||' '||type_id FROM devices WHERE deleted_at IS NULL", dispatchDevice+" "+valveType)
				c.check("SELECT coalesce((SELECT group_concat(device_eui||' '||kind||' '||enabled||' '||start_time) FROM valve_schedules),'')", x.stored)
				if calls := radio.took(); len(calls) != 4 || !strings.HasPrefix(calls[1], "create "+dispatchDevice) {
					t.Error(calls)
				}
				if calls := radio.queue.take(); (len(calls) != 0) != (x.stored != "") {
					t.Error(calls)
				}
			})
		}
	}
}

// The sensor commands stop only when the delivery has no lease or no key.
func TestBlankCardSensorSettingsThatStop(t *testing.T) {
	for _, kind := range []string{"SET_LSN50_MODE", "SET_LSN50_INTERVAL", "SET_LSN50_INTERRUPT_MODE", "SET_LSN50_5V_WARMUP", "SET_KIWI_INTERVAL", "ENABLE_KIWI_TEMP_HUMIDITY"} {
		for _, scoped := range []string{"0", "1"} {
			for _, shape := range []string{blankUnheld, blankOldLeased, blankOld} {
				t.Run(kind+"/scoped="+scoped+"/"+shape, func(t *testing.T) {
					c := newBlankCard(t, scoped)
					before := c.contents()
					c.deliver(blankItem(shape, kind, blankConfig(kind), blankCamel+`,"mode":"MOD3","intervalMinutes":20,"interruptMode":1,"milliseconds":500`))
					if got := c.answer(); got != "" {
						t.Error(got)
					}
					c.untouched(before)
				})
			}
		}
	}
}
