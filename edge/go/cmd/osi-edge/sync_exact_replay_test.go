package main

import (
	"errors"
	"strings"
	"testing"
	"time"

	"osi-edge/internal/jsvalue"
)

const replayNine = `{"commandId":9,"commandType":"VALVE_COMMAND"}`
const replaySeed = `INSERT INTO applied_commands(command_id,device_eui,command_type,result,applied_at,effect_key,result_detail) VALUES('9','AA','OPEN_FOR_DURATION','APPLIED','then','action:x',`
const replayStamp = "2026-07-30T00:00:00.123Z"

func runExactReplay(t *testing.T, b *backend, raw string) (jsvalue.Value, error) {
	t.Helper()
	env := jwoTestParse(t, raw)
	now := time.Date(2026, 7, 30, 0, 0, 0, 123456789, time.UTC)
	ctx := t.Context()
	b.writes.RLock()
	defer b.writes.RUnlock()
	var ack jsvalue.Value
	err := b.db.withImmediateTx(ctx, func(tx *farmConn) error {
		var err error
		ack, err = replayExactDeliveryTx(ctx, tx, env, now)
		return err
	})
	if err != nil {
		return jsvalue.Nil(), err
	}
	return ack, nil
}

func TestSyncExactReplayExpiry(t *testing.T) {
	b := supportFixture(t).b
	first := checkExpiryAck(t, b, expiredItem, "gw", expiryClock)
	b.historyExec(t, "UPDATE command_ack_outbox SET delivered_at='sent'")
	for _, raw := range []string{
		`{"commandId":9,"commandType":"VALVE_COMMAND","expiresAt":"bad","effectKey":"changed"}`,
		`{"commandId":9,"commandType":"OPEN_FOR_DURATION","payload":{"expires_at":{"toString":null}}}`,
	} {
		ack, err := runExactReplay(t, b, raw)
		if err != nil || rainJSON(ack) != first || jwrDB(t, b, queuePending+" AND created_at=?", "9", replayStamp) != first {
			t.Fatal(err, rainJSON(ack))
		}
	}
	if jwrDB(t, b, "SELECT count(*) FROM command_ack_outbox") != "2" || jwrDB(t, b, "SELECT payload_json FROM command_ack_outbox WHERE delivered_at='sent'") != first || jwrDB(t, b, "SELECT result_detail FROM applied_commands WHERE applied_at=?", expiryClock) != first {
		t.Fatal("expiry history changed")
	}
}

func TestSyncExactReplayComplete(t *testing.T) {
	b := supportFixture(t).b
	const facts = `{"commandId":9,"result":"CONFLICT","status":"CONFLICT","duplicate":false,"custom":{"x":7},"appliedAt":"original"}`
	historyRun(t, b, seedExpiryQueue, replaySeed+"'"+facts+"')")
	ack, err := runExactReplay(t, b, replayNine)
	if err != nil || rainJSON(ack) != facts || jwrDB(t, b, queuePending+" AND retry_count=0 AND created_at=?", "9", replayStamp) != facts {
		t.Fatal(err, ack)
	}
	if jwrDB(t, b, "SELECT count(*) FROM command_ack_outbox") != "3" || jwrDB(t, b, queuePending+" AND retry_count=4", "8") != "other" || jwrDB(t, b, "SELECT payload_json FROM command_ack_outbox WHERE delivered_at='b' AND retry_count=2") != "history" {
		t.Fatal("history or unrelated ACK changed")
	}
	if jwrDB(t, b, "SELECT result_detail FROM applied_commands WHERE result='APPLIED' AND applied_at='then'") != facts {
		t.Fatal("marker changed")
	}
}

func TestSyncExactReplayPresence(t *testing.T) {
	b := supportFixture(t).b
	const facts = `{"commandId":null,"status":"","result":null,"duplicate":false}`
	b.historyExec(t, replaySeed+"'"+facts+"')")
	ack, err := runExactReplay(t, b, replayNine)
	if err != nil || rainJSON(ack) != facts || jwrDB(t, b, queuePending, "9") != facts {
		t.Fatal(ack, err)
	}
}

