package main

import (
	"errors"
	"strings"
	"testing"
	"time"

	"osi-edge/internal/jsvalue"
)

const manualCloudKey = "irrigation:manual:A840410000000001:cloud:abcdef01-2345-6789-abcd-0123456789ab"
const manualRaw = `{"commandId":9,"commandType":"VALVE_COMMAND","payload":{"device_eui":" a840410000000001 ","effect_key":"` + manualCloudKey + `","duration_minutes":10,"action":"OPEN_FOR_DURATION"}}`
const manualOwner = `('2','other','VALVE_COMMAND','` + manualCloudKey + `','then','APPLIED',NULL)`

func runManualReplay(t *testing.T, b *backend, env jsvalue.Value) (jsvalue.Value, error) {
	t.Helper()
	item, err := pendingEnvelope(env)
	if err != nil {
		t.Fatal(err)
	}
	msg := guardDecision(t, item, true, jwrTestGateway, "pass")
	recognized := msg.Get("_commandTypeRecognized")
	if recognized.Kind != jsvalue.Boolean || !recognized.Bool {
		t.Fatal("guard did not recognize delivery")
	}
	return runReplayFixture(t, b, msg.Get("payload").Get(stationEnvelope), recognized, replayManualEffectTx)
}

func TestSyncManualReplayOrigins(t *testing.T) {
	for _, kind := range []string{"VALVE_COMMAND", "OPEN_FOR_DURATION"} {
		for _, origin := range []string{"cloud", "edge"} {
			b := supportFixture(t).b
			replace := strings.NewReplacer("VALVE_COMMAND", kind, ":cloud:", ":"+origin+":")
			key := replace.Replace(manualCloudKey)
			env := jwoTestParse(t, replace.Replace(manualRaw))
			b.historyExec(t, actionReplayInsert+replace.Replace(manualOwner))
			ack, err := runManualReplay(t, b, env)
			if err != nil || ack.Get("commandId").Num != 9 || !ack.Get("duplicate").Truthy() || ack.Get("effectKey").MustString() != key || ack.Get("commandType").MustString() != kind || jwrDB(t, b, queuePending, "9") != rainJSON(ack) {
				t.Fatal(kind, origin, ack, err)
			}
		}
	}
}

func TestSyncManualReplayAliases(t *testing.T) {
	for _, raw := range []string{
		`{"effectKey":"bad","payload":{"effect_key":" ` + manualCloudKey + ` ","effectKey":"bad","device_eui":" a840410000000001 ","deviceEui":"bad","devEui":"bad"}}`,
		`{"effectKey":"bad","payload":{"effect_key":0,"effectKey":"` + manualCloudKey + `","device_eui":null,"deviceEui":"A840410000000001","devEui":"bad"}}`,
		`{"effectKey":"` + manualCloudKey + `","payload":{"effectKey":"","devEui":"A840410000000001"}}`,
	} {
		if got := manualEffectKey(jwoTestParse(t, raw), jsvalue.Bool(true)); got != manualCloudKey {
			t.Fatal(raw, got)
		}
	}
}

func TestSyncManualReplayInvalid(t *testing.T) {
	for _, tc := range []struct{ from, to string }{
		{"cloud:abcdef01-2345-6789-abcd-0123456789ab", "cloud"},
		{"cloud:abcdef01-2345-6789-abcd-0123456789ab", "edge"},
		{"irrigation:", "other:"}, {"manual:", "scheduler:"}, {":cloud:", ":Cloud:"}, {":cloud:", ":other:"}, {":cloud:", ":"}, {":cloud:", ":edge:extra:"},
		{"A840", "a840"}, {"410000000001", "41000000000G"}, {"410000000001", "41000000000"}, {" a840", " b840"}, {"abcdef", "ABCDEF"}, {"01-2345", "012345"}, {"89ab", "89ab:extra"},
		{`"effect_key":`, `"effect_key":" ","effectKey":`}, {`"device_eui":`, `"device_eui":" ","deviceEui":`},
	} {
		raw := strings.ReplaceAll(manualRaw, tc.from, tc.to)
		if raw == manualRaw || manualEffectKey(jwoTestParse(t, raw), jsvalue.Bool(true)) != "" {
			t.Fatal(tc, raw)
		}
	}
	for _, raw := range []string{`{}`, `{"payload":null}`, `{"payload":[],"effectKey":"` + manualCloudKey + `"}`} {
		if manualEffectKey(jwoTestParse(t, raw), jsvalue.Bool(true)) != "" {
			t.Fatal(raw)
		}
	}
	env := jwoTestParse(t, strings.Replace(manualRaw, `"payload":{`, `"payload":{"_commandTypeRecognized":true,`, 1))
	for _, flag := range []jsvalue.Value{{}, jsvalue.Nil(), jsvalue.Bool(false), jsvalue.Num(1), jsvalue.Str("true")} {
		if manualEffectKey(env, flag) != "" {
			t.Fatal(flag)
		}
	}
}

