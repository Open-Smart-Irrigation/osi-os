package main

import (
	"bytes"
	"errors"
	"log"
	"reflect"
	"strings"
	"testing"
	"time"

	"osi-edge/internal/jsvalue"
)

const pendingTransportSeed = `INSERT INTO applied_commands(command_id,device_eui,command_type,effect_key,applied_at,result,result_detail,originator,attempt_count,last_error,last_ack_attempt_at,expires_at)
 VALUES('9','AA','SET_STREGA_FLUSHING','` + actionReplayKey + `','then','IN_PROGRESS','{"commandId":45,"status":"PENDING","result":"IN_PROGRESS","duplicate":false,"commandType":"wrong","effectKey":"wrong","appliedAt":"wrong"}','edge',7,'prior','yesterday','later'),
 ('09','BB','VALVE_COMMAND','other','earlier','IN_PROGRESS',NULL,'cloud',3,NULL,NULL,NULL)`

func seedTransportOwner(t *testing.T, b *backend, id, device, command, created string, raw any) {
	t.Helper()
	_, err := b.db.Exec(`INSERT INTO valve_actuation_expectations(expectation_id,device_eui,command_id,commanded_at,commanded_duration_seconds,expected_close_at,volume_source,reconciliation_state,created_at,transport_json)
 VALUES(?,?,?,'then',300,'later','unknown','PENDING_OBSERVATION',?,?)`, id, device, command, created, raw)
	if err != nil {
		t.Fatal(err)
	}
}

func pendingTransportFixture(t *testing.T, raw any) *backend {
	t.Helper()
	b := supportFixture(t).b
	historyRun(t, b, pendingTransportSeed, seedExpiryQueue)
	seedTransportOwner(t, b, "first", "AA", "9", "z", raw)
	return b
}

// Exercise the exact path first. Never expose a candidate ACK on failed commit.
func runTransportRecovery(t *testing.T, b *backend, raw string) (jsvalue.Value, error) {
	t.Helper()
	ctx := t.Context()
	now := time.Date(2026, 7, 30, 0, 0, 0, 123456789, time.UTC)
	env := jwoTestParse(t, raw)
	b.writes.RLock()
	defer b.writes.RUnlock()
	var ack jsvalue.Value
	err := b.db.withImmediateTx(ctx, func(tx *farmConn) error {
		var err error
		ack, err = replayExactDeliveryTx(ctx, tx, env, now)
		if errors.Is(err, errReplayInProgress) {
			ack, err = recoverPendingTransportTx(ctx, tx, env.Get("commandId"), now)
		}
		return err
	})
	if err != nil {
		return jsvalue.Nil(), err
	}
	return ack, nil
}

