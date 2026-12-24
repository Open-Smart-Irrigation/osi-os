package main

import (
	"errors"
	"strings"
	"testing"

	"osi-edge/internal/jsvalue"
)

const schedulerInstant = "2026-07-14T06:00:00.000Z"
const schedulerKey = "irrigation:scheduler:12:3:" + schedulerInstant
const schedulerRaw = `{"commandId":9,"commandType":"VALVE_COMMAND","payload":{"zone_id":12,"effect_key":"` + schedulerKey + `","duration_minutes":10,"action":"OPEN_FOR_DURATION"}}`
const schedulerOwner = `('2','other','VALVE_COMMAND','` + schedulerKey + `','then','APPLIED',NULL)`

func runSchedulerReplay(t *testing.T, b *backend, env jsvalue.Value) (jsvalue.Value, error) {
	t.Helper()
	item, err := pendingEnvelope(env)
	if err != nil {
		t.Fatal(err)
	}
	msg := guardDecision(t, item, true, jwrTestGateway, "pass")
	flag := msg.Get("_commandTypeRecognized")
	if flag.Kind != jsvalue.Boolean || !flag.Bool {
		t.Fatal("unrecognized scheduler fixture")
	}
	return runReplayFixture(t, b, msg.Get("payload").Get(stationEnvelope), flag, replaySchedulerEffectTx)
}

func TestSyncSchedulerReplayZone(t *testing.T) {
	for _, tc := range []struct {
		fields, zone string
		valid        bool
	}{
		{`"zone_id":12,"zoneId":13`, "12", true},
		{`"zone_id":null,"zoneId":12`, "12", true},
		{`"zoneId":null`, "0", true}, {`"zone_id":null`, "0", false}, {`"other":0`, "0", false},
		{`"zone_id":"","zoneId":12`, "0", true}, {`"zone_id":0,"zoneId":12`, "0", true},
		{`"zone_id":" 12 "`, "12", true}, {`"zone_id":"1e2"`, "100", true}, {`"zone_id":"0x10"`, "16", true}, {`"zone_id":"+1"`, "1", true},
		{`"zone_id":true`, "1", true}, {`"zone_id":false,"zoneId":12`, "0", true},
		{`"zone_id":[12]`, "12", true}, {`"zone_id":[]`, "0", true}, {`"zone_id":[1,2]`, "12", false},
		{`"zone_id":9007199254740991`, "9007199254740991", true}, {`"zone_id":9007199254740992`, "9007199254740992", false},
		{`"zone_id":12.5`, "12", false}, {`"zone_id":13`, "12", false}, {`"zone_id":"no"`, "0", false},
	} {
		key := strings.Replace(schedulerKey, ":12:", ":"+tc.zone+":", 1)
		env := jwoTestParse(t, `{"payload":{`+tc.fields+`,"effect_key":"`+key+`"}}`)
		want := key
		if !tc.valid {
			want = ""
		}
		if got := schedulerEffectKey(env, jsvalue.Bool(true)); got != want {
			t.Fatal(tc, got)
		}
	}
}

func TestSyncSchedulerReplayAliases(t *testing.T) {
	for _, raw := range []string{
		`{"effectKey":"bad","payload":{"zone_id":12,"effect_key":" ` + schedulerKey + ` ","effectKey":"bad"}}`,
		`{"effectKey":"bad","payload":{"zone_id":12,"effect_key":0,"effectKey":"` + schedulerKey + `"}}`,
		`{"effectKey":"` + schedulerKey + `","payload":{"zone_id":12,"effectKey":false}}`,
	} {
		if got := schedulerEffectKey(jwoTestParse(t, raw), jsvalue.Bool(true)); got != schedulerKey {
			t.Fatal(raw, got)
		}
	}
	for _, raw := range []string{
		`{}`, `{"payload":null}`, `{"payload":[],"effectKey":"` + schedulerKey + `"}`,
		`{"payload":{"zone_id":12,"effect_key":" ","effectKey":"` + schedulerKey + `"}}`,
	} {
		if schedulerEffectKey(jwoTestParse(t, raw), jsvalue.Bool(true)) != "" {
			t.Fatal(raw)
		}
	}
	env := jwoTestParse(t, schedulerRaw)
	for _, flag := range []jsvalue.Value{jsvalue.Bool(false), jsvalue.Str("true"), jsvalue.Num(1), jsvalue.Nil()} {
		if schedulerEffectKey(env, flag) != "" {
			t.Fatal(flag)
		}
	}
}