func TestSyncManualReplayOrder(t *testing.T) {
	b := supportFixture(t).b
	row := func(id, at, kind, key, result string) string {
		return strings.NewReplacer("'2'", "'"+id+"'", "then", at, "VALVE_COMMAND", kind, manualCloudKey, key, "APPLIED", result).Replace(manualOwner)
	}
	edge := strings.Replace(manualCloudKey, ":cloud:", ":edge:", 1)
	b.historyExec(t, actionReplayInsert+strings.Join([]string{
		manualOwner, row("10", "then", "VALVE_COMMAND", manualCloudKey, "CONFLICT"),
		row("1", "zzz", "VALVE_COMMAND", manualCloudKey, "UNKNOWN"),
		row("3", "aaa", "OPEN_FOR_DURATION", manualCloudKey, "EXPIRED"),
		row("4", "000", "VALVE_COMMAND", edge, "APPLIED"),
	}, ","))
	ack, err := runManualReplay(t, b, jwoTestParse(t, manualRaw))
	if err != nil || ack.Get("status").MustString() != "CONFLICT" || ack.Get("commandId").Num != 9 || ack.Get("appliedAt").MustString() != "then" || jwrDB(t, b, queuePending, "9") != rainJSON(ack) || jwrDB(t, b, "SELECT count(*) FROM applied_commands") != "5" {
		t.Fatal(err, ack)
	}
}

func TestSyncManualReplayTerminal(t *testing.T) {
	b := supportFixture(t).b
	const facts = `{"commandId":2,"status":"ACKED","result":"APPLIED","duplicate":false,"custom":42,"appliedAt":"saved"}`
	const want = `{"commandId":9,"status":"ACKED","result":"APPLIED","duplicate":true,"custom":42,"appliedAt":"saved","commandType":"VALVE_COMMAND","effectKey":"` + manualCloudKey + `"}`
	historyRun(t, b, seedExpiryQueue, actionReplayInsert+strings.Replace(manualOwner, "NULL", "'"+facts+"'", 1))
	for _, expiry := range []string{replayStamp, "bad"} {
		env := jwoTestParse(t, manualRaw)
		payload := env.Get("payload")
		payload.Set(jsvalue.Property("expires_at", jsvalue.Str(expiry)))
		env.Set(jsvalue.Property("payload", payload))
		ack, err := runManualReplay(t, b, env)
		if err != nil || rainJSON(ack) != want || jwrDB(t, b, queuePending+" AND created_at=? AND retry_count=0", "9", replayStamp) != want {
			t.Fatal(err, rainJSON(ack))
		}
	}
	if jwrDB(t, b, "SELECT count(*) FROM applied_commands") != "1" || jwrDB(t, b, "SELECT result_detail FROM applied_commands WHERE command_id='2'") != facts || jwrDB(t, b, "SELECT count(*) FROM command_ack_outbox") != "3" || jwrDB(t, b, queuePending, "8") != "other" || jwrDB(t, b, "SELECT payload_json FROM command_ack_outbox WHERE delivered_at='b'") != "history" {
		t.Fatal("changed history")
	}
}

