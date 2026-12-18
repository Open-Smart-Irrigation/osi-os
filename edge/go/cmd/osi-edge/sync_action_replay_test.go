package main

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"osi-edge/internal/jsdate"
	"osi-edge/internal/jsvalue"
)

const actionReplayKey = "action:A840410000000001:flushing:abcdef01-2345-6789-abcd-0123456789ab"
const actionReplayRaw = `{"commandId":9,"commandType":"SET_STREGA_FLUSHING","payload":{"device_eui":" a840410000000001 ","effect_key":"` + actionReplayKey + `"}}`
const actionReplayInsert = `INSERT INTO applied_commands(command_id,device_eui,command_type,effect_key,applied_at,result,result_detail) VALUES `
const actionReplayOwner = `('2','other','SET_STREGA_FLUSHING','` + actionReplayKey + `','then','APPLIED',NULL)`

func runActionReplay(t *testing.T, b *backend, env, recognized jsvalue.Value) (jsvalue.Value, error) {
	t.Helper()
	return runReplayFixture(t, b, env, recognized, replayActionEffectTx)
}

// The test selects one family. Do not publish an answer before COMMIT.
func runReplayFixture(t *testing.T, b *backend, env, recognized jsvalue.Value, replay func(context.Context, *farmConn, jsvalue.Value, jsvalue.Value, time.Time) (jsvalue.Value, error)) (jsvalue.Value, error) {
	t.Helper()
	ctx := t.Context()
	now := time.Date(2026, 7, 30, 0, 0, 0, 123456789, time.UTC)
	b.writes.RLock()
	defer b.writes.RUnlock()
	var ack jsvalue.Value
	err := b.db.withImmediateTx(ctx, func(tx *farmConn) error {
		var err error
		ack, err = replayExactDeliveryTx(ctx, tx, env, now)
		if err != nil || ack.Kind != jsvalue.Null {
			return err
		}
		kind := upperTrim(env.Get("commandType").MustString())
		decision, err := valveCommandExpiry(env, kind, jsdate.ISOString(now), time.UTC)
		if err != nil {
			return err
		}
		ack, err = replay(ctx, tx, env, recognized, now)
		if err != nil || ack.Kind != jsvalue.Null || !decision.Get("terminal").Truthy() {
			return err
		}
		ack, err = persistPreDispatchTerminalAck(ctx, tx, env, kind, jwrTestGateway, now, decision)
		return err
	})
	if err != nil {
		return jsvalue.Nil(), err
	}
	return ack, nil
}

func TestSyncActionReplayRecognition(t *testing.T) {
	p, str := jsvalue.Property, jsvalue.Str
	for kind, setting := range map[string]string{"SET_STREGA_TIMED_ACTION": "timed_action", "SET_STREGA_PARTIAL_OPENING": "partial_opening", "SET_STREGA_FLUSHING": "flushing"} {
		b := supportFixture(t).b
		replace := strings.NewReplacer("SET_STREGA_FLUSHING", kind, ":flushing:", ":"+setting+":")
		b.historyExec(t, actionReplayInsert+replace.Replace(actionReplayOwner))
		env := jwoTestParse(t, replace.Replace(actionReplayRaw))
		item := jsvalue.Obj(p("commandType", str(kind)), p("action", str("OPEN")), p("duration_seconds", jsvalue.Num(60)), p(stationEnvelope, env))
		msg := guardDecision(t, item, true, jwrTestGateway, "pass")
		ack, err := runActionReplay(t, b, msg.Get("payload").Get(stationEnvelope), msg.Get("_commandTypeRecognized"))
		if err != nil || ack.Get("commandId").Num != 9 || jwrDB(t, b, queuePending, "9") != rainJSON(ack) || !ack.Get("duplicate").Truthy() || ack.Get("commandType").MustString() != kind || ack.Get("effectKey").MustString() != replace.Replace(actionReplayKey) {
			t.Fatal(kind, err, ack)
		}
	}
}