func TestSyncSchedulerReplayGrammar(t *testing.T) {
	for _, bad := range []string{"x" + schedulerKey, schedulerKey + "x", "irrigation:scheduler:12:3", "irrigation:manual:12:3:" + schedulerInstant, "other:scheduler:12:3:" + schedulerInstant,
		"irrigation:scheduler:012:3:" + schedulerInstant, "irrigation:scheduler:12:03:" + schedulerInstant, "irrigation:scheduler:12::" + schedulerInstant, "irrigation:scheduler:12:-1:" + schedulerInstant, "irrigation:scheduler:12:1e2:" + schedulerInstant} {
		env := jwoTestParse(t, strings.Replace(schedulerRaw, schedulerKey, bad, 1))
		if schedulerEffectKey(env, jsvalue.Bool(true)) != "" {
			t.Fatal(bad)
		}
	}
	// The grammar must fail before zone conversion, even for a leading zero.
	for _, bad := range []string{"012:3", "00:3", "12:00", "12:03", "12:0x1", "12:3:4"} {
		env := jwoTestParse(t, strings.NewReplacer("12:3:", bad+":", `"zone_id":12`, `"zone_id":{"toString":null}`).Replace(schedulerRaw))
		if schedulerEffectKey(env, jsvalue.Bool(true)) != "" {
			t.Fatal(bad)
		}
	}
}

func TestSyncSchedulerReplayInstant(t *testing.T) {
	for _, stamp := range []string{"0000-01-01T00:00:00.001Z", "2024-02-29T23:59:59.123Z", "9999-12-31T23:59:59.999Z"} {
		env := jwoTestParse(t, strings.Replace(schedulerRaw, schedulerInstant, stamp, 1))
		if got := schedulerEffectKey(env, jsvalue.Bool(true)); got != "irrigation:scheduler:12:3:"+stamp {
			t.Fatal(stamp, got)
		}
	}
	for _, stamp := range []string{"2026-07-14T06:00:00Z", "2026-07-14T06:00:00.00Z", "2026-07-14T06:00:00.0000Z", "2026-07-14T06:00:00x000Z", "2026-07-14T06:00:00.000+00:00", "+010000-07-14T06:00:00.000Z", "2026-7-14T06:00:00.000Z", "2026-07-14t06:00:00.000Z", "2026-07-14T06:00:00.000z", "2026-07-14T06:00:00.000", "2026-07-1T06:00:00.000Z", "2026-07-14T6:00:00.000Z", "2026-07-14T06:0:00.000Z", "2026-07-14T06:00:0.000Z"} {
		if schedulerEffectPattern.MatchString("irrigation:scheduler:12:3:" + stamp) {
			t.Fatal(stamp)
		}
	}
	for _, stamp := range []string{"2025-02-29T00:00:00.000Z", "2024-02-30T00:00:00.000Z", "2026-07-14T24:01:00.000Z", "2026-04-31T00:00:00.000Z", "2026-07-14T24:00:00.000Z", "2026-13-14T00:00:00.000Z", "2026-07-14T00:00:60.000Z"} {
		key := "irrigation:scheduler:12:3:" + stamp
		if !schedulerEffectPattern.MatchString(key) || schedulerEffectKey(jwoTestParse(t, strings.Replace(schedulerRaw, schedulerKey, key, 1)), jsvalue.Bool(true)) != "" {
			t.Fatal(stamp)
		}
	}
}

func TestSyncSchedulerReplayRecognition(t *testing.T) {
	for _, kind := range []string{"VALVE_COMMAND", "OPEN_FOR_DURATION"} {
		for _, schedule := range []string{"0", "90071992547409931234567890"} {
			b := supportFixture(t).b
			replace := strings.NewReplacer("VALVE_COMMAND", kind, ":3:", ":"+schedule+":")
			b.historyExec(t, actionReplayInsert+replace.Replace(schedulerOwner))
			raw := strings.Replace(replace.Replace(schedulerRaw), `"zone_id":12`, `"zone_id":12,"schedule_id":99,"scheduled_for":"ignored"`, 1)
			ack, err := runSchedulerReplay(t, b, jwoTestParse(t, raw))
			if err != nil || ack.Get("commandId").Num != 9 || !ack.Get("duplicate").Truthy() || ack.Get("commandType").MustString() != kind || ack.Get("effectKey").MustString() != replace.Replace(schedulerKey) || jwrDB(t, b, queuePending, "9") != rainJSON(ack) {
				t.Fatal(kind, schedule, ack, err)
			}
		}
	}
}