func TestSyncTransportRecoveryPhases(t *testing.T) {
	for _, tc := range []struct {
		raw   any
		phase string
	}{
		{nil, "UNKNOWN"}, {"", "UNKNOWN"}, {"{", "UNKNOWN"}, {"[]", "UNKNOWN"},
		{`{"phase":"INTENT"}`, "UNKNOWN"}, {`{"phase":"ATTEMPTED"}`, "UNKNOWN"},
		{`{"phase":"UNKNOWN"}`, "UNKNOWN"}, {`{"phase":"ACCEPTED"}`, "UNKNOWN"},
		{`{"phase":"not_enqueue_rejected"}`, "UNKNOWN"},
		{`{"phase":" enQueue_RejectEd "}`, "enqueue_rejected"},
		{`{"phase":" enqueue_failed_before_acceptance "}`, "enqueue_failed_before_acceptance"},
		{`{"phase":"ENQUEUE_REJECTED","accepted":1,"queue_id":null,"accepted_at":null}`, "enqueue_rejected"},
		{`{"phase":"enqueue_rejected","accepted":"true"}`, "enqueue_rejected"},
		{`{"phase":"enqueue_rejected","accepted":false}`, "enqueue_rejected"},
		{`{"phase":"enqueue_rejected","accepted":true}`, "UNKNOWN"},
		{`{"phase":"enqueue_rejected","queue_id":""}`, "UNKNOWN"},
		{`{"phase":"enqueue_rejected","accepted_at":0}`, "UNKNOWN"},
		{`{"phase":"enqueue_failed_before_acceptance","queue_id":false}`, "UNKNOWN"},
		{`{"phase":"enqueue_failed_before_acceptance","accepted":true}`, "UNKNOWN"},
		{`{"phase":"enqueue_failed_before_acceptance","accepted_at":"then"}`, "UNKNOWN"},
	} {
		b := pendingTransportFixture(t, tc.raw)
		result, status := "REJECTED_PERMANENT", "NACKED"
		if tc.phase == "UNKNOWN" {
			result, status = "FAILED_RETRYABLE", "FAILED_RETRYABLE"
		}
		want := `{"commandId":9,"eventUuid":null,"aggregateType":null,"aggregateKey":null,"commandType":"SET_STREGA_FLUSHING","effectKey":"` + actionReplayKey + `","status":"` + status + `","result":"` + result + `","appliedAt":"then","appliedSyncVersion":null,"duplicate":false,"reason":"transport_pending","detail":"STREGA transport owner is unresolved","transportPhase":"` + tc.phase + `"}`
		ack, err := runTransportRecovery(t, b, `{"commandId":9,"commandType":"VALVE_COMMAND","effectKey":"incoming","expiresAt":"bad"}`)
		if err != nil || rainJSON(ack) != want || jwrDB(t, b, "SELECT result_detail FROM applied_commands WHERE command_id='9' AND result=? AND last_error='transport_pending'", result) != want || jwrDB(t, b, queuePending+" AND created_at=? AND retry_count=0", "9", replayStamp) != want {
			t.Fatal(tc, err, rainJSON(ack))
		}
	}
}

func TestSyncTransportRecoveryFallback(t *testing.T) {
	for _, effect := range []string{"NULL", "''"} {
		b := pendingTransportFixture(t, nil)
		b.historyExec(t, "UPDATE applied_commands SET applied_at='',command_type=' valve_command ',effect_key="+effect+" WHERE command_id='9'")
		ack, err := runTransportRecovery(t, b, replayNine)
		key := ack.Get("effectKey")
		if err != nil || ack.Get("commandType").MustString() != " valve_command " || ack.Get("appliedAt").MustString() != replayStamp || jwrDB(t, b, "SELECT applied_at FROM applied_commands WHERE command_id='9'") != "" ||
			(effect == "NULL" && key.Kind != jsvalue.Null) || (effect == "''" && (key.Kind != jsvalue.String || key.MustString() != "")) {
			t.Fatal(effect, ack, err)
		}
	}
}

// Include every column except the three allowed changes on the target row.
// The pending rows for 9 are checked separately since they are replaced.
func transportSnapshot(t *testing.T, b *backend, all bool) [][]any {
	t.Helper()
	return transportTables(t, b, all, "applied_commands", "valve_actuation_expectations", "command_ack_outbox")
}

func transportTables(t *testing.T, b *backend, all bool, tables ...string) [][]any {
	t.Helper()
	var out [][]any
	for _, table := range tables {
		where := ""
		if !all && table == "command_ack_outbox" {
			where = " WHERE delivered_at IS NOT NULL OR command_id<>'9'"
		}
		rows, err := b.db.QueryContext(t.Context(), "SELECT rowid,* FROM "+table+where+" ORDER BY rowid")
		if err != nil {
			t.Fatal(err)
		}
		cols, err := rows.Columns()
		if err != nil {
			rows.Close()
			t.Fatal(err)
		}
		for rows.Next() {
			row := make([]any, len(cols))
			args := make([]any, len(cols))
			for i := range row {
				args[i] = &row[i]
			}
			if err = rows.Scan(args...); err != nil {
				rows.Close()
				t.Fatal(err)
			}
			if !all && table == "applied_commands" && row[1] == "9" {
				for i, name := range cols {
					if name == "result" || name == "result_detail" || name == "last_error" {
						row[i] = nil
					}
				}
			}
			out = append(out, row)
		}
		rows.Close()
		if err = rows.Err(); err != nil {
			t.Fatal(err)
		}
	}
	return out
}

