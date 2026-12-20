package ingest

import (
	"errors"
	"net"
	"testing"
	"time"

	"github.com/eclipse/paho.mqtt.golang/packets"
)

// localTestBroker accepts one local connection, answers CONNECT and the
// uplink SUBSCRIBE, and returns the socket for reading what the client sends.
func localTestBroker(t *testing.T, listener *net.TCPListener) net.Conn {
	t.Helper()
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
	if packet, err := packets.ReadPacket(conn); err != nil {
		t.Fatal(err)
	} else if _, ok := packet.(*packets.ConnectPacket); !ok {
		t.Fatalf("first packet %v, want CONNECT", packet)
	}
	if err := packets.NewControlPacket(packets.Connack).Write(conn); err != nil {
		t.Fatal(err)
	}
	packet, err := packets.ReadPacket(conn)
	if err != nil {
		t.Fatal(err)
	}
	subscribe, ok := packet.(*packets.SubscribePacket)
	if !ok {
		t.Fatalf("second packet %v, want SUBSCRIBE", packet)
	}
	suback := packets.NewControlPacket(packets.Suback).(*packets.SubackPacket)
	suback.MessageID = subscribe.MessageID
	suback.ReturnCodes = []byte{1}
	if err := suback.Write(conn); err != nil {
		t.Fatal(err)
	}
	return conn
}

// Publish is the flows' local mqtt out: one QoS 0, non-retained PUBLISH on
// the given topic with the payload unchanged, and nothing while the client is
// not connected.
func TestPublishSendsQoS0NotRetained(t *testing.T) {
	service := New()
	if err := service.Publish("application/app-1/device/a840410000000001/command/down", []byte("{}")); !errors.Is(err, ErrNotConnected) {
		t.Fatalf("publish before start = %v, want ErrNotConnected", err)
	}
	listener, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	if err := service.Start(t.Context(), "tcp://"+listener.Addr().String(), "nodered", func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	conn := localTestBroker(t, listener)
	select {
	case <-service.ready:
	case <-time.After(3 * time.Second):
		t.Fatal("client never became ready")
	}

	const topic = "application/app-1/device/a840410000000001/command/down"
	payload := []byte(`{"devEui":"a840410000000001","confirmed":false,"fPort":2,"data":"qAI/IQEBAA=="}`)
	if err := service.Publish(topic, payload); err != nil {
		t.Fatal(err)
	}
	packet, err := packets.ReadPacket(conn)
	if err != nil {
		t.Fatal(err)
	}
	publish, ok := packet.(*packets.PublishPacket)
	if !ok || publish.TopicName != topic || string(publish.Payload) != string(payload) ||
		publish.Qos != 0 || publish.Retain || publish.Dup || publish.MessageID != 0 {
		t.Fatalf("published %v", packet)
	}
	// No acknowledgement is awaited and nothing else is sent.
	if err := conn.SetReadDeadline(time.Now().Add(100 * time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	var timeout net.Error
	if extra, err := packets.ReadPacket(conn); !errors.As(err, &timeout) || !timeout.Timeout() {
		t.Fatalf("extra packet after the publish: %v (%v)", extra, err)
	}

	service.Stop()
	if err := service.Publish(topic, payload); !errors.Is(err, ErrNotConnected) {
		t.Fatalf("publish after stop = %v, want ErrNotConnected", err)
	}
}
