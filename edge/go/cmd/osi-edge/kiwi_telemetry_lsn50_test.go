package main

// Build Telemetry's LSN50 and STREGA messages against the de8abaa0 node:
// testdata/build-telemetry-de8abaa0.json holds what the pinned function node
// (8809bb5239dfb3d4) returned for each synthetic uplink, run under Node
// v20.18.3 on a copy of the seed database with the same setup statements, an
// in-memory flow context and a fixed clock. Every EUI and reading is
// synthetic.

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	v3 "github.com/eclipse/paho.mqtt.golang/packets"

	"osi-edge/internal/ingest"
	"osi-edge/internal/jsdate"
	"osi-edge/internal/jsvalue"
)

type buildTelemetryVectors struct {
	Flows  string `json:"oracle_flows_sha256"`
	NodeID string `json:"node_id"`
	Func   string `json:"func_sha256"`
	Now    string `json:"now"`
	Groups []struct {
		ID    string            `json:"id"`
		Env   map[string]string `json:"env"`
		Setup []string          `json:"setup"`
		Cases []struct {
			ID      string          `json:"id"`
			Uplink  json.RawMessage `json:"uplink"`
			Topic   *string         `json:"topic"`
			Payload *string         `json:"payload"`
			QoS     *int            `json:"qos"`
		} `json:"cases"`
	} `json:"groups"`
}

func TestBuildTelemetryOracleVectors(t *testing.T) {
	data, err := os.ReadFile("testdata/build-telemetry-de8abaa0.json")
	if err != nil {
		t.Fatal(err)
	}
	var vectors buildTelemetryVectors
	if err := json.Unmarshal(data, &vectors); err != nil {
		t.Fatal(err)
	}
	if vectors.Flows != "8867690a1cda7bd116e12eb66920048cdccc96448d40fc723b1d687ce0154d1f" || vectors.NodeID != "8809bb5239dfb3d4" {
		t.Fatalf("vectors are not from the de8abaa0 Build Telemetry node: %s %s", vectors.Flows, vectors.NodeID)
	}
	now, ok := jsdate.Parse(vectors.Now, time.UTC)
	if !ok {
		t.Fatal(vectors.Now)
	}
	var keys []string
	for _, g := range vectors.Groups {
		for key := range g.Env {
			if !slices.Contains(keys, key) {
				keys = append(keys, key)
			}
		}
	}
	published, dropped := 0, 0
	for _, g := range vectors.Groups {
		t.Run(g.ID, func(t *testing.T) {
			for _, key := range keys {
				t.Setenv(key, g.Env[key]) // env.get of an unset key is undefined, used as ''
			}
			db, err := openDB(copySeed(t, t.TempDir()))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { db.Close() })
			b := &backend{db: db}
			for _, statement := range g.Setup {
				if _, err := db.ExecContext(t.Context(), statement); err != nil {
					t.Fatal(err)
				}
			}
			for _, c := range g.Cases {
				topic, value, err := b.buildTelemetry(t.Context(), ingest.Uplink{Payload: c.Uplink, Received: now})
				if err != nil {
					t.Fatalf("%s: %v", c.ID, err)
				}
				if c.Payload == nil {
					if topic != "" {
						t.Errorf("%s: Build Telemetry returns null, Go builds %s", c.ID, topic)
					}
					dropped++
					continue
				}
				if c.QoS == nil || *c.QoS != 1 || c.Topic == nil {
					t.Fatalf("%s: vector without QoS 1 and topic", c.ID)
				}
				payload, err := jsvalue.Stringify(value)
				if err != nil {
					t.Fatal(err)
				}
				if topic != *c.Topic || string(payload) != *c.Payload {
					t.Errorf("%s:\n go   %s %s\n node %s %s", c.ID, topic, payload, *c.Topic, *c.Payload)
				}
				published++
			}
		})
	}
	t.Logf("%d messages equal to Build Telemetry's, %d uplinks it drops also dropped", published, dropped)
}