func TestSyncTransportRecoveryScope(t *testing.T) {
	b := pendingTransportFixture(t, `{"phase":"enqueue_rejected"}`)
	before := transportSnapshot(t, b, false)
	ack, err := runTransportRecovery(t, b, replayNine)
	if err != nil || ack.Get("result").MustString() != "REJECTED_PERMANENT" || !reflect.DeepEqual(before, transportSnapshot(t, b, false)) || jwrDB(t, b, "SELECT count(*) FROM command_ack_outbox") != "3" || jwrDB(t, b, queuePending, "9") != rainJSON(ack) {
		t.Fatal(ack, err)
	}
}

func TestSyncTransportRecoveryLatest(t *testing.T) {
	b := pendingTransportFixture(t, `{"phase":"INTENT"}`)
	seedTransportOwner(t, b, "second", "BB", "9", "a", `{"phase":"enqueue_failed_before_acceptance"}`)
	seedTransportOwner(t, b, "decoy", "AA", "09", "b", `{"accepted":true}`)
	assertTransportUncertain(t, b, false)
}

func assertTransportUncertain(t *testing.T, b *backend, missingTable bool) {
	t.Helper()
	tables := []string{"applied_commands", "command_ack_outbox"}
	if !missingTable {
		tables = append(tables, "valve_actuation_expectations")
	}
	before := transportTables(t, b, false, tables...)
	count := historyPreferenceChangeCount(t, b)
	first, err := runTransportRecovery(t, b, replayNine)
	// Update one marker, delete two pending rows and insert one replacement.
	if changes := historyPreferenceChangeCount(t, b) - count; changes != 4 {
		t.Fatal("unexpected recovery write count", changes, err)
	}
	want := `{"commandId":9,"eventUuid":null,"aggregateType":null,"aggregateKey":null,"commandType":"SET_STREGA_FLUSHING","effectKey":"` + actionReplayKey + `","status":"FAILED_RETRYABLE","result":"FAILED_RETRYABLE","appliedAt":"then","appliedSyncVersion":null,"duplicate":false,"reason":"transport_pending","detail":"STREGA transport owner is unresolved","transportPhase":"UNKNOWN"}`
	if err != nil || rainJSON(first) != want || !reflect.DeepEqual(before, transportTables(t, b, false, tables...)) ||
		jwrDB(t, b, "SELECT result_detail FROM applied_commands WHERE command_id='9' AND result='FAILED_RETRYABLE' AND last_error='transport_pending'") != want ||
		jwrDB(t, b, "SELECT count(*) FROM command_ack_outbox") != "3" || jwrDB(t, b, queuePending+" AND created_at=? AND retry_count=0", "9", replayStamp) != want {
		t.Fatal(err, first)
	}
	checkTransportRetransmission(t, b, first, missingTable)
}

func TestSyncTransportRecoveryContradiction(t *testing.T) {
	for _, earlier := range []any{
		nil, "{", `{}`, `{"phase":"INTENT"}`, `{"phase":"ATTEMPTED"}`, `{"phase":"UNKNOWN"}`, `{"phase":"ACCEPTED"}`,
		`{"phase":"enqueue_rejected","accepted":true}`,
		`{"phase":"enqueue_failed_before_acceptance","queue_id":""}`,
		`{"phase":"enqueue_rejected","accepted_at":0}`,
	} {
		b := pendingTransportFixture(t, earlier)
		seedTransportOwner(t, b, "middle", "BB", "9", "b", `{"phase":"enqueue_failed_before_acceptance"}`)
		seedTransportOwner(t, b, "last", "CC", "9", "a", `{"phase":"enqueue_rejected"}`)
		assertTransportUncertain(t, b, false)
	}
	// Neither endpoint alone reveals an unresolved middle attempt.
	b := pendingTransportFixture(t, `{"phase":"enqueue_rejected"}`)
	seedTransportOwner(t, b, "middle", "BB", "9", "b", nil)
	seedTransportOwner(t, b, "last", "CC", "9", "a", `{"phase":"enqueue_failed_before_acceptance"}`)
	assertTransportUncertain(t, b, false)
}

