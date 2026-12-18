package main

import (
	"errors"
	"strings"
	"testing"
	"time"

	"osi-edge/internal/jsdate"
	"osi-edge/internal/jsvalue"
)

// The fixture assumes an effect miss. It refuses existing IDs before testing first writes.
func runExpiryAck(t *testing.T, b *backend, raw, kind, gateway, clock string) (string, error) {
	t.Helper()
	env := jwoTestParse(t, raw)
	id := env.Get("commandId")
	if !deliveryInteger(id) || id.Num == 0 {
		return "", errors.New("invalid delivery")
	}
	ctx := t.Context()
	b.writes.RLock()
	defer b.writes.RUnlock()
	var ack jsvalue.Value
	err := b.db.withImmediateTx(ctx, func(tx *farmConn) error {
		var prior int
		if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM applied_commands WHERE command_id=?", id.MustString()).Scan(&prior); err != nil {
			return err
		}
		if prior != 0 {
			return errors.New("prior delivery")
		}
		decision, err := valveCommandExpiry(env, kind, clock, time.UTC)
		if err != nil || !decision.Get("terminal").Truthy() {
			return err
		}
		now, ok := jsdate.Parse(clock, time.UTC)
		if !ok {
			return errors.New("invalid_runtime_clock")
		}
		ack, err = persistPreDispatchTerminalAck(ctx, tx, env, kind, gateway, now, decision)
		return err
	})
	if err != nil || ack.Kind != jsvalue.Object {
		return "", err
	}
	return rainJSON(ack), nil
}

const expiredItem = `{"commandId":9,"expiresAt":"2026-07-29T11:59:59.123999999+02:00"}`

func checkExpiryAck(t *testing.T, b *backend, item, gateway, clock string) string {
	t.Helper()
	out, err := runExpiryAck(t, b, item, "VALVE_COMMAND", gateway, clock)
	if err != nil || out == "" {
		t.Fatal(out, err)
	}
	if out != jwrDB(t, b, "SELECT result_detail FROM applied_commands WHERE command_id='9' AND originator='edge'") || out != jwrDB(t, b, queuePending, "9") {
		t.Fatal("durable ACK mismatch", out)
	}
	return out
}

func TestSyncExpiryAckExpired(t *testing.T) {
	b := supportFixture(t).b
	item := `{"commandId":9,"eventUuid":"evt","aggregateType":"DEVICE","aggregateKey":"a","payload":{"expires_at":"2026-07-29T11:59:59.123999999+02:00","effect_key":" act ","device_eui":" aa "}}`
	out := checkExpiryAck(t, b, item, "gw", "2026-07-29T12:00:00.987654+02:00")
	want := `{"commandId":9,"eventUuid":"evt","aggregateType":"DEVICE","aggregateKey":"a","commandType":"VALVE_COMMAND","effectKey":"act","status":"NACKED","result":"EXPIRED","appliedAt":"2026-07-29T10:00:00.987Z","appliedSyncVersion":null,"duplicate":false,"reason":"effect_expired","detail":"effect_expired"}`
	if out != want {
		t.Fatal(out)
	}
	if jwrDB(t, b, `SELECT count(*) FROM applied_commands a JOIN command_ack_outbox q USING(command_id)
 WHERE a.command_id='9' AND a.command_type='VALVE_COMMAND' AND a.device_eui='AA' AND a.result='EXPIRED'
 AND a.effect_key='act' AND a.expires_at='2026-07-29T09:59:59.123Z' AND a.applied_at='2026-07-29T10:00:00.987Z'
 AND q.created_at=a.applied_at AND q.delivered_at IS NULL`) != "1" {
		t.Fatal("marker or stamp")
	}
}

func TestSyncExpiryAckInvalid(t *testing.T) {
	for _, item := range []string{`{"commandId":9,"expires_at":"bad"}`, `{"commandId":9,"expiresAt":"2025-01-01T00:00:00Z","payload":{"expiresAt":"2026-01-01T00:00:00Z"}}`} {
		b := supportFixture(t).b
		out := checkExpiryAck(t, b, item, " ", expiryClock)
		if out != `{"commandId":9,"eventUuid":null,"aggregateType":null,"aggregateKey":null,"commandType":"VALVE_COMMAND","effectKey":null,"status":"NACKED","result":"REJECTED_PERMANENT","appliedAt":"2026-07-29T10:00:00.000Z","appliedSyncVersion":null,"duplicate":false,"reason":"invalid_expires_at","detail":"invalid_expires_at"}` {
			t.Fatal(out)
		}
		if jwrDB(t, b, `SELECT count(*) FROM applied_commands WHERE result='REJECTED_PERMANENT' AND expires_at IS NULL AND effect_key IS NULL AND device_eui='UNKNOWN' AND applied_at=?`, expiryClock) != "1" {
			t.Fatal("invalid marker")
		}
	}
}

