package main

// Force batch: one command ID fetched by both the timer poll and a manual
// sync reaches dispatchPolled twice at once. The timer poll's dispatcher is
// held inside its device-service effect (the loopback radio's enqueue, the
// registry's key creation) while the manual sync's dispatcher runs the same
// delivery; the effect counts, ledger rows and answers show whether the
// second repeats the effect. Without commandDispatch the ledgerless case
// failed: the second dispatcher passed replayStored before the first
// stored its answer, found the device in ChirpStack and deleted it
// (get, getKeys, delete). Synthetic loopback services and a disposable
// database only. The race detector needs cgo, which the sidecar disables.

import (
	"bytes"
	"strings"
	"sync"
	"testing"
	"time"
)

// raceLog records the interleaving of the two dispatchers.
type raceLog struct {
	mu     sync.Mutex
	events []string
}

func (r *raceLog) note(event string) {
	r.mu.Lock()
	r.events = append(r.events, event)
	r.mu.Unlock()
}

func (r *raceLog) String() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return strings.Join(r.events, ",")
}

// forcedFrom is the manual sync's dispatch of the commands it fetched: the
// peer it verified when it began and its own account fence.
func forcedFrom(t *testing.T, b *backend, poll commandPollResult) *forceCycle {
	t.Helper()
	target, err := readRefreshTarget(t.Context(), b.db)
	if err != nil || target.peer.token == "" {
		t.Fatal("no verified peer", err)
	}
	if b.forceSync == nil {
		b.forceSync = &forceAdapter{transport: cfTransport(cycleUnexpected)}
	}
	return &forceCycle{backend: b, caller: target, peer: target.peer, fence: b.fences.start("sync-force"), queue: poll.normal, sources: poll.sources}
}

// holdSecond runs second once, from inside the first dispatcher's effect,
// and waits for it to finish or to block (wait elapses).
func holdSecond(log *raceLog, wait time.Duration, second func()) (hook func(), done chan struct{}) {
	done = make(chan struct{})
	var once sync.Once
	hook = func() {
		once.Do(func() {
			log.note("first-in-effect")
			go func() {
				log.note("second-start")
				second()
				log.note("second-end")
				close(done)
			}()
			select {
			case <-done:
			case <-time.After(wait):
				log.note("second-blocked")
			}
			log.note("first-effect-returns")
		})
	}
	return hook, done
}

// A bound timed open (VALVE_COMMAND, protected) from both paths.
func TestSyncForceDispatchRaceBound(t *testing.T) {
	for round := range 5 {
		t.Run(string(rune('a'+round)), func(t *testing.T) {
			h := newBoundRig(t)
			t.Setenv("DEVICE_MQTT_PASSWORD", "fixture-broker")
			var mu sync.Mutex
			var published []string
			h.b.cloudJobs = &cloudJobs{clock: h.commandClock, publish: func(topic string, payload []byte) error {
				mu.Lock()
				published = append(published, topic+" "+string(payload))
				mu.Unlock()
				return nil
			}}
			historyRun(t, h.b, "DELETE FROM applied_commands WHERE command_id='9'", "DELETE FROM valve_actuation_expectations WHERE command_id='9'",
				"DELETE FROM command_ack_outbox WHERE command_id='9'")
			radio := startLoopbackRadio(t)
			timer := h.poll(cycleAnswer(200, "["+actorInput+"]"))
			forced := forcedFrom(t, h.b, h.poll(cycleAnswer(200, "["+actorInput+"]")))
			order := &raceLog{}
			hook, done := holdSecond(order, 300*time.Millisecond, func() { h.b.dispatchForced(forced) })
			radio.during = hook
			if err := h.b.dispatchPolled(t.Context(), timer, h.commandClock); err != nil {
				t.Fatal(err)
			}
			order.note("first-end")
			<-done
			if !strings.Contains(order.String(), "second-blocked") {
				t.Fatalf("the second dispatcher did not wait: %s", order)
			}
			if radio.sent() != 1 || !bytes.Equal(radio.frames[0], []byte{2, 0x41, 5}) {
				t.Fatalf("frames %x (order %s)", radio.frames, order)
			}
			h.check("SELECT count(*) FROM applied_commands WHERE command_id='9'", "1")
			h.check("SELECT count(*) FROM valve_actuation_expectations WHERE command_id='9'", "1")
			h.check("SELECT count(*)||' '||json_extract(payload_json,'$.result') FROM command_ack_outbox WHERE command_id='9' AND delivered_at IS NULL", "1 APPLIED")
			h.check("SELECT count(*) FROM actuator_log WHERE deveui='"+dispatchDevice+"'", "1")
			mu.Lock()
			defer mu.Unlock()
			opens := 0
			for _, p := range published {
				if strings.Contains(p, `"state":"OPEN"`) {
					opens++
				}
			}
			if opens != 1 {
				t.Fatalf("status notices %d: %q", opens, published)
			}
			t.Logf("order %s", order)
		})
	}
}

// A ledgerless REGISTER_DEVICE from both paths: its writer keeps no ledger
// of its own, so only replayStored stands between a redelivery and a
// second provisioning.
func TestSyncForceDispatchRaceLedgerless(t *testing.T) {
	const eui = "A840410000000009"
	for round := range 5 {
		t.Run(string(rune('a'+round)), func(t *testing.T) {
			d := newDispatchJobs(t)
			radio := startRegistryRadio(t)
			historyRun(t, d.b, linkedUser)
			item := registerItem(90, eui, "")
			timer := d.poll(cycleAnswer(200, "["+item+"]"))
			forced := forcedFrom(t, d.b, d.poll(cycleAnswer(200, "["+item+"]")))
			order := &raceLog{}
			hook, done := holdSecond(order, 300*time.Millisecond, func() { d.b.dispatchForced(forced) })
			radio.afterKeys = hook
			if err := d.b.dispatchPolled(t.Context(), timer, d.commandClock); err != nil {
				t.Fatal(err)
			}
			order.note("first-end")
			<-done
			if !strings.Contains(order.String(), "second-blocked") {
				t.Fatalf("the second dispatcher did not wait: %s", order)
			}
			calls := radio.took()
			want := "get " + eui + "|create " + eui + " fixture-sensors fixture-kiwi|getKeys " + eui + "|createKeys " + eui
			if got := strings.Join(calls, "|"); got != want {
				t.Fatalf("device service calls %q (order %s)", got, order)
			}
			d.check("SELECT count(*) FROM devices WHERE deveui='"+eui+"'", "1")
			d.check("SELECT count(*) FROM applied_commands WHERE command_id='90'", "1")
			d.check("SELECT count(*) FROM command_ack_outbox WHERE command_id='90' AND delivered_at IS NULL", "1")
			d.check("SELECT count(*) FROM sync_outbox WHERE aggregate_type='DEVICE'", jwrDB(t, d.b, "SELECT count(*) FROM sync_outbox WHERE aggregate_type='DEVICE' AND aggregate_key='"+eui+"'"))
			t.Logf("order %s", order)
		})
	}
}
