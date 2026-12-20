package main

// Item 5 review follow-ups: account fences on the bridge after the valve
// writer wait (Fable P1) and on the local and bound transactions (Neon B1).
// Every poll is a verified stock poll on a disposable database; the device
// service is the loopback fake. Nothing reaches a real radio, broker or host.

import (
	"bytes"
	"context"
	"database/sql"
	"log"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

// valveWaiters counts the holder and waiters on eui's valve writer.
func valveWaiters(b *backend, eui string) int {
	b.valves.mu.Lock()
	defer b.valves.mu.Unlock()
	if q := b.valves.queues[valveWriterKey(eui)]; q != nil {
		return q.Len()
	}
	return 0
}

// fencedStockRig is membershipRig with the stock unlink route and the
// production commit hook of wireCloud (fence bumps; no MQTT client here).
func fencedStockRig(t *testing.T) (*cycleRig, *[]string) {
	t.Helper()
	h := membershipRig(t, false)
	t.Setenv("DEVICE_MQTT_PASSWORD", "fixture-broker")
	h.b.recordPolicy, h.b.recordValve = nil, nil
	var mu sync.Mutex
	published := &[]string{}
	h.b.cloudJobs = &cloudJobs{clock: h.commandClock, publish: func(topic string, payload []byte) error {
		mu.Lock()
		*published = append(*published, topic+" "+string(payload))
		mu.Unlock()
		return nil
	}}
	f := &unlinkRecorder{config: accountMQTT{host: sql.NullString{String: "cloud.invalid", Valid: true}, password: sql.NullString{String: "synthetic", Valid: true}}}
	h.b.accountChanges = &accountChanges{io: f, now: func() time.Time { return h.now }, operationID: func() string { return "op1" }}
	h.b.accountChanges.committed = func() {
		h.b.fences.accountCommitted()
		h.b.cloudJobs.accountCommitted()
	}
	return h, published
}

const fenceEffects = `SELECT coalesce((SELECT group_concat(scheduler_status) FROM valve_settings),'-')||' '||(SELECT count(*) FROM valve_schedule_pushes)||' '||
(SELECT count(*) FROM command_ack_outbox)||' '||(SELECT count(*) FROM applied_commands)||' '||coalesce((SELECT group_concat(reconciliation_state) FROM valve_actuation_expectations),'-')`

// P1. Another operation holds the valve writer (a real valveWriters lock,
// as a local command holds it across its radio call). The bridge command
// passes its peer check and waits; the stock unlink route commits meanwhile:
// account changes take only the write gate's read lock, as the bridge does,
// so nothing excludes them. When the writer is released, the command must
// neither write nor call the device service nor answer.
func TestSyncPendingStockBridgeUnlinkWhileValveWaits(t *testing.T) {
	const event = "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"
	for _, c := range []struct{ name, item string }{
		{"resend", `{"commandId":401,"commandType":"RESEND_VALVE_PLAN","eventUuid":"e401","payload":{"device_eui":"A840410000000001"}}`},
		{"status", `{"commandId":402,"commandType":"SET_VALVE_SCHEDULER_STATUS","eventUuid":"e402","payload":{"device_eui":"A840410000000001","status":"DEACTIVATED"}}`},
		{"cancel", `{"commandId":403,"commandType":"CANCEL_VALVE_ACTUATION","eventUuid":"` + event + `","effectKey":"irrigation:manual:A840410000000001:cloud:` + event + `","leasedToGateway":"` + jwrTestGateway + `","payload":{"device_eui":"A840410000000001","expectation_id":"pending"}}`},
	} {
		for _, unlink := range []bool{false, true} {
			name := c.name + "/control"
			if unlink {
				name = c.name + "/unlink"
			}
			t.Run(name, func(t *testing.T) {
				h, published := fencedStockRig(t)
				// The pending manual open the cancel names (as ReplayFences).
				historyRun(t, h.b, strings.Replace(editPending, ",11,", ",1,", 1))
				radio := startStockRadio(t)
				poll := h.poll(cycleAnswer(200, "["+c.item+"]"))
				if poll.peer.gateway == "" {
					t.Fatal("unverified poll")
				}
				before := jwrDB(t, h.b, fenceEffects)
				unlock, err := h.b.valves.lock(t.Context(), membershipValve, "")
				if err != nil {
					t.Fatal(err)
				}
				done := make(chan error, 1)
				go func() { done <- h.b.dispatchPolled(context.WithoutCancel(t.Context()), poll, h.commandClock) }()
				deadline := time.Now().Add(10 * time.Second)
				for valveWaiters(h.b, membershipValve) < 2 {
					if time.Now().After(deadline) {
						unlock()
						t.Fatal("the command never waited for the valve writer")
					}
					time.Sleep(time.Millisecond)
				}
				if unlink {
					h.unlink(h.admin, 200)
				}
				unlock()
				if err := <-done; err != nil {
					t.Fatal(err)
				}
				calls := radio.take()
				after := jwrDB(t, h.b, fenceEffects)
				if !unlink {
					// The same command without the unlink acts and answers,
					// so the unlink case below is not vacuous.
					if len(calls) == 0 && after == before || len(*published) == 0 {
						t.Fatalf("control did nothing: calls %q, effects %s -> %s", calls, before, after)
					}
					return
				}
				if len(calls) != 0 || after != before || len(*published) != 0 {
					t.Fatalf("acted for the unlinked account: calls %q, effects %s -> %s, published %q", calls, before, after, *published)
				}
			})
		}
	}
}

// B1. The production commit hook fires between the verified poll and the
// dispatch, with the peer rows unchanged: the relink that "leaves the peer
// reading the same" which withCommandFence exists for. A local writer and
// the bound terminal must write and answer nothing, and report the change
// so that dispatchPolled stops the poll.
func TestSyncFenceLocalAndBoundStop(t *testing.T) {
	const event = "bbbbbbbb-cccc-4ddd-8eee-ffffffffffff"
	local := primaryMsg(411, assignCloud, membershipFree, `,"zoneUuid":"`+jwrZoneA+`","syncVersion":7,"effect_key":"move"`)
	expired := `{"commandId":412,"commandType":"OPEN_FOR_DURATION","eventUuid":"` + event + `","effectKey":"irrigation:manual:A840410000000001:cloud:` + event + `","leasedToGateway":"` + jwrTestGateway + `","expiresAt":"2020-01-01T00:00:00.000Z","payload":{"device_eui":"A840410000000001","duration_minutes":5}}`
	const moved = "SELECT coalesce(irrigation_zone_id,'-')||':'||sync_version FROM devices WHERE name='Free'"
	for _, c := range []struct {
		name, item string
	}{{"local", local}, {"bound", expired}} {
		t.Run(c.name+"/control", func(t *testing.T) {
			h, published := fencedStockRig(t)
			poll := h.poll(cycleAnswer(200, "["+c.item+"]"))
			before := jwrDB(t, h.b, fenceEffects)
			if err := h.b.dispatchPolled(t.Context(), poll, h.commandClock); err != nil {
				t.Fatal(err)
			}
			if jwrDB(t, h.b, fenceEffects) == before || len(*published) == 0 {
				t.Fatal("the control dispatch did nothing; the fenced case would prove nothing")
			}
			if c.name == "local" {
				h.check(moved, "1:7")
			}
		})
		t.Run(c.name+"/fenced", func(t *testing.T) {
			h, published := fencedStockRig(t)
			poll := h.poll(cycleAnswer(200, "["+c.item+"]"))
			if poll.peer.gateway == "" || len(poll.normal) != 1 {
				t.Fatal("verified poll")
			}
			before, zone := jwrDB(t, h.b, fenceEffects), jwrDB(t, h.b, moved)
			h.b.accountChanges.committed()
			var logs bytes.Buffer
			log.SetOutput(&logs)
			defer log.SetOutput(os.Stderr)
			err := h.b.dispatchPolled(t.Context(), poll, h.commandClock)
			log.SetOutput(os.Stderr)
			if err != nil {
				t.Fatal(err)
			}
			h.check(fenceEffects, before)
			h.check(moved, zone)
			if len(*published) != 0 {
				t.Fatal(*published)
			}
			if !strings.Contains(logs.String(), "remaining commands not dispatched") {
				t.Fatalf("the poll did not stop:\n%s", logs.String())
			}
		})
	}
}