func TestSyncTransportRecoveryAllRejected(t *testing.T) {
	for _, latest := range []string{"enqueue_failed_before_acceptance", "enqueue_rejected"} {
		b := pendingTransportFixture(t, `{"phase":" enQueue_RejectEd "}`)
		seedTransportOwner(t, b, "middle", "BB", "9", "b", `{"phase":"ENQUEUE_FAILED_BEFORE_ACCEPTANCE","accepted":false,"queue_id":null}`)
		seedTransportOwner(t, b, "last", "CC", "9", "a", `{"phase":"`+latest+`"}`)
		seedTransportOwner(t, b, "decoy", "AA", "09", "zz", `{"accepted":true}`)
		ack, err := runTransportRecovery(t, b, replayNine)
		if err != nil || ack.Get("result").MustString() != "REJECTED_PERMANENT" || ack.Get("transportPhase").MustString() != latest || jwrDB(t, b, queuePending, "9") != rainJSON(ack) {
			t.Fatal(latest, ack, err)
		}
	}
}

func TestSyncTransportRecoveryLatestUnresolved(t *testing.T) {
	for _, latest := range []any{nil, "{", "null", `{"phase":{"toString":null}}`, `{"phase":"INTENT"}`, `{"phase":"ATTEMPTED"}`, `{"phase":"UNKNOWN"}`, `{"phase":"enqueue_rejected","queue_id":"q"}`, `{"phase":"ACCEPTED"}`} {
		for _, older := range []string{`{"accepted":true}`, `{"phase":"enqueue_rejected"}`} {
			b := pendingTransportFixture(t, older)
			seedTransportOwner(t, b, "last", "BB", "9", "a", latest)
			ack, err := runTransportRecovery(t, b, replayNine)
			if err != nil || ack.Get("result").MustString() != "FAILED_RETRYABLE" || ack.Get("transportPhase").MustString() != "UNKNOWN" || jwrDB(t, b, queuePending, "9") != rainJSON(ack) {
				t.Fatal(older, latest, ack, err)
			}
		}
	}
}

func TestSyncTransportRecoveryReplay(t *testing.T) {
	for _, raw := range []string{`{"phase":"enqueue_rejected"}`, `{"phase":"ATTEMPTED"}`} {
		b := pendingTransportFixture(t, raw)
		first, err := runTransportRecovery(t, b, replayNine)
		if err != nil || first.Get("duplicate").Truthy() || first.Get("commandId").Num != 9 {
			t.Fatal(err, first)
		}
		checkTransportRetransmission(t, b, first, false)
	}
}

