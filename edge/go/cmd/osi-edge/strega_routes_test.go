package main

// The six STREGA settings routes over a disposable copy of the seed with
// synthetic accounts and devices, and a ChirpStack stand-in on IPv4
// loopback. Expected answers come from the de8abaa0 flow and modules:
// testdata/strega-oracle-vectors-de8abaa0.json is the output of the auth
// nodes, the authorize nodes, write-strega-expectation and liveEncoder run
// at de8abaa0 against stub seams (see the packet's strega-oracle-vectors.js).

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/chirpstack/chirpstack/api/go/v4/api"
	"github.com/google/uuid"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"osi-edge/internal/cloudmqtt"
	"osi-edge/internal/jsvalue"
)

const (
	stregaValveEUI = "A840410000000001" // owner's STREGA valve, zone 1
	stregaMotorEUI = "A840410000000002" // owner's motorized STREGA valve, zone 1
	stregaLooseEUI = "A840410000000003" // owner's STREGA valve, in no zone
	stregaGoneEUI  = "A840410000000004" // owner's STREGA valve, soft-deleted
	stregaSoilEUI  = "A840410000000005" // owner's soil sensor, zone 1
	stregaBadEUI   = "A84041000000000G" // owner's STREGA valve whose DevEUI is not hex
	stregaGateway  = "0016C001F1000001"
	stregaQueueID  = "d4e9ac79-94b1-4971-9495-96cf10c34122"
	stregaAPIKey   = "synthetic-strega-key"
	stregaRefused  = "STREGA transport did not accept the command"
)

// stregaRoute is one route with a body its auth node accepts.
type stregaRoute struct{ suffix, body string }

var stregaRoutes = []stregaRoute{
	{"interval", `{"minutes":5}`},
	{"model", `{"model":"motorized"}`},
	{"timed-action", `{"action":"OPEN","unit":"minutes","amount":2}`},
	{"magnet", `{"enabled":true}`},
	{"partial-opening", `{"action":"OPEN","percentage":50}`},
	{"flushing", `{"returnPosition":"CLOSE","percentage":20}`},
}

func (route stregaRoute) sends() bool { return route.suffix != "model" }

func (route stregaRoute) accepted() int {
	if route.sends() {
		return 202
	}
	return 200
}

// stregaEnqueue is one Enqueue the stand-in received, with what the gateway
// had committed for that frame when the call arrived.
type stregaEnqueue struct {
	eui, hex, bearer, durable string
	port                      uint32
	expires, flush            bool
}

// stregaRadio is the ChirpStack device service on loopback.
type stregaRadio struct {
	api.UnimplementedDeviceServiceServer
	mu      sync.Mutex
	calls   []stregaEnqueue
	fail    error
	durable func(eui string) string
}

func (r *stregaRadio) Enqueue(ctx context.Context, request *api.EnqueueDeviceQueueItemRequest) (*api.EnqueueDeviceQueueItemResponse, error) {
	item := request.GetQueueItem()
	call := stregaEnqueue{eui: item.GetDevEui(), hex: stregaHex(item.GetData()), port: item.GetFPort(),
		expires: item.GetExpiresAt() != nil, flush: request.GetFlushQueue() || item.GetConfirmed()}
	if header := metadata.ValueFromIncomingContext(ctx, "authorization"); len(header) == 1 {
		call.bearer = header[0]
	}
	call.durable = r.durable(item.GetDevEui())
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, call)
	if r.fail != nil {
		return nil, r.fail
	}
	return &api.EnqueueDeviceQueueItemResponse{Id: stregaQueueID}, nil
}

func (r *stregaRadio) take() []stregaEnqueue {
	r.mu.Lock()
	defer r.mu.Unlock()
	calls := r.calls
	r.calls = nil
	return calls
}

func (r *stregaRadio) refuse(err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.fail = err
}

type stregaHarness struct {
	deviceSensorHarness
	radio *stregaRadio
}

type stregaDeviceRow struct {
	eui, typeID, name           string
	model, zone, state, deleted any
	updated                     string
}