func TestSyncManualReplayExactFirst(t *testing.T) {
	b := supportFixture(t).b
	historyRun(t, b, replaySeed+"NULL)", actionReplayInsert+manualOwner)
	env := jwoTestParse(t, strings.Replace(manualRaw, `"duration_minutes"`, `"expires_at":{"toString":null},"duration_minutes"`, 1))
	ack, err := runManualReplay(t, b, env)
	if err != nil || ack.Get("effectKey").MustString() != "action:x" || jwrDB(t, b, queuePending, "9") != rainJSON(ack) {
		t.Fatal(err, ack)
	}
}

func TestSyncManualReplayMiss(t *testing.T) {
	for expiry, want := range map[string]string{replayStamp: "EXPIRED", "bad": "REJECTED_PERMANENT", "2030-01-01T00:00:00Z": ""} {
		b := supportFixture(t).b
		env := jwoTestParse(t, strings.Replace(manualRaw, `"duration_minutes"`, `"expires_at":"`+expiry+`","duration_minutes"`, 1))
		before := historyPreferenceChangeCount(t, b)
		ack, err := runManualReplay(t, b, env)
		if err != nil {
			t.Fatal(err)
		}
		if want == "" {
			if ack.Kind != jsvalue.Null || historyPreferenceChangeCount(t, b) != before || jwrDB(t, b, "SELECT count(*) FROM applied_commands") != "0" || jwrDB(t, b, "SELECT count(*) FROM command_ack_outbox") != "0" {
				t.Fatal(ack)
			}
		} else if ack.Get("result").MustString() != want || ack.Get("duplicate").Truthy() || jwrDB(t, b, "SELECT result_detail FROM applied_commands WHERE command_id='9' AND effect_key=?", manualCloudKey) != rainJSON(ack) || jwrDB(t, b, queuePending, "9") != rainJSON(ack) {
			t.Fatal(ack)
		}
	}
}

func TestSyncManualReplayHold(t *testing.T) {
	for change, want := range map[string]error{"binding_hash=''": errAckProtected, "intent_hash='bound'": errAckProtected, "result='IN_PROGRESS'": errReplayInProgress, "result='IN_PROGRESS',binding_hash='both'": errAckProtected} {
		b := supportFixture(t).b
		historyRun(t, b, seedExpiryQueue, actionReplayInsert+manualOwner, "UPDATE applied_commands SET "+change)
		env := jwoTestParse(t, strings.Replace(manualRaw, `"duration_minutes"`, `"expires_at":"bad","duration_minutes"`, 1))
		before := historyPreferenceChangeCount(t, b)
		ack, err := runManualReplay(t, b, env)
		if !errors.Is(err, want) || ack.Kind != jsvalue.Null || historyPreferenceChangeCount(t, b) != before || jwrDB(t, b, "SELECT count(*) FROM applied_commands") != "1" {
			t.Fatal(change, ack, err)
		}
		checkActionRollback(t, b)
	}
}

func TestSyncManualReplayRollback(t *testing.T) {
	b := supportFixture(t).b
	historyRun(t, b, seedExpiryQueue, actionReplayInsert+manualOwner, `CREATE TEMP TRIGGER manual_fault BEFORE INSERT ON command_ack_outbox BEGIN SELECT RAISE(ABORT,'manual fault'); END`)
	ack, err := runManualReplay(t, b, jwoTestParse(t, manualRaw))
	if err == nil || !strings.Contains(err.Error(), "manual fault") || ack.Kind != jsvalue.Null || jwrDB(t, b, "SELECT count(*) FROM applied_commands") != "1" || jwrDB(t, b, "SELECT command_id FROM applied_commands") != "2" {
		t.Fatal(ack, err)
	}
	checkActionRollback(t, b)
}

func TestSyncManualReplayBindingMiss(t *testing.T) {
	b := supportFixture(t).b
	historyRun(t, b, seedExpiryQueue, actionReplayInsert+manualOwner)
	before := historyPreferenceChangeCount(t, b)
	// The key and type would hit the owner if the payload device were ignored.
	env := jwoTestParse(t, strings.Replace(manualRaw, " a840", " b840", 1))
	ack, err := runManualReplay(t, b, env)
	if err != nil || ack.Kind != jsvalue.Null || historyPreferenceChangeCount(t, b) != before || jwrDB(t, b, "SELECT count(*) FROM applied_commands") != "1" {
		t.Fatal(err, ack)
	}
	assertReplayQueueUnchanged(t, b)
}