func checkTransportRetransmission(t *testing.T, b *backend, first jsvalue.Value, missingTable bool) {
	t.Helper()
	saved := rainJSON(first)
	tables := []string{"applied_commands", "command_ack_outbox"}
	if !missingTable {
		// Reverse the evidence. A retransmission must still read the ledger.
		raw := `{"phase":"enqueue_rejected"}`
		if first.Get("result").MustString() == "REJECTED_PERMANENT" {
			raw = `{"phase":"UNKNOWN"}`
		}
		b.historyExec(t, "UPDATE valve_actuation_expectations SET transport_json='"+raw+"' WHERE command_id='9'")
		tables = append(tables, "valve_actuation_expectations")
	}
	before := transportTables(t, b, false, tables...)
	exact, err := runTransportRecovery(t, b, replayNine)
	if err != nil || rainJSON(exact) != saved || jwrDB(t, b, queuePending, "9") != saved || !reflect.DeepEqual(before, transportTables(t, b, false, tables...)) {
		t.Fatal(err, exact)
	}
	env := jwoTestParse(t, strings.Replace(actionReplayRaw, `"commandId":9`, `"commandId":10`, 1))
	env.Set(jsvalue.Property("expiresAt", jsvalue.Str("bad")))
	replay, err := runActionReplay(t, b, env, jsvalue.Bool(true))
	first.Set(jsvalue.Property("commandId", jsvalue.Num(10)))
	first.Set(jsvalue.Property("duplicate", jsvalue.Bool(true)))
	if err != nil || rainJSON(replay) != rainJSON(first) || jwrDB(t, b, queuePending, "10") != rainJSON(replay) || jwrDB(t, b, queuePending, "9") != saved || jwrDB(t, b, "SELECT result_detail FROM applied_commands WHERE command_id='9'") != saved || jwrDB(t, b, "SELECT count(*) FROM applied_commands") != "2" || jwrDB(t, b, "SELECT count(*) FROM command_ack_outbox") != "4" {
		t.Fatal(err, replay)
	}
}

func TestSyncTransportRecoveryNoCrossID(t *testing.T) {
	b := pendingTransportFixture(t, `{"phase":"enqueue_rejected"}`)
	before := transportSnapshot(t, b, true)
	env := jwoTestParse(t, strings.Replace(actionReplayRaw, `"commandId":9`, `"commandId":10`, 1))
	ack, err := runActionReplay(t, b, env, jsvalue.Bool(true))
	if !errors.Is(err, errReplayInProgress) || ack.Kind != jsvalue.Null || !reflect.DeepEqual(before, transportSnapshot(t, b, true)) {
		t.Fatal(ack, err)
	}
}

func TestSyncTransportRecoveryMissing(t *testing.T) {
	b := supportFixture(t).b
	historyRun(t, b, pendingTransportSeed, seedExpiryQueue)
	seedTransportOwner(t, b, "decoy", "AA", "09", "a", nil)
	assertTransportUncertain(t, b, false)
}

func TestSyncTransportRecoveryMissingTable(t *testing.T) {
	for text, want := range map[string]bool{
		"SQL logic error: no such table: valve_actuation_expectations (1)": true,
		"NO SUCH TABLE:  VALVE_ACTUATION_EXPECTATIONS":                     true,
		"no such table: valve_actuation_expectations_archive":              false,
		"no such table: applied_commands":                                  false,
		"no such column: valve_actuation_expectations":                     false,
	} {
		if missingExpectationTable.MatchString(text) != want {
			t.Fatal(text)
		}
	}
	b := supportFixture(t).b
	historyRun(t, b, pendingTransportSeed, seedExpiryQueue)
	b.historyExec(t, "DROP TABLE valve_actuation_expectations")
	assertTransportUncertain(t, b, true)
}

func TestSyncTransportRecoveryOwner(t *testing.T) {
	for _, tc := range []struct {
		change string
		want   error
	}{
		{"command_id='99'", errReplayInProgress}, {"result='APPLIED'", errReplayInProgress},
		{"result='in_progress'", errReplayInProgress}, {"binding_hash=''", errAckProtected}, {"intent_hash='bound'", errAckProtected},
		{"command_type=' " + strings.ToLower(wmSet) + " '", errAckProtected},
		{"command_type='" + wmDepths + "'", errAckProtected},
	} {
		b := pendingTransportFixture(t, nil)
		before := transportSnapshot(t, b, true)
		ctx, now := t.Context(), b.supportReads.now()
		env := jwoTestParse(t, replayNine)
		var ack jsvalue.Value
		b.writes.RLock()
		err := b.db.withImmediateTx(ctx, func(tx *farmConn) error {
			if _, err := replayExactDeliveryTx(ctx, tx, env, now); !errors.Is(err, errReplayInProgress) {
				return errors.New("expected pending exact owner")
			}
			if _, err := tx.ExecContext(ctx, "UPDATE applied_commands SET "+tc.change+" WHERE command_id='9'"); err != nil {
				return err
			}
			var err error
			ack, err = recoverPendingTransportTx(ctx, tx, env.Get("commandId"), now)
			return err
		})
		b.writes.RUnlock()
		if !errors.Is(err, tc.want) || ack.Kind != jsvalue.Null || !reflect.DeepEqual(before, transportSnapshot(t, b, true)) {
			t.Fatal(tc, ack, err)
		}
	}
}