func TestSyncActionReplayAliases(t *testing.T) {
	for _, raw := range []string{
		`{"effectKey":"bad","payload":{"device_eui":" a840410000000001 ","deviceEui":"bad","effect_key":"  ` + actionReplayKey + ` ","effectKey":"bad"}}`,
		`{"effectKey":"bad","payload":{"device_eui":0,"deviceEui":"A840410000000001","devEui":"bad","effect_key":"","effectKey":"` + actionReplayKey + `"}}`,
		`{"effectKey":"` + actionReplayKey + `","payload":{"devEui":"A840410000000001"}}`,
	} {
		if got := actionEffectKey(jwoTestParse(t, raw), "SET_STREGA_FLUSHING", jsvalue.Bool(true)); got != actionReplayKey {
			t.Fatal(raw, got)
		}
	}
}

func TestSyncActionReplayMiss(t *testing.T) {
	b := supportFixture(t).b
	historyRun(t, b, seedExpiryQueue, actionReplayInsert+actionReplayOwner)
	before := historyPreferenceChangeCount(t, b)
	for _, tc := range []struct{ from, to string }{
		{"A840", "a840"}, {"410000000001", "41000000000G"}, {"abcdef", "ABCDEF"}, {"01-2345", "012345"}, {"action:", "other:"}, {":flushing:", ":partial_opening:"}, {" a840", " b840"}, {"SET_STREGA_FLUSHING", "SET_STREGA_INTERVAL"}, {"effect_key", "ignored"},
		{`"effect_key":`, `"effect_key":" ","effectKey":`},
	} {
		env := jwoTestParse(t, strings.ReplaceAll(actionReplayRaw, tc.from, tc.to))
		if key := actionEffectKey(env, env.Get("commandType").MustString(), jsvalue.Bool(true)); key != "" {
			t.Fatalf("accepted %v as %q", tc, key)
		}
		ack, err := runActionReplay(t, b, env, jsvalue.Bool(true))
		if err != nil || ack.Kind != jsvalue.Null {
			t.Fatal(tc, ack, err)
		}
	}
	for _, recognized := range []jsvalue.Value{{}, jsvalue.Bool(false), jsvalue.Num(1), jsvalue.Str("true")} {
		ack, err := runActionReplay(t, b, jwoTestParse(t, actionReplayRaw), recognized)
		if err != nil || ack.Kind != jsvalue.Null {
			t.Fatal(ack, err)
		}
	}
	if actionEffectKey(jwoTestParse(t, `{"payload":[],"effectKey":"`+actionReplayKey+`"}`), "SET_STREGA_FLUSHING", jsvalue.Bool(true)) != "" || historyPreferenceChangeCount(t, b) != before {
		t.Fatal("invalid binding")
	}
	if jwrDB(t, b, "SELECT count(*) FROM applied_commands") != "1" || jwrDB(t, b, "SELECT effect_key FROM applied_commands WHERE command_id='2' AND result='APPLIED' AND applied_at='then'") != actionReplayKey {
		t.Fatal("changed ledger on miss")
	}
	assertReplayQueueUnchanged(t, b)
}

func TestSyncActionReplayComplete(t *testing.T) {
	const facts = `{"commandId":2,"result":"APPLIED","status":"ACKED","duplicate":false,"custom":7,"appliedAt":"saved"}`
	const want = `{"commandId":9,"result":"APPLIED","status":"ACKED","duplicate":true,"custom":7,"appliedAt":"saved","commandType":"SET_STREGA_FLUSHING","effectKey":"` + actionReplayKey + `"}`
	b := supportFixture(t).b
	historyRun(t, b, seedExpiryQueue, actionReplayInsert+strings.Replace(actionReplayOwner, "NULL", "'"+facts+"'", 1))
	for _, expires := range []string{"bad", replayStamp} {
		env := jwoTestParse(t, actionReplayRaw)
		env.Set(jsvalue.Property("expiresAt", jsvalue.Str(expires)))
		ack, err := runActionReplay(t, b, env, jsvalue.Bool(true))
		if err != nil || rainJSON(ack) != want || jwrDB(t, b, queuePending+" AND created_at=? AND retry_count=0", "9", replayStamp) != want {
			t.Fatal(err, rainJSON(ack))
		}
	}
	if jwrDB(t, b, "SELECT count(*) FROM applied_commands") != "1" || jwrDB(t, b, "SELECT result_detail FROM applied_commands WHERE command_id='2'") != facts || jwrDB(t, b, "SELECT count(*) FROM command_ack_outbox") != "3" || jwrDB(t, b, queuePending, "8") != "other" || jwrDB(t, b, "SELECT payload_json FROM command_ack_outbox WHERE delivered_at='b'") != "history" {
		t.Fatal("changed history")
	}
}

