package main

import (
	"errors"
	"strings"
	"testing"

	"osi-edge/internal/jsvalue"
)

const configReplayKey = "config:A840410000000001:uplink_interval:1"
const configReplayRaw = `{"commandId":9,"commandType":"SET_LSN50_INTERVAL","payload":{"device_eui":" a840410000000001 ","effect_key":"` + configReplayKey + `"}}`
const configReplayOwner = `('2','other','SET_LSN50_INTERVAL','` + configReplayKey + `','then','APPLIED',NULL)`

func runConfigReplay(t *testing.T, b *backend, env jsvalue.Value) (jsvalue.Value, error) {
	t.Helper()
	item, err := pendingEnvelope(env)
	if err != nil {
		t.Fatal(err)
	}
	msg := guardDecision(t, item, true, jwrTestGateway, "pass")
	flag := msg.Get("_commandTypeRecognized")
	if flag.Kind != jsvalue.Boolean || !flag.Bool {
		t.Fatal("interval type not recognized")
	}
	return runReplayFixture(t, b, msg.Get("payload").Get(stationEnvelope), flag, replayConfigEffectTx)
}

func TestSyncConfigReplayRecognition(t *testing.T) {
	for _, kind := range []string{"SET_LSN50_INTERVAL", "SET_KIWI_INTERVAL"} {
		b := supportFixture(t).b
		replace := strings.NewReplacer("SET_LSN50_INTERVAL", kind, "uplink_interval:1", "x-9._:90071992547409931234567890")
		b.historyExec(t, actionReplayInsert+replace.Replace(configReplayOwner))
		ack, err := runConfigReplay(t, b, jwoTestParse(t, replace.Replace(configReplayRaw)))
		if err != nil || ack.Get("commandId").Num != 9 || !ack.Get("duplicate").Truthy() || ack.Get("commandType").MustString() != kind || ack.Get("effectKey").MustString() != replace.Replace(configReplayKey) || jwrDB(t, b, queuePending, "9") != rainJSON(ack) {
			t.Fatal(kind, ack, err)
		}
	}
}

func TestSyncConfigReplayAliases(t *testing.T) {
	for _, raw := range []string{
		`{"effectKey":"bad","payload":{"effect_key":" ` + configReplayKey + ` ","effectKey":"bad","device_eui":" a840410000000001 ","deviceEui":"bad","devEui":"bad"}}`,
		`{"effectKey":"bad","payload":{"effect_key":0,"effectKey":"` + configReplayKey + `","device_eui":false,"deviceEui":"A840410000000001","devEui":"bad"}}`,
		`{"effectKey":"` + configReplayKey + `","payload":{"effectKey":"","devEui":"A840410000000001"}}`,
	} {
		if got := configEffectKey(jwoTestParse(t, raw), jsvalue.Bool(true)); got != configReplayKey {
			t.Fatal(raw, got)
		}
	}
	for _, tail := range []string{"a:0", "0:1", "-:10", ".:99", "_:123456789012345678901234567890"} {
		key := strings.Replace(configReplayKey, "uplink_interval:1", tail, 1)
		if got := configEffectKey(jwoTestParse(t, strings.Replace(configReplayRaw, configReplayKey, key, 1)), jsvalue.Bool(true)); got != key {
			t.Fatal(key, got)
		}
	}
}

func TestSyncConfigReplayInvalid(t *testing.T) {
	for _, tc := range []struct{ from, to string }{
		{"config:", "other:"}, {"config:", "xconfig:"}, {"A840", "a840"}, {"410000000001", "41000000000G"}, {"410000000001", "41000000000"}, {"410000000001", "4100000000011"}, {" a840", " b840"},
		{"uplink_interval", ""}, {"uplink_interval", "A"}, {"uplink_interval", "a b"}, {"uplink_interval", "a/b"}, {"uplink_interval", "a:b"},
		{"interval:1", "interval"}, {"interval:1", "interval:"}, {"interval:1", "interval:00"}, {"interval:1", "interval:01"}, {"interval:1", "interval:-1"}, {"interval:1", "interval:+1"}, {"interval:1", "interval:1.0"}, {"interval:1", "interval:1x"}, {"interval:1", "interval:1:2"},
		{`"effect_key":`, `"effect_key":" ","effectKey":`}, {`"device_eui":`, `"device_eui":" ","deviceEui":`},
	} {
		raw := strings.ReplaceAll(configReplayRaw, tc.from, tc.to)
		if raw == configReplayRaw || configEffectKey(jwoTestParse(t, raw), jsvalue.Bool(true)) != "" {
			t.Fatal(tc, raw)
		}
	}
	for _, raw := range []string{`{}`, `{"payload":null}`, `{"payload":[],"effectKey":"` + configReplayKey + `"}`} {
		if configEffectKey(jwoTestParse(t, raw), jsvalue.Bool(true)) != "" {
			t.Fatal(raw)
		}
	}
	env := jwoTestParse(t, strings.Replace(configReplayRaw, `"payload":{`, `"payload":{"_commandTypeRecognized":true,`, 1))
	for _, flag := range []jsvalue.Value{{}, jsvalue.Nil(), jsvalue.Bool(false), jsvalue.Num(1), jsvalue.Str("true")} {
		if configEffectKey(env, flag) != "" {
			t.Fatal(flag)
		}
	}
}

