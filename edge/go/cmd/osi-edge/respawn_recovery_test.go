package main

import (
	"context"
	"fmt"
	"net"
	"os"
	"regexp"
	"slices"
	"strconv"
	"testing"
	"testing/synctest"
	"time"

	"github.com/eclipse/paho.mqtt.golang/packets"
	"golang.org/x/sys/unix"

	"osi-edge/internal/ingest"
)

// procdRespawn is procd's rule for a service instance that exits by itself
// (procd service/instance.c, instance_exit): a run shorter than threshold
// counts one more and any other run resets the count. A count above a
// positive retry leaves the instance stopped. A retry of 0 or less never does.
type procdRespawn struct {
	threshold, timeout time.Duration
	retry, count       int
}

func (p *procdRespawn) exited(ran time.Duration) (restart bool) {
	if ran < p.threshold {
		p.count++
	} else {
		p.count = 0
	}
	return p.retry <= 0 || p.count <= p.retry
}

var respawnLine = regexp.MustCompile(`(?m)^\s*procd_set_param respawn (\d+) (\d+) (-?\d+)$`)

// initRespawn reads the policy the shipped init script gives procd.
func initRespawn(t *testing.T) procdRespawn {
	t.Helper()
	lines := respawnLine.FindAllStringSubmatch(readRepoFile(t, "../../../package/files/etc/init.d/osi-edge"), -1)
	if len(lines) != 1 {
		t.Fatalf("%d respawn lines in the init script, want 1", len(lines))
	}
	var n [3]int
	for i := range n {
		n[i], _ = strconv.Atoi(lines[0][i+1])
	}
	return procdRespawn{threshold: time.Duration(n[0]) * time.Second, timeout: time.Duration(n[1]) * time.Second, retry: n[2]}
}

// lateBroker holds a loopback port as a broker that has not started: the
// socket is bound but does not listen, so a dial is refused and no other
// process can take the port. start makes the same port listen.
type lateBroker struct {
	fd  int
	url string
}

func newLateBroker(t *testing.T) *lateBroker {
	t.Helper()
	fd, err := unix.Socket(unix.AF_INET, unix.SOCK_STREAM|unix.SOCK_CLOEXEC|unix.SOCK_NONBLOCK, 0)
	if err != nil {
		t.Fatal(err)
	}
	b := &lateBroker{fd: fd}
	t.Cleanup(func() {
		if b.fd >= 0 {
			unix.Close(b.fd)
		}
	})
	if err := unix.Bind(fd, &unix.SockaddrInet4{Addr: [4]byte{127, 0, 0, 1}}); err != nil {
		t.Fatal(err)
	}
	name, err := unix.Getsockname(fd)
	if err != nil {
		t.Fatal(err)
	}
	b.url = fmt.Sprintf("tcp://127.0.0.1:%d", name.(*unix.SockaddrInet4).Port)
	return b
}

func (b *lateBroker) start(t *testing.T) *net.TCPListener {
	t.Helper()
	if err := unix.Listen(b.fd, 16); err != nil {
		t.Fatal(err)
	}
	file := os.NewFile(uintptr(b.fd), "late-broker")
	b.fd = -1
	defer file.Close()
	listener, err := net.FileListener(file)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })
	return listener.(*net.TCPListener)
}

// deliver serves one client: CONNECT, the uplink subscription, then one QoS 1
// uplink. It returns nil once the client has acknowledged the uplink, and
// leaves the connection open for the caller to close.
func deliver(listener *net.TCPListener, topic, payload string) (net.Conn, error) {
	deadline := time.Now().Add(10 * time.Second)
	listener.SetDeadline(deadline)
	conn, err := listener.Accept()
	if err != nil {
		return nil, err
	}
	conn.SetDeadline(deadline)
	for {
		packet, err := packets.ReadPacket(conn)
		if err != nil {
			return conn, err
		}
		switch p := packet.(type) {
		case *packets.ConnectPacket:
			if p.ClientIdentifier != "nodered" || p.CleanSession {
				return conn, fmt.Errorf("CONNECT as %q, clean session %t", p.ClientIdentifier, p.CleanSession)
			}
			err = packets.NewControlPacket(packets.Connack).Write(conn)
		case *packets.SubscribePacket:
			if !slices.Equal(p.Topics, []string{ingest.Topic}) || ingest.Topic != "application/+/device/+/event/up" {
				return conn, fmt.Errorf("SUBSCRIBE to %v", p.Topics)
			}
			suback := packets.NewControlPacket(packets.Suback).(*packets.SubackPacket)
			suback.MessageID, suback.ReturnCodes = p.MessageID, p.Qoss
			if err = suback.Write(conn); err != nil {
				break
			}
			uplink := packets.NewControlPacket(packets.Publish).(*packets.PublishPacket)
			uplink.Qos, uplink.MessageID, uplink.TopicName, uplink.Payload = 1, 7, topic, []byte(payload)
			err = uplink.Write(conn)
		case *packets.PubackPacket:
			if p.MessageID != 7 {
				return conn, fmt.Errorf("PUBACK for packet %d", p.MessageID)
			}
			return conn, nil
		}
		if err != nil {
			return conn, err
		}
	}
}