func TestSyncActionReplayOrder(t *testing.T) {
	b := supportFixture(t).b
	row := func(id, at, kind, result string) string {
		return strings.NewReplacer("'2'", "'"+id+"'", "then", at, "SET_STREGA_FLUSHING", kind, "APPLIED", result).Replace(actionReplayOwner)
	}
	otherKey := strings.Replace(row("4", "000", "SET_STREGA_FLUSHING", "APPLIED"), "abcdef01-", "abcdef02-", 1)
	b.historyExec(t, actionReplayInsert+strings.Join([]string{
		actionReplayOwner,
		row("10", "then", "SET_STREGA_FLUSHING", "REJECTED_PERMANENT"),
		row("1", "zzz", "SET_STREGA_FLUSHING", "UNKNOWN"),
		row("3", "aaa", "SET_STREGA_PARTIAL_OPENING", "CONFLICT"),
		otherKey,
	}, ","))
	ack, err := runActionReplay(t, b, jwoTestParse(t, actionReplayRaw), jsvalue.Bool(true))
	if err != nil || ack.Get("commandId").Num != 9 || jwrDB(t, b, queuePending, "9") != rainJSON(ack) || ack.Get("status").MustString() != "NACKED" || ack.Get("result").MustString() != "REJECTED_PERMANENT" || ack.Get("appliedAt").MustString() != "then" {
		t.Fatal(ack, err)
	}
}

func TestSyncActionReplayExactFirst(t *testing.T) {
	b := supportFixture(t).b
	historyRun(t, b, actionReplayInsert+actionReplayOwner, replaySeed+"NULL)")
	env := jwoTestParse(t, actionReplayRaw)
	env.Set(jsvalue.Property("expiresAt", jwoTestParse(t, `{"toString":null}`)))
	ack, err := runActionReplay(t, b, env, jsvalue.Bool(true))
	if err != nil || ack.Get("effectKey").MustString() != "action:x" {
		t.Fatal(ack, err)
	}
}

func TestSyncActionReplayExpiry(t *testing.T) {
	for expiry, result := range map[string]string{"bad": "REJECTED_PERMANENT", replayStamp: "EXPIRED", "2030-01-01T00:00Z": ""} {
		b := supportFixture(t).b
		env := jwoTestParse(t, actionReplayRaw)
		env.Set(jsvalue.Property("expiresAt", jsvalue.Str(expiry)))
		before := historyPreferenceChangeCount(t, b)
		ack, err := runActionReplay(t, b, env, jsvalue.Bool(true))
		if err != nil {
			t.Fatal(err)
		}
		if result == "" {
			if ack.Kind != jsvalue.Null || historyPreferenceChangeCount(t, b) != before || jwrDB(t, b, "SELECT count(*) FROM applied_commands") != "0" || jwrDB(t, b, "SELECT count(*) FROM command_ack_outbox") != "0" {
				t.Fatal(ack)
			}
		} else if ack.Get("duplicate").Truthy() || ack.Get("result").MustString() != result || jwrDB(t, b, "SELECT result_detail FROM applied_commands WHERE command_id='9'") != rainJSON(ack) || jwrDB(t, b, queuePending, "9") != rainJSON(ack) {
			t.Fatal(ack)
		}
	}
}

func TestSyncActionReplayExpiryBeforeEffect(t *testing.T) {
	b := supportFixture(t).b
	historyRun(t, b, seedExpiryQueue, actionReplayInsert+actionReplayOwner)
	env := jwoTestParse(t, actionReplayRaw)
	env.Set(jsvalue.Property("expiresAt", jwoTestParse(t, `{"toString":null}`)))
	ack, err := runActionReplay(t, b, env, jsvalue.Bool(true))
	if err == nil || err.Error() != jsvalue.PrimitiveConversionError || ack.Kind != jsvalue.Null || jwrDB(t, b, "SELECT count(*) FROM applied_commands") != "1" || jwrDB(t, b, "SELECT command_id FROM applied_commands") != "2" {
		t.Fatal(err, ack)
	}
	assertReplayQueueUnchanged(t, b)
}

func checkActionRollback(t *testing.T, b *backend) {
	t.Helper()
	assertReplayQueueUnchanged(t, b)
	b.historyExec(t, "UPDATE command_ack_outbox SET retry_count=5 WHERE command_id='8'")
	if jwrDB(t, b, queuePending+" AND retry_count=5", "8") != "other" {
		t.Fatal("write after rollback failed")
	}
}