func TestSyncConfigReplayOrder(t *testing.T) {
	b := supportFixture(t).b
	row := func(id, at, kind, key, result string) string {
		return strings.NewReplacer("'2'", "'"+id+"'", "then", at, "SET_LSN50_INTERVAL", kind, configReplayKey, key, "APPLIED", result).Replace(configReplayOwner)
	}
	b.historyExec(t, actionReplayInsert+strings.Join([]string{
		configReplayOwner, row("10", "then", "SET_LSN50_INTERVAL", configReplayKey, "REJECTED_PERMANENT"),
		row("1", "zzz", "SET_LSN50_INTERVAL", configReplayKey, "UNKNOWN"),
		row("3", "aaa", "SET_KIWI_INTERVAL", configReplayKey, "CONFLICT"),
		row("4", "000", "SET_LSN50_INTERVAL", configReplayKey+"0", "APPLIED"),
	}, ","))
	ack, err := runConfigReplay(t, b, jwoTestParse(t, configReplayRaw))
	if err != nil || ack.Get("status").MustString() != "NACKED" || ack.Get("result").MustString() != "REJECTED_PERMANENT" || ack.Get("commandId").Num != 9 || ack.Get("appliedAt").MustString() != "then" || jwrDB(t, b, queuePending, "9") != rainJSON(ack) || jwrDB(t, b, "SELECT count(*) FROM applied_commands") != "5" {
		t.Fatal(err, ack)
	}
}

func TestSyncConfigReplayTerminal(t *testing.T) {
	b := supportFixture(t).b
	const facts = `{"commandId":2,"status":"ACKED","result":"APPLIED","duplicate":false,"currentSyncVersion":1,"appliedAt":"saved"}`
	const want = `{"commandId":9,"status":"ACKED","result":"APPLIED","duplicate":true,"currentSyncVersion":1,"appliedAt":"saved","commandType":"SET_LSN50_INTERVAL","effectKey":"` + configReplayKey + `"}`
	historyRun(t, b, seedExpiryQueue, actionReplayInsert+strings.Replace(configReplayOwner, "NULL", "'"+facts+"'", 1))
	env := jwoTestParse(t, strings.Replace(configReplayRaw, "SET_LSN50_INTERVAL", " set_lsn50_interval ", 1))
	ack, err := runReplayFixture(t, b, env, jsvalue.Bool(true), replayConfigEffectTx)
	if err != nil || rainJSON(ack) != want || jwrDB(t, b, queuePending+" AND created_at=? AND retry_count=0", "9", replayStamp) != want {
		t.Fatal(err, rainJSON(ack))
	}
	if jwrDB(t, b, "SELECT count(*) FROM applied_commands") != "1" || jwrDB(t, b, "SELECT result_detail FROM applied_commands WHERE command_id='2'") != facts || jwrDB(t, b, "SELECT count(*) FROM command_ack_outbox") != "3" || jwrDB(t, b, queuePending, "8") != "other" || jwrDB(t, b, "SELECT payload_json FROM command_ack_outbox WHERE delivered_at='b'") != "history" {
		t.Fatal("changed history")
	}
}

func TestSyncConfigReplayMiss(t *testing.T) {
	for _, kind := range []string{"SET_LSN50_INTERVAL", "SET_KIWI_INTERVAL"} {
		b := supportFixture(t).b
		before := historyPreferenceChangeCount(t, b)
		for _, expiry := range []string{`"2026-07-29T09:00:00.000Z"`, `"bad"`, `{"toString":null}`} {
			raw := strings.NewReplacer("SET_LSN50_INTERVAL", kind, `"payload":{`, `"payload":{"expires_at":`+expiry+",").Replace(configReplayRaw)
			ack, err := runConfigReplay(t, b, jwoTestParse(t, raw))
			if err != nil || ack.Kind != jsvalue.Null || historyPreferenceChangeCount(t, b) != before || jwrDB(t, b, "SELECT count(*) FROM applied_commands") != "0" || jwrDB(t, b, "SELECT count(*) FROM command_ack_outbox") != "0" {
				t.Fatal(kind, expiry, ack, err)
			}
		}
	}
}

func TestSyncConfigReplayBindingMiss(t *testing.T) {
	b := supportFixture(t).b
	historyRun(t, b, seedExpiryQueue, actionReplayInsert+configReplayOwner)
	before := historyPreferenceChangeCount(t, b)
	env := jwoTestParse(t, strings.Replace(configReplayRaw, " a840", " b840", 1))
	ack, err := runConfigReplay(t, b, env)
	if err != nil || ack.Kind != jsvalue.Null || historyPreferenceChangeCount(t, b) != before || jwrDB(t, b, "SELECT count(*) FROM applied_commands") != "1" {
		t.Fatal(ack, err)
	}
	assertReplayQueueUnchanged(t, b)
}

