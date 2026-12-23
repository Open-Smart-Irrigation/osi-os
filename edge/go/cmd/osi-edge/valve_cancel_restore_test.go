package main

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/chirpstack/chirpstack/api/go/v4/api"

	"osi-edge/internal/jsvalue"
)

// cancelRestoreCase is a device queue holding the target open (editPending,
// 480 s, sent as 2/4108) and other frames behind it.
type cancelRestoreCase struct {
	name     string
	queue    []*api.DeviceQueueItem
	restored []string // device service calls after the read and the flush
	closes   int      // timed closes the answer reports
	opens    int      // dropped_opens.count
}

func cancelRestoreItem(id int, port uint32, data ...byte) *api.DeviceQueueItem {
	return &api.DeviceQueueItem{Id: fmt.Sprintf("00000000-0000-4000-8000-%012d", id), DevEui: membershipValve, FPort: port, Data: data}
}

func cancelRestoreCases() []cancelRestoreCase {
	target := cancelRestoreItem(1, 2, 0x41, 8)
	pending := cancelRestoreItem(3, 2, 0x40, 5)
	pending.IsPending = true
	return []cancelRestoreCase{
		// The edge/DELTAS.md case: an active open and a timed close behind it.
		{"active open and timed close queued", []*api.DeviceQueueItem{target, cancelRestoreItem(2, 2, 0x40, 5)}, nil, 1, 0},
		{"plain close goes back", []*api.DeviceQueueItem{target, cancelRestoreItem(2, 1, 0x30)}, []string{"enqueue 1 30"}, 0, 0},
		{"plain close goes back without the timed close", []*api.DeviceQueueItem{target, cancelRestoreItem(2, 2, 0x40, 5), cancelRestoreItem(3, 1, 0x30)},
			[]string{"enqueue 1 30"}, 1, 0},
		{"permanent open", []*api.DeviceQueueItem{target, cancelRestoreItem(2, 1, 0x31)}, nil, 0, 1},
		{"every timed close unit", []*api.DeviceQueueItem{target, cancelRestoreItem(2, 2, 0x20, 5), cancelRestoreItem(3, 2, 0x40, 5), cancelRestoreItem(4, 2, 0x80, 5)},
			nil, 3, 0},
		{"everything at once", []*api.DeviceQueueItem{cancelRestoreItem(2, 11, 0, 30, 0, 2), cancelRestoreItem(3, 1, 0x31), target,
			cancelRestoreItem(4, 2, 0x21, 9), cancelRestoreItem(5, 2, 0x80, 1), cancelRestoreItem(6, 27, 0x31, 40), cancelRestoreItem(7, 28, 0x30, 30),
			cancelRestoreItem(8, 1, 0x30), cancelRestoreItem(9, 22, 0x31)},
			[]string{"enqueue 11 001e0002", "enqueue 1 30", "enqueue 22 31"}, 1, 4},
		// A pending item is already on its way: neither restored nor reported.
		{"pending timed close", []*api.DeviceQueueItem{target, pending}, nil, 0, 0},
	}
}

func cancelRestoreRig(t *testing.T, tc cancelRestoreCase) (*cycleRig, *stockRadio) {
	t.Helper()
	h := membershipRig(t, false)
	historyRun(t, h.b, strings.Replace(editPending, ",11,", ",1,", 1))
	radio := startStockRadio(t)
	radio.queue = tc.queue
	return h, radio
}

// cancelRestoreSent checks the calls and that no frame put back can open the
// valve.
func cancelRestoreSent(t *testing.T, radio *stockRadio, tc cancelRestoreCase) {
	t.Helper()
	calls := radio.take()
	if want := append([]string{"get " + membershipValve, "flush " + membershipValve}, tc.restored...); !slices.Equal(calls, want) {
		t.Fatalf("device service calls %q, want %q", calls, want)
	}
}

// After a selective cancel nothing that can open the valve goes back in the
// queue, a plain CLOSE does, and a timed close taken out is named in the local
// answer and the log. Without one the answer keeps 0.9's fields.
func TestValveCancelRestoresNoOpening(t *testing.T) {
	for _, tc := range cancelRestoreCases() {
		t.Run(tc.name, func(t *testing.T) {
			logs := respawnLog(t)
			h, radio := cancelRestoreRig(t, tc)
			w := membershipCall(h.b, "POST", "/api/v1/valves/"+membershipValve+"/cancel", historySessionToken(t, 1, "farmer"), `{}`)
			body, err := jsvalue.Parse(w.Body.Bytes())
			if err != nil || w.Code != 200 || body.Get("status").MustString() != "cancelled" || body.Get("queue_scope").MustString() != "target_only" {
				t.Fatal(w.Code, w.Body.String(), err)
			}
			cancelRestoreSent(t, radio, tc)
			if got := body.Get("dropped_opens").Get("count").MustNumber(); got != float64(tc.opens) {
				t.Fatalf("dropped_opens %v, want %d: %s", got, tc.opens, w.Body.String())
			}
			reported, logged := body.Get("dropped_timed_closes"), strings.Contains(logs.String(), "queued timed CLOSE dropped")
			if tc.closes == 0 {
				if reported.Kind != jsvalue.Undefined || logged {
					t.Fatalf("reports a timed close that was not queued: %s\n%s", w.Body.String(), logs)
				}
			} else if reported.MustNumber() != float64(tc.closes) || !logged {
				t.Fatalf("dropped_timed_closes %v, want %d and a warning: %s\n%s", reported, tc.closes, w.Body.String(), logs)
			}
			h.check("SELECT reconciliation_state FROM valve_actuation_expectations", "CANCELLED")
		})
	}
}

// The cloud cancel takes the same path, and its stored and published answers
// name the timed closes.
func TestSyncPendingStockCancelRestoresNoOpening(t *testing.T) {
	const event = "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"
	item := `{"commandId":211,"commandType":"CANCEL_VALVE_ACTUATION","eventUuid":"` + event + `","effectKey":"irrigation:manual:A840410000000001:cloud:` + event +
		`","leasedToGateway":"` + jwrTestGateway + `","payload":{"device_eui":"A840410000000001","expectation_id":"pending"}}`
	for _, tc := range cancelRestoreCases() {
		t.Run(tc.name, func(t *testing.T) {
			h, radio := cancelRestoreRig(t, tc)
			published := stockPoll(h, item)
			cancelRestoreSent(t, radio, tc)
			var parts []string
			if tc.closes > 0 {
				parts = append(parts, fmt.Sprintf("dropped_timed_closes=%d", tc.closes))
			}
			if tc.opens > 0 {
				parts = append(parts, fmt.Sprintf("dropped_opens=%d expectation_ids=", tc.opens))
			}
			detail := strings.Join(parts, "; ")
			durable := jwrDB(t, h.b, pendingAck("211"))
			if len(published) != 2 || published[1] != stockAckTopic+durable {
				t.Fatal(published)
			}
			for i, field := range []string{"reason", "detail"} {
				answer, err := jsvalue.Parse([]byte(strings.TrimPrefix(published[i], stockAckTopic)))
				if err != nil {
					t.Fatal(err)
				}
				if got := answer.Get(field).OrEmpty().MustString(); got != detail {
					t.Fatalf("%s %q, want %q: %s", field, got, detail, published[i])
				}
			}
			h.check("SELECT result FROM applied_commands WHERE command_id='211'", "APPLIED")
		})
	}
}