func TestSyncExactReplayLegacy(t *testing.T) {
	for _, tc := range []struct{ detail, prefix string }{
		{"NULL", ""}, {"''", ""}, {"'bad'", `"storedResultDetail":"bad",`},
		{"'42'", `"storedResultDetail":42,`}, {"'[false]'", `"storedResultDetail":[false],`},
		{"'null'", `"storedResultDetail":null,`}, {`'{"reason":"short"}'`, `"reason":"short",`},
	} {
		b := supportFixture(t).b
		b.historyExec(t, replaySeed+tc.detail+")")
		ack, err := runExactReplay(t, b, replayNine)
		want := "{" + tc.prefix + `"commandId":9,"commandType":"OPEN_FOR_DURATION","effectKey":"action:x","appliedAt":"then","status":"ACKED","result":"APPLIED","duplicate":true}`
		if err != nil || rainJSON(ack) != want || jwrDB(t, b, queuePending, "9") != want {
			t.Fatal(tc, err, rainJSON(ack))
		}
	}
}

func TestSyncExactReplayStatus(t *testing.T) {
	for result, status := range map[string]string{"CONFLICT": "CONFLICT", "FAILED_RETRYABLE": "FAILED_RETRYABLE", "UNKNOWN": "UNKNOWN", "EXPIRED": "NACKED", "REJECTED_PERMANENT": "NACKED"} {
		b := supportFixture(t).b
		b.historyExec(t, strings.Replace(replaySeed, "'APPLIED'", "'"+result+"'", 1)+`'{"commandType":"saved","effectKey":"","appliedAt":"old","duplicate":false}')`)
		ack, err := runExactReplay(t, b, replayNine)
		if err != nil || ack.Get("status").MustString() != status || ack.Get("result").MustString() != result || !ack.Get("duplicate").Truthy() || ack.Get("commandType").MustString() != "saved" || ack.Get("effectKey").MustString() != "" || ack.Get("appliedAt").MustString() != "old" {
			t.Fatal(result, err, ack)
		}
	}
}

func TestSyncExactReplayMiss(t *testing.T) {
	b := supportFixture(t).b
	historyRun(t, b, seedExpiryQueue, strings.Replace(replaySeed, "'9'", "'009'", 1)+"NULL)")
	before := historyPreferenceChangeCount(t, b)
	ack, err := runExactReplay(t, b, `{"commandId":9,"commandType":"OPEN_FOR_DURATION","effectKey":"action:x","expiresAt":"bad"}`)
	if err != nil || ack.Kind != jsvalue.Null || historyPreferenceChangeCount(t, b) != before {
		t.Fatal(ack, err)
	}
	assertReplayQueueUnchanged(t, b)
	if jwrDB(t, b, "SELECT command_id FROM applied_commands") != "009" {
		t.Fatal("changed miss")
	}
}

func TestSyncExactReplayAdmission(t *testing.T) {
	b := supportFixture(t).b
	b.historyExec(t, strings.Replace(replaySeed, "'9'", "'9007199254740991'", 1)+"NULL)")
	before := historyPreferenceChangeCount(t, b)
	for _, raw := range []string{`{}`, `{"commandId":"9","commandType":"X"}`, `{"commandId":0,"commandType":"X"}`, `{"commandId":1.5,"commandType":"X"}`, `{"commandId":9007199254740992,"commandType":"X"}`, `{"commandId":9,"commandType":" "}`, `{"commandId":9}`} {
		ack, err := runExactReplay(t, b, raw)
		if err == nil || ack.Kind != jsvalue.Null || historyPreferenceChangeCount(t, b) != before {
			t.Fatal(raw, ack, err)
		}
	}
	ack, err := runExactReplay(t, b, `{"commandId":9007199254740991,"commandType":"X"}`)
	if err != nil || ack.Get("commandId").Num != 9007199254740991 || jwrDB(t, b, queuePending, "9007199254740991") != rainJSON(ack) {
		t.Fatal(ack, err)
	}
}