func TestSyncManualReplayExpiryBeforeEffect(t *testing.T) {
	b := supportFixture(t).b
	historyRun(t, b, seedExpiryQueue, actionReplayInsert+manualOwner)
	env := jwoTestParse(t, strings.Replace(manualRaw, `"duration_minutes"`, `"expires_at":{"toString":null},"duration_minutes"`, 1))
	ack, err := runManualReplay(t, b, env)
	if err == nil || err.Error() != jsvalue.PrimitiveConversionError || ack.Kind != jsvalue.Null || jwrDB(t, b, "SELECT count(*) FROM applied_commands") != "1" {
		t.Fatal(ack, err)
	}
	assertReplayQueueUnchanged(t, b)
}

func TestSyncManualReplayEmptyKey(t *testing.T) {
	b := supportFixture(t).b
	historyRun(t, b, seedExpiryQueue, actionReplayInsert+strings.Replace(manualOwner, manualCloudKey, "", 1))
	env := jwoTestParse(t, strings.Replace(manualRaw, manualCloudKey, "", 1))
	ack, err := runManualReplay(t, b, env)
	if err != nil || ack.Kind != jsvalue.Null || jwrDB(t, b, "SELECT count(*) FROM applied_commands WHERE effect_key='' AND command_type='VALVE_COMMAND'") != "1" {
		t.Fatal(err, ack)
	}
	assertReplayQueueUnchanged(t, b)
}

func TestSyncManualReplayNormalizeType(t *testing.T) {
	b := supportFixture(t).b
	b.historyExec(t, actionReplayInsert+manualOwner)
	// Bypass the splitter so normalization must happen in the replay helper.
	env := jwoTestParse(t, strings.Replace(manualRaw, "VALVE_COMMAND", " valve_command ", 1))
	ack, err := runReplayFixture(t, b, env, jsvalue.Bool(true), replayManualEffectTx)
	if err != nil || ack.Get("commandId").Num != 9 || ack.Get("commandType").MustString() != "VALVE_COMMAND" || !ack.Get("duplicate").Truthy() || jwrDB(t, b, queuePending, "9") != rainJSON(ack) {
		t.Fatal(err, ack)
	}
}

func TestSyncManualReplayDeviceConversion(t *testing.T) {
	for _, tc := range []struct{ raw, owner string }{{manualRaw, manualOwner}, {actionReplayRaw, actionReplayOwner}} {
		b := supportFixture(t).b
		historyRun(t, b, seedExpiryQueue, actionReplayInsert+tc.owner)
		env := jwoTestParse(t, strings.Replace(tc.raw, `" a840410000000001 "`, `{"toString":null}`, 1))
		replay := replayManualEffectTx
		if tc.raw == actionReplayRaw {
			replay = replayActionEffectTx
		}
		ctx := t.Context()
		now := time.Date(2026, 7, 30, 0, 0, 0, 0, time.UTC)
		var ack jsvalue.Value
		err := b.db.withImmediateTx(ctx, func(tx *farmConn) error {
			prior, err := replayExactDeliveryTx(ctx, tx, env, now)
			if err != nil || prior.Kind != jsvalue.Null {
				return errors.New("expected exact miss")
			}
			// This write must roll back when device conversion fails inside replay.
			if _, err = tx.ExecContext(ctx, "UPDATE command_ack_outbox SET retry_count=99 WHERE command_id='8'"); err != nil {
				return err
			}
			ack, err = replay(ctx, tx, env, jsvalue.Bool(true), now)
			return err
		})
		if err == nil || err.Error() != jsvalue.PrimitiveConversionError || ack.Kind != jsvalue.Null || jwrDB(t, b, "SELECT count(*) FROM applied_commands") != "1" || jwrDB(t, b, "SELECT command_id FROM applied_commands") != "2" {
			t.Fatal(tc.raw, err, ack)
		}
		checkActionRollback(t, b)
	}
}