func TestSyncTransportRecoveryIDs(t *testing.T) {
	b := pendingTransportFixture(t, nil)
	before := transportSnapshot(t, b, true)
	for _, id := range []jsvalue.Value{jsvalue.Num(0), jsvalue.Num(1.5), jsvalue.Num(9007199254740992), jsvalue.Str("9"), jwoTestParse(t, `{"toString":null}`)} {
		err := b.db.withImmediateTx(t.Context(), func(tx *farmConn) error {
			ack, err := recoverPendingTransportTx(t.Context(), tx, id, b.supportReads.now())
			if ack.Kind != jsvalue.Null {
				return errors.New("unexpected ack")
			}
			return err
		})
		if err == nil || err.Error() != "invalid delivery" {
			t.Fatal(id, err)
		}
	}
	for _, raw := range []string{`{"commandId":9,"commandType":"` + wmSet + `"}`, `{"commandId":9,"commandType":"` + wmDepths + `"}`} {
		ack, err := runTransportRecovery(t, b, raw)
		if !errors.Is(err, errAckProtected) || ack.Kind != jsvalue.Null {
			t.Fatal(raw, ack, err)
		}
	}
	if !reflect.DeepEqual(before, transportSnapshot(t, b, true)) {
		t.Fatal("invalid delivery changed state")
	}
}

func TestSyncTransportRecoveryInvalid(t *testing.T) {
	var output bytes.Buffer
	old := log.Writer()
	log.SetOutput(&output)
	defer log.SetOutput(old)
	for _, raw := range []any{nil, "{", "null", `{"phase":{"toString":null},"accepted":true,"private":"secret"}`} {
		label := "unreadable valve transport record"
		if raw == nil {
			label = "no valve transport record yet"
		}
		for _, position := range []string{"alone", "newest", "before rejection", "before unknown"} {
			var b *backend
			target := "first"
			switch position {
			case "newest":
				b = pendingTransportFixture(t, `{"phase":"enqueue_rejected"}`)
				target = "last"
				seedTransportOwner(t, b, target, "BB", "9", "a", raw)
			default:
				b = pendingTransportFixture(t, raw)
				if position == "before rejection" {
					seedTransportOwner(t, b, "last", "BB", "9", "a", `{"phase":"enqueue_rejected"}`)
				} else if position == "before unknown" {
					seedTransportOwner(t, b, "last", "BB", "9", "a", `{"phase":"UNKNOWN"}`)
				}
			}
			id := jwrDB(t, b, "SELECT rowid FROM valve_actuation_expectations WHERE expectation_id=?", target)
			output.Reset()
			assertTransportUncertain(t, b, false)
			if strings.Count(output.String(), "valve transport record") != 1 || !strings.Contains(output.String(), label+" command=9 rowid="+id+"\n") || strings.Contains(output.String(), "secret") {
				t.Fatal(output.String())
			}
		}
	}
}

