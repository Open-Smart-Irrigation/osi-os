package main

// Item 5: commands that a stock poll leaves pending, the REBOOT seam and the
// exact command-ID replay. Synthetic rigs only: a disposable database,
// recorded notices, a synthetic sysfs and a reboot double that records
// calls. Nothing here can reboot or touch a host service.

import (
	"encoding/json"
	"fmt"
	"log"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// dispatchInventory is the tree's record of the commands a stock poll
// leaves pending.
const dispatchInventory = "../../../contracts/dispatch-inventory.json"

// settingsKinds are the eleven commands item 8e moved from that list to
// sync_settings_dispatch.go.
var settingsKinds = []string{"SET_LSN50_MODE", "SET_LSN50_INTERVAL", "SET_LSN50_INTERRUPT_MODE", "SET_LSN50_5V_WARMUP", "SET_KIWI_INTERVAL",
	"ENABLE_KIWI_TEMP_HUMIDITY", "SET_STREGA_INTERVAL", "SET_STREGA_MODEL", "SET_STREGA_MAGNET_MODE", "SET_STREGA_PARTIAL_OPENING", "SET_STREGA_FLUSHING"}

// The inventory keeps deferredCommands as an empty list: no recognized
// command is left pending by design, and the eleven former rows all reach a
// writer.
func TestSyncPendingDeferredInventory(t *testing.T) {
	raw, err := os.ReadFile(dispatchInventory)
	if err != nil {
		t.Fatal(err)
	}
	var inventory struct {
		DeferredCommands *[]json.RawMessage `json:"deferredCommands"`
	}
	if err := json.Unmarshal(raw, &inventory); err != nil {
		t.Fatal(err)
	}
	if inventory.DeferredCommands == nil || len(*inventory.DeferredCommands) != 0 {
		t.Fatalf("deferredCommands %v, want []", inventory.DeferredCommands)
	}
	for _, kind := range settingsKinds {
		if !settingsCommand(kind) {
			t.Fatalf("%s has no writer", kind)
		}
	}
}

// A settings delivery the bound answer does not admit gets no effect and no
// answer: here no issuance UUID and no effect key, both for a fresh ID and
// for one whose ID already holds a terminal APPLIED answer, which
// Deduplicate Pending Command would replay in 0.9. The stored rows stay as
// they were.
func TestSyncPendingDeferredStockPoll(t *testing.T) {
	d := newDispatchJobs(t)
	var items, stored []string
	for i, kind := range settingsKinds {
		fresh, replay := 300+2*i, 301+2*i
		for _, id := range []int{fresh, replay} {
			items = append(items, fmt.Sprintf(`{"commandId":%d,"commandType":%q,"eventUuid":"d%d","aggregateType":"DEVICE","aggregateKey":"A840410000000001","payload":{"deviceEui":"A840410000000001","devEui":"A840410000000001","mode":1,"interval":20,"intervalMinutes":20,"enabled":true,"model":"GEN2","percentage":50,"duration_seconds":60}}`, id, kind, id))
		}
		detail := fmt.Sprintf(`{"commandId":%d,"eventUuid":"d%d","aggregateType":"DEVICE","aggregateKey":"A840410000000001","commandType":%q,"status":"ACKED","result":"APPLIED","appliedAt":"2026-01-01T00:00:00.000Z","requestedSyncVersion":null,"appliedSyncVersion":null,"duplicate":false,"reason":null,"detail":null}`, replay, replay, kind)
		stored = append(stored, fmt.Sprintf(`('%d','A840410000000001',%q,'2026-01-01T00:00:00.000Z','APPLIED','%s')`, replay, kind, detail))
	}
	historyRun(t, d.b, `INSERT INTO applied_commands(command_id,device_eui,command_type,applied_at,result,result_detail) VALUES `+strings.Join(stored, ","))
	const ledger = `SELECT group_concat(command_id||result||result_detail,'|') FROM (SELECT * FROM applied_commands ORDER BY command_id)`
	before := jwrDB(t, d.b, ledger)
	d.serve("[" + strings.Join(items, ",") + "]")
	d.pollTick()
	d.check(ledger, before)
	d.check("SELECT count(*) FROM command_ack_outbox", "0")
	d.check("SELECT count(*) FROM valve_actuation_expectations", "0")
	d.check(flagRow, "[0,0,0,0,0,9]")
	if n := d.notices(); len(n) != 0 {
		t.Fatal(n)
	}
	jwrWant(t, d.b.cloudJobs.prior(), "22", "lastPendingCommandCount")
	t.Run("legacy rows", deferredLegacyRows)
}

// Pre-upgrade rows. 0.9 stored no effect key for the six sensor kinds,
// INTERVAL and MAGNET, and the device UNKNOWN for the sensor kinds. After an
// upgrade, an admitted same-ID redelivery (genuine issuance, bound key,
// lease) of such a row stops at checkOwner: no answer, frame, downlink, log
// or ledger change, on every poll until the cloud lets the command expire.
// The PARTIAL and FLUSHING rows 0.9 wrote carry the key and device, and are
// answered from the ledger with nothing sent.
func deferredLegacyRows(t *testing.T) {
	d := newDispatchJobs(t)
	radio := startLoopbackRadio(t)
	// The rows were written while this link stood (the terminal
	// chronology check needs a parseable link time).
	const at = "2026-01-01T12:00:00.000Z"
	historyRun(t, d.b, "UPDATE users SET server_linked_at='2026-01-01T00:00:00.000Z' WHERE server_linked_at IS NOT NULL")
	var items, rows, replays []string
	stops := map[string]string{}
	for i, kind := range settingsKinds {
		if kind == stregaModelKind {
			continue
		}
		id := 700 + i
		device, key := dispatchDevice, "'"+settingsKey(kind, id)+"'"
		switch kind {
		case stregaIntervalKind, stregaMagnetKind:
			key = "NULL"
			stops[fmt.Sprint(id)] = "owner key mismatch"
		case stregaPartialKind, stregaFlushingKind:
		default:
			device, key = "UNKNOWN", "NULL"
			stops[fmt.Sprint(id)] = "owner device mismatch"
		}
		detail := fmt.Sprintf(`{"commandId":%d,"eventUuid":%q,"aggregateType":"DEVICE","aggregateKey":%q,"commandType":%q,"status":"ACKED","result":"APPLIED","appliedAt":%q,"requestedSyncVersion":7,"appliedSyncVersion":7,"duplicate":false,"reason":null,"detail":null}`,
			id, settingsEvent(id), dispatchDevice, kind, at)
		rows = append(rows, fmt.Sprintf(`('%d','%s',%q,%s,'%s','APPLIED','%s','edge')`, id, device, kind, key, at, detail))
		if key != "NULL" {
			replays = append(replays, "devices/"+jwrTestGateway+"/command_ack "+detail)
		}
		items = append(items, settingsItem(id, kind, settingsFields[kind]))
	}
	historyRun(t, d.b, `INSERT INTO applied_commands(command_id,device_eui,command_type,effect_key,applied_at,result,result_detail,originator) VALUES `+strings.Join(rows, ","))
	const ledger = `SELECT group_concat(command_id||device_eui||ifnull(effect_key,'-')||result||result_detail,'|') FROM (SELECT * FROM applied_commands ORDER BY command_id)`
	before := jwrDB(t, d.b, ledger)
	var logged strings.Builder
	log.SetOutput(&logged)
	defer log.SetOutput(os.Stderr)
	d.serve("[" + strings.Join(items, ",") + "]")
	for range 3 {
		d.pollTick()
	}
	log.SetOutput(os.Stderr)
	d.check(ledger, before)
	d.check("SELECT count(*) FROM valve_actuation_expectations", "0")
	d.check("SELECT count(*) FROM actuator_log", "0")
	if radio.sent() != 0 {
		t.Fatal("a legacy redelivery was sent")
	}
	for id, reason := range stops {
		if n := strings.Count(logged.String(), "ordinary command="+id+" stopped: "+reason+"\n"); n != 3 {
			t.Fatalf("command %s: %d stops (%s)\n%s", id, n, reason, logged.String())
		}
	}
	// Only the keyed PARTIAL and FLUSHING rows answer, on every poll, with
	// their stored answer unchanged; the stopped ids answer nothing.
	if n := d.notices(); !slices.Equal(n, slices.Concat(replays, replays, replays)) {
		t.Fatal(n)
	}
}

// rebootDouble records the scheduled reboot; it never reboots anything.
type rebootDouble struct {
	calls atomic.Int32
	fired chan time.Time
}

func injectReboot(d *dispatchJobs) *rebootDouble {
	r := &rebootDouble{fired: make(chan time.Time, 4)}
	d.b.systemReboot = func() {
		r.calls.Add(1)
		r.fired <- time.Now()
	}
	return r
}

const rebootAck = `{"commandId":71,"eventUuid":"e71","aggregateType":null,"aggregateKey":null,"commandType":"REBOOT","status":"ACKED","result":"APPLIED","appliedAt":"2026-01-02T12:00:00.000Z","requestedSyncVersion":null,"appliedSyncVersion":null,"duplicate":false,"reason":null,"detail":null}`

const rebootRaw = `{"commandId":71,"eventUuid":"e71","result":"SUCCESS","commandType":"REBOOT","appliedSyncVersion":null,"error":null}`

// REBOOT reaches 0.9's answers (command-routing.js:260-267: SUCCESS, which
// Queue REST Command ACK records as APPLIED). For each command ID the
// APPLIED ledger row and its outbox row commit first; then that ID's own
// reboot is scheduled rebootDelay later; then the raw answer and the
// durable one are published, in that order. Two distinct IDs committed
// before either fires get two timers, as 0.9's two setTimeout calls do. A
// redelivery replays the durable answer and schedules nothing.
// REBOOT_DEVICE is recognized but has no route at de8abaa0
// (command-routing.js:260-274 handles only REBOOT, then returns null): it
// gets no reboot and no answer.
func TestSyncPendingReboot(t *testing.T) {
	d := newDispatchJobs(t)
	r := injectReboot(d)
	d.serve(`[{"commandId":72,"commandType":"REBOOT_DEVICE","eventUuid":"e72","payload":{}}]`)
	d.pollTick()
	d.check("SELECT count(*) FROM applied_commands", "0")
	d.check("SELECT count(*) FROM command_ack_outbox", "0")
	if len(d.notices()) != 0 || d.b.rebootsScheduled.Load() != 0 {
		t.Fatal(d.notices())
	}

	// At each publish: the ledger result of its command and the timers started.
	var state []string
	publish := d.b.cloudJobs.publish
	d.b.cloudJobs.publish = func(topic string, payload []byte) error {
		id := jwoTestParse(t, string(payload)).Get("commandId").MustString()
		state = append(state, jwrDB(t, d.b, "SELECT result FROM applied_commands WHERE command_id='"+id+"'")+" "+fmt.Sprint(d.b.rebootsScheduled.Load()))
		return publish(topic, payload)
	}
	start := time.Now()
	d.serve(`[{"commandId":71,"commandType":"REBOOT","eventUuid":"e71","payload":{}}]`)
	d.pollTick()
	d.check(pendingAck("71"), rebootAck)
	d.check("SELECT result||' '||result_detail FROM applied_commands WHERE command_id='71'", "APPLIED "+rebootAck)
	topic := "devices/" + jwrTestGateway + "/command_ack "
	if n := d.notices(); !slices.Equal(n, []string{topic + rebootRaw, topic + rebootAck}) {
		t.Fatal(n)
	}
	// Redelivered before it fires: the stored answer alone, no new timer.
	d.pollTick()
	// A distinct REBOOT before the first fires: its own commit, timer and answers.
	d.serve(`[{"commandId":77,"commandType":"REBOOT","eventUuid":"e77","payload":{}}]`)
	d.pollTick()
	d.check("SELECT result FROM applied_commands WHERE command_id='77'", "APPLIED")
	// Its redelivery: the stored answer alone.
	d.pollTick()
	if r.calls.Load() != 0 || time.Since(start) >= rebootDelay {
		t.Fatal("a reboot fired before both were scheduled", time.Since(start))
	}
	raw77 := strings.ReplaceAll(rebootRaw, "71", "77")
	durable77 := jwrDB(t, d.b, pendingAck("77"))
	if n := d.notices(); !slices.Equal(n, []string{topic + rebootRaw, topic + rebootAck, topic + rebootAck, topic + raw77, topic + durable77, topic + durable77}) {
		t.Fatal(n)
	}
	if !slices.Equal(state, []string{"APPLIED 1", "APPLIED 1", "APPLIED 1", "APPLIED 2", "APPLIED 2", "APPLIED 2"}) {
		t.Fatal("published before the answer was stored and its reboot scheduled", state)
	}
	for range 2 {
		select {
		case at := <-r.fired:
			if at.Sub(start) < rebootDelay {
				t.Fatal("reboot ran early", at.Sub(start))
			}
		case <-time.After(rebootDelay + 5*time.Second):
			t.Fatal("reboot never fired")
		}
	}
	select {
	case <-r.fired:
		t.Fatal("a third reboot was scheduled")
	case <-time.After(time.Second):
	}
	if r.calls.Load() != 2 || d.b.rebootsScheduled.Load() != 2 {
		t.Fatal(r.calls.Load(), d.b.rebootsScheduled.Load())
	}
	d.serve(`[{"commandId":72,"commandType":"REBOOT_DEVICE","eventUuid":"e72","payload":{}}]`)
	d.pollTick()
	d.check("SELECT count(*) FROM applied_commands WHERE command_id='72'", "0")
	if r.calls.Load() != 2 || d.b.rebootsScheduled.Load() != 2 {
		t.Fatal("REBOOT_DEVICE rebooted")
	}
}

// After a restart (the database closed and reopened under a new backend),
// the redelivered REBOOT finds its ledger row: the stored answer is
// replayed and nothing is scheduled.
func TestSyncPendingRebootRestart(t *testing.T) {
	d := newDispatchJobs(t)
	injectReboot(d)
	item := `[{"commandId":71,"commandType":"REBOOT","eventUuid":"e71","payload":{}}]`
	d.serve(item)
	d.pollTick()
	d.check(pendingAck("71"), rebootAck)
	published := restartBackend(d.cycleRig)
	calls := 0
	d.b.systemReboot = func() { calls++ }
	if err := d.b.dispatchPolled(t.Context(), d.poll(cycleAnswer(200, item)), d.commandClock); err != nil {
		t.Fatal(err)
	}
	if d.b.rebootsScheduled.Load() != 0 || calls != 0 {
		t.Fatal("rescheduled after restart")
	}
	if !slices.Equal(*published, []string{"devices/" + jwrTestGateway + "/command_ack " + rebootAck}) {
		t.Fatal(*published)
	}
}

// Without an executor (production off OpenWrt), REBOOT stays pending: no
// effect and no answer. An account change before the commit, a change in
// progress, or a failed commit stores nothing, publishes nothing and
// schedules nothing.
func TestSyncPendingRebootHeld(t *testing.T) {
	d := newDispatchJobs(t)
	d.serve(`[{"commandId":71,"commandType":"REBOOT","eventUuid":"e71","payload":{}}]`)
	d.pollTick()
	d.untouched("no executor")

	injectReboot(d)
	poll := d.poll(cycleAnswer(200, "["+flagItem+`,{"commandId":73,"commandType":"REBOOT","eventUuid":"e73","payload":{}}]`))
	var published []string
	d.b.cloudJobs.publish = func(topic string, payload []byte) error {
		published = append(published, string(payload))
		if strings.Contains(string(payload), `"UPSERT_DEVICE_FLAGS"`) {
			d.b.fences.accountCommitted()
		}
		return nil
	}
	if err := d.b.dispatchPolled(t.Context(), poll, d.commandClock); err != nil {
		t.Fatal(err)
	}
	d.check("SELECT count(*) FROM applied_commands WHERE command_id='73'", "0")
	d.check("SELECT count(*) FROM command_ack_outbox WHERE command_id='73'", "0")
	d.b.accountChanges = &accountChanges{}
	d.b.accountChanges.active.Store(true)
	poll = d.poll(cycleAnswer(200, `[{"commandId":74,"commandType":"REBOOT","eventUuid":"e74","payload":{}}]`))
	if err := d.b.dispatchPolled(t.Context(), poll, d.commandClock); err != nil {
		t.Fatal(err)
	}
	d.check("SELECT count(*) FROM command_ack_outbox WHERE command_id='74'", "0")
	d.b.accountChanges.active.Store(false)
	historyRun(t, d.b, `CREATE TRIGGER refuse_ack BEFORE INSERT ON command_ack_outbox BEGIN SELECT RAISE(ABORT, 'synthetic commit failure'); END`)
	poll = d.poll(cycleAnswer(200, `[{"commandId":78,"commandType":"REBOOT","eventUuid":"e78","payload":{}}]`))
	if err := d.b.dispatchPolled(t.Context(), poll, d.commandClock); err != nil {
		t.Fatal(err)
	}
	d.check("SELECT count(*) FROM applied_commands WHERE command_id='78'", "0")
	if d.b.rebootsScheduled.Load() != 0 || len(published) != 1 {
		t.Fatal("scheduled or published without a stored answer", published)
	}
}

// A redelivered SET_FAN whose ID already has a ledger row is answered from
// it and not applied again (Deduplicate Pending Command,
// osi-command-ledger/index.js:706-719).
func TestSyncPendingReplayLedgerless(t *testing.T) {
	d := newDispatchJobs(t)
	rig := newFanRig(t)
	d.b.fan.sysfs, d.b.fan.write = rig.b.fan.sysfs, rig.b.fan.write
	fan := `{"commandId":69,"commandType":"SET_FAN","eventUuid":"e9","payload":{"speed":10.4}}`
	published := stockPoll(d.cycleRig, fan)
	rig.wrote(fanPolicyManual, fanEnable, fanPWM+"10")
	first := jwrDB(t, d.b, pendingAck("69"))
	historyRun(t, d.b, "DELETE FROM command_ack_outbox")
	again := stockPoll(d.cycleRig, fan)
	if len(rig.writes) != 0 {
		t.Fatal("fan written again", rig.writes)
	}
	d.check(pendingAck("69"), first)
	// The first delivery publishes the raw answer, then the durable one; the
	// replay publishes only the durable answer, as Deduplicate's output does.
	if len(published) != 2 || len(again) != 1 || again[0] != published[1] {
		t.Fatal(published, again)
	}

	// The flag path answers on MQTT only and keeps no ledger row, so 0.9's
	// dedupe finds nothing and a redelivery applies again, as here.
	stockPoll(d.cycleRig, flagItem)
	d.check(flagRow, "[1,1,1,1,1,12]")
	d.check("SELECT count(*) FROM applied_commands WHERE command_id='84'", "0")
	historyRun(t, d.b, "UPDATE devices SET dendro_enabled=0 WHERE deveui='A840410000000001'")
	stockPoll(d.cycleRig, flagItem)
	d.check("SELECT dendro_enabled FROM devices WHERE deveui='A840410000000001'", "1")

	// A delivery ID 0.9's ledger refuses gets nothing.
	historyRun(t, d.b, "DELETE FROM command_ack_outbox")
	none := stockPoll(d.cycleRig, `{"commandId":"75","commandType":"SET_FAN","eventUuid":"e75","payload":{"speed":20}}`)
	if len(none) != 0 || len(rig.writes) != 0 {
		t.Fatal(none, rig.writes)
	}
	d.check("SELECT count(*) FROM command_ack_outbox", "0")
}