// Only the JS unit fixture supplies recognition for IRRIGATION_START.
func TestSyncSchedulerReplayInjected(t *testing.T) {
	b := supportFixture(t).b
	env := jwoTestParse(t, strings.Replace(schedulerRaw, "VALVE_COMMAND", "IRRIGATION_START", 1))
	b.historyExec(t, actionReplayInsert+strings.Replace(schedulerOwner, "VALVE_COMMAND", "IRRIGATION_START", 1))
	for _, recognized := range []bool{false, true} {
		ack, err := runReplayFixture(t, b, env, jsvalue.Bool(recognized), replaySchedulerEffectTx)
		if err != nil {
			t.Fatal(err)
		}
		if !recognized {
			if ack.Kind != jsvalue.Null || jwrDB(t, b, "SELECT count(*) FROM command_ack_outbox") != "0" {
				t.Fatal(ack)
			}
		} else if !ack.Get("duplicate").Truthy() || ack.Get("commandId").Num != 9 || jwrDB(t, b, queuePending, "9") != rainJSON(ack) {
			t.Fatal(ack)
		}
	}
}

func TestSyncSchedulerReplayExpiry(t *testing.T) {
	for expiry, result := range map[string]string{"bad": "REJECTED_PERMANENT", replayStamp: "EXPIRED", "2030-01-01T00:00Z": ""} {
		for _, hit := range []bool{false, true} {
			b := supportFixture(t).b
			if hit {
				b.historyExec(t, actionReplayInsert+schedulerOwner)
			}
			raw := strings.Replace(schedulerRaw, `"zone_id":12`, `"zone_id":12,"expires_at":"`+expiry+`"`, 1)
			ack, err := runSchedulerReplay(t, b, jwoTestParse(t, raw))
			if err != nil {
				t.Fatal(err)
			}
			if !hit && result == "" {
				if ack.Kind != jsvalue.Null || jwrDB(t, b, "SELECT count(*) FROM applied_commands") != "0" || jwrDB(t, b, "SELECT count(*) FROM command_ack_outbox") != "0" {
					t.Fatal(ack)
				}
				continue
			}
			if ack.Get("commandId").Num != 9 || ack.Get("duplicate").Truthy() != hit || jwrDB(t, b, "SELECT count(*) FROM applied_commands") != "1" || jwrDB(t, b, queuePending, "9") != rainJSON(ack) {
				t.Fatal(hit, expiry, ack)
			}
			if hit {
				if ack.Get("result").MustString() != "APPLIED" || jwrDB(t, b, "SELECT command_id FROM applied_commands") != "2" {
					t.Fatal(ack)
				}
			} else if ack.Get("result").MustString() != result || jwrDB(t, b, "SELECT result_detail FROM applied_commands WHERE command_id='9'") != rainJSON(ack) {
				t.Fatal(ack)
			}
		}
	}
}

func TestSyncSchedulerReplayBindingMiss(t *testing.T) {
	b := supportFixture(t).b
	historyRun(t, b, seedExpiryQueue, actionReplayInsert+schedulerOwner)
	before := historyPreferenceChangeCount(t, b)
	env := jwoTestParse(t, strings.Replace(schedulerRaw, `"zone_id":12`, `"zone_id":13`, 1))
	ack, err := runSchedulerReplay(t, b, env)
	if err != nil || ack.Kind != jsvalue.Null || historyPreferenceChangeCount(t, b) != before || jwrDB(t, b, "SELECT count(*) FROM applied_commands") != "1" {
		t.Fatal(ack, err)
	}
	assertReplayQueueUnchanged(t, b)
}

