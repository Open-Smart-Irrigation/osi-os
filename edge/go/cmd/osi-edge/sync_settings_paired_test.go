package main

// Item 8e paired comparison, Go half (CTO 37fcdc7). The stimuli are the
// de8abaa0 oracle recordings' own (out-a1, out-b1), handed over by the
// sealed step's input file; this test replays each one on a fresh synthetic
// rig and writes what Go did, in the shape the oracle worker recorded:
// cloud publishes, local broker publishes, radio enqueues, HTTP answers and
// the same table reads. It compares nothing itself; the step's comparator
// does. Without OSI_8E_PAIRED_INPUT and OSI_8E_PAIRED_OUT it skips.
//
// Sequence is the order in which the rig's stand-ins took the cloud (C),
// local (L) and HTTP (H) effects, under one lock: cloudJobs.publish at its
// call, the cloud client's broker stand-in on receipt (before its PUBACK),
// the HTTP answer when the handler starts writing it, and a local publish
// when it is read from the local broker stand-in's socket. Every cloud and
// HTTP stamp first reads what that socket already holds: on loopback a local
// publish is readable once ingest.Service.Publish has returned, so a local
// publish written before a later cloud hand-off or answer is stamped before
// it. The rig observes no radio or table-write order (0.9 recorded none).
//
// Inputs the rig takes from the recordings, besides the stimuli: the
// vector's devices and owner seeds (item8e-vectors.js), the command clock
// (the instant 0.9 stamped the vector's first answer) and the queue id the
// 0.9 radio stand-in returned for each enqueue. Synthetic identities only.

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chirpstack/chirpstack/api/go/v4/api"
	"github.com/eclipse/paho.mqtt.golang/packets"
	"github.com/google/uuid"
	"google.golang.org/grpc"

	"osi-edge/internal/cloudmqtt"
	"osi-edge/internal/jsvalue"
)

type pairedInput struct {
	Profiles []pairedProfile `json:"profiles"`
}

type pairedProfile struct {
	Name    string             `json:"name"`
	Env     map[string]*string `json:"env"`
	Actor   string             `json:"actor"`
	Vectors []pairedVector     `json:"vectors"`
}

type pairedVector struct {
	ID         string            `json:"id"`
	Devices    [][2]string       `json:"devices"`
	Seed       []json.RawMessage `json:"seed"`
	CommandIDs []string          `json:"commandIds"`
	Clock      string            `json:"clock"`
	RadioIDs   []string          `json:"radioIds"`
	Stimuli    []pairedStimulus  `json:"stimuli"`
	Upgrade    *pairedUpgrade    `json:"upgrade"`
}

type pairedStimulus struct {
	Kind     string          `json:"kind"`
	Commands json.RawMessage `json:"commands"`
	Method   string          `json:"method"`
	URL      string          `json:"url"`
	Body     json.RawMessage `json:"body"`
	Msg      json.RawMessage `json:"msg"`
}

// pairedUpgrade rewrites ledger rows to the values 0.9 stored, after the
// stimulus with index After: the upgrade of a gateway between two polls.
type pairedUpgrade struct {
	After int `json:"after"`
	Rows  []struct {
		CommandID string  `json:"command_id"`
		EffectKey *string `json:"effect_key"`
		DeviceEUI string  `json:"device_eui"`
	} `json:"rows"`
}

type pairedPublish struct {
	Topic   string `json:"topic"`
	Payload string `json:"payload"`
}

type pairedEnqueue struct {
	Fn        string  `json:"fn"`
	EUI       string  `json:"eui"`
	Port      uint32  `json:"port"`
	Hex       string  `json:"hex"`
	ExpiresAt *string `json:"expiresAt"`
}

type pairedHTTP struct {
	Status int             `json:"status"`
	JSON   json.RawMessage `json:"json"`
}

