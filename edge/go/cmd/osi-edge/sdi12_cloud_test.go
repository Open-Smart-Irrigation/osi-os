package main

// SDI-12 cloud telemetry through the production wiring: the local ingest
// client, the SDI-12 handler, the Kiwi telemetry receipt handler,
// resolveCloudConnect and the real cloud MQTT client behind cloudDialGate.
// Both brokers are IPv4 loopback stand-ins; every EUI, credential and
// reading is synthetic.

import (
	"context"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	v5 "github.com/eclipse/paho.golang/packets"
	v3 "github.com/eclipse/paho.mqtt.golang/packets"

	"osi-edge/internal/cloudmqtt"
	"osi-edge/internal/ingest"
)

const (
	sdi12CloudGateway  = "0016C001F1000001"
	sdi12CloudPrevious = "0016C001F1000002"
	sdi12CloudProbe    = "devices/" + sdi12CloudGateway + "/probe"
	sdi12CloudTopic    = "devices/" + sdi12CloudGateway + "/telemetry"
)

type sdi12CloudPublish struct {
	topic   string
	payload []byte
	qos     byte
	retain  bool
}

// sdi12CloudBroker is an MQTT 5 cloud broker stand-in that counts every TCP
// connection it accepts, before any packet, and keeps each PUBLISH whole.
type sdi12CloudBroker struct {
	ln        net.Listener
	accepted  atomic.Int32
	mu        sync.Mutex
	connects  []string // CONNECT client id and user name
	published []sdi12CloudPublish
}

func newSDI12CloudBroker(t *testing.T) *sdi12CloudBroker {
	t.Helper()
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	m := &sdi12CloudBroker{ln: ln}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			m.accepted.Add(1)
			go m.serve(conn)
		}
	}()
	return m
}

func (m *sdi12CloudBroker) serve(conn net.Conn) {
	defer conn.Close()
	for {
		packet, err := v5.ReadPacket(conn)
		if err != nil {
			return
		}
		var reply *v5.ControlPacket
		switch p := packet.Content.(type) {
		case *v5.Connect:
			m.mu.Lock()
			m.connects = append(m.connects, p.ClientID+" "+p.Username)
			m.mu.Unlock()
			reply = v5.NewControlPacket(v5.CONNACK)
		case *v5.Publish:
			m.mu.Lock()
			m.published = append(m.published, sdi12CloudPublish{p.Topic, slices.Clone(p.Payload), p.QoS, p.Retain})
			m.mu.Unlock()
			if p.QoS == 1 {
				reply = v5.NewControlPacket(v5.PUBACK)
				reply.Content.(*v5.Puback).PacketID = p.PacketID
			}
		case *v5.Pingreq:
			reply = v5.NewControlPacket(v5.PINGRESP)
		case *v5.Disconnect:
			return
		}
		if reply != nil {
			if _, err := reply.WriteTo(conn); err != nil {
				return
			}
		}
	}
}

func (m *sdi12CloudBroker) seen(topic string) (connects []string, published []sdi12CloudPublish) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, p := range m.published {
		if p.topic == topic {
			published = append(published, p)
		}
	}
	return slices.Clone(m.connects), published
}

