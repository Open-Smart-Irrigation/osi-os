package main

// The WATERMARK contact message through the production chain: the local ingest
// client with every LSN50 handler that main registers, the Kiwi telemetry
// receipt handler, resolveCloudConnect and the real cloud MQTT client behind
// cloudDialGate. Both brokers are IPv4 loopback stand-ins; every EUI,
// credential and reading is synthetic.

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	v3 "github.com/eclipse/paho.mqtt.golang/packets"

	"osi-edge/internal/cloudmqtt"
	"osi-edge/internal/ingest"
)

// One FPort 11 uplink, delivered twice, is stored once and sends exactly one
// cloud message: the contact message, at QoS 1, not retained.
func TestWatermarkCloudContactOnce(t *testing.T) {
	root := t.TempDir()
	t.Setenv("OSI_EDGE_DATA_ROOT", root)
	if err := os.MkdirAll(filepath.Join(root, "data/db"), 0o700); err != nil {
		t.Fatal(err)
	}
	r := newWMRig(t)
	r.calibrate()
	r.w.publish = nil
	t.Setenv("DEVICE_EUI", wmTestGateway)
	broker := newSDI12CloudBroker(t)
	connect, err := resolveCloudConnect(wmTestGateway, "synthetic-mqtt-password")
	if err != nil {
		t.Fatal(err)
	}
	r.b.cloud, err = cloudmqtt.Start(t.Context(), r.b.cloudDialGate(t.Context(), func() error { return nil }),
		"mqtt://"+broker.ln.Addr().String(), connect.ClientID, connect.User, connect.Password, imagePath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(r.b.cloud.Close)
	service := ingest.New()
	dendro := &lsn50DendroIngest{}
	uc512 := &uc512Ingest{}
	service.Handle("lsn50", r.b.ingestLSN50Mod9)
	service.Handle("lsn50 dendrometer", func(ctx context.Context, u ingest.Uplink) error { return dendro.handle(r.b, ctx, u) })
	service.Handle("watermark", func(ctx context.Context, u ingest.Uplink) error { return r.w.handle(r.b, ctx, u) })
	service.Handle("uc512", func(ctx context.Context, u ingest.Uplink) error { return uc512.handle(r.b, ctx, u) })
	service.HandleOnReceipt("kiwi telemetry", r.b.publishKiwiTelemetry)
	r.b.ingest = service
	local := sdi12StartLocal(t, service)
	t.Cleanup(service.Stop)

	probe := "devices/" + wmTestGateway + "/probe"
	waitFor(t, "the connected cloud client", func() bool {
		_ = r.b.cloud.Publish(probe, []byte(`{}`))
		time.Sleep(20 * time.Millisecond)
		_, probes := broker.seen(probe)
		return len(probes) > 0
	})
	if err := local.SetDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	body := r.body(wmTestFrame, "")
	for range 2 {
		publish := v3.NewControlPacket(v3.Publish).(*v3.PublishPacket)
		publish.TopicName = "application/app-1/device/" + "a840410000000011" + "/event/up"
		publish.Payload = []byte(body)
		if err := publish.Write(local); err != nil {
			t.Fatal(err)
		}
	}
	waitFor(t, "the stored reading", func() bool {
		var n int
		return r.b.db.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM watermark_readings").Scan(&n) == nil && n == 1
	})
	topic := "devices/" + wmTestGateway + "/telemetry"
	waitFor(t, "the contact message", func() bool { _, p := broker.seen(topic); return len(p) >= 1 })
	time.Sleep(300 * time.Millisecond)
	_, published := broker.seen(topic)
	want := `{"deviceEui":"` + wmTestEUI + `","gatewayDeviceEui":"` + wmTestGateway +
		`","deviceType":"DRAGINO_LSN50","fPort":11,"timestamp":"2026-10-28T10:00:00.123Z"}`
	if len(published) != 1 || string(published[0].payload) != want || published[0].qos != 1 || published[0].retain {
		t.Fatalf("telemetry %+v", published)
	}
	broker.mu.Lock()
	all := len(broker.published)
	broker.mu.Unlock()
	if _, probes := broker.seen(probe); all != 1+len(probes) {
		t.Fatalf("%d cloud messages besides the probes and the contact", all-1-len(probes))
	}
	r.rows(wmCounts, `[{"d":1,"w":1,"q":0}]`)
	r.rows(`SELECT ch1_status, ch2_status FROM watermark_readings`, `[{"ch1_status":"ok","ch2_status":"ok"}]`)
}