func TestSyncActionReplayHold(t *testing.T) {
	for change, want := range map[string]error{"binding_hash=''": errAckProtected, "intent_hash='bound'": errAckProtected, "result='IN_PROGRESS'": errReplayInProgress} {
		b := supportFixture(t).b
		historyRun(t, b, seedExpiryQueue, actionReplayInsert+actionReplayOwner, "UPDATE applied_commands SET "+change)
		env := jwoTestParse(t, actionReplayRaw)
		env.Set(jsvalue.Property("expiresAt", jsvalue.Str("bad")))
		before := historyPreferenceChangeCount(t, b)
		ack, err := runActionReplay(t, b, env, jsvalue.Bool(true))
		if !errors.Is(err, want) || ack.Kind != jsvalue.Null || historyPreferenceChangeCount(t, b) != before || jwrDB(t, b, "SELECT count(*) FROM applied_commands") != "1" {
			t.Fatal(change, err, ack)
		}
		checkActionRollback(t, b)
	}
}

func TestSyncActionReplayRollback(t *testing.T) {
	b := supportFixture(t).b
	historyRun(t, b, seedExpiryQueue, actionReplayInsert+actionReplayOwner, `CREATE TEMP TRIGGER action_fault BEFORE INSERT ON command_ack_outbox BEGIN SELECT RAISE(ABORT,'action fault'); END`)
	ack, err := runActionReplay(t, b, jwoTestParse(t, actionReplayRaw), jsvalue.Bool(true))
	if err == nil || !strings.Contains(err.Error(), "action fault") || ack.Kind != jsvalue.Null || jwrDB(t, b, "SELECT count(*) FROM applied_commands") != "1" || jwrDB(t, b, "SELECT command_id FROM applied_commands") != "2" {
		t.Fatal(err, ack)
	}
	checkActionRollback(t, b)
}

func TestSyncActionReplayTruncated(t *testing.T) {
	for kind, setting := range map[string]string{"SET_STREGA_FLUSHING": "flushing", "SET_STREGA_TIMED_ACTION": "timed_action"} {
		key := "action:A840410000000001:" + setting
		env := jwoTestParse(t, strings.NewReplacer(actionReplayKey, key, "SET_STREGA_FLUSHING", kind).Replace(actionReplayRaw))
		if env.Get("payload").Get("effect_key").MustString() != key || actionEffectKey(env, kind, jsvalue.Bool(true)) != "" {
			t.Fatal(kind, key)
		}
	}
}

func TestSyncActionReplayLookupError(t *testing.T) {
	b := supportFixture(t).b
	historyRun(t, b, seedExpiryQueue, actionReplayInsert+actionReplayOwner)
	env := jwoTestParse(t, actionReplayRaw)
	ctx, now := t.Context(), b.supportReads.now()
	var ack jsvalue.Value
	b.writes.RLock()
	defer b.writes.RUnlock()
	err := b.db.withImmediateTx(ctx, func(tx *farmConn) error {
		prior, err := replayExactDeliveryTx(ctx, tx, env, now)
		if err != nil || prior.Kind != jsvalue.Null {
			return errors.New("expected exact miss")
		}
		// Hide only binding_hash from the effect query, after the exact lookup.
		if _, err = tx.ExecContext(ctx, `CREATE TEMP VIEW applied_commands AS
 SELECT command_id,command_type,effect_key,applied_at,result,result_detail,intent_hash FROM main.applied_commands`); err != nil {
			return err
		}
		ack, err = replayTypedEffectTx(ctx, tx, env, "SET_STREGA_FLUSHING", actionReplayKey, now)
		return err
	})
	if err == nil || !strings.Contains(err.Error(), "no such column: binding_hash") || ack.Kind != jsvalue.Null {
		t.Fatal(ack, err)
	}
	if jwrDB(t, b, "SELECT count(*) FROM sqlite_temp_master WHERE name='applied_commands'") != "0" || jwrDB(t, b, "SELECT count(*) FROM main.applied_commands") != "1" || jwrDB(t, b, "SELECT effect_key FROM main.applied_commands WHERE command_id='2'") != actionReplayKey {
		t.Fatal("lookup fault left a view or changed the ledger")
	}
	checkActionRollback(t, b)
}