func TestSyncTransportRecoveryUnreadableOrder(t *testing.T) {
	b := pendingTransportFixture(t, "null")
	seedTransportOwner(t, b, "second", "BB", "9", "a", `{"phase":{"toString":null}}`)
	var output bytes.Buffer
	old := log.Writer()
	log.SetOutput(&output)
	defer log.SetOutput(old)
	assertTransportUncertain(t, b, false)
	for _, id := range []string{"first", "second"} {
		row := jwrDB(t, b, "SELECT rowid FROM valve_actuation_expectations WHERE expectation_id=?", id)
		if strings.Count(output.String(), "command=9 rowid="+row+"\n") != 1 {
			t.Fatal(output.String())
		}
	}
}

func TestSyncTransportRecoveryStepError(t *testing.T) {
	// A reverse rowid scan streams the newest record before the older
	// expression overflows. A sort could move the error to QueryContext,
	// so require the first row's diagnostic in the NULL case.
	var output bytes.Buffer
	old := log.Writer()
	log.SetOutput(&output)
	defer log.SetOutput(old)
	for _, newest := range []any{nil, `{"phase":"enqueue_rejected"}`} {
		b := pendingTransportFixture(t, `{"phase":"INTENT"}`)
		seedTransportOwner(t, b, "last", "BB", "9", "a", newest)
		id := jwrDB(t, b, "SELECT rowid FROM valve_actuation_expectations WHERE expectation_id='last'")
		before := transportSnapshot(t, b, true)
		count := historyPreferenceChangeCount(t, b)
		ctx, now := t.Context(), b.supportReads.now()
		var ack jsvalue.Value
		output.Reset()
		b.writes.RLock()
		err := b.db.withImmediateTx(ctx, func(tx *farmConn) error {
			if _, err := replayExactDeliveryTx(ctx, tx, jwoTestParse(t, replayNine), now); !errors.Is(err, errReplayInProgress) {
				return errors.New("expected pending exact owner")
			}
			if _, err := tx.ExecContext(ctx, `CREATE TEMP VIEW valve_actuation_expectations AS
 SELECT rowid AS rowid, command_id,
 CASE WHEN expectation_id='first' THEN abs(-9223372036854775808) ELSE transport_json END AS transport_json
 FROM main.valve_actuation_expectations NOT INDEXED`); err != nil {
				return err
			}
			var err error
			ack, err = recoverPendingTransportTx(ctx, tx, jsvalue.Num(9), now)
			return err
		})
		b.writes.RUnlock()
		if newest == nil && !strings.Contains(output.String(), "no valve transport record yet command=9 rowid="+id+"\n") {
			t.Fatal("first row was not processed", output.String(), err)
		}
		if err == nil || !strings.Contains(err.Error(), "integer overflow") || ack.Kind != jsvalue.Null || historyPreferenceChangeCount(t, b) != count || !reflect.DeepEqual(before, transportSnapshot(t, b, true)) {
			t.Fatal(newest, err, ack)
		}
		checkActionRollback(t, b)
	}
}

func TestSyncTransportRecoveryLookup(t *testing.T) {
	for _, tc := range []struct{ view, want string }{
		{"valve_actuation_expectations AS SELECT * FROM valve_actuation_expectations_archive", "valve_actuation_expectations_archive"},
		{"valve_actuation_expectations AS SELECT 2 AS rowid,'9' AS command_id,'{}' AS transport_json UNION ALL SELECT NULL,'9','{}'", "converting NULL to int64"},
		{"valve_actuation_expectations AS SELECT 1 AS rowid,'9' AS command_id,abs(-9223372036854775808) AS transport_json", "integer overflow"},
		{"valve_actuation_expectations AS SELECT rowid AS rowid,command_id FROM main.valve_actuation_expectations", "no such column: transport_json"},
		{"applied_commands AS SELECT command_id,command_type,effect_key,applied_at,result,intent_hash FROM main.applied_commands", "no such column: binding_hash"},
	} {
		b := pendingTransportFixture(t, nil)
		before := transportSnapshot(t, b, true)
		ctx, now := t.Context(), b.supportReads.now()
		var ack jsvalue.Value
		b.writes.RLock()
		err := b.db.withImmediateTx(ctx, func(tx *farmConn) error {
			if _, err := replayExactDeliveryTx(ctx, tx, jwoTestParse(t, replayNine), now); !errors.Is(err, errReplayInProgress) {
				return errors.New("expected pending exact owner")
			}
			if _, err := tx.ExecContext(ctx, "CREATE TEMP VIEW "+tc.view); err != nil {
				return err
			}
			var err error
			ack, err = recoverPendingTransportTx(ctx, tx, jsvalue.Num(9), now)
			return err
		})
		b.writes.RUnlock()
		if err == nil || !strings.Contains(err.Error(), tc.want) || ack.Kind != jsvalue.Null || !reflect.DeepEqual(before, transportSnapshot(t, b, true)) {
			t.Fatal(tc, err, ack)
		}
		checkActionRollback(t, b)
	}
}

