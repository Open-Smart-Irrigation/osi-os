package cloudmqtt

import (
	"context"
	"net"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/eclipse/paho.golang/packets"
)

// testBroker is a plain MQTT 5 broker on IPv4 loopback for one test: it
// accepts CONNECT, acknowledges QoS 1 PUBLISH and answers PINGREQ. It
// records CONNECTs, topics and open connections.
type testBroker struct {
	ln       net.Listener
	mu       sync.Mutex
	connects int
	open     int
	topics   []string
}

func newTestBroker(t *testing.T) *testBroker {
	t.Helper()
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	b := &testBroker{ln: ln}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go b.serve(conn)
		}
	}()
	return b
}

func (b *testBroker) serve(conn net.Conn) {
	defer conn.Close()
	b.mu.Lock()
	b.open++
	b.mu.Unlock()
	defer func() {
		b.mu.Lock()
		b.open--
		b.mu.Unlock()
	}()
	for {
		packet, err := packets.ReadPacket(conn)
		if err != nil {
			return
		}
		var reply *packets.ControlPacket
		switch p := packet.Content.(type) {
		case *packets.Connect:
			b.mu.Lock()
			b.connects++
			b.mu.Unlock()
			reply = packets.NewControlPacket(packets.CONNACK)
		case *packets.Publish:
			b.mu.Lock()
			b.topics = append(b.topics, p.Topic)
			b.mu.Unlock()
			if p.QoS == 1 {
				reply = packets.NewControlPacket(packets.PUBACK)
				reply.Content.(*packets.Puback).PacketID = p.PacketID
			}
		case *packets.Pingreq:
			reply = packets.NewControlPacket(packets.PINGRESP)
		case *packets.Disconnect:
			return
		}
		if reply != nil {
			if _, err := reply.WriteTo(conn); err != nil {
				return
			}
		}
	}
}

func (b *testBroker) seen() (connects, open int, topics []string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.connects, b.open, slices.Clone(b.topics)
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for " + what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// A connected client that is retired publishes nothing more, closes its
// connection and stops its connection manager, so no reconnect can replay
// the stored session.
func TestRetireStopsAConnectedClient(t *testing.T) {
	broker := newTestBroker(t)
	dir := t.TempDir()
	var dials atomic.Int32
	c, err := Start(t.Context(), func() error { dials.Add(1); return nil }, "mqtt://"+broker.ln.Addr().String(),
		"fixture-client", "fixture-user", "fixture-password", func(path string) string { return filepath.Join(dir, path) })
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	eventually(t, "the connection", c.connected.Load)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if err := c.PublishAwait(ctx, "fixture/before-await", []byte("1")); err != nil {
		t.Fatal(err)
	}
	if err := c.Publish("fixture/before-queue", []byte("2")); err != nil {
		t.Fatal(err)
	}
	eventually(t, "both publishes", func() bool { _, _, topics := broker.seen(); return len(topics) == 2 })

	c.Retire()
	c.Retire() // a second account change is harmless
	select {
	case <-c.manager.Done():
	case <-ctx.Done():
		t.Fatal("the connection manager still runs after Retire")
	}
	if err := c.Publish("fixture/after-queue", []byte("3")); err != nil {
		t.Fatal(err)
	}
	if err := c.PublishAwait(ctx, "fixture/after-await", []byte("4")); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the closed connection", func() bool { _, open, _ := broker.seen(); return open == 0 })
	connects, _, topics := broker.seen()
	if connects != 1 || dials.Load() != 1 || !slices.Equal(topics, []string{"fixture/before-await", "fixture/before-queue"}) {
		t.Fatalf("connects=%d dials=%d topics=%v", connects, dials.Load(), topics)
	}
	c.Close() // shutdown after Retire closes nothing twice
}