// lsn50TelemetryFrame is an LSN50 MOD3 frame: 3.3 V, 21.5 C, channel 0 and 1
// in millivolts.
func lsn50TelemetryFrame(signal, reference uint16) string {
	return base64.StdEncoding.EncodeToString(lsn50DendroPayload(3, signal, reference))
}

func lsn50TelemetryPublish(t *testing.T, local net.Conn, eui string, body string) {
	t.Helper()
	publish := v3.NewControlPacket(v3.Publish).(*v3.PublishPacket)
	publish.TopicName = "application/app-1/device/" + strings.ToLower(eui) + "/event/up"
	publish.Payload = []byte(body)
	if err := publish.Write(local); err != nil {
		t.Fatal(err)
	}
}

const (
	lsn50TelemetryEUI  = "A840410000000051"
	stregaTelemetryEUI = "A840410000000052"
)

// lsn50TelemetryUplinks sends two LSN50 MOD3 frames with a WATERMARK frame
// (FPort 11) between them, then one STREGA uplink.
func lsn50TelemetryUplinks(t *testing.T, local net.Conn) {
	t.Helper()
	if err := local.SetDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	lsn50 := `{"deviceInfo":{"devEui":"` + lsn50TelemetryEUI + `","deviceProfileName":"OSI LSN50"},"time":"2026-10-28T10:%s:00Z","fPort":%d,"data":"%s"}`
	for _, body := range []string{
		fmt.Sprintf(lsn50, "00", 2, lsn50TelemetryFrame(1000, 2000)),
		fmt.Sprintf(lsn50, "10", 11, lsn50TelemetryFrame(1000, 2000)),
		fmt.Sprintf(lsn50, "20", 2, lsn50TelemetryFrame(1100, 2000)),
	} {
		lsn50TelemetryPublish(t, local, lsn50TelemetryEUI, body)
	}
	lsn50TelemetryPublish(t, local, stregaTelemetryEUI, `{"deviceInfo":{"devEui":"`+stregaTelemetryEUI+
		`","deviceProfileName":"OSI STREGA valve"},"time":"2026-10-28T10:30:00Z","fPort":1,"object":{"Valve":1,"Battery":87}}`)
}

func lsn50TelemetryDevice(r *sdi12Rig) {
	r.exec(`INSERT INTO devices(deveui,name,type_id,user_id,created_at,updated_at,device_mode,dendro_enabled,temp_enabled,
		dendro_stroke_mm,dendro_ratio_at_retracted,dendro_ratio_at_extended) VALUES (?,'Dendro','DRAGINO_LSN50',1,'2026-01-01','2026-01-01',3,1,1,10,0.2,0.8)`,
		lsn50TelemetryEUI)
}

func (b *backend) cloudDendroPosition(eui string) (float64, bool) {
	b.cloudDendro.mu.Lock()
	defer b.cloudDendro.mu.Unlock()
	sample, ok := b.cloudDendro.previous[eui]
	return sample.positionMm, ok
}