func TestSyncTransportRecoveryRollback(t *testing.T) {
	for _, fault := range []string{"update", "ignore", "queue", "commit"} {
		b := pendingTransportFixture(t, nil)
		want := "recovery fault"
		switch fault {
		case "update":
			b.historyExec(t, `CREATE TEMP TRIGGER recovery_fault BEFORE UPDATE ON applied_commands BEGIN SELECT RAISE(ABORT,'recovery fault'); END`)
		case "ignore":
			b.historyExec(t, `CREATE TEMP TRIGGER recovery_fault BEFORE UPDATE ON applied_commands BEGIN SELECT RAISE(IGNORE); END`)
		case "queue":
			b.historyExec(t, `CREATE TEMP TRIGGER recovery_fault BEFORE INSERT ON command_ack_outbox BEGIN SELECT RAISE(ABORT,'recovery fault'); END`)
		case "commit":
			want = "FOREIGN KEY"
			historyRun(t, b, "CREATE TEMP TABLE recovery_parent(id INTEGER PRIMARY KEY)", "CREATE TEMP TABLE recovery_child(id INTEGER REFERENCES recovery_parent(id) DEFERRABLE INITIALLY DEFERRED)", `CREATE TEMP TRIGGER recovery_fault AFTER INSERT ON command_ack_outbox BEGIN INSERT INTO recovery_child VALUES(1); END`)
		}
		before := transportSnapshot(t, b, true)
		ack, err := runTransportRecovery(t, b, replayNine)
		if fault == "ignore" {
			if !errors.Is(err, errReplayInProgress) {
				t.Fatal(fault, err)
			}
		} else if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatal(fault, err)
		}
		if ack.Kind != jsvalue.Null || !reflect.DeepEqual(before, transportSnapshot(t, b, true)) {
			t.Fatal(fault, ack)
		}
		checkActionRollback(t, b)
	}
}

func TestSyncTransportRecoveryStoredID(t *testing.T) {
	b := pendingTransportFixture(t, `{"phase":"enqueue_rejected"}`)
	// Recover a later ledger row while the older pending command stays untouched.
	b.historyExec(t, `UPDATE applied_commands SET command_id='11',effect_key=NULL WHERE command_id='09'`)
	seedTransportOwner(t, b, "later", "BB", "11", "later", `{"phase":"INTENT"}`)
	ack, err := runTransportRecovery(t, b, `{"commandId":11,"commandType":"OPEN_FOR_DURATION"}`)
	if err != nil || ack.Get("commandId").Num != 11 || ack.Get("commandType").MustString() != "VALVE_COMMAND" || ack.Get("effectKey").Kind != jsvalue.Null || ack.Get("appliedAt").MustString() != "earlier" || ack.Get("result").MustString() != "FAILED_RETRYABLE" || jwrDB(t, b, queuePending, "11") != rainJSON(ack) || jwrDB(t, b, "SELECT result FROM applied_commands WHERE command_id='9'") != "IN_PROGRESS" || jwrDB(t, b, "SELECT result_detail FROM applied_commands WHERE command_id='11'") != rainJSON(ack) {
		t.Fatal(ack, err)
	}
}