func TestSyncExpiryAckAliases(t *testing.T) {
	for _, tc := range []struct{ payload, want string }{
		{`{"effect_key":" first ","effectKey":"second","device_eui":" a ","deviceEui":"b","devEui":"c"}`, "first:A"},
		{`{"effect_key":0,"effectKey":"second","device_eui":false,"deviceEui":" b ","devEui":"c"}`, "second:B"},
		{`{"devEui":" c "}`, "outer:C"},
		{`{"effect_key":" ","effectKey":"second","device_eui":" ","deviceEui":"b"}`, "-:GW"},
		{`[{"effectKey":"bad"}]`, "outer:GW"},
	} {
		b := supportFixture(t).b
		item := `{"commandId":9,"expiresAt":"bad","effectKey":" outer ","payload":` + tc.payload + `}`
		checkExpiryAck(t, b, item, " gw ", expiryClock)
		if got := jwrDB(t, b, "SELECT coalesce(effect_key,'-')||':'||device_eui FROM applied_commands"); got != tc.want {
			t.Fatal(got, tc)
		}
	}
}

func TestSyncExpiryAckMetadata(t *testing.T) {
	b := supportFixture(t).b
	key := strings.Repeat("ä", 300)
	item := `{"commandId":9,"eventUuid":false,"aggregateType":0,"aggregateKey":"","effectKey":"` + key + `","appliedSyncVersion":42,"expiresAt":"` + expiryClock + `"}`
	out := checkExpiryAck(t, b, item, "", expiryClock)
	if !strings.Contains(out, `"eventUuid":false,"aggregateType":0,"aggregateKey":"","commandType":"VALVE_COMMAND","effectKey":"`+key+`"`) || !strings.Contains(out, `"appliedSyncVersion":null`) {
		t.Fatal(out)
	}
}

const seedExpiryQueue = `INSERT INTO command_ack_outbox(command_id,payload_json,created_at,delivered_at,retry_count) VALUES
 ('9','history','a','b',2),('9','old','b',NULL,1),('9','old2','c',NULL,3),('8','other','d',NULL,4)`

func TestSyncExpiryAckReplace(t *testing.T) {
	b := supportFixture(t).b
	b.historyExec(t, seedExpiryQueue)
	checkExpiryAck(t, b, expiredItem, "", expiryClock)
	if jwrDB(t, b, "SELECT count(*) FROM command_ack_outbox") != "3" || jwrDB(t, b, queuePending+" AND retry_count=4", "8") != "other" || jwrDB(t, b, "SELECT payload_json FROM command_ack_outbox WHERE command_id='9' AND delivered_at='b' AND retry_count=2") != "history" {
		t.Fatal("replacement")
	}
}

// The marker trigger checks statement error propagation. The queue trigger
// checks transaction rollback of the successful marker and pending deletion.
func TestSyncExpiryAckRollback(t *testing.T) {
	for _, point := range []string{"AFTER INSERT ON applied_commands", "BEFORE INSERT ON command_ack_outbox"} {
		b := supportFixture(t).b
		b.historyExec(t, seedExpiryQueue)
		b.historyExec(t, "CREATE TEMP TRIGGER expiry_fault "+point+" BEGIN SELECT RAISE(ABORT,'expiry fault'); END")
		const snapshot = `SELECT group_concat(id||':'||payload_json||':'||retry_count||':'||coalesce(delivered_at,'-'),'|') FROM (SELECT * FROM command_ack_outbox ORDER BY id)`
		before := jwrDB(t, b, snapshot)
		out, err := runExpiryAck(t, b, expiredItem, "VALVE_COMMAND", "", expiryClock)
		if err == nil || !strings.Contains(err.Error(), "expiry fault") || out != "" || jwrDB(t, b, "SELECT count(*) FROM applied_commands") != "0" || jwrDB(t, b, snapshot) != before {
			t.Fatal(point, out, err)
		}
	}
}