type pairedObserved struct {
	ID    string          `json:"id"`
	Cloud []pairedPublish `json:"cloud"`
	Local []pairedPublish `json:"local"`
	Radio []pairedEnqueue `json:"radio"`
	HTTP  []pairedHTTP    `json:"http"`
	// Refusals are the answers of the route entry that an actorless scoped
	// injection is driven through (seam); 0.9 records the same refusal as
	// the write-strega-expectation warn log.
	Refusals []pairedHTTP                `json:"refusals"`
	Errors   []string                    `json:"errors"`
	Sequence string                      `json:"sequence"`
	DB       map[string][]map[string]any `json:"db"`
	// Link evidence (sync_settings_paired_link_test.go): the full trigger
	// table rows before and after the vector, each link row's trigger
	// projections, and the sha256 of each trigger statement in the schema.
	Pre      map[string][]map[string]any `json:"pre"`
	Post     map[string][]map[string]any `json:"post"`
	Link     []pairedLink                `json:"link"`
	Triggers map[string]string           `json:"triggers"`
}

// pairedRadio is a ChirpStack device service on loopback that accepts any
// device and answers each enqueue with the next queue id of the vector.
type pairedRadio struct {
	api.UnimplementedDeviceServiceServer
	mu    sync.Mutex
	calls []pairedEnqueue
	ids   []string
}