func TestSyncConfigReplayExactFirst(t *testing.T) {
	b := supportFixture(t).b
	historyRun(t, b, actionReplayInsert+configReplayOwner, replaySeed+"NULL)")
	ack, err := runConfigReplay(t, b, jwoTestParse(t, configReplayRaw))
	if err != nil || ack.Get("effectKey").MustString() != "action:x" || jwrDB(t, b, queuePending, "9") != rainJSON(ack) {
		t.Fatal(ack, err)
	}
}

func TestSyncConfigReplayHold(t *testing.T) {
	for change, want := range map[string]error{"binding_hash=''": errAckProtected, "intent_hash='bound'": errAckProtected, "result='IN_PROGRESS'": errReplayInProgress, "result='IN_PROGRESS',binding_hash='both'": errAckProtected} {
		b := supportFixture(t).b
		historyRun(t, b, seedExpiryQueue, actionReplayInsert+configReplayOwner, "UPDATE applied_commands SET "+change)
		before := historyPreferenceChangeCount(t, b)
		ack, err := runConfigReplay(t, b, jwoTestParse(t, configReplayRaw))
		if !errors.Is(err, want) || ack.Kind != jsvalue.Null || historyPreferenceChangeCount(t, b) != before || jwrDB(t, b, "SELECT count(*) FROM applied_commands") != "1" {
			t.Fatal(change, ack, err)
		}
		assertReplayQueueUnchanged(t, b)
	}
}

func TestSyncConfigReplayProtectedFirst(t *testing.T) {
	b := supportFixture(t).b
	b.historyExec(t, seedExpiryQueue)
	for _, kind := range []string{wmSet, wmDelete, wmDepths, wmChameleon} {
		env := jwoTestParse(t, strings.Replace(configReplayRaw, "SET_LSN50_INTERVAL", kind, 1))
		ack, err := runReplayFixture(t, b, env, jsvalue.Bool(true), replayConfigEffectTx)
		if !errors.Is(err, errAckProtected) || ack.Kind != jsvalue.Null || jwrDB(t, b, "SELECT count(*) FROM applied_commands") != "0" {
			t.Fatal(kind, err, ack)
		}
		assertReplayQueueUnchanged(t, b)
	}
}

func TestSyncConfigReplayRollback(t *testing.T) {
	b := supportFixture(t).b
	historyRun(t, b, seedExpiryQueue, actionReplayInsert+configReplayOwner, `CREATE TEMP TRIGGER config_fault BEFORE INSERT ON command_ack_outbox BEGIN SELECT RAISE(ABORT,'config fault'); END`)
	ack, err := runConfigReplay(t, b, jwoTestParse(t, configReplayRaw))
	if err == nil || !strings.Contains(err.Error(), "config fault") || ack.Kind != jsvalue.Null || jwrDB(t, b, "SELECT count(*) FROM applied_commands") != "1" {
		t.Fatal(ack, err)
	}
	checkActionRollback(t, b)
}

func TestSyncConfigReplayConversion(t *testing.T) {
	b := supportFixture(t).b
	historyRun(t, b, seedExpiryQueue, actionReplayInsert+configReplayOwner)
	env := jwoTestParse(t, strings.Replace(configReplayRaw, `" a840410000000001 "`, `{"toString":null}`, 1))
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
		ack, err = replayConfigEffectTx(ctx, tx, env, jsvalue.Bool(true), now)
		return err
	})
	if err == nil || err.Error() != jsvalue.PrimitiveConversionError || ack.Kind != jsvalue.Null || jwrDB(t, b, "SELECT count(*) FROM applied_commands") != "1" {
		t.Fatal(ack, err)
	}
	checkActionRollback(t, b)
}

// Pinned JS index.test.js injects recognition for CONFIG_UPDATE. The real
// registry is unchanged; the interval fixtures above go through admission.
func TestSyncConfigReplayInjected(t *testing.T) {
	b := supportFixture(t).b
	const key = "config:A840410000000001:irrigation_interval:1"
	b.historyExec(t, actionReplayInsert+`('702','other','CONFIG_UPDATE','`+key+`','then','APPLIED','{"reason":null,"currentSyncVersion":1}')`)
	env := jwoTestParse(t, `{"commandId":703,"commandType":"CONFIG_UPDATE","payload":{"effect_key":"`+key+`","device_eui":"A840410000000001"}}`)
	ack, err := runReplayFixture(t, b, env, jsvalue.Bool(true), replayConfigEffectTx)
	if err != nil || ack.Get("commandId").Num != 703 || !ack.Get("duplicate").Truthy() || ack.Get("currentSyncVersion").Num != 1 || ack.Get("result").MustString() != "APPLIED" || jwrDB(t, b, queuePending, "703") != rainJSON(ack) {
		t.Fatal(err, ack)
	}
}