func TestSyncExpiryAckSkip(t *testing.T) {
	b := supportFixture(t).b
	before := historyPreferenceChangeCount(t, b)
	for _, tc := range []struct {
		item, kind, clock string
		fail              bool
	}{
		{`{"commandId":9}`, "VALVE_COMMAND", expiryClock, false},
		{`{"commandId":9,"expiresAt":"2027-01-01T00:00:00Z"}`, "OPEN_FOR_DURATION", expiryClock, false},
		{expiredItem, "CLOSE", expiryClock, false},
		{expiredItem, "VALVE_COMMAND", "bad", true},
		{`{"commandId":"9","expiresAt":"bad"}`, "VALVE_COMMAND", expiryClock, true},
		{`{"commandId":0,"expiresAt":"bad"}`, "VALVE_COMMAND", expiryClock, true},
	} {
		out, err := runExpiryAck(t, b, tc.item, tc.kind, "", tc.clock)
		if out != "" || (err != nil) != tc.fail || historyPreferenceChangeCount(t, b) != before {
			t.Fatal(tc, out, err)
		}
	}
}

func TestSyncExpiryAckExisting(t *testing.T) {
	b := supportFixture(t).b
	b.historyExec(t, seedExpiryQueue)
	b.historyExec(t, `INSERT INTO applied_commands(command_id,device_eui,command_type,result,applied_at,binding_hash) VALUES('9','AA','SET_CHAMELEON_CONFIG','APPLIED','then','protected')`)
	before := historyPreferenceChangeCount(t, b)
	out, err := runExpiryAck(t, b, expiredItem, "VALVE_COMMAND", "", expiryClock)
	if err == nil || err.Error() != "prior delivery" || out != "" || historyPreferenceChangeCount(t, b) != before {
		t.Fatal(out, err)
	}
}

func TestSyncExpiryAckInsertMiss(t *testing.T) {
	b := supportFixture(t).b
	b.historyExec(t, seedExpiryQueue)
	b.historyExec(t, `CREATE TEMP TRIGGER skip_marker BEFORE INSERT ON applied_commands BEGIN SELECT RAISE(IGNORE); END`)
	before := historyPreferenceChangeCount(t, b)
	out, err := runExpiryAck(t, b, expiredItem, "VALVE_COMMAND", "", expiryClock)
	if err == nil || err.Error() != "expected command ID miss" || out != "" || historyPreferenceChangeCount(t, b) != before {
		t.Fatal(out, err)
	}
}

func TestSyncExpiryAckDirectConflict(t *testing.T) {
	b := supportFixture(t).b
	historyRun(t, b, seedExpiryQueue, `INSERT INTO applied_commands(command_id,device_eui,command_type,result,applied_at) VALUES('9','AA','OPEN_FOR_DURATION','APPLIED','then')`)
	before := historyPreferenceChangeCount(t, b)
	for _, tc := range []struct {
		raw  string
		want string
	}{
		{expiredItem, "expected command ID miss"}, {`{"commandId":9,"payload":{"device_eui":{"toString":null}}}`, jsvalue.PrimitiveConversionError},
	} {
		env := jwoTestParse(t, tc.raw)
		decision := jwoTestParse(t, expiryEqual)
		var ack jsvalue.Value
		err := b.db.withImmediateTx(t.Context(), func(tx *farmConn) error {
			var e error
			ack, e = persistPreDispatchTerminalAck(t.Context(), tx, env, "VALVE_COMMAND", "", b.supportReads.now(), decision)
			return e
		})
		if err == nil || err.Error() != tc.want || ack.Kind != jsvalue.Null || historyPreferenceChangeCount(t, b) != before {
			t.Fatal(tc, ack, err)
		}
		assertReplayQueueUnchanged(t, b)
		if jwrDB(t, b, "SELECT command_id||':'||result FROM applied_commands") != "9:APPLIED" {
			t.Fatal("changed owner")
		}
	}
}

func TestSyncExpiryAckNumericAlias(t *testing.T) {
	for _, tc := range []struct{ payload, want string }{{`{"devEui":0}`, "UNKNOWN"}, {`{"device_eui":123,"deviceEui":"ignored"}`, "123"}} {
		b := supportFixture(t).b
		checkExpiryAck(t, b, `{"commandId":9,"expiresAt":"bad","payload":`+tc.payload+`}`, "", expiryClock)
		if got := jwrDB(t, b, "SELECT device_eui FROM applied_commands"); got != tc.want {
			t.Fatal(tc, got)
		}
	}
}