func (p *pairedRadio) Enqueue(_ context.Context, request *api.EnqueueDeviceQueueItemRequest) (*api.EnqueueDeviceQueueItemResponse, error) {
	item := request.GetQueueItem()
	// The oracle's radio stand-in records the bytes as lower-case hex.
	call := pairedEnqueue{Fn: "enqueue", EUI: item.GetDevEui(), Port: item.GetFPort(), Hex: hex.EncodeToString(item.GetData())}
	if item.GetExpiresAt() != nil {
		at := valveISO(item.GetExpiresAt().AsTime())
		call.ExpiresAt = &at
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls = append(p.calls, call)
	id := "00000000-0000-4000-8000-00000000ffff"
	if len(p.ids) > 0 {
		id, p.ids = p.ids[0], p.ids[1:]
	}
	return &api.EnqueueDeviceQueueItemResponse{Id: id}, nil
}

func (p *pairedRadio) take() []pairedEnqueue {
	p.mu.Lock()
	defer p.mu.Unlock()
	calls := p.calls
	p.calls = nil
	return calls
}

type pairedRig struct {
	*boundRig
	radio *pairedRadio
	local net.Conn
	// localIn buffers local so a read deadline never splits a packet.
	localIn *bufio.Reader
	// order guards cloud, locals and seq, and every read of local.
	order  sync.Mutex
	cloud  []pairedPublish
	locals []pairedPublish
	seq    []byte
	// broker is the cloud MQTT stand-in behind b.cloud: the local STREGA
	// routes report status through the client, not through cloudJobs.
	broker *mqttStandIn
}

func newPairedRig(t *testing.T, profile pairedProfile) *pairedRig {
	t.Helper()
	h := newBoundRig(t)
	r := &pairedRig{boundRig: h, radio: &pairedRadio{}}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := grpc.NewServer()
	api.RegisterDeviceServiceServer(server, r.radio)
	go server.Serve(listener)
	t.Cleanup(server.Stop)
	t.Setenv("CHIRPSTACK_API_URL", "http://"+listener.Addr().String())
	t.Setenv("CHIRPSTACK_API_KEY", "synthetic")
	t.Setenv("OSI_CHIRPSTACK_GRPC_DEADLINE_MS", "")
	t.Setenv("DEVICE_MQTT_PASSWORD", "synthetic")
	service, conn := sdi12LocalBroker(t)
	t.Cleanup(service.Stop)
	h.b.ingest, r.local, r.localIn = service, conn, bufio.NewReader(conn)
	h.b.recordPolicy, h.b.recordValve = nil, nil
	h.b.cloudJobs = &cloudJobs{clock: h.commandClock, publish: func(topic string, payload []byte) error {
		r.takeCloud(topic, string(payload))
		return nil
	}}
	r.broker = newMQTTStandIn(t)
	client, err := cloudmqtt.Start(t.Context(), func() error { return nil },
		"mqtt://"+r.broker.ln.Addr().String(), "fixture-client", "fixture-user", "fixture-broker", imagePath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(client.Close)
	h.b.cloud = client
	probe := "devices/" + jwrTestGateway + "/telemetry"
	waitFor(t, "the connected client", func() bool {
		_ = client.Publish(probe, []byte(`{"probe":true}`))
		time.Sleep(20 * time.Millisecond)
		return len(r.broker.published()) > 0
	})
	r.broker.mu.Lock()
	r.broker.onPublish = func(topic, payload string) {
		if payload == `{"probe":true}` && topic == probe {
			return
		}
		r.takeCloud(topic, payload)
	}
	r.broker.mu.Unlock()
	historyRun(t, h.b, "DELETE FROM applied_commands WHERE command_id<>'9'", "DELETE FROM command_ack_outbox WHERE command_id<>'9'")
	// The release-smoke runtime's environment (runtime.js), then the profile's.
	for name, value := range map[string]string{"OSI_SCOPED_ACCESS": "0", "CHIRPSTACK_APP_ACTUATORS": "synthetic-actuators-app",
		"CHIRPSTACK_APP_SENSORS": sensorApp, "DEVICE_EUI": jwrTestGateway, "LSN50_COMMAND_FPORT": ""} {
		t.Setenv(name, value)
	}
	os.Unsetenv("LSN50_COMMAND_FPORT")
	for name, value := range profile.Env {
		t.Setenv(name, "")
		if value == nil {
			os.Unsetenv(name)
		} else {
			os.Setenv(name, *value)
		}
	}
	if profile.Actor != "" {
		// The b1 worker gave its user this uuid; the rig's user 1 takes it.
		historyRun(t, h.b, "UPDATE users SET user_uuid='"+profile.Actor+"' WHERE id=1")
	}
	return r
}

// takeCloud records one cloud publish, after the local publishes written
// before it.
func (r *pairedRig) takeCloud(topic, payload string) {
	r.order.Lock()
	defer r.order.Unlock()
	r.pullLocal()
	r.cloud = append(r.cloud, pairedPublish{topic, payload})
	r.seq = append(r.seq, 'C')
}

// pullLocal records the local publishes the local broker stand-in's socket
// already holds. The caller holds r.order. It may run on a stand-in's
// goroutine, so a fault is reported with Errorf.
func (r *pairedRig) pullLocal() {
	for {
		// Wait briefly for the first byte only; the packet is then read
		// whole under a long deadline.
		if err := r.local.SetReadDeadline(time.Now().Add(10 * time.Millisecond)); err != nil {
			r.t.Errorf("local deadline: %v", err)
			return
		}
		_, err := r.localIn.Peek(1)
		var timeout net.Error
		if errors.As(err, &timeout) && timeout.Timeout() {
			return
		}
		if err != nil {
			r.t.Errorf("local read: %v", err)
			return
		}
		if err := r.local.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
			r.t.Errorf("local deadline: %v", err)
			return
		}
		packet, err := packets.ReadPacket(r.localIn)
		publish, ok := packet.(*packets.PublishPacket)
		if err != nil || !ok {
			r.t.Errorf("local publish %v (%v)", packet, err)
			return
		}
		r.locals = append(r.locals, pairedPublish{publish.TopicName, string(publish.Payload)})
		r.seq = append(r.seq, 'L')
	}
}

// drain records the local publishes that arrive until none has for quiet.
func (r *pairedRig) drain(quiet time.Duration) {
	r.t.Helper()
	deadline := time.Now().Add(quiet)
	for time.Now().Before(deadline) {
		r.order.Lock()
		n := len(r.locals)
		r.pullLocal()
		if len(r.locals) > n {
			deadline = time.Now().Add(quiet)
		}
		r.order.Unlock()
	}
}

// pairedAnswer stamps an HTTP answer when the handler starts writing it.
type pairedAnswer struct {
	*httptest.ResponseRecorder
	r       *pairedRig
	stamped bool
}

func (a *pairedAnswer) stamp() {
	if a.stamped {
		return
	}
	a.stamped = true
	a.r.order.Lock()
	defer a.r.order.Unlock()
	a.r.pullLocal()
	a.r.seq = append(a.r.seq, 'H')
}

func (a *pairedAnswer) WriteHeader(code int) {
	a.stamp()
	a.ResponseRecorder.WriteHeader(code)
}

func (a *pairedAnswer) Write(b []byte) (int, error) {
	a.stamp()
	return a.ResponseRecorder.Write(b)
}

func (r *pairedRig) rows(query string, args ...any) []map[string]any {
	r.t.Helper()
	rows, err := r.b.db.QueryContext(context.Background(), query, args...)
	if err != nil {
		r.t.Fatalf("%s: %v", query, err)
	}
	defer rows.Close()
	columns, err := rows.Columns()
	if err != nil {
		r.t.Fatal(err)
	}
	out := []map[string]any{}
	for rows.Next() {
		values := make([]any, len(columns))
		pointers := make([]any, len(columns))
		for i := range values {
			pointers[i] = &values[i]
		}
		if err := rows.Scan(pointers...); err != nil {
			r.t.Fatal(err)
		}
		row := map[string]any{}
		for i, name := range columns {
			if b, ok := values[i].([]byte); ok {
				values[i] = string(b)
			}
			row[name] = values[i]
		}
		out = append(out, row)
	}
	return out
}

// in runs query with "(?)" expanded to one placeholder per key; no keys, no rows.
func (r *pairedRig) in(query string, keys []string) []map[string]any {
	if len(keys) == 0 {
		return []map[string]any{}
	}
	args := make([]any, len(keys))
	for i, k := range keys {
		args[i] = k
	}
	return r.rows(strings.Replace(query, "(?)", "("+strings.TrimSuffix(strings.Repeat("?,", len(keys)), ",")+")", 1), args...)
}

func (r *pairedRig) max(table string) int64 {
	var n int64
	if err := r.b.db.QueryRowContext(context.Background(), "SELECT COALESCE(MAX(rowid),0) FROM "+table).Scan(&n); err != nil {
		r.t.Fatal(err)
	}
	return n
}

func (r *pairedRig) seedDevices(vectors []pairedVector) {
	r.t.Helper()
	const at = "2026-12-19T00:00:00.000Z"
	for _, v := range vectors {
		for _, d := range v.Devices {
			var model any
			if d[1] == "STREGA_VALVE" {
				model = "MOTORIZED"
			}
			if _, err := r.b.db.ExecContext(context.Background(), `INSERT INTO devices(deveui,name,type_id,user_id,created_at,updated_at,claimed_at,irrigation_zone_id,current_state,strega_model)
 VALUES (?,?,?,1,?,?,?,1,'CLOSED',?)`, d[0], "Oracle "+d[1], d[1], at, at, at, model); err != nil {
				r.t.Fatalf("device %s: %v", d[0], err)
			}
		}
	}
}

// seam is the Go side of an R1 probe that 0.9 injected into
// write-strega-expectation: the mutated frame or duration reaches
// dispatchValve with the local timed options, as the timed route builds them.
func (r *pairedRig) seam(msg json.RawMessage, o *pairedObserved) error {
	var m struct {
		Actor     *string `json:"_actorUserUuid"`
		ActorWire *string `json:"actor_user_uuid"`
		Payload   struct {
			Device struct {
				DevEUI string `json:"devEui"`
			} `json:"device"`
			Data struct {
				Unit   string   `json:"unit"`
				Amount float64  `json:"amount"`
				FPort  *float64 `json:"fPort"`
			} `json:"data"`
			Seconds   *float64 `json:"duration_seconds"`
			Actor     *string  `json:"actor_user_uuid"`
			ActorWire *string  `json:"actorUserUuid"`
		} `json:"payload"`
	}
	if err := json.Unmarshal(msg, &m); err != nil {
		return err
	}
	cmd := stregaCommand{action: stregaTimedAction, valveAction: "OPEN", unit: m.Payload.Data.Unit, amount: m.Payload.Data.Amount}
	// live-authorize.js:336-338: String(msg._actorUserUuid ||
	// msg.actor_user_uuid || raw.actor_user_uuid || raw.actorUserUuid ||
	// '').trim(). A scoped gateway refuses a timed open without one
	// (scope_actor_required) before R1 sees the frame. In Go that check is
	// held by the timed-action route entry, so the injection is driven
	// through it; it answers before the frame is built, so the injected
	// fPort and duration_seconds never reach a send on either side.
	actor := ""
	for _, a := range []*string{m.Actor, m.ActorWire, m.Payload.Actor, m.Payload.ActorWire} {
		if a != nil && *a != "" {
			actor = *a
			break
		}
	}
	if scopedAccess() && jsvalue.Trim(actor) == "" {
		eui := m.Payload.Device.DevEUI
		req := httptest.NewRequest("PUT", "/api/devices/"+eui+"/strega/timed-action", nil)
		w := httptest.NewRecorder()
		r.b.sendStregaTimedRoute(w, req, stregaRequest{eui: eui, actor: storedOf(nil)}, cmd, []jsvalue.Field{
			jsvalue.Property("action", jsvalue.Str("OPEN")),
			jsvalue.Property("unit", jsvalue.Str(cmd.unit)),
			jsvalue.Property("amount", jsvalue.Num(cmd.amount)),
		})
		o.Refusals = append(o.Refusals, pairedHTTP{w.Code, json.RawMessage(strings.TrimSpace(w.Body.String()))})
		return nil
	}
	port, frame, refusal := encodeStregaCommand(cmd)
	if refusal != nil {
		return errors.New(refusal.message)
	}
	if m.Payload.Data.FPort != nil {
		port = uint32(*m.Payload.Data.FPort)
	}
	seconds := cmd.timedSeconds()
	if m.Payload.Seconds != nil {
		seconds = int(*m.Payload.Seconds)
	}
	flow := &valveFlow{source: sql.NullString{String: "none", Valid: true}}
	_, _, err := r.b.dispatchValve(r.t.Context(), valveDevice{eui: m.Payload.Device.DevEUI}, uuid.NewString(), valveOpen, (seconds+59)/60,
		valveDispatchOptions{flow: flow, timed: &stregaTimedOpen{port: port, frame: frame, seconds: seconds}})
	return err
}

func (r *pairedRig) run(v pairedVector) pairedObserved {
	r.t.Helper()
	ctx := r.t.Context()
	o := pairedObserved{ID: v.ID, Cloud: []pairedPublish{}, Local: []pairedPublish{}, Radio: []pairedEnqueue{}, HTTP: []pairedHTTP{}, Refusals: []pairedHTTP{}, Errors: []string{}}
	if v.Clock != "" {
		at, err := time.Parse(time.RFC3339Nano, v.Clock)
		if err != nil {
			r.t.Fatal(err)
		}
		r.now = at
	}
	r.radio.mu.Lock()
	r.radio.ids = append([]string(nil), v.RadioIDs...)
	r.radio.mu.Unlock()
	r.order.Lock()
	r.locals, r.seq = nil, nil
	cloud := len(r.cloud)
	r.order.Unlock()
	acks, outbox := r.max("command_ack_outbox"), r.max("sync_outbox")
	// The trigger tables as they stand where the window opens: before the
	// vector's seed, as the oracle worker opens it (item8e-worker.js:76-80).
	euis := []string{}
	for _, d := range v.Devices {
		euis = append(euis, d[0])
	}
	o.Pre = r.linkRows(euis)
	for _, seed := range v.Seed {
		var statement []any
		if err := json.Unmarshal(seed, &statement); err != nil || len(statement) == 0 {
			r.t.Fatalf("%s: seed %s", v.ID, seed)
		}
		if _, err := r.b.db.ExecContext(ctx, statement[0].(string), statement[1:]...); err != nil {
			r.t.Fatalf("%s: seed: %v", v.ID, err)
		}
	}
	for i, s := range v.Stimuli {
		var err error
		switch s.Kind {
		case "poll":
			poll := r.poll(cycleAnswer(200, string(s.Commands)))
			if poll.peer.gateway == "" {
				err = errors.New("unverified poll")
			} else {
				err = r.b.dispatchPolled(ctx, poll, r.commandClock)
			}
		case "http":
			req := httptest.NewRequest(s.Method, s.URL, strings.NewReader(string(s.Body)))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Authorization", r.admin)
			w := &pairedAnswer{ResponseRecorder: httptest.NewRecorder(), r: r}
			r.b.ServeHTTP(w, req)
			o.HTTP = append(o.HTTP, pairedHTTP{w.Code, json.RawMessage(strings.TrimSpace(w.Body.String()))})
		case "inject":
			err = r.seam(s.Msg, &o)
		default:
			r.t.Fatalf("%s: stimulus %s", v.ID, s.Kind)
		}
		if err != nil {
			o.Errors = append(o.Errors, fmt.Sprintf("stimulus %d: %v", i, err))
		}
		r.drain(150 * time.Millisecond)
		// The client's background publishes are stamped on receipt; wait for
		// the stimulus's last one.
		r.b.cloudSequences.Wait()
		if v.Upgrade != nil && v.Upgrade.After == i {
			for _, row := range v.Upgrade.Rows {
				if _, err := r.b.db.ExecContext(ctx, "UPDATE applied_commands SET effect_key=?, device_eui=? WHERE command_id=?", row.EffectKey, row.DeviceEUI, row.CommandID); err != nil {
					r.t.Fatal(err)
				}
			}
		}
	}
	r.order.Lock()
	o.Cloud = append(o.Cloud, r.cloud[cloud:]...)
	o.Local = append(o.Local, r.locals...)
	o.Sequence = string(r.seq)
	r.order.Unlock()
	o.Radio = append(o.Radio, r.radio.take()...)
	o.DB = map[string][]map[string]any{
		"command_ack_outbox_new":       r.rows("SELECT rowid AS rowid, command_id, payload_json, delivered_at FROM command_ack_outbox WHERE rowid > ? ORDER BY rowid", acks),
		"applied_commands":             r.in("SELECT * FROM applied_commands WHERE command_id IN (?) ORDER BY command_id", v.CommandIDs),
		"actuator_log":                 r.in("SELECT * FROM actuator_log WHERE deveui IN (?) ORDER BY id", euis),
		"devices":                      r.in("SELECT deveui, device_mode, strega_model, target_state, current_state, updated_at FROM devices WHERE deveui IN (?) ORDER BY deveui", euis),
		"valve_settings":               r.in("SELECT device_eui, conditional_control_json FROM valve_settings WHERE device_eui IN (?) ORDER BY device_eui", euis),
		"valve_actuation_expectations": r.in("SELECT * FROM valve_actuation_expectations WHERE device_eui IN (?) ORDER BY rowid", euis),
		"sync_outbox_new":              r.rows("SELECT rowid AS rowid, * FROM sync_outbox WHERE rowid > ? ORDER BY rowid", outbox),
	}
	o.Post = r.linkRows(euis)
	texts := r.triggerTexts()
	o.Triggers = pairedHashes(texts)
	o.Link = r.project(texts, o.DB["sync_outbox_new"])
	return o
}

func TestSettingsPairedCollect(t *testing.T) {
	in, out := os.Getenv("OSI_8E_PAIRED_INPUT"), os.Getenv("OSI_8E_PAIRED_OUT")
	if in == "" || out == "" {
		t.Skip("paired comparison inputs not set")
	}
	raw, err := os.ReadFile(in)
	if err != nil {
		t.Fatal(err)
	}
	var input pairedInput
	if err := json.Unmarshal(raw, &input); err != nil {
		t.Fatal(err)
	}
	clock := pairedRuntimeClock(t)
	result := map[string][]pairedObserved{}
	for _, profile := range input.Profiles {
		t.Run(profile.Name, func(t *testing.T) {
			r := newPairedRig(t, profile)
			r.seedDevices(profile.Vectors)
			observed := []pairedObserved{}
			for _, v := range profile.Vectors {
				observed = append(observed, r.run(v))
			}
			result[profile.Name] = observed
		})
	}
	clock.checkNoRejection()
	encoded, err := json.MarshalIndent(result, "", " ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(out, append(encoded, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
}

// pairedClock is the runtime clock the 0.9 recordings were taken with: a
// trusted marker for the current boot. The boot id and uptime are the real
// procfs files, so the uptime advances with the wall clock; the marker and
// both rejection records are private to the test.
type pairedClock struct {
	t     *testing.T
	dir   string
	paths valveClockFilePaths
	reads atomic.Int64
}

func pairedRuntimeClock(t *testing.T) *pairedClock {
	t.Helper()
	dir := t.TempDir()
	c := &pairedClock{t: t, dir: dir, paths: valveClockFilePaths{
		boot: "/proc/sys/kernel/random/boot_id", uptime: "/proc/uptime",
		marker:    filepath.Join(dir, "osi-irrigation-clock.json"),
		rejection: filepath.Join(dir, "osi-irrigation-clock-rejection.json"),
	}}
	c.paths.fallback = c.paths.marker + ".rejected.json"
	runtime := readValveProc(c.paths)
	if runtime.bootID == "" || !runtime.uptimeOK {
		t.Fatal("paired clock: procfs boot id or uptime unreadable")
	}
	marker := fmt.Sprintf(`{"boot_id":%q,"epoch_ms":%d,"uptime_ms":%d,"stratum":2}`, runtime.bootID, time.Now().UnixMilli(), runtime.uptimeMS)
	if err := os.WriteFile(c.paths.marker, []byte(marker+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	saved := valveClockFiles
	valveClockFiles = func() valveClockFilePaths {
		c.reads.Add(1)
		return c.paths
	}
	t.Cleanup(func() {
		valveClockFiles = saved
		valveClockState.Lock()
		delete(valveClockState.sticky, c.paths.rejection+"|"+c.paths.fallback)
		valveClockState.Unlock()
	})
	return c
}

// checkNoRejection runs before cleanup: the private directory still holds
// only the marker (no primary or fallback rejection record, no temporary
// record file) and no sticky failure is held for the private pair.
func (c *pairedClock) checkNoRejection() {
	c.t.Helper()
	entries, err := os.ReadDir(c.dir)
	if err != nil {
		c.t.Fatal(err)
	}
	names := []string{}
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	valveClockState.Lock()
	_, sticky := valveClockState.sticky[c.paths.rejection+"|"+c.paths.fallback]
	valveClockState.Unlock()
	if len(names) != 1 || names[0] != filepath.Base(c.paths.marker) || sticky {
		c.t.Errorf("paired clock: private directory holds %v, sticky failure %v; want only the marker", names, sticky)
		return
	}
	c.t.Logf("paired clock: %d clock reads; before cleanup the private directory holds only the marker (no rejection or fallback record) and no sticky failure", c.reads.Load())
}
