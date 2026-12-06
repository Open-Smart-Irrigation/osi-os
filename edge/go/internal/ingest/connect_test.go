package ingest

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/eclipse/paho.mqtt.golang/packets"
)

// Node-RED's local broker node sends CONNECT with protocol level 4, clean
// session off and keepalive 0 (review r2 raw-paired.log, client "nodered").
func TestLocalConnectMatchesNodeRed(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	got := make(chan []byte, 1)
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		reader := bufio.NewReader(conn)
		header, _ := reader.ReadByte()
		length, multiplier := 0, 1
		for {
			b, err := reader.ReadByte()
			if err != nil {
				return
			}
			length += int(b&0x7f) * multiplier
			multiplier *= 128
			if b&0x80 == 0 {
				break
			}
		}
		body := make([]byte, length)
		if _, err := io.ReadFull(reader, body); err != nil {
			return
		}
		got <- append([]byte{header}, body...)
	}()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s := New()
	if err := s.Start(ctx, "tcp://"+listener.Addr().String(), "nodered", func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	select {
	case packet := <-got:
		// 0x10, "\x00\x04MQTT", level, flags, keepalive (2 bytes), client id.
		if packet[0] != 0x10 || string(packet[1:7]) != "\x00\x04MQTT" {
			t.Fatalf("not a CONNECT: % x", packet)
		}
		level, flags, keepalive := packet[7], packet[8], int(packet[9])<<8|int(packet[10])
		if level != 4 || flags&0x02 != 0 || keepalive != 0 {
			t.Errorf("CONNECT level %d, clean %t, keepalive %d; want 4, false, 0", level, flags&0x02 != 0, keepalive)
		}
		if id := string(packet[13:]); id != "nodered" {
			t.Errorf("client id %q", id)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("no CONNECT")
	}
	cancel()
	s.Stop()
}

func TestDeferredReplayReconnectsAfterLocalClose(t *testing.T) {
	listener, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()

	var writes atomic.Int32
	service := New()
	service.HandleDeferred("report", func(_ context.Context, u Uplink) (func() error, error) {
		return func() error {
			return u.WithDeviceReplay("valve", func() error {
				if writes.Add(1) == 1 {
					return ReplayOnError(errors.New("synthetic commit failure"), "report")
				}
				return nil
			})
		}, nil
	})
	if err := service.Start(t.Context(), "tcp://"+listener.Addr().String(), "nodered", func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	defer service.Stop()

	read := func(conn net.Conn) packets.ControlPacket {
		t.Helper()
		packet, err := packets.ReadPacket(conn)
		if err != nil {
			t.Fatal(err)
		}
		return packet
	}
	write := func(conn net.Conn, packet packets.ControlPacket) {
		t.Helper()
		if err := packet.Write(conn); err != nil {
			t.Fatal(err)
		}
	}
	accept := func(label string, resumed bool) net.Conn {
		t.Helper()
		if err := listener.SetDeadline(time.Now().Add(3 * time.Second)); err != nil {
			t.Fatal(err)
		}
		conn, err := listener.AcceptTCP()
		if err != nil {
			t.Fatalf("waiting for %s CONNECT: %v", label, err)
		}
		t.Cleanup(func() { conn.Close() })
		if err := conn.SetDeadline(time.Now().Add(3 * time.Second)); err != nil {
			t.Fatal(err)
		}
		connect, ok := read(conn).(*packets.ConnectPacket)
		if !ok || connect.ClientIdentifier != "nodered" || connect.CleanSession || connect.Keepalive != 0 {
			t.Fatalf("%s connection did not request the persistent session: %v", label, connect)
		}
		connack := packets.NewControlPacket(packets.Connack).(*packets.ConnackPacket)
		connack.SessionPresent = resumed
		write(conn, connack)
		subscribe, ok := read(conn).(*packets.SubscribePacket)
		if !ok || len(subscribe.Topics) != 1 || subscribe.Topics[0] != Topic {
			t.Fatalf("%s connection did not subscribe to uplinks: %v", label, subscribe)
		}
		suback := packets.NewControlPacket(packets.Suback).(*packets.SubackPacket)
		suback.MessageID = subscribe.MessageID
		suback.ReturnCodes = []byte{1}
		write(conn, suback)
		return conn
	}

	const packetID = 101
	report := packets.NewControlPacket(packets.Publish).(*packets.PublishPacket)
	report.Qos = 1
	report.TopicName = "application/fixture/device/fixture-valve/event/up"
	report.MessageID = packetID
	report.Payload = []byte("synthetic valve report")
	first := accept("first", false)
	write(first, report)
	if packet, err := packets.ReadPacket(first); !errors.Is(err, io.EOF) {
		t.Fatalf("first connection must close without PUBACK: packet=%v error=%v", packet, err)
	}
	if count := writes.Load(); count != 1 {
		t.Fatalf("writes before reconnect = %d, want 1", count)
	}

	second := accept("second", true)
	if err := second.SetReadDeadline(time.Now().Add(50 * time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	var beforeReplay [1]byte
	var timeout net.Error
	if n, err := second.Read(beforeReplay[:]); n != 0 || !errors.As(err, &timeout) || !timeout.Timeout() {
		t.Fatalf("second connection must stay quiet before replay: read %d bytes, error=%v", n, err)
	}
	if count := writes.Load(); count != 1 {
		t.Fatalf("writes before redelivery = %d, want 1", count)
	}
	if err := second.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	report.Dup = true
	write(second, report)
	ack, ok := read(second).(*packets.PubackPacket)
	if !ok || ack.MessageID != packetID {
		t.Fatalf("replayed report did not receive its matching PUBACK: %v", ack)
	}
	if count := writes.Load(); count != 2 {
		t.Fatalf("writes after replay = %d, want 2", count)
	}
}