func TestSyncSchedulerReplayPrecedence(t *testing.T) {
	for _, exact := range []bool{false, true} {
		b := supportFixture(t).b
		historyRun(t, b, seedExpiryQueue, actionReplayInsert+schedulerOwner)
		env := jwoTestParse(t, schedulerRaw)
		env.Set(jsvalue.Property("expiresAt", jwoTestParse(t, `{"toString":null}`)))
		if exact {
			b.historyExec(t, replaySeed+"NULL)")
		}
		ack, err := runReplayFixture(t, b, env, jsvalue.Bool(true), replaySchedulerEffectTx)
		if exact {
			if err != nil || ack.Get("effectKey").MustString() != "action:x" || jwrDB(t, b, queuePending, "9") != rainJSON(ack) || jwrDB(t, b, "SELECT count(*) FROM applied_commands") != "2" {
				t.Fatal(err, ack)
			}
		} else {
			// The effect's owner answers before the unreadable expiry is refused.
			if err != nil || !ack.Get("duplicate").Bool || ack.Get("effectKey").MustString() != schedulerKey || jwrDB(t, b, queuePending, "9") != rainJSON(ack) || jwrDB(t, b, "SELECT count(*) FROM applied_commands") != "1" {
				t.Fatal(err, ack)
			}
		}
	}
}

func TestSyncSchedulerReplayOrder(t *testing.T) {
	b := supportFixture(t).b
	row := func(id, at, kind, key, result string) string {
		return strings.NewReplacer("'2'", "'"+id+"'", "then", at, "VALVE_COMMAND", kind, schedulerKey, key, "APPLIED", result).Replace(schedulerOwner)
	}
	b.historyExec(t, actionReplayInsert+strings.Join([]string{
		schedulerOwner, row("10", "then", "VALVE_COMMAND", schedulerKey, "REJECTED_PERMANENT"),
		row("1", "zzz", "VALVE_COMMAND", schedulerKey, "UNKNOWN"),
		row("3", "aaa", "OPEN_FOR_DURATION", schedulerKey, "CONFLICT"),
		row("4", "000", "VALVE_COMMAND", strings.Replace(schedulerKey, ":3:", ":4:", 1), "APPLIED"),
	}, ","))
	ack, err := runSchedulerReplay(t, b, jwoTestParse(t, schedulerRaw))
	if err != nil || ack.Get("status").MustString() != "NACKED" || ack.Get("result").MustString() != "REJECTED_PERMANENT" || ack.Get("commandId").Num != 9 || ack.Get("appliedAt").MustString() != "then" || jwrDB(t, b, queuePending, "9") != rainJSON(ack) || jwrDB(t, b, "SELECT count(*) FROM applied_commands") != "5" {
		t.Fatal(err, ack)
	}
}

func TestSyncSchedulerReplayTerminal(t *testing.T) {
	b := supportFixture(t).b
	const facts = `{"commandId":2,"status":"ACKED","result":"APPLIED","duplicate":false,"currentSyncVersion":1,"appliedAt":"saved"}`
	const want = `{"commandId":9,"status":"ACKED","result":"APPLIED","duplicate":true,"currentSyncVersion":1,"appliedAt":"saved","commandType":"VALVE_COMMAND","effectKey":"` + schedulerKey + `"}`
	historyRun(t, b, seedExpiryQueue, actionReplayInsert+strings.Replace(schedulerOwner, "NULL", "'"+facts+"'", 1))
	env := jwoTestParse(t, strings.Replace(schedulerRaw, "VALVE_COMMAND", " valve_command ", 1))
	ack, err := runReplayFixture(t, b, env, jsvalue.Bool(true), replaySchedulerEffectTx)
	if err != nil || rainJSON(ack) != want || jwrDB(t, b, queuePending+" AND created_at=? AND retry_count=0", "9", replayStamp) != want {
		t.Fatal(err, rainJSON(ack))
	}
	if jwrDB(t, b, "SELECT count(*) FROM applied_commands") != "1" || jwrDB(t, b, "SELECT result_detail FROM applied_commands WHERE command_id='2'") != facts || jwrDB(t, b, "SELECT count(*) FROM command_ack_outbox") != "3" || jwrDB(t, b, queuePending, "8") != "other" || jwrDB(t, b, "SELECT payload_json FROM command_ack_outbox WHERE delivered_at='b'") != "history" {
		t.Fatal("changed history")
	}
}

func TestSyncSchedulerReplayHold(t *testing.T) {
	for change, want := range map[string]error{"binding_hash=''": errAckProtected, "intent_hash='bound'": errAckProtected, "result='IN_PROGRESS'": errReplayInProgress, "result='IN_PROGRESS',binding_hash='both'": errAckProtected} {
		b := supportFixture(t).b
		historyRun(t, b, seedExpiryQueue, actionReplayInsert+schedulerOwner, "UPDATE applied_commands SET "+change)
		before := historyPreferenceChangeCount(t, b)
		ack, err := runSchedulerReplay(t, b, jwoTestParse(t, strings.Replace(schedulerRaw, `"zone_id":12`, `"zone_id":12,"expiresAt":"bad"`, 1)))
		if !errors.Is(err, want) || ack.Kind != jsvalue.Null || historyPreferenceChangeCount(t, b) != before || jwrDB(t, b, "SELECT count(*) FROM applied_commands") != "1" {
			t.Fatal(change, ack, err)
		}
		assertReplayQueueUnchanged(t, b)
	}
}