// TestRespawnPolicy pins the shipped values and what procd makes of them,
// against the bounded values they replaced.
func TestRespawnPolicy(t *testing.T) {
	shipped := initRespawn(t)
	if want := (procdRespawn{threshold: time.Hour, timeout: 5 * time.Second, retry: -1}); shipped != want {
		t.Fatalf("respawn policy %+v, want %+v (3600 5 -1)", shipped, want)
	}
	// Each start lasts the 30 s subscription wait.
	attempts := func(p procdRespawn) int {
		for n := 1; n < 1000; n++ {
			if !p.exited(30 * time.Second) {
				return n
			}
		}
		return 1000
	}
	if n := attempts(shipped); n != 1000 {
		t.Fatalf("procd gives up after %d failed starts", n)
	}
	if n := attempts(procdRespawn{threshold: time.Minute, timeout: 5 * time.Second, retry: 2}); n != 3 {
		t.Fatalf("60 5 2 allowed %d starts, want 3: the procd model is wrong", n)
	}
}

// TestRespawnRecoversFromLateBroker: the local broker is down for more than
// two minutes, then starts, and the service recovers with procd's restarts
// alone.
//
// The outage runs the real runActive, its real 30 s subscription wait and the
// real MQTT client's redials on synctest's controlled clock, against a port
// that refuses connections. Between the starts the test does what procd does
// with the policy in the shipped init script. An open socket holds that clock
// still, so the start that finds the broker runs in real time, with the crash
// registration's clock carried on from the outage.
func TestRespawnRecoversFromLateBroker(t *testing.T) {
	const outage = 2 * time.Minute
	const eui = "A840410000000001"
	broker := newLateBroker(t)
	file := crashLoopFixture(t, broker.url)
	dbPath := os.Getenv("OSI_EDGE_DB")
	farmBootMismatch(t, dbPath, "INSERT INTO devices(deveui,name,type_id,created_at,updated_at) VALUES('"+eui+"','late','KIWI_SENSOR','2026-01-01','2026-01-01')")
	previous := productionCrashLoop
	t.Cleanup(func() { productionCrashLoop = previous })

	respawn := initRespawn(t)
	var counts []float64
	var recoveredAt time.Time
	synctest.Test(t, func(t *testing.T) {
		// A failure must outlast the MQTT client's 2 s redial too, or the
		// bubble ends in a deadlock panic instead.
		defer time.Sleep(respawn.timeout)
		began := time.Now()
		for time.Since(began) <= outage {
			started := time.Now()
			err := runActive(context.Background(), func() error { return nil })
			ran := time.Since(started)
			if err == nil || err.Error() != "local MQTT: no subscription after 30 s" || ran < 30*time.Second {
				t.Fatalf("start %d ended after %v with %v, want the 30 s MQTT timeout", len(counts)+1, ran, err)
			}
			count, at := crashLoopCount(t, crashLoopRead(t, file))
			if want := float64(started.Add(crashLoopStartupDelay).UnixMilli()); at != want {
				t.Fatalf("start %d registered at %v, want %v", len(counts)+1, at, want)
			}
			counts = append(counts, count)
			if !respawn.exited(ran) {
				t.Fatalf("procd gave up after %d starts, %v into the outage: the service stays down", len(counts), time.Since(began))
			}
			time.Sleep(respawn.timeout)
		}
		recoveredAt = time.Now()
	})
	if t.Failed() {
		return
	}
	// More failed starts than the two retries 60 5 2 allowed, each counted.
	if !slices.Equal(counts, []float64{0, 1, 2, 3}) {
		t.Fatalf("crash counts during the outage %v, want 0 to 3", counts)
	}

	lastFailed := crashLoopRead(t, file)
	listener := broker.start(t)
	resumed := time.Now()
	productionCrashLoop.now = func() time.Time { return recoveredAt.Add(time.Since(resumed)) }
	ctx, stop := context.WithTimeout(context.Background(), 20*time.Second)
	defer stop()
	ended := make(chan error, 1)
	go func() { ended <- runActive(ctx, func() error { return nil }) }()
	conn, err := deliver(listener, "application/fixture/device/"+eui+"/event/up",
		`{"deduplicationId":"late-1","deviceInfo":{"devEui":"`+eui+`","deviceProfileName":"KIWI"},"object":{"input5_frequency":485}}`)
	if conn != nil {
		defer conn.Close()
	}
	if err != nil {
		stop()
		t.Fatalf("no uplink delivered after the broker started: %v; runActive: %v", err, <-ended)
	}
	// The recovered start registers too, and keeps running.
	for crashLoopRead(t, file) == lastFailed {
		if ctx.Err() != nil {
			t.Fatal("the recovered start registered nothing")
		}
		time.Sleep(10 * time.Millisecond)
	}
	select {
	case err := <-ended:
		t.Fatalf("the recovered service ended: %v", err)
	default:
	}
	stop()
	if err := <-ended; err != nil {
		t.Fatalf("the recovered service did not stop cleanly: %v", err)
	}

	count, at := crashLoopCount(t, crashLoopRead(t, file))
	if got, looping := crashState(time.UnixMilli(int64(at))); count != 4 || got != 4 || !looping {
		t.Fatalf("after recovery the file counts %v and the heartbeat reads %v, looping %t; want 4, 4, true", count, got, looping)
	}
	crashLoopAbsent(t, file+".tmp")
	if got := farmDMLRead(t, dbPath, "SELECT count(*) || ':' || max(swt_1) FROM device_data WHERE deveui='"+eui+"'"); got != "1:100.0" {
		t.Fatalf("stored uplinks %q, want one row at 100 kPa", got)
	}
}