// newStregaHarness: users and zone as the sensor harness (owner id 1 admin;
// granted researcher and viewer hold a grant on zone 1); the cloud link is
// on, so a changed device row writes sync_outbox.
func newStregaHarness(t *testing.T, scoped string, devices ...stregaDeviceRow) stregaHarness {
	t.Helper()
	t.Setenv("AUTH_TOKEN_SECRET", deviceSensorSecret)
	t.Setenv("OSI_SCOPED_ACCESS", scoped)
	t.Setenv("DEVICE_EUI", stregaGateway)
	t.Setenv("DEVICE_MQTT_PASSWORD", "")
	t.Setenv("CHIRPSTACK_APP_ACTUATORS", "synthetic-actuators-app")
	t.Setenv("CHIRPSTACK_API_KEY", stregaAPIKey)
	t.Setenv("OSI_CHIRPSTACK_GRPC_DEADLINE_MS", "")
	db, err := openDB(copySeed(t, t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	h := stregaHarness{deviceSensorHarness{t, &backend{db: db}}, &stregaRadio{}}
	h.radio.durable = h.durable
	for _, statement := range []string{
		`INSERT INTO users(id,username,password_hash,created_at,role,user_uuid,disabled_at) VALUES
			(1,'owner','synthetic-unused','2026-01-01','admin','sv-owner',NULL),
			(2,'granted','synthetic-unused','2026-01-01','researcher','sv-granted',NULL),
			(3,'viewer','synthetic-unused','2026-01-01','viewer','sv-viewer',NULL),
			(4,'stranger','synthetic-unused','2026-01-01','researcher','sv-stranger',NULL),
			(5,'disabled','synthetic-unused','2026-01-01','researcher','sv-disabled','2026-01-02')`,
		`INSERT INTO irrigation_zones(id,user_id,name,zone_uuid,gateway_device_eui,timezone,sync_version,updated_at,deleted_at) VALUES
			(1,1,'One','sv-zone-1','` + stregaGateway + `','UTC',1,'2026-01-01',NULL)`,
		`INSERT INTO user_zone_assignments(assignment_uuid,user_uuid,zone_uuid,created_at) VALUES
			('sv-a1','sv-granted','sv-zone-1','2026-01-01'),
			('sv-a2','sv-viewer','sv-zone-1','2026-01-01')`,
		`INSERT INTO sync_link_state(peer_node,linked,gateway_device_eui,updated_at)
			VALUES('cloud',1,'` + stregaGateway + `','2026-01-01')
			ON CONFLICT(peer_node) DO UPDATE SET linked=1,gateway_device_eui=excluded.gateway_device_eui`,
	} {
		h.exec(statement)
	}
	for _, d := range devices {
		updated := d.updated
		if updated == "" {
			updated = "2026-01-01"
		}
		h.exec(`INSERT INTO devices(deveui,name,type_id,user_id,irrigation_zone_id,strega_model,current_state,
			created_at,updated_at,deleted_at) VALUES (?,?,?,1,?,?,?,'2026-01-01',?,?)`,
			d.eui, d.name, d.typeID, d.zone, d.model, d.state, updated, d.deleted)
	}
	h.exec("DELETE FROM sync_outbox")
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := grpc.NewServer()
	api.RegisterDeviceServiceServer(server, h.radio)
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)
	t.Setenv("CHIRPSTACK_API_URL", "http://"+listener.Addr().String())
	return h
}

// stregaFleet is the owner's devices of the authorization and effect tests.
var stregaFleet = []stregaDeviceRow{
	{eui: stregaValveEUI, typeID: valveType, name: "Valve", zone: 1},
	{eui: stregaMotorEUI, typeID: valveType, name: "Valve", model: "MOTORIZED", zone: 1},
	{eui: stregaLooseEUI, typeID: valveType, name: "Valve", model: "MOTORIZED"},
	{eui: stregaGoneEUI, typeID: valveType, name: "Valve", model: "MOTORIZED", zone: 1, deleted: "2026-01-02"},
	{eui: stregaSoilEUI, typeID: "DRAGINO_LSN50", name: "Sensor", zone: 1},
	{eui: stregaBadEUI, typeID: valveType, name: "Valve", zone: 1},
}

// durable is what the gateway had committed for a frame: the phase of the
// newest opaque owner (valve_settings) and of every expectation. It runs on
// the radio's goroutine, so it reports a failure instead of stopping the test.
func (h stregaHarness) durable(eui string) string {
	var control, expectations string
	err := h.b.db.QueryRowContext(context.Background(), `SELECT
		COALESCE((SELECT conditional_control_json FROM valve_settings WHERE device_eui=?),'{}'),
		COALESCE((SELECT group_concat(transport_json,char(10)) FROM valve_actuation_expectations WHERE device_eui=?),'')`,
		eui, eui).Scan(&control, &expectations)
	if err != nil {
		return "error: " + err.Error()
	}
	parsed, err := valveStoredJSON(control)
	if err != nil {
		return "error: " + err.Error()
	}
	var parts []string
	if owners := parsed.Get("opaque").List; len(owners) > 0 {
		last := owners[len(owners)-1]
		parts = append(parts, "opaque "+last.Get("phase").ToString()+" queue="+last.Get("queue_id").ToString())
	}
	for _, raw := range strings.Split(expectations, "\n") {
		if raw == "" {
			continue
		}
		transport, err := valveStoredJSON(raw)
		if err != nil {
			return "error: " + err.Error()
		}
		parts = append(parts, "expectation "+transport.Get("phase").ToString()+" queue="+transport.Get("queue_id").ToString())
	}
	return strings.Join(parts, "; ")
}

// snapshot is everything these routes may change.
func (h stregaHarness) snapshot() string {
	h.t.Helper()
	return h.text(`SELECT COALESCE((SELECT group_concat(quote(deveui)||quote(strega_model)||quote(current_state)||
		quote(target_state)||quote(updated_at)||quote(sync_version)||quote(deleted_at),';')
		FROM (SELECT * FROM devices ORDER BY deveui)),'')
		||'|'||(SELECT count(*) FROM sync_outbox)
		||'|'||(SELECT count(*) FROM actuator_log)
		||'|'||COALESCE((SELECT group_concat(device_eui||conditional_control_json,';') FROM valve_settings),'')
		||'|'||(SELECT count(*) FROM valve_actuation_expectations)
		||'|'||(SELECT count(*) FROM irrigation_occurrences)
		||'|'||(SELECT count(*) FROM applied_commands)`)
}

func (h stregaHarness) put(user, eui, suffix, contentType, body string) (int, string) {
	h.t.Helper()
	w := h.send(http.MethodPut, h.bearer(user), "/api/devices/"+eui+"/strega/"+suffix, contentType, body)
	return w.Code, w.Body.String()
}

// refuse asserts a refusal that writes nothing and sends nothing.
func (h stregaHarness) refuse(route stregaRoute, user, eui string, status int, want string) {
	h.t.Helper()
	before := h.snapshot()
	w := h.send(http.MethodPut, h.bearer(user), "/api/devices/"+eui+"/strega/"+route.suffix, "application/json", route.body)
	h.expect(w, status, want)
	if after := h.snapshot(); after != before {
		h.t.Fatalf("%s %s as %q wrote:\n %s\n %s", route.suffix, eui, user, before, after)
	}
	if calls := h.radio.take(); len(calls) != 0 {
		h.t.Fatalf("%s %s as %q sent %v", route.suffix, eui, user, calls)
	}
}

func (h stregaHarness) accept(route stregaRoute, user, eui string) jsvalue.Value {
	h.t.Helper()
	code, body := h.put(user, eui, route.suffix, "application/json", route.body)
	if code != route.accepted() {
		h.t.Fatalf("%s %s as %q: %d %s", route.suffix, eui, user, code, body)
	}
	if calls := h.radio.take(); len(calls) != map[bool]int{true: 1, false: 0}[route.sends()] {
		h.t.Fatalf("%s %s as %q sent %v", route.suffix, eui, user, calls)
	}
	value, err := jsvalue.Parse([]byte(body))
	if err != nil {
		h.t.Fatal(err)
	}
	return value
}

func (h stregaHarness) count(table string) int {
	h.t.Helper()
	n, err := strconv.Atoi(h.text("SELECT count(*) FROM " + table))
	if err != nil {
		h.t.Fatal(err)
	}
	return n
}

// opaqueOwners is the valve's opaque owners in order.
func (h stregaHarness) opaqueOwners(eui string) []jsvalue.Value {
	h.t.Helper()
	raw := h.text("SELECT COALESCE((SELECT conditional_control_json FROM valve_settings WHERE device_eui=?),'{}')", eui)
	parsed, err := valveStoredJSON(raw)
	if err != nil {
		h.t.Fatal(err)
	}
	return parsed.Get("opaque").List
}

// modelEvent asserts the only sync_outbox row, the linked gateway's report of
// a changed model, and removes it.
func (h stregaHarness) modelEvent(eui, model string) {
	h.t.Helper()
	got := h.text(`SELECT count(*)||' '||COALESCE(group_concat(op||' '||aggregate_key||' '||
		json_extract(payload_json,'$.strega_model')),'') FROM sync_outbox`)
	if got != "1 DEVICE_FLAGS_UPDATED "+eui+" "+model {
		h.t.Fatalf("sync_outbox = %q", got)
	}
	h.exec("DELETE FROM sync_outbox")
}

func stregaJSONBody(t *testing.T, raw json.RawMessage) string {
	t.Helper()
	value, err := jsvalue.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	return valveJSON(value)
}

type stregaVector struct {
	Route string          `json:"route"`
	Body  json.RawMessage `json:"body"`
	Row   *struct {
		DevEUI string  `json:"deveui"`
		TypeID string  `json:"type_id"`
		Name   string  `json:"name"`
		Model  *string `json:"strega_model"`
	} `json:"row"`
	DeviceState *struct {
		CurrentState string `json:"current_state"`
		UpdatedAt    string `json:"updated_at"`
	} `json:"deviceState"`
	Result struct {
		Stage      string          `json:"stage"`
		StatusCode int             `json:"statusCode"`
		Payload    json.RawMessage `json:"payload"`
		Error      string          `json:"error"`
		Lookup     string          `json:"lookup"`
		Update     string          `json:"update"`
		Seam       string          `json:"seam"`
		Frame      *struct {
			FPort      uint32          `json:"fPort"`
			Hex        string          `json:"hex"`
			Provenance json.RawMessage `json:"provenance"`
		} `json:"frame"`
		Command *struct {
			DurationMinutes int    `json:"duration_minutes"`
			DurationSeconds int    `json:"duration_seconds"`
			FlowRateSource  string `json:"flow_rate_source"`
			VolumeSource    string `json:"volume_source"`
			SameID          bool   `json:"expectation_id_is_command_id"`
		} `json:"command"`
		Log    string            `json:"log"`
		DBRuns []json.RawMessage `json:"dbRuns"`
		ACK    json.RawMessage   `json:"ack"`
	} `json:"result"`
}

var (
	stregaLogValues = regexp.MustCompile(`VALUES\s*\('([0-9A-F]{16})', (\d+|NULL), '([^']*)', NULL, '([^']*)', '[^']*'\);$`)
	stregaModelSet  = regexp.MustCompile(`^UPDATE devices SET strega_model = '([A-Z]+)' WHERE deveui = '([0-9A-F]{16})'$`)
	stregaOwnerID   = regexp.MustCompile(`^strega-config:[0-9]+:[0-9.e-]+$`)
)

// Every oracle vector through the Go route: status and body, the frame on
// the radio, the seam's durable record, actuator_log, the model write, and
// for a refusal no write and no frame.
func TestStregaOracleVectors(t *testing.T) {
	raw, err := os.ReadFile("testdata/strega-oracle-vectors-de8abaa0.json")
	if err != nil {
		t.Fatal(err)
	}
	var vectors []stregaVector
	if err := json.Unmarshal(raw, &vectors); err != nil {
		t.Fatal(err)
	}
	if len(vectors) != 36 {
		t.Fatalf("%d oracle vectors, want 36", len(vectors))
	}
	for i, v := range vectors {
		t.Run(strconv.Itoa(i)+"-"+v.Route, func(t *testing.T) {
			var devices []stregaDeviceRow
			if v.Row != nil {
				d := stregaDeviceRow{eui: v.Row.DevEUI, typeID: v.Row.TypeID, name: v.Row.Name, zone: 1}
				if v.Row.Model != nil {
					d.model = *v.Row.Model
				}
				if v.DeviceState != nil {
					d.state, d.updated = v.DeviceState.CurrentState, v.DeviceState.UpdatedAt
				}
				devices = append(devices, d)
			}
			h := newStregaHarness(t, "0", devices...)
			contentType, body := "application/json", string(v.Body)
			var text string
			if json.Unmarshal(v.Body, &text) == nil {
				contentType, body = "text/plain", text
			}
			before := h.snapshot()
			code, got := h.put("owner", stregaValveEUI, v.Route, contentType, body)
			calls := h.radio.take()
			r := v.Result
			if r.Lookup != "" && !strings.Contains(r.Lookup, "user_id = 1 AND deleted_at IS NULL") {
				t.Fatalf("oracle lookup %q", r.Lookup)
			}
			switch r.Stage {
			case "auth-node", "authorize":
				if want := stregaJSONBody(t, r.Payload); code != r.StatusCode || got != want {
					t.Fatalf("got %d %s, want %d %s", code, got, r.StatusCode, want)
				}
				if after := h.snapshot(); after != before || len(calls) != 0 {
					t.Fatalf("refusal wrote or sent: %v\n %s\n %s", calls, before, after)
				}
			case "auth-node-throw":
				want := `{"error":"device-api failed","message":"TypeError: ` + r.Error + `"}`
				if code != 500 || got != want {
					t.Fatalf("got %d %s, want 500 %s", code, got, want)
				}
				if after := h.snapshot(); after != before || len(calls) != 0 {
					t.Fatalf("throw wrote or sent: %v", calls)
				}
			case "model":
				if want := stregaJSONBody(t, r.Payload); code != 200 || got != want {
					t.Fatalf("got %d %s, want 200 %s", code, got, want)
				}
				m := stregaModelSet.FindStringSubmatch(r.Update)
				if m == nil || m[2] != stregaValveEUI {
					t.Fatalf("oracle update %q", r.Update)
				}
				if stored := h.text("SELECT strega_model FROM devices WHERE deveui=?", stregaValveEUI); stored != m[1] || len(calls) != 0 {
					t.Fatalf("strega_model %q, calls %v", stored, calls)
				}
				h.modelEvent(stregaValveEUI, m[1])
			case "encoder":
				// Frozen de8abaa0 vectors predate the timed-close refusal:
				// timed-action CLOSE now stops at ingress with 400 timed_close_not_allowed.
				if v.Route == "timed-action" && strings.Contains(stregaJSONBody(t, r.Payload), `"action":"CLOSE"`) {
					if code != 400 || got != wantTimedCloseRefusal {
						t.Fatalf("got %d %s, want 400 %s", code, got, wantTimedCloseRefusal)
					}
					if after := h.snapshot(); after != before || len(calls) != 0 {
						t.Fatalf("refused timed close wrote or sent: %v\n %s\n %s", calls, before, after)
					}
					return
				}
				h.checkEncoded(v, code, got, calls)
			default:
				t.Fatalf("unknown oracle stage %q", r.Stage)
			}
		})
	}
}

func (h stregaHarness) checkEncoded(v stregaVector, code int, got string, calls []stregaEnqueue) {
	t := h.t
	t.Helper()
	r := v.Result
	if want := stregaJSONBody(t, r.Payload); code != 202 || got != want {
		t.Fatalf("got %d %s, want 202 %s", code, got, want)
	}
	if r.ACK != nil && string(r.ACK) != "null" || len(r.DBRuns) != 0 {
		t.Fatalf("oracle sent an ACK or wrote devices: %s %v", r.ACK, r.DBRuns)
	}
	if len(calls) != 1 {
		t.Fatalf("radio calls %v", calls)
	}
	call := calls[0]
	if call.eui != stregaValveEUI || call.port != r.Frame.FPort || call.hex != r.Frame.Hex ||
		call.bearer != "Bearer "+stregaAPIKey || call.expires || call.flush {
		t.Fatalf("enqueue %+v, want %d %s", call, r.Frame.FPort, r.Frame.Hex)
	}
	m := stregaLogValues.FindStringSubmatch(r.Log)
	if m == nil {
		t.Fatalf("oracle log %q", r.Log)
	}
	logged := h.text(`SELECT group_concat(deveui||' '||quote(irrigation_zone_id)||' '||action||' '||quote(duration_minutes)||' '||
		quote(reason)||' '||(created_at GLOB '????-??-??T??:??:??.???Z'),';') FROM actuator_log`)
	if want := m[1] + " " + m[2] + " " + m[3] + " NULL '" + m[4] + "' 1"; logged != want {
		t.Fatalf("actuator_log %q, want %q", logged, want)
	}
	// The encoder writes no device state for these actions, and a local
	// command has no ledger row.
	if state := h.text("SELECT quote(target_state) FROM devices WHERE deveui=?", stregaValveEUI); state != "NULL" ||
		h.count("applied_commands") != 0 || h.count("irrigation_occurrences") != 0 {
		t.Fatalf("target_state %s, applied_commands %d", state, h.count("applied_commands"))
	}
	outbox := h.text("SELECT COALESCE(group_concat(op||' '||aggregate_key,';'),'') FROM sync_outbox")
	switch r.Seam {
	case "enqueueValveCommand":
		// dispatch.js writes the opaque owner into a new valve_settings row;
		// trg_sync_valve_settings_outbox_ai reports that row when linked.
		if outbox != "VALVE_SETTINGS_UPSERTED "+stregaValveEUI {
			t.Fatalf("sync_outbox %q", outbox)
		}
		if call.durable != "opaque ATTEMPTED queue=null" {
			t.Fatalf("committed before the enqueue: %q", call.durable)
		}
		owners := h.opaqueOwners(stregaValveEUI)
		if len(owners) != 1 || h.count("valve_actuation_expectations") != 0 {
			t.Fatalf("opaque owners %d, expectations %d", len(owners), h.count("valve_actuation_expectations"))
		}
		o := owners[0]
		if !stregaOwnerID.MatchString(o.Get("owner_id").ToString()) || o.Get("phase").ToString() != "ACCEPTED" ||
			o.Get("queue_id").ToString() != stregaQueueID || o.Get("fPort").Num != float64(r.Frame.FPort) ||
			valveJSON(o.Get("provenance")) != stregaJSONBody(t, r.Frame.Provenance) ||
			o.Get("expiresAt").Kind != jsvalue.Null || o.Get("confirmed").Truthy() {
			t.Fatalf("opaque owner %s", valveJSON(o))
		}
	case "executeValveAttempt":
		c := r.Command
		if outbox != "" {
			t.Fatalf("sync_outbox %q", outbox)
		}
		if call.durable != "expectation ATTEMPTED queue=undefined" {
			t.Fatalf("committed before the enqueue: %q", call.durable)
		}
		// A local route carries no effect key: the reservation stores NULL.
		row := h.text(`SELECT (expectation_id=command_id)||' '||quote(zone_id)||' '||quote(effect_key)||' '||commanded_duration_seconds||' '||
			quote(flow_rate_lpm)||' '||flow_rate_source||' '||quote(estimated_gross_liters)||' '||volume_source||' '||
			quote(trigger)||' '||((julianday(expected_close_at)-julianday(commanded_at))*86400) FROM valve_actuation_expectations`)
		want := "1 NULL NULL " + strconv.Itoa(c.DurationSeconds) + " NULL " + c.FlowRateSource + " NULL " + c.VolumeSource + " NULL "
		if !c.SameID || !strings.HasPrefix(row, want) || len(h.opaqueOwners(stregaValveEUI)) != 0 {
			t.Fatalf("expectation %q, want prefix %q", row, want)
		}
		transport, err := valveStoredJSON(h.text("SELECT transport_json FROM valve_actuation_expectations"))
		if err != nil {
			t.Fatal(err)
		}
		snapshot := transport.Get("effect_snapshot")
		if transport.Get("phase").ToString() != "ACCEPTED" || transport.Get("queue_id").ToString() != stregaQueueID ||
			snapshot.Get("bytes_hex").ToString() != r.Frame.Hex || snapshot.Get("fPort").Num != float64(r.Frame.FPort) ||
			snapshot.Get("encoded_duration_seconds").Num != float64(c.DurationSeconds) ||
			snapshot.Get("effect_class").ToString() != "SELF_CLOSING_OPEN" ||
			valveJSON(snapshot.Get("provenance")) != stregaJSONBody(t, r.Frame.Provenance) {
			t.Fatalf("transport %s", valveJSON(transport))
		}
		if c.DurationMinutes != (c.DurationSeconds+59)/60 {
			t.Fatalf("oracle duration_minutes %d for %d s", c.DurationMinutes, c.DurationSeconds)
		}
	default:
		t.Fatalf("oracle seam %q", r.Seam)
	}
}

// Who may write which device, in both modes. The auth nodes look the device
// up by the token user's own user_id also with scoped access on, so a zone
// grant that passes the guard still finds no valve.
func TestStregaAuthorization(t *testing.T) {
	const unknown = "A8404100000000FF"
	const valveMissing = `{"message":"Strega valve not found"}`
	for _, route := range stregaRoutes {
		t.Run("legacy "+route.suffix, func(t *testing.T) {
			h := newStregaHarness(t, "0", stregaFleet...)
			h.refuse(route, "", stregaMotorEUI, 401, `{"error":"Unauthorized","message":"Unauthorized"}`)
			h.refuse(route, "forged", stregaMotorEUI, 401, `{"error":"Unauthorized","message":"Invalid token"}`)
			h.refuse(route, "disabled", stregaMotorEUI, 401, unauthorizedResponse)
			for _, user := range []string{"granted", "viewer", "stranger"} {
				h.refuse(route, user, stregaMotorEUI, 404, valveMissing)
			}
			h.refuse(route, "owner", unknown, 404, valveMissing)
			h.refuse(route, "owner", stregaGoneEUI, 404, valveMissing)
			h.refuse(route, "owner", stregaSoilEUI, 409, `{"message":"Device is not a Strega valve"}`)
			h.accept(route, "owner", stregaMotorEUI)
			h.accept(route, "owner", strings.ToLower(stregaLooseEUI))
		})
		t.Run("scoped "+route.suffix, func(t *testing.T) {
			h := newStregaHarness(t, "1", stregaFleet...)
			const notFound = `{"message":"Device not found"}`
			h.refuse(route, "", stregaMotorEUI, 401, `{"message":"Unauthorized"}`)
			h.refuse(route, "forged", stregaMotorEUI, 401, `{"message":"Invalid token"}`)
			h.refuse(route, "disabled", stregaMotorEUI, 401, unauthorizedResponse)
			h.refuse(route, "viewer", stregaMotorEUI, 403, `{"message":"Forbidden"}`)
			h.refuse(route, "viewer", unknown, 403, `{"message":"Forbidden"}`)
			h.refuse(route, "stranger", stregaMotorEUI, 404, notFound)
			h.refuse(route, "owner", stregaLooseEUI, 404, notFound)
			h.refuse(route, "owner", stregaGoneEUI, 404, notFound)
			h.refuse(route, "owner", unknown, 404, notFound)
			h.refuse(route, "granted", stregaMotorEUI, 404, valveMissing)
			h.refuse(route, "owner", stregaSoilEUI, 409, `{"message":"Device is not a Strega valve"}`)
			h.accept(route, "owner", stregaMotorEUI)
		})
	}
}

// A path the http-in node would not match is refused by the guard.
func TestStregaRouteGuard(t *testing.T) {
	for _, scoped := range []string{"0", "1"} {
		h := newStregaHarness(t, scoped, stregaFleet...)
		before := h.snapshot()
		for _, route := range stregaRoutes {
			path := "/api/devices/" + stregaMotorEUI + "/strega/" + route.suffix
			for _, target := range []string{
				path + "/",
				"/api/devices/" + stregaMotorEUI + "/STREGA/" + route.suffix,
				"/api/devices/A8404100000000%30%32/strega/" + route.suffix,
			} {
				w := h.send(http.MethodPut, h.bearer("owner"), target, "application/json", route.body)
				h.expect(w, 404, `{"message":"Device config route not found"}`)
			}
		}
		if after := h.snapshot(); after != before || len(h.radio.take()) != 0 {
			t.Fatalf("scoped=%s: a refused path wrote or sent", scoped)
		}
	}
}

// Without an actuators application the encoder refuses before any write;
// the model route sends nothing and still stores the model.
func TestStregaMissingActuatorsApplication(t *testing.T) {
	for _, scoped := range []string{"0", "1"} {
		h := newStregaHarness(t, scoped, stregaFleet...)
		t.Setenv("CHIRPSTACK_APP_ACTUATORS", " ")
		for _, route := range stregaRoutes {
			if !route.sends() {
				h.accept(route, "owner", stregaMotorEUI)
				continue
			}
			h.refuse(route, "owner", stregaMotorEUI, 503,
				`{"error":"transport_unavailable","message":"Missing CHIRPSTACK_APP_ACTUATORS; refusing STREGA downlink"}`)
		}
	}
}

// A transport failure leaves the attempt recorded with its phase and logs
// nothing; a resend is a new owner and a new frame, never a replay.
func TestStregaTransportFailures(t *testing.T) {
	interval := stregaRoutes[0]
	h := newStregaHarness(t, "0", stregaFleet...)
	sendOnce := func(route stregaRoute, eui string, status int, want string) {
		t.Helper()
		if code, body := h.put("owner", eui, route.suffix, "application/json", route.body); code != status || body != want {
			t.Fatalf("%s: %d %s, want %d %s", route.suffix, code, body, status, want)
		}
		if calls := h.radio.take(); len(calls) != 1 || calls[0].hex != map[string]string{"interval": "00050002", "timed-action": "4102"}[route.suffix] {
			t.Fatalf("%s sent %v", route.suffix, calls)
		}
	}
	h.radio.refuse(status.Error(codes.InvalidArgument, "synthetic rejection"))
	sendOnce(interval, stregaValveEUI, 422, `{"error":"enqueue_rejected","message":"`+stregaRefused+`"}`)
	h.radio.refuse(status.Error(codes.DeadlineExceeded, "synthetic loss"))
	for range 2 {
		sendOnce(interval, stregaValveEUI, 503, `{"error":"UNKNOWN","message":"`+stregaRefused+`"}`)
	}
	h.radio.refuse(nil)
	h.accept(interval, "owner", stregaValveEUI)
	owners := h.opaqueOwners(stregaValveEUI)
	var phases []string
	ids := map[string]bool{}
	for _, o := range owners {
		phases = append(phases, o.Get("phase").ToString())
		ids[o.Get("owner_id").ToString()] = true
	}
	if strings.Join(phases, ",") != "enqueue_rejected,UNKNOWN,UNKNOWN,ACCEPTED" || len(ids) != 4 {
		t.Fatalf("opaque owners %v, %d ids", phases, len(ids))
	}
	if logged := h.count("actuator_log"); logged != 1 {
		t.Fatalf("actuator_log %d rows, want 1 for the accepted frame", logged)
	}

	// A lost timed open keeps its expectation UNKNOWN and logs nothing.
	h.radio.refuse(status.Error(codes.DeadlineExceeded, "synthetic loss"))
	timed := stregaRoutes[2]
	sendOnce(timed, stregaMotorEUI, 503, `{"error":"UNKNOWN","message":"`+stregaRefused+`"}`)
	if phase := h.text("SELECT json_extract(transport_json,'$.phase') FROM valve_actuation_expectations WHERE device_eui=?",
		stregaMotorEUI); phase != "UNKNOWN" || h.count("actuator_log") != 1 {
		t.Fatalf("lost timed open: phase %s, actuator_log %d", phase, h.count("actuator_log"))
	}
}

// The client constructor and normalizeDevice refuse before the opaque
// attempt is written.
func TestStregaRefusedBeforeAttempt(t *testing.T) {
	h := newStregaHarness(t, "0", stregaFleet...)
	interval := stregaRoutes[0]
	h.refuse(interval, "owner", stregaBadEUI, 503, `{"error":"invalid_device_eui","message":"`+stregaRefused+`"}`)
	t.Setenv("CHIRPSTACK_API_KEY", "")
	h.refuse(interval, "owner", stregaValveEUI, 503, `{"error":"UNKNOWN","message":"`+stregaRefused+`"}`)
}

// A stored conditional-irrigation occurrence holds the valve against a timed
// open only; every other setting goes through enqueueValveCommand.
func TestStregaConditionalHold(t *testing.T) {
	h := newStregaHarness(t, "0", stregaFleet...)
	h.exec(`INSERT INTO irrigation_occurrences(schedule_uuid,local_date,local_time,device_eui,due_at,state,command_id)
		VALUES('sv-schedule','2026-01-01','06:00',?,'2026-01-01T06:00:00.000Z','RESERVED','sv-held')`, stregaMotorEUI)
	timed := stregaRoutes[2]
	h.refuse(timed, "owner", stregaMotorEUI, 409,
		`{"error":"valve_busy","message":"A conditional irrigation run on this valve is not resolved yet"}`)
	for _, route := range stregaRoutes {
		if route.suffix == timed.suffix {
			continue
		}
		h.accept(route, "owner", stregaMotorEUI)
	}
	closeTimed := stregaRoute{"timed-action", `{"action":"CLOSE","unit":"minutes","amount":2}`}
	h.refuse(closeTimed, "owner", stregaMotorEUI, 400,
		`{"code":"timed_close_not_allowed","message":"A timed close can reopen the valve. Use plain CLOSE instead."}`)
	partialClose := stregaRoute{"partial-opening", `{"action":"CLOSE","percentage":40}`}
	h.accept(partialClose, "owner", stregaMotorEUI)
}

// stregaHoldRecords is testdata/strega-hold-records-de8abaa0.json, written by
// the 8d fix packet's hold-fixture.js: linked conditional records built with
// the de8abaa0 effects module and its observationState verdicts, for the
// device's stored state and for an empty one.
type stregaHoldRecords struct {
	Cases []struct {
		Name, EUI   string
		EffectClass string `json:"effect_class"`
		Stored      struct {
			Verdict struct{ Blocks bool } `json:"verdict"`
		} `json:"stored"`
		Empty struct {
			Verdict struct{ Blocks bool } `json:"verdict"`
		} `json:"empty"`
	} `json:"cases"`
	SQL []string `json:"sql"`
}

// A timed open decides the conditional hold on the device's stored state, as
// executeValveAttempt reads it in its reservation (Neon B1): a completed
// SELF_CLOSING_OPEN run holds a valve that last reported OPEN, and a
// CLOSE_ONLY owner releases a valve that reported CLOSED after the attempt.
// The oracle's verdict on an empty state is the opposite in both cases.
func TestStregaLinkedConditionalHold(t *testing.T) {
	raw, err := os.ReadFile("testdata/strega-hold-records-de8abaa0.json")
	if err != nil {
		t.Fatal(err)
	}
	var records stregaHoldRecords
	if err := json.Unmarshal(raw, &records); err != nil {
		t.Fatal(err)
	}
	if len(records.Cases) != 2 || records.Cases[0].EffectClass != "SELF_CLOSING_OPEN" || records.Cases[1].EffectClass != "CLOSE_ONLY" ||
		!records.Cases[0].Stored.Verdict.Blocks || records.Cases[0].Empty.Verdict.Blocks ||
		records.Cases[1].Stored.Verdict.Blocks || !records.Cases[1].Empty.Verdict.Blocks {
		t.Fatalf("oracle records: %s", raw)
	}
	held, released := records.Cases[0].EUI, records.Cases[1].EUI
	timed := stregaRoutes[2]
	for _, scoped := range []string{"0", "1"} {
		h := newStregaHarness(t, scoped)
		for _, statement := range records.SQL {
			h.exec(statement)
		}
		h.refuse(timed, "owner", held, 409,
			`{"error":"valve_busy","message":"A conditional irrigation run on this valve is not resolved yet"}`)
		expectations := h.count("valve_actuation_expectations")
		v := h.accept(timed, "owner", released)
		if v.Get("status").ToString() != "queued" || v.Get("warning").Kind != jsvalue.Undefined {
			t.Fatal(valveJSON(v))
		}
		if got := h.count("valve_actuation_expectations"); got != expectations+1 {
			t.Fatalf("scoped=%s: %d expectations after the open, want %d", scoped, got, expectations+1)
		}
		if got := h.text(`SELECT quote(zone_id)||' '||flow_rate_source||' '||commanded_duration_seconds||' '||volume_source
			FROM valve_actuation_expectations WHERE device_eui=? ORDER BY rowid DESC LIMIT 1`, released); got != "NULL none 120 unknown" {
			t.Fatalf("scoped=%s: expectation %s", scoped, got)
		}
		if got := h.text("SELECT quote(current_state)||' '||quote(target_state) FROM devices WHERE deveui=?", released); got != "'CLOSED' NULL" {
			t.Fatalf("scoped=%s: device %s", scoped, got)
		}
		// The hold reads the state again on every open.
		h.exec("UPDATE devices SET current_state='OPEN' WHERE deveui=?", released)
		h.exec("UPDATE devices SET current_state='CLOSED' WHERE deveui=?", held)
		h.refuse(timed, "owner", released, 409,
			`{"error":"valve_busy","message":"A conditional irrigation run on this valve is not resolved yet"}`)
		h.accept(timed, "owner", held)
	}
}

// With scoped access on, write-strega-expectation re-checks the trimmed actor
// of a timed open only (live-authorize.js:336-338, 361-363, 384-413). The
// auth node and the guard bind the stored user_uuid as it is, so a
// whitespace-only or padded one passes them and is refused here, after the
// encoder's actuators check, with no write, ACK or frame (Neon B2).
func TestStregaTimedOpenDispatchScope(t *testing.T) {
	timedOpen := stregaRoutes[2]
	timedClose := stregaRoute{"timed-action", `{"action":"CLOSE","unit":"minutes","amount":2}`}
	partialClose := stregaRoute{"partial-opening", `{"action":"CLOSE","percentage":40}`}
	for _, c := range []struct{ uuid, want string }{
		{"   ", `{"error":"scope_actor_required","message":"STREGA command requires an authenticated actor"}`},
		{" sv-owner ", `{"error":"scope_denied","message":"unknown user"}`},
	} {
		t.Run(strconv.Quote(c.uuid), func(t *testing.T) {
			h := newStregaHarness(t, "1", stregaFleet...)
			h.exec("UPDATE users SET user_uuid=? WHERE id=1", c.uuid)
			h.refuse(timedOpen, "owner", stregaMotorEUI, 403, c.want)
			t.Setenv("CHIRPSTACK_APP_ACTUATORS", "")
			h.refuse(timedOpen, "owner", stregaMotorEUI, 503,
				`{"error":"transport_unavailable","message":"Missing CHIRPSTACK_APP_ACTUATORS; refusing STREGA downlink"}`)
			t.Setenv("CHIRPSTACK_APP_ACTUATORS", "synthetic-actuators-app")
			h.refuse(timedClose, "owner", stregaMotorEUI, 400,
				`{"code":"timed_close_not_allowed","message":"A timed close can reopen the valve. Use plain CLOSE instead."}`)
			h.accept(partialClose, "owner", stregaMotorEUI)
			if n := h.count("applied_commands"); n != 0 {
				t.Fatalf("%d applied_commands rows", n)
			}
		})
	}
}

// The accepted timed open reports the stored OPEN state it was sent over;
// a closed valve gets no note.
func TestStregaTimedOpenLastReport(t *testing.T) {
	h := newStregaHarness(t, "0", stregaDeviceRow{eui: stregaValveEUI, typeID: valveType, name: "Valve", zone: 1,
		state: "OPEN", updated: "2026-01-02T03:04:05.000Z"},
		stregaDeviceRow{eui: stregaMotorEUI, typeID: valveType, name: "Valve", zone: 1, state: "CLOSED"})
	timed := stregaRoutes[2]
	if v := h.accept(timed, "owner", stregaValveEUI); v.Get("warning").ToString() != "valve_last_reported_open" ||
		valveJSON(v.Get("valve_last_report")) != `{"state":"OPEN","since":"2026-01-02T03:04:05.000Z"}` {
		t.Fatal(valveJSON(v))
	}
	if v := h.accept(timed, "owner", stregaMotorEUI); v.Get("warning").Kind != jsvalue.Undefined {
		t.Fatal(valveJSON(v))
	}
}

// With a linked gateway and a connected client, an accepted setting reports
// the valve CLOSED on devices/<gateway>/status, and a refusal reports nothing.
func TestStregaCloudStatus(t *testing.T) {
	h := newStregaHarness(t, "0", stregaFleet...)
	t.Setenv("DEVICE_MQTT_PASSWORD", "synthetic-broker")
	broker := newMQTTStandIn(t)
	client, err := cloudmqtt.Start(t.Context(), func() error { return nil },
		"mqtt://"+broker.ln.Addr().String(), "fixture-client", "fixture-user", "fixture-broker", imagePath)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	h.b.cloud = client
	topic := "devices/" + stregaGateway + "/status"
	waitFor(t, "the connected client", func() bool {
		_ = client.Publish("devices/"+stregaGateway+"/telemetry", []byte(`{"probe":true}`))
		time.Sleep(20 * time.Millisecond)
		_, _, topics := broker.seen()
		return len(topics) > 0
	})
	h.refuse(stregaRoutes[4], "owner", stregaValveEUI, 409,
		`{"message":"Partial opening is only supported for motorized Strega valves"}`)
	h.accept(stregaRoutes[1], "owner", stregaValveEUI) // the model sends nothing
	h.accept(stregaRoutes[3], "owner", stregaValveEUI)
	// A timed open also reports CLOSED: "Build Status + ACK" says OPEN only
	// for the actions OPEN and OPEN_FOR_DURATION, and its action is
	// TIMED_ACTION (0.9 parity, O1).
	h.accept(stregaRoutes[2], "owner", stregaValveEUI)
	h.b.cloudSequences.Wait()
	status := regexp.MustCompile(`^` + regexp.QuoteMeta(topic+` {"deviceEui":"`+stregaValveEUI+`","gatewayDeviceEui":"`+stregaGateway+
		`","state":"CLOSED","timestamp":"`) + `\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d\.\d{3}Z"}$`)
	statuses := 0
	for _, seen := range broker.published() {
		switch {
		case strings.HasPrefix(seen, topic+" "):
			if !status.MatchString(seen) {
				t.Fatalf("status publish %s", seen)
			}
			statuses++
		case strings.HasPrefix(seen, "devices/"+stregaGateway+"/command_ack "):
			t.Fatal("a local setting has no command to acknowledge")
		}
	}
	if statuses != 2 {
		t.Fatalf("%d status publishes in %v, want 2", statuses, broker.published())
	}
	at := time.Date(2026, 1, 2, 3, 4, 5, 6_000_000, time.UTC)
	if got := string(stregaStatusMessage(stregaValveEUI, stregaGateway, at)); got !=
		`{"deviceEui":"A840410000000001","gatewayDeviceEui":"0016C001F1000001","state":"CLOSED","timestamp":"2026-01-02T03:04:05.006Z"}` {
		t.Fatal(got)
	}
}

// The model route stores the model without the device's sync_version and
// reports the change when linked; an unchanged model reports nothing.
func TestStregaModelStore(t *testing.T) {
	h := newStregaHarness(t, "0", stregaFleet...)
	model := stregaRoute{"model", `{"model":"Standard"}`}
	row := "SELECT quote(strega_model)||' '||quote(sync_version)||' '||quote(updated_at) FROM devices WHERE deveui=?"
	before := h.text(row, stregaMotorEUI)
	if !strings.HasPrefix(before, "'MOTORIZED' ") {
		t.Fatal(before)
	}
	if v := h.accept(model, "owner", stregaMotorEUI); valveJSON(v) !=
		`{"status":"APPLIED","confirmation":"stored_locally","strega_model":"STANDARD","motorized":false}` {
		t.Fatal(valveJSON(v))
	}
	h.modelEvent(stregaMotorEUI, "STANDARD")
	if v := h.text(row, stregaMotorEUI); v != "'STANDARD' "+strings.TrimPrefix(before, "'MOTORIZED' ") {
		t.Fatalf("%s after %s", v, before)
	}
	h.accept(model, "owner", stregaMotorEUI)
	if n := h.count("sync_outbox"); n != 0 {
		t.Fatalf("unchanged model wrote %d outbox rows", n)
	}
	// The advanced routes read the stored model at once.
	h.refuse(stregaRoutes[5], "owner", stregaMotorEUI, 409, `{"message":"Flushing is only supported for motorized Strega valves"}`)
}

// The six STREGA http-in nodes of the shipped flow, and only these, are Go
// routes, each behind scoped-device-config-guard.
func TestStregaRoutesMatchFlow(t *testing.T) {
	raw, err := os.ReadFile("../../../../conf/full_raspberrypi_bcm27xx_bcm2709/files/usr/share/flows.json")
	if err != nil {
		t.Fatal(err)
	}
	var nodes []struct {
		ID     string     `json:"id"`
		Type   string     `json:"type"`
		Method string     `json:"method"`
		URL    string     `json:"url"`
		Wires  [][]string `json:"wires"`
	}
	if err := json.Unmarshal(raw, &nodes); err != nil {
		t.Fatal(err)
	}
	var flow, served []string
	for _, n := range nodes {
		if n.Type != "http in" || !strings.Contains(n.URL, "/strega/") {
			continue
		}
		if len(n.Wires) != 1 || !slices.Equal(n.Wires[0], []string{"scoped-device-config-guard"}) {
			t.Fatalf("%s is wired to %v", n.ID, n.Wires)
		}
		flow = append(flow, strings.ToUpper(n.Method)+" "+n.URL)
	}
	for _, rt := range routes {
		if path := "/" + strings.Join(rt.segments, "/"); strings.Contains(path, "/strega/") {
			served = append(served, rt.method+" "+path)
		}
	}
	slices.Sort(flow)
	slices.Sort(served)
	if len(flow) != 6 || !slices.Equal(flow, served) {
		t.Fatalf("flow %v, Go %v", flow, served)
	}
}

// The encoder's own checks and its frames, as liveEncoder builds them; the
// cloud slice (8e) passes data.fPort through.
func TestEncodeStregaCommand(t *testing.T) {
	for _, tc := range []struct {
		cmd       stregaCommand
		port      uint32
		hex, code string
	}{
		{stregaCommand{action: stregaSetInterval, closedMinutes: 10, openMinutes: 2}, 11, "000A0002", ""},
		{stregaCommand{action: stregaSetInterval, closedMinutes: 255, openMinutes: 7, tamperDisabled: true}, 11, "01FF0007", ""},
		{stregaCommand{action: stregaSetInterval, closedMinutes: 0, openMinutes: 2}, 0, "", "invalid_interval"},
		{stregaCommand{action: stregaSetInterval, closedMinutes: 5, openMinutes: 2.5}, 0, "", "invalid_interval"},
		{stregaCommand{action: stregaTimedAction, valveAction: "CLOSE", unit: "MINUTES", amount: 5}, 2, "4005", ""},
		{stregaCommand{action: stregaTimedAction, valveAction: "OPEN", unit: "SECONDS", amount: 90}, 2, "215A", ""},
		{stregaCommand{action: stregaTimedAction, valveAction: "OPEN", unit: "HOURS", amount: 2}, 2, "8102", ""},
		{stregaCommand{action: stregaTimedAction, valveAction: "OPEN", unit: "DAYS", amount: 2}, 0, "", "invalid_timed_action"},
		{stregaCommand{action: stregaTimedAction, valveAction: "OPEN", unit: "HOURS", amount: 256}, 0, "", "invalid_timed_action"},
		{stregaCommand{action: stregaSetMagnetMode, enabled: true}, 22, "31", ""},
		{stregaCommand{action: stregaSetMagnetMode}, 22, "30", ""},
		{stregaCommand{action: stregaPartialOpening, valveAction: "OPEN", percentage: 50}, 27, "3132", ""},
		{stregaCommand{action: stregaPartialOpening, valveAction: "CLOSE", percentage: 100}, 27, "3064", ""},
		{stregaCommand{action: stregaPartialOpening, valveAction: "OPEN", percentage: 101}, 0, "", "invalid_partial_opening"},
		{stregaCommand{action: stregaSetFlushing, returnPosition: "CLOSE", percentage: 20}, 28, "3014", ""},
		{stregaCommand{action: stregaSetFlushing, returnPosition: "UP", percentage: 20}, 0, "", "invalid_flushing"},
		{stregaCommand{action: stregaSetMagnetMode, enabled: true, fPort: 99}, 99, "31", ""},
		{stregaCommand{action: "OPEN"}, 0, "", "unsupported_action"},
	} {
		port, frame, refusal := encodeStregaCommand(tc.cmd)
		code := ""
		if refusal != nil {
			code = refusal.code
		}
		if port != tc.port || stregaHex(frame) != tc.hex || code != tc.code {
			t.Errorf("%+v: %d %s %q, want %d %s %q", tc.cmd, port, stregaHex(frame), code, tc.port, tc.hex, tc.code)
		}
	}
	for _, tc := range []struct {
		cmd  stregaCommand
		text string
	}{
		{stregaCommand{action: stregaPartialOpening, valveAction: "OPEN", percentage: 50}, "SET_PARTIAL_OPENING 50%"},
		{stregaCommand{action: stregaSetFlushing, returnPosition: "CLOSE", percentage: 20}, "SET_FLUSHING 20% -> CLOSE"},
		{stregaCommand{action: stregaSetMagnetMode, enabled: true}, "SET_MAGNET_MODE"},
	} {
		if got := tc.cmd.logAction(); got != tc.text {
			t.Errorf("logAction %q, want %q", got, tc.text)
		}
	}
	if !stregaOwnerID.MatchString(stregaConfigOwner(time.UnixMilli(1767225600000))) {
		t.Fatal(stregaConfigOwner(time.UnixMilli(1767225600000)))
	}
}

// stregaPanicReader stands in for uuid's random source. It panics on the
// timed open's own goroutine at the expectation id, the first value the route
// draws inside the valve's writer, after noting that it fired and whether the
// writer is held there.
type stregaPanicReader struct {
	b     *backend
	fired *bool
	held  *bool
}

const stregaSyntheticPanic = "synthetic panic inside the valve writer"

func (r stregaPanicReader) Read([]byte) (int, error) {
	*r.fired = true
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if unlock, err := r.b.valves.lock(ctx, stregaValveEUI, ""); err == nil {
		unlock()
	} else {
		*r.held = true
	}
	panic(stregaSyntheticPanic)
}

// A panic inside the radio attempt must not strand the valve's writer (R2).
// The router recovers the panic and answers 500; the next command on the
// valve must still get the writer, and the panicked attempt wrote and sent
// nothing.
func TestStregaRoutePanicReleasesValveWriter(t *testing.T) {
	h := newStregaHarness(t, "0", stregaFleet...)
	before := h.snapshot()
	fired, held := false, false
	uuid.SetRand(stregaPanicReader{h.b, &fired, &held})
	t.Cleanup(func() { uuid.SetRand(nil) })
	code, body := h.put("owner", stregaValveEUI, stregaRoutes[2].suffix, "application/json", stregaRoutes[2].body)
	uuid.SetRand(nil)
	if !fired || !held {
		t.Fatalf("the synthetic panic fired %v with the writer held %v; want it inside the writer", fired, held)
	}
	if code != 500 || body != "Internal Server Error" {
		t.Fatalf("answered %d %q; want the router's 500", code, body)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	unlock, err := h.b.valves.lock(ctx, stregaValveEUI, "")
	if err != nil {
		t.Fatalf("the valve writer is still held after the panic: %v", err)
	}
	unlock()
	if after := h.snapshot(); after != before {
		t.Fatalf("the panicked attempt wrote:\n%s\nwant\n%s", after, before)
	}
	if calls := h.radio.take(); len(calls) != 0 {
		t.Fatalf("the panicked attempt sent %v", calls)
	}
	h.accept(stregaRoutes[2], "owner", stregaValveEUI)
}