// sdi12CloudRig starts the production chain with the given current broker
// password. stale stores the previous link's broker client id and
// credentials where Node-RED kept them, under a synthetic data root.
func sdi12CloudRig(t *testing.T, password string, stale bool) (*sdi12Rig, *sdi12CloudBroker, net.Conn, *atomic.Int32) {
	t.Helper()
	root := t.TempDir()
	t.Setenv("OSI_EDGE_DATA_ROOT", root)
	// resolveCloudConnect keeps its store in /data/db.
	if err := os.MkdirAll(filepath.Join(root, "data/db"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DEVICE_EUI", sdi12CloudGateway)
	t.Setenv("DEVICE_MQTT_PASSWORD", password)
	r := sdi12NewRig(t)
	if stale {
		dir := filepath.Join(root, "srv/node-red")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		flows := `[{"id":"` + cloudBrokerNodeID + `","clientid":"device_` + sdi12CloudPrevious + `"}]`
		creds := `{"` + cloudBrokerNodeID + `":{"user":"` + sdi12CloudPrevious + `","password":"synthetic-previous"}}`
		if err := os.WriteFile(filepath.Join(dir, "flows.json"), []byte(flows), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "flows_cred.json"), []byte(creds), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	broker := newSDI12CloudBroker(t)
	connect, err := resolveCloudConnect(sdi12CloudGateway, password)
	if err != nil {
		t.Fatal(err)
	}
	if stale && (connect.User != sdi12CloudPrevious || connect.Password != "synthetic-previous") {
		t.Fatalf("the stored credentials of the previous link were not resolved: %+v", connect)
	}
	var dials atomic.Int32
	r.b.cloud, err = cloudmqtt.Start(t.Context(), r.b.cloudDialGate(t.Context(), func() error { dials.Add(1); return nil }),
		"mqtt://"+broker.ln.Addr().String(), connect.ClientID, connect.User, connect.Password, imagePath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(r.b.cloud.Close)
	service := ingest.New()
	service.Handle("sdi12", func(ctx context.Context, u ingest.Uplink) error { return r.s.handle(r.b, ctx, u) })
	service.HandleOnReceipt("kiwi telemetry", r.b.publishKiwiTelemetry)
	r.b.ingest = service
	local := sdi12StartLocal(t, service)
	t.Cleanup(service.Stop)
	return r, broker, local, &dials
}

// sdi12CloudUplink delivers two SDI-12 readings from the local broker to the
// ingest client, as ChirpStack does, and waits until both are stored.
func sdi12CloudUplinks(t *testing.T, r *sdi12Rig, local net.Conn) {
	t.Helper()
	if err := local.SetDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	for i, at := range []string{"2026-10-28T10:00:00.123456Z", "2026-10-28T10:20:00.123456Z"} {
		envelope := sdi12TestFrame(i+1, sdi12TestRaw)
		envelope["time"] = at
		payload, err := json.Marshal(envelope)
		if err != nil {
			t.Fatal(err)
		}
		publish := v3.NewControlPacket(v3.Publish).(*v3.PublishPacket)
		publish.TopicName = "application/app-1/device/" + strings.ToLower(sdi12TestEUI) + "/event/up"
		publish.Payload = payload
		if err := publish.Write(local); err != nil {
			t.Fatal(err)
		}
	}
	waitFor(t, "two stored SDI-12 readings", func() bool {
		var n int
		return r.b.db.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM device_data WHERE deveui=?", sdi12TestEUI).Scan(&n) == nil && n == 2
	})
}

// Linked by the current broker password alone (the copied seed holds no
// sync_link_state, installation or server user): both SDI-12 readings are
// stored and each is published once to devices/<eui>/telemetry as the Kiwi
// message with deviceType DRAGINO_SDI12 and null WATERMARK values.
func TestSDI12CloudTelemetryLinked(t *testing.T) {
	r, broker, local, _ := sdi12CloudRig(t, "synthetic-mqtt-password", false)
	// The client drops publishes until CONNACK; probe on a topic of its own.
	waitFor(t, "the connected cloud client", func() bool {
		_ = r.b.cloud.Publish(sdi12CloudProbe, []byte(`{}`))
		time.Sleep(20 * time.Millisecond)
		_, probes := broker.seen(sdi12CloudProbe)
		return len(probes) > 0
	})
	sdi12CloudUplinks(t, r, local)
	waitFor(t, "two telemetry publishes", func() bool { _, p := broker.seen(sdi12CloudTopic); return len(p) >= 2 })
	time.Sleep(100 * time.Millisecond)
	connects, published := broker.seen(sdi12CloudTopic)
	if len(connects) != 1 || connects[0] != "device_"+sdi12CloudGateway+" "+sdi12CloudGateway || len(published) != 2 {
		t.Fatalf("connects %v, telemetry %d", connects, len(published))
	}
	for i, p := range published {
		var got map[string]any
		if err := json.Unmarshal(p.payload, &got); err != nil {
			t.Fatal(err)
		}
		if p.qos != 1 || p.retain || got["deviceEui"] != sdi12TestEUI || got["deviceType"] != "DRAGINO_SDI12" {
			t.Fatalf("telemetry %d: qos %d retain %v %s", i, p.qos, p.retain, p.payload)
		}
		for _, key := range []string{"swt_wm1", "swt_wm2"} {
			if value, ok := got[key]; !ok || value != nil {
				t.Fatalf("telemetry %d: %s = %v, want null: %s", i, key, value, p.payload)
			}
		}
	}
	r.expect("SELECT COUNT(*) FROM sync_link_state", "0")
	t.Logf("linked by password: 1 connection, 2 SDI-12 readings stored, 2 DRAGINO_SDI12 telemetry publishes (QoS 1, not retained)")
}

// Started unlinked (empty current password) with the previous link's broker
// credentials still stored: the readings are stored, the cloud broker never
// sees a TCP connection and nothing is published, also after a direct
// telemetry attempt.
func TestSDI12CloudTelemetryStartedUnlinked(t *testing.T) {
	r, broker, local, dials := sdi12CloudRig(t, "", true)
	waitFor(t, "the refused first dial", func() bool { return dials.Load() > 0 })
	sdi12CloudUplinks(t, r, local)
	if err := r.b.cloud.Publish(sdi12CloudTopic, []byte(`{"direct":true}`)); err != nil {
		t.Fatal(err)
	}
	time.Sleep(300 * time.Millisecond)
	connects, published := broker.seen(sdi12CloudTopic)
	if n := broker.accepted.Load(); n != 0 || len(connects) != 0 || len(published) != 0 {
		t.Fatalf("accepted %d, connects %v, telemetry %d", n, connects, len(published))
	}
	if r.b.cloudLinked() {
		t.Fatal("cloudLinked with an empty current password")
	}
	t.Logf("started unlinked with stale stored credentials: %d dial attempts refused before any connection, 0 accepted, 0 published, 2 readings stored", dials.Load())
}