func TestSyncSchedulerReplayProtectedFirst(t *testing.T) {
	b := supportFixture(t).b
	b.historyExec(t, seedExpiryQueue)
	for _, kind := range []string{wmSet, wmDelete, wmDepths, wmChameleon} {
		env := jwoTestParse(t, strings.Replace(schedulerRaw, "VALVE_COMMAND", kind, 1))
		ack, err := runReplayFixture(t, b, env, jsvalue.Bool(true), replaySchedulerEffectTx)
		if !errors.Is(err, errAckProtected) || ack.Kind != jsvalue.Null || jwrDB(t, b, "SELECT count(*) FROM applied_commands") != "0" {
			t.Fatal(kind, err, ack)
		}
		assertReplayQueueUnchanged(t, b)
	}
}

func TestSyncSchedulerReplayRollback(t *testing.T) {
	b := supportFixture(t).b
	historyRun(t, b, seedExpiryQueue, actionReplayInsert+schedulerOwner, `CREATE TEMP TRIGGER scheduler_fault BEFORE INSERT ON command_ack_outbox BEGIN SELECT RAISE(ABORT,'scheduler fault'); END`)
	ack, err := runSchedulerReplay(t, b, jwoTestParse(t, schedulerRaw))
	if err == nil || !strings.Contains(err.Error(), "scheduler fault") || ack.Kind != jsvalue.Null || jwrDB(t, b, "SELECT count(*) FROM applied_commands") != "1" {
		t.Fatal(ack, err)
	}
	checkActionRollback(t, b)
}

func TestSyncSchedulerReplayConversion(t *testing.T) {
	b := supportFixture(t).b
	historyRun(t, b, seedExpiryQueue, actionReplayInsert+schedulerOwner)
	env := jwoTestParse(t, strings.Replace(schedulerRaw, `"zone_id":12`, `"zone_id":{"toString":null}`, 1))
	ctx, now := t.Context(), b.supportReads.now()
	var ack jsvalue.Value
	b.writes.RLock()
	defer b.writes.RUnlock()
	err := b.db.withImmediateTx(ctx, func(tx *farmConn) error {
		prior, err := replayExactDeliveryTx(ctx, tx, env, now)
		if err != nil || prior.Kind != jsvalue.Null {
			return errors.New("expected exact miss")
		}
		if _, err = tx.ExecContext(ctx, "UPDATE command_ack_outbox SET retry_count=99 WHERE command_id='8'"); err != nil {
			return err
		}
		ack, err = replaySchedulerEffectTx(ctx, tx, env, jsvalue.Bool(true), now)
		return err
	})
	if err == nil || err.Error() != jsvalue.PrimitiveConversionError || ack.Kind != jsvalue.Null || jwrDB(t, b, "SELECT count(*) FROM applied_commands") != "1" {
		t.Fatal(ack, err)
	}
	checkActionRollback(t, b)
}

func TestSyncSchedulerReplayLookupError(t *testing.T) {
	b := supportFixture(t).b
	historyRun(t, b, seedExpiryQueue, actionReplayInsert+schedulerOwner)
	env := jwoTestParse(t, schedulerRaw)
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
		ack, err = replaySchedulerEffectTx(ctx, tx, env, jsvalue.Bool(true), now)
		return err
	})
	if err == nil || !strings.Contains(err.Error(), "no such column: binding_hash") || ack.Kind != jsvalue.Null {
		t.Fatal(ack, err)
	}
	if jwrDB(t, b, "SELECT count(*) FROM sqlite_temp_master WHERE name='applied_commands'") != "0" || jwrDB(t, b, "SELECT count(*) FROM main.applied_commands") != "1" || jwrDB(t, b, "SELECT effect_key FROM main.applied_commands WHERE command_id='2'") != schedulerKey {
		t.Fatal("lookup fault left a view or changed the ledger")
	}
	checkActionRollback(t, b)
}