// Linked: the two LSN50 MOD3 frames and the STREGA uplink are published once
// each with QoS 1 through the production receipt handler; the WATERMARK frame
// is not, and the second LSN50 message carries the delta from the first.
func TestLSN50StregaTelemetryLinked(t *testing.T) {
	r, broker, local, _ := sdi12CloudRig(t, "synthetic-mqtt-password", false)
	lsn50TelemetryDevice(r)
	waitFor(t, "the connected cloud client", func() bool {
		_ = r.b.cloud.Publish(sdi12CloudProbe, []byte(`{}`))
		time.Sleep(20 * time.Millisecond)
		_, probes := broker.seen(sdi12CloudProbe)
		return len(probes) > 0
	})
	lsn50TelemetryUplinks(t, local)
	waitFor(t, "three telemetry publishes", func() bool { _, p := broker.seen(sdi12CloudTopic); return len(p) >= 3 })
	time.Sleep(200 * time.Millisecond)
	_, published := broker.seen(sdi12CloudTopic)
	if len(published) != 3 {
		t.Fatalf("telemetry %d, want 3", len(published))
	}
	var lsn50 []map[string]any
	var strega map[string]any
	for _, p := range published {
		var got map[string]any
		if err := json.Unmarshal(p.payload, &got); err != nil {
			t.Fatal(err)
		}
		if p.qos != 1 || p.retain {
			t.Fatalf("qos %d retain %v: %s", p.qos, p.retain, p.payload)
		}
		switch got["deviceType"] {
		case "DRAGINO_LSN50":
			lsn50 = append(lsn50, got)
		case "STREGA_VALVE":
			strega = got
		default:
			t.Fatalf("unexpected telemetry %s", p.payload)
		}
	}
	if len(lsn50) != 2 || strega == nil {
		t.Fatalf("LSN50 %d, STREGA %v", len(lsn50), strega)
	}
	slices.SortFunc(lsn50, func(a, b map[string]any) int {
		return strings.Compare(a["timestamp"].(string), b["timestamp"].(string))
	})
	if lsn50[0]["timestamp"] != "2026-10-28T10:00:00Z" || lsn50[0]["dendro_position_raw_mm"] != 5.0 || lsn50[0]["dendro_delta_mm"] != nil ||
		lsn50[0]["dendro_stem_change_um"] != 0.0 || lsn50[0]["lsn50_mode_label"] != "MOD3" {
		t.Errorf("first LSN50 message %v", lsn50[0])
	}
	if lsn50[1]["timestamp"] != "2026-10-28T10:20:00Z" || lsn50[1]["dendro_position_raw_mm"] != 5.833 || lsn50[1]["dendro_delta_mm"] != 0.833 {
		t.Errorf("second LSN50 message %v", lsn50[1])
	}
	if strega["deviceEui"] != stregaTelemetryEUI || strega["gatewayDeviceEui"] != sdi12CloudGateway || strega["state"] != "OPEN" ||
		strega["bat_pct"] != 87.0 {
		t.Errorf("STREGA message %v", strega)
	}
	t.Logf("linked: 2 LSN50 and 1 STREGA telemetry publishes (QoS 1), none for the FPort 11 frame")
}

// Started unlinked: nothing reaches the cloud broker, yet Build Telemetry's
// delta state moves as the node's does before the account guard drops the
// message.
func TestLSN50StregaTelemetryUnlinked(t *testing.T) {
	r, broker, local, dials := sdi12CloudRig(t, "", true)
	lsn50TelemetryDevice(r)
	waitFor(t, "the refused first dial", func() bool { return dials.Load() > 0 })
	lsn50TelemetryUplinks(t, local)
	waitFor(t, "the second LSN50 position in the delta state", func() bool {
		position, ok := r.b.cloudDendroPosition(lsn50TelemetryEUI)
		return ok && position == 5.833
	})
	time.Sleep(300 * time.Millisecond)
	connects, published := broker.seen(sdi12CloudTopic)
	if n := broker.accepted.Load(); n != 0 || len(connects) != 0 || len(published) != 0 {
		t.Fatalf("accepted %d, connects %v, telemetry %d", n, connects, len(published))
	}
	t.Logf("unlinked: 0 accepted, 0 published; the delta state holds the last LSN50 position")
}

// Without a cloud client nothing is built: no database read and no state.
func TestLSN50TelemetryWithoutCloud(t *testing.T) {
	r := sdi12NewRig(t)
	lsn50TelemetryDevice(r)
	body := `{"deviceInfo":{"devEui":"` + lsn50TelemetryEUI + `","deviceProfileName":"OSI LSN50"},"fPort":2,"data":"` + lsn50TelemetryFrame(1000, 2000) + `"}`
	if err := r.b.publishKiwiTelemetry(t.Context(), ingest.Uplink{Payload: []byte(body), Received: r.now}); err != nil {
		t.Fatal(err)
	}
	if _, ok := r.b.cloudDendroPosition(lsn50TelemetryEUI); ok {
		t.Fatal("state moved without a cloud client")
	}
}