func TestSyncExactReplayHolds(t *testing.T) {
	for _, tc := range []struct {
		change, raw string
		want        error
	}{
		{"", `{"commandId":9,"commandType":" set_chameleon_config "}`, errAckProtected},
		{"command_type='set_watermark_calibration'", replayNine, errAckProtected},
		{"binding_hash=''", replayNine, errAckProtected}, {"intent_hash='bound'", replayNine, errAckProtected},
		{"result='IN_PROGRESS'", replayNine, errReplayInProgress},
	} {
		b := supportFixture(t).b
		historyRun(t, b, replaySeed+"NULL)", seedExpiryQueue)
		if tc.change != "" {
			b.historyExec(t, "UPDATE applied_commands SET "+tc.change)
		}
		before := historyPreferenceChangeCount(t, b)
		ack, err := runExactReplay(t, b, tc.raw)
		if !errors.Is(err, tc.want) || ack.Kind != jsvalue.Null || historyPreferenceChangeCount(t, b) != before {
			t.Fatal(tc, ack, err)
		}
		assertReplayQueueUnchanged(t, b)
		if jwrDB(t, b, "SELECT count(*) FROM applied_commands WHERE command_id='9' AND result_detail IS NULL") != "1" {
			t.Fatal("changed owner")
		}
	}
}

func TestSyncExactReplayRollback(t *testing.T) {
	for _, fault := range []string{"insert", "commit"} {
		b := supportFixture(t).b
		historyRun(t, b, replaySeed+"NULL)", seedExpiryQueue)
		want := "replay fault"
		if fault == "insert" {
			b.historyExec(t, `CREATE TEMP TRIGGER replay_fault BEFORE INSERT ON command_ack_outbox BEGIN SELECT RAISE(ABORT,'replay fault'); END`)
		} else {
			want = "FOREIGN KEY"
			historyRun(t, b, "CREATE TEMP TABLE replay_parent(id INTEGER PRIMARY KEY)", "CREATE TEMP TABLE replay_child(id INTEGER REFERENCES replay_parent(id) DEFERRABLE INITIALLY DEFERRED)", `CREATE TEMP TRIGGER replay_fault AFTER INSERT ON command_ack_outbox BEGIN INSERT INTO replay_child VALUES(1); END`)
		}
		ack, err := runExactReplay(t, b, replayNine)
		if err == nil || !strings.Contains(err.Error(), want) || ack.Kind != jsvalue.Null || jwrDB(t, b, "SELECT count(*) FROM command_ack_outbox") != "4" || jwrDB(t, b, queuePending+" AND retry_count=1", "9") != "old" || jwrDB(t, b, queuePending+" AND retry_count=3", "9") != "old2" {
			t.Fatal(fault, ack, err)
		}
		b.historyExec(t, "UPDATE command_ack_outbox SET retry_count=5 WHERE command_id='8'")
		if jwrDB(t, b, queuePending+" AND retry_count=5", "8") != "other" {
			t.Fatal("write after rollback failed")
		}
	}
}

func assertReplayQueueUnchanged(t *testing.T, b *backend) {
	t.Helper()
	if jwrDB(t, b, "SELECT count(*) FROM command_ack_outbox") != "4" || jwrDB(t, b, queuePending+" AND retry_count=1", "9") != "old" || jwrDB(t, b, queuePending+" AND retry_count=3", "9") != "old2" || jwrDB(t, b, queuePending+" AND retry_count=4", "8") != "other" || jwrDB(t, b, "SELECT payload_json FROM command_ack_outbox WHERE command_id='9' AND delivered_at='b' AND retry_count=2") != "history" {
		t.Fatal("changed seeded queue")
	}
}

func TestSyncExactReplayFallback(t *testing.T) {
	b := supportFixture(t).b
	b.historyExec(t, replaySeed+`'{"commandId":1,"status":"old","commandType":"","appliedAt":"","effectKey":null,"result":"old"}')`)
	ack, err := runExactReplay(t, b, replayNine)
	const want = `{"commandId":9,"status":"ACKED","commandType":"OPEN_FOR_DURATION","appliedAt":"then","effectKey":"action:x","result":"APPLIED","duplicate":true}`
	if err != nil || rainJSON(ack) != want || jwrDB(t, b, queuePending, "9") != want {
		t.Fatal(err, rainJSON(ack))
	}
}
