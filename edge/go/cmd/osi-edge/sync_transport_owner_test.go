package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"reflect"
	"strings"
	"testing"
	"time"

	"osi-edge/internal/jsvalue"
)

// The key identifies this issuance. The records cannot establish the link
// generation at reservation. No result of this audit permits an ACK, replay or actuation.
const ownerLinked = "2026-01-01T11:58:00.000Z"
const ownerEvent = "abcdef01-2345-6789-abcd-0123456789ab"

// One synthetic issuance at 11:59 UTC, reservation at noon, poll at 12:02.
const ownerExpiry = "2026-01-01T12:04:00.000Z"
const ownerPollRaw = `{"commandId":9,"eventUuid":"` + ownerEvent + `","commandType":"VALVE_COMMAND","actorUserUuid":"` + grantAdmin + `","leasedToGateway":"` + jwrTestGateway + `","effectKey":"` + manualCloudKey + `","expiresAt":"` + ownerExpiry + `","payload":{"expires_at":"` + ownerExpiry + `","zone_id":1,"device_eui":"` + dispatchDevice + `","effect_key":"` + manualCloudKey + `","action":"OPEN_FOR_DURATION","duration_seconds":300}}`

type ownerProbe struct {
	h    *cycleRig
	peer dispatchPeer
	msg  jsvalue.Value
}

func pollOwner(t *testing.T, h *cycleRig, raw string) ownerProbe {
	t.Helper()
	poll := h.poll(cycleAnswer(200, "["+raw+"]"))
	if len(poll.normal) != 1 || poll.peer.gateway != jwrTestGateway {
		t.Fatal("missing linked poll")
	}
	msg := guardDecision(t, poll.normal[0], true, poll.peer.gateway, "pass")
	if !msg.Get("_commandTypeRecognized").Bool {
		t.Fatal("fixture not recognized")
	}
	return ownerProbe{h, poll.peer, msg}
}

// Model the stored columns from live-authorize.js:511 and dispatch.js:617,
// 1308. Leave gateway_device_eui, binding_hash and intent_hash unset.
func seedOwner(t *testing.T, h *cycleRig) {
	t.Helper()
	historyRun(t, h.b, seedExpiryQueue, `INSERT INTO applied_commands(command_id,device_eui,command_type,effect_key,applied_at,result,result_detail,originator)
 VALUES('9','`+dispatchDevice+`','VALVE_COMMAND','`+manualCloudKey+`','2026-01-01T12:00:00.000Z','IN_PROGRESS',
 '{"commandId":"9","commandType":"VALVE_COMMAND","status":"PENDING","result":"IN_PROGRESS","duplicate":false,"reason":"transport_pending"}','`+grantAdmin+`')`)
	// dispatch.js:1301 captures effects.js:143's default snapshot in this
	// same transaction. Reuse the pure builder with the five-minute frame.
	anchor, err := time.Parse(time.RFC3339Nano, dispatchDate)
	if err != nil {
		t.Fatal(err)
	}
	snapshot := valveEffectSnapshot(dispatchDevice, 2, []byte{0x41, 5}, anchor, 5*time.Minute)
	// The server window closes before the default queue cutoff. The calculated
	// cutoff and the physical effect horizon are unchanged (effects.js:155-171).
	for _, name := range []string{"explicit_expiry_at", "queue_expires_at", "expires_at"} {
		snapshot.Set(jsvalue.Property(name, jsvalue.Str(ownerExpiry)))
	}
	seedTransportOwner(t, h.b, "reservation", dispatchDevice, "9", dispatchDate, rainJSON(jsvalue.Obj(
		jsvalue.Property("explicit_expiry_at", jsvalue.Str(ownerExpiry)), jsvalue.Property("effect_snapshot", snapshot))))
	h.b.historyExec(t, `UPDATE valve_actuation_expectations SET zone_id=1,flow_rate_source='none',effect_key='`+manualCloudKey+`',commanded_at='`+dispatchDate+`',expected_close_at='2026-01-01T12:05:00.000Z' WHERE expectation_id='reservation'`)
}

func newOwnerProbe(t *testing.T, raw string) ownerProbe {
	t.Helper()
	h := membershipRig(t, false)
	h.now = time.Date(2026, 1, 1, 12, 2, 0, 0, time.UTC)
	ownerAccount(t, h, "42", ownerLinked)
	seedOwner(t, h)
	return pollOwner(t, h, raw)
}

// Compare only the admitted timed manual open. Other server valve types
// do not inherit its evidence. Never consult result_detail for authority.
func (o ownerProbe) inspect(ctx context.Context, tx *farmConn) (err error) {
	defer jsvalue.CatchConversion(&err)
	current, err := readRefreshTarget(ctx, tx)
	if err != nil {
		return fmt.Errorf("peer lookup: %w", err)
	}
	if dispatchPeerOf(current) != o.peer {
		return errors.New("changed peer")
	}
	if err := membershipLinkFence(ctx, tx); err != nil {
		return fmt.Errorf("link fence: %w", err)
	}
	item := o.msg.Get("payload")
	env := item.Get(stationEnvelope)
	data := env.Get("payload")
	known := o.msg.Get("_commandTypeRecognized")
	if known.Kind != jsvalue.Boolean || !known.Bool {
		return errors.New("unrecognized delivery")
	}
	if item.Get("leasedToGateway").MustString() != o.peer.gateway {
		return errors.New("lease mismatch")
	}
	id := env.Get("commandId")
	if !deliveryInteger(id) || id.Num == 0 {
		return errors.New("invalid delivery ID")
	}
	kind := env.Get("commandType").MustString()
	if ackProtectedType(kind) {
		return errAckProtected
	}
	if kind != "VALVE_COMMAND" {
		return errors.New("outside manual valve proof")
	}
	if data.Get("action").MustString() != "OPEN_FOR_DURATION" {
		return errors.New("action mismatch")
	}
	key := env.Get("effectKey").OrEmpty().MustString()
	device := data.Get("device_eui").MustString()
	actor := env.Get("actorUserUuid").MustString()
	if !membershipZoneUUID.MatchString(actor) {
		return errors.New("missing actor")
	}
	for _, a := range []struct{ name, want string }{
		{"command_id", id.MustString()}, {"commandId", id.MustString()}, {"command_type", kind}, {"commandType", kind},
		{"deviceEui", device}, {"devEui", device}, {"dev_eui", device}, {"effect_key", key}, {"effectKey", key},
		{"actor_user_uuid", actor}, {"actorUserUuid", actor}, {"gateway_device_eui", o.peer.gateway}, {"gatewayDeviceEui", o.peer.gateway},
		{"valveAction", "OPEN_FOR_DURATION"}, {"valve_action", "OPEN_FOR_DURATION"},
	} {
		if v := data.Get(a.name); v.Kind != jsvalue.Undefined && (v.Kind != jsvalue.String && v.Kind != jsvalue.Number || v.MustString() != a.want) {
			return errors.New("conflicting " + a.name)
		}
	}
	if validated := manualEffectKey(env, known); validated == "" {
		return errors.New("unbound effect")
	}
	var storedDevice, storedType, state, applied string
	var storedKey, origin sql.NullString
	var protected int
	err = tx.QueryRowContext(ctx, `SELECT device_eui,command_type,result,effect_key,originator,
 binding_hash IS NOT NULL OR intent_hash IS NOT NULL, applied_at FROM applied_commands WHERE command_id=?`, id.MustString()).Scan(&storedDevice, &storedType, &state, &storedKey, &origin, &protected, &applied)
	if errors.Is(err, sql.ErrNoRows) {
		return errors.New("missing marker")
	}
	if err != nil {
		return fmt.Errorf("marker lookup: %w", err)
	}
	if protected != 0 || ackProtectedType(upperTrim(storedType)) {
		return errAckProtected
	}
	if state != "IN_PROGRESS" {
		return errors.New("not pending")
	}
	if storedType != kind {
		return errors.New("marker type mismatch")
	}
	if storedDevice != device {
		return errors.New("marker device mismatch")
	}
	if storedKey.String != key {
		return errors.New("marker effect mismatch")
	}
	// CommandService.hardwareIntent binds the canonical delivery UUID in
	// the manual cloud key. Equality is evidence of issuance, not of link age.
	event := env.Get("eventUuid")
	if event.Kind != jsvalue.String || storedKey.String != "irrigation:manual:"+device+":cloud:"+event.MustString() {
		return errors.New("issuance mismatch")
	}
	if origin.String != actor {
		return errors.New("marker actor mismatch")
	}
	// A later link label disqualifies the marker. An earlier label cannot
	// prove continuity because timed opens need no boot clock sync.
	var updated string
	if err := tx.QueryRowContext(ctx, "SELECT updated_at FROM sync_link_state WHERE peer_node='cloud'").Scan(&updated); err != nil {
		return fmt.Errorf("link lookup: %w", err)
	}
	reservation, err := time.Parse(time.RFC3339Nano, applied)
	if err != nil {
		return errors.New("invalid reservation time")
	}
	for _, label := range []string{current.linkedAt, updated} {
		linked, err := time.Parse(time.RFC3339Nano, label)
		if err != nil || linked.After(reservation) {
			return errors.New("link chronology unproven")
		}
	}
	expiry, err := valveCommandExpiry(env, kind, valveISO(o.h.now), time.UTC)
	if err != nil {
		return err
	}
	if expiry.Get("expiresAt").MustString() != ownerExpiry || expiry.Get("terminal").Bool {
		return errors.New("outside issuance window")
	}
	var live int
	var zone sql.NullInt64
	err = tx.QueryRowContext(ctx, `SELECT count(*),max(irrigation_zone_id) FROM devices WHERE deveui=? AND type_id='STREGA_VALVE'
 AND gateway_device_eui=? AND deleted_at IS NULL`, device, o.peer.gateway).Scan(&live, &zone)
	if err != nil {
		return fmt.Errorf("valve lookup: %w", err)
	}
	if live != 1 {
		return errors.New("unlinked valve")
	}
	if z := data.Get("zone_id"); z.Kind != jsvalue.Number || !zone.Valid || z.Num != float64(zone.Int64) {
		return errors.New("valve zone mismatch")
	}
	if data.Get("zoneId").Kind != jsvalue.Undefined {
		return errors.New("alternative zone")
	}
	for _, name := range []string{"durationMinutes", "duration_minutes", "amount", "unit"} {
		if data.Get(name).Kind != jsvalue.Undefined {
			return errors.New("alternative duration " + name)
		}
	}
	seconds := item.Get("duration_seconds")
	if raw := data.Get("duration_seconds"); raw.Kind != jsvalue.Number || raw.Num != seconds.Num || seconds.Num != 300 {
		return errors.New("invalid duration")
	}
	var total, matching int
	err = tx.QueryRowContext(ctx, `SELECT count(*),count(CASE WHEN device_eui=? AND effect_key=? AND commanded_duration_seconds=?
 AND zone_id=? AND created_at=? AND commanded_at=? AND expected_close_at=?
 AND reconciliation_state='PENDING_OBSERVATION' AND cancel_reason IS NULL
 AND observed_open_at IS NULL AND observed_close_at IS NULL AND valve_channel IS NULL AND trigger IS NULL
 AND json_extract(transport_json,'$.explicit_expiry_at')=?
 AND json_extract(transport_json,'$.effect_snapshot.explicit_expiry_at')=?
 AND json_extract(transport_json,'$.effect_snapshot.queue_expires_at')=?
 AND json_extract(transport_json,'$.effect_snapshot.expires_at')=?
 AND json_extract(transport_json,'$.effect_snapshot.device_eui')=device_eui
 AND json_extract(transport_json,'$.effect_snapshot.qualification_context.device_eui')=device_eui
 AND json_extract(transport_json,'$.effect_snapshot.anchor_at')=created_at
 AND json_extract(transport_json,'$.effect_snapshot.encoded_duration_seconds')=?
 AND json_extract(transport_json,'$.effect_snapshot.effect_class')='SELF_CLOSING_OPEN'
 AND json_extract(transport_json,'$.effect_snapshot.fPort')=2
 AND json_extract(transport_json,'$.effect_snapshot.data')='QQU='
 AND json_extract(transport_json,'$.effect_snapshot.bytes_hex')='4105'
 THEN 1 END)
 FROM valve_actuation_expectations WHERE command_id=?`, device, key, int64(seconds.Num), zone, applied, applied,
		valveISO(reservation.Add(time.Duration(seconds.Num)*time.Second)), ownerExpiry, ownerExpiry, ownerExpiry, ownerExpiry, int64(seconds.Num), id.MustString()).Scan(&total, &matching)
	if err != nil {
		return fmt.Errorf("expectation lookup: %w", err)
	}
	if total == 0 {
		return errors.New("missing expectation")
	}
	if matching != total {
		return errors.New("contradictory expectation")
	}
	// Even a matching issuance has no durable link generation. See TestSyncTransportOwnerHistories.
	return errors.New("reservation link generation unknown")
}

func (o ownerProbe) stop(t *testing.T, reason string) {
	t.Helper()
	b := o.h.b
	before := transportSnapshot(t, b, true)
	count := historyPreferenceChangeCount(t, b)
	b.writes.RLock()
	err := b.db.withImmediateTx(t.Context(), func(tx *farmConn) error { return o.inspect(t.Context(), tx) })
	b.writes.RUnlock()
	if err == nil || err.Error() != reason {
		t.Fatalf("want %q, got %v", reason, err)
	}
	log.Printf("valve recovery withheld: %s", err.Error())
	if count != historyPreferenceChangeCount(t, b) || !reflect.DeepEqual(before, transportSnapshot(t, b, true)) {
		t.Fatal("ownership check wrote state")
	}
}

func ownerAccount(t *testing.T, h *cycleRig, id, stamp string) {
	t.Helper()
	historyRun(t, h.b, "UPDATE users SET cloud_user_id="+id+",server_linked_at='"+stamp+"',last_auth_sync_at='"+stamp+"' WHERE id=1",
		"UPDATE sync_link_state SET cloud_user_id='"+id+"',updated_at='"+stamp+"' WHERE peer_node='cloud'")
}

func TestSyncTransportOwnerHistories(t *testing.T) {
	// Conditional on redelivery. This models neither a server lease decision
	// nor the link workflow. Same account, gateway and issuance throughout.
	// A stays linked. B relinks at 12:01 with its clock reading 11:58,
	// then corrects it before the 12:02 poll. Timed opens require no boot
	// clock sync (dispatch.js:1249). Only the current link labels survive.
	var evidence [][]any
	var current dispatchPeer
	var message string
	for _, relinked := range []bool{false, true} {
		h := membershipRig(t, false)
		stamp := ownerLinked
		if relinked {
			stamp = "2026-01-01T11:57:00.000Z"
		}
		ownerAccount(t, h, "42", stamp)
		h.now = time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
		issued := pollOwner(t, h, ownerPollRaw)
		if issued.peer.user != "42" || issued.peer.linkedAt != stamp || issued.msg.Get("payload").Get(stationEnvelope).Get("eventUuid").MustString() != ownerEvent {
			t.Fatal("issuing peer or event")
		}
		seedOwner(t, h)
		if relinked {
			h.now = h.now.Add(time.Minute)
			ownerAccount(t, h, "42", valveISO(h.now.Add(-3*time.Minute)))
		}
		h.now = time.Date(2026, 1, 1, 12, 2, 0, 0, time.UTC)
		today := pollOwner(t, h, ownerPollRaw)
		h.check("SELECT server_linked_at||'/'||last_auth_sync_at FROM users WHERE id=1", ownerLinked+"/"+ownerLinked)
		h.check("SELECT updated_at FROM sync_link_state WHERE peer_node='cloud'", ownerLinked)
		if today.peer.user != "42" || (issued.peer != today.peer) != relinked || rainJSON(issued.msg) != rainJSON(today.msg) {
			t.Fatal("peer or issuance control")
		}
		rows := transportTables(t, h.b, true, "applied_commands", "valve_actuation_expectations", "sync_link_state", "installation_identity", "installation_recovery_audit", "devices")
		if !relinked {
			evidence, current, message = rows, today.peer, rainJSON(today.msg)
		} else if !reflect.DeepEqual(evidence, rows) || current != today.peer || message != rainJSON(today.msg) {
			t.Fatal("histories distinguishable")
		}
		today.stop(t, "reservation link generation unknown")
	}
}

func TestSyncTransportOwnerIssuance(t *testing.T) {
	const fresh = "abcdef02-2345-6789-abcd-0123456789ab"
	// A changed event with the old key is inconsistent. A new issuance
	// under a reused decimal ID changes both the event and its key.
	newOwnerProbe(t, strings.Replace(ownerPollRaw, ownerEvent, fresh, 1)).stop(t, "issuance mismatch")
	raw := strings.ReplaceAll(ownerPollRaw, ownerEvent, fresh)
	o := newOwnerProbe(t, raw)
	env := o.msg.Get("payload").Get(stationEnvelope)
	if got := manualEffectKey(env, o.msg.Get("_commandTypeRecognized")); got != "irrigation:manual:"+dispatchDevice+":cloud:"+fresh || got == manualCloudKey {
		t.Fatal("fresh issuance key", got)
	}
	o.stop(t, "marker effect mismatch")
	array := strings.Replace(ownerPollRaw, `"eventUuid":"`+ownerEvent+`"`, `"eventUuid":["`+ownerEvent+`"]`, 1)
	newOwnerProbe(t, array).stop(t, "issuance mismatch")
	// Even agreeing keys must have the server's cloud origin.
	edge := newOwnerProbe(t, strings.ReplaceAll(ownerPollRaw, ":cloud:", ":edge:"))
	historyRun(t, edge.h.b, "UPDATE applied_commands SET effect_key=replace(effect_key,':cloud:',':edge:')", "UPDATE valve_actuation_expectations SET effect_key=replace(effect_key,':cloud:',':edge:')")
	edge.stop(t, "issuance mismatch")
}

func TestSyncTransportOwnerExpiry(t *testing.T) {
	for _, expiry := range []string{"", "bad", "2026-01-01T12:03:59.999Z"} {
		newOwnerProbe(t, strings.ReplaceAll(ownerPollRaw, ownerExpiry, expiry)).stop(t, "outside issuance window")
	}
	o := newOwnerProbe(t, ownerPollRaw)
	o.h.now = o.h.now.Add(2 * time.Minute)
	o.stop(t, "outside issuance window")
	for _, field := range []string{"explicit_expiry_at", "effect_snapshot.explicit_expiry_at", "effect_snapshot.queue_expires_at", "effect_snapshot.expires_at"} {
		o := newOwnerProbe(t, ownerPollRaw)
		o.h.b.historyExec(t, "UPDATE valve_actuation_expectations SET transport_json=json_set(transport_json,'$."+field+"','other')")
		o.stop(t, "contradictory expectation")
	}
}

func TestSyncTransportOwnerChronology(t *testing.T) {
	const later = "2026-01-01T12:00:00.001Z"
	for _, change := range []string{"", "UPDATE users SET server_linked_at='" + later + "' WHERE id=1", "UPDATE sync_link_state SET updated_at='" + later + "'", "UPDATE users SET server_linked_at='?' WHERE id=1", "UPDATE sync_link_state SET updated_at='?'"} {
		h := membershipRig(t, false)
		h.now = time.Date(2026, 1, 1, 12, 2, 0, 0, time.UTC)
		ownerAccount(t, h, "42", ownerLinked)
		seedOwner(t, h)
		if change == "" {
			ownerAccount(t, h, "42", later)
		} else {
			h.b.historyExec(t, change)
		}
		pollOwner(t, h, ownerPollRaw).stop(t, "link chronology unproven")
	}
	o := newOwnerProbe(t, ownerPollRaw)
	o.h.b.historyExec(t, "UPDATE applied_commands SET applied_at='?'")
	o.stop(t, "invalid reservation time")
}

func TestSyncTransportOwnerReservation(t *testing.T) {
	for _, change := range []string{
		"zone_id=2", "commanded_at='other'", "expected_close_at='2026-01-01T12:05:01.000Z'",
		"reconciliation_state='OBSERVED_RUNNING'", "cancel_reason='cancelled'", "observed_open_at='then'", "observed_close_at='then'", "valve_channel=1", "trigger='conditional'",
		"transport_json=NULL",
		"created_at='other',transport_json=json_set(transport_json,'$.effect_snapshot.anchor_at','other')",
	} {
		o := newOwnerProbe(t, ownerPollRaw)
		o.h.b.historyExec(t, "UPDATE valve_actuation_expectations SET "+change)
		o.stop(t, "contradictory expectation")
	}
	for _, field := range []string{"device_eui", "qualification_context.device_eui", "encoded_duration_seconds", "anchor_at", "effect_class", "fPort", "data", "bytes_hex"} {
		o := newOwnerProbe(t, ownerPollRaw)
		o.h.b.historyExec(t, "UPDATE valve_actuation_expectations SET transport_json=json_set(transport_json,'$.effect_snapshot."+field+"','other')")
		o.stop(t, "contradictory expectation")
	}
	o := newOwnerProbe(t, ownerPollRaw)
	o.h.b.historyExec(t, "UPDATE devices SET irrigation_zone_id=2 WHERE deveui='"+dispatchDevice+"'")
	o.stop(t, "valve zone mismatch")
	for _, z := range []string{"null", "2"} {
		newOwnerProbe(t, strings.Replace(ownerPollRaw, `"zone_id":1`, `"zone_id":`+z, 1)).stop(t, "valve zone mismatch")
	}
	newOwnerProbe(t, strings.Replace(ownerPollRaw, `"zone_id":1`, `"zone_id":1,"zoneId":2`, 1)).stop(t, "alternative zone")
}

func TestSyncTransportOwnerLostAliases(t *testing.T) {
	h := membershipRig(t, false)
	h.now = time.Date(2026, 1, 1, 12, 2, 0, 0, time.UTC)
	ownerAccount(t, h, "42", ownerLinked)
	seedOwner(t, h)
	a := pollOwner(t, h, ownerPollRaw)
	b := pollOwner(t, h, `{"command_id":10,"command_type":"CLOSE","effect_key":"other","actor_user_uuid":"other",`+ownerPollRaw[1:])
	if rainJSON(a.msg) != rainJSON(b.msg) {
		t.Fatal("revisit alias loss at normalization")
	}
	b.stop(t, "reservation link generation unknown")
}

func TestSyncTransportOwnerPayloadAliases(t *testing.T) {
	newOwnerProbe(t, strings.Replace(ownerPollRaw, `"payload":{`, `"payload":{"command_id":[9],`, 1)).stop(t, "conflicting command_id")
	for _, name := range []string{"command_id", "commandId", "command_type", "commandType", "deviceEui", "devEui", "dev_eui", "effect_key", "effectKey", "actor_user_uuid", "actorUserUuid", "gateway_device_eui", "gatewayDeviceEui", "valveAction", "valve_action"} {
		raw := strings.Replace(ownerPollRaw, `"payload":{`, `"payload":{"`+name+`":"other",`, 1)
		if name == "effect_key" {
			raw = strings.Replace(ownerPollRaw, `"effect_key":"`+manualCloudKey+`"`, `"effect_key":"other"`, 1)
		}
		newOwnerProbe(t, raw).stop(t, "conflicting "+name)
	}
}

func TestSyncTransportOwnerDurationAliases(t *testing.T) {
	for _, name := range []string{"durationMinutes", "duration_minutes", "amount", "unit"} {
		raw := strings.Replace(ownerPollRaw, `"payload":{`, `"payload":{"`+name+`":1,`, 1)
		newOwnerProbe(t, raw).stop(t, "alternative duration "+name)
	}
}

func TestSyncTransportOwnerPendingDetail(t *testing.T) {
	o := newOwnerProbe(t, ownerPollRaw)
	// Even a detail which repeats every incoming field cannot replace the device column.
	if _, err := o.h.b.db.Exec("UPDATE applied_commands SET result_detail=?,device_eui='A840410000000002'", ownerPollRaw); err != nil {
		t.Fatal(err)
	}
	o.stop(t, "marker device mismatch")
}

func TestSyncTransportOwnerActorOnly(t *testing.T) {
	o := newOwnerProbe(t, ownerPollRaw)
	// Mirror dispatch.js ON CONFLICT. Only the actor is overwritten.
	historyRun(t, o.h.b, `UPDATE applied_commands SET originator='other',effect_key='other'`,
		`INSERT INTO applied_commands(command_id,device_eui,command_type,result,applied_at,originator)
 VALUES('9','`+dispatchDevice+`','VALVE_COMMAND','IN_PROGRESS','later','`+grantAdmin+`') ON CONFLICT(command_id) DO UPDATE SET originator=excluded.originator`)
	o.h.check("SELECT originator FROM applied_commands", grantAdmin)
	o.stop(t, "marker effect mismatch")
}

func TestSyncTransportOwnerIncomingType(t *testing.T) {
	o := newOwnerProbe(t, ownerPollRaw)
	o.h.b.historyExec(t, "UPDATE applied_commands SET command_type='SET_LSN50_INTERVAL'")
	o.stop(t, "marker type mismatch")
}

func TestSyncTransportOwnerMarker(t *testing.T) {
	for _, tc := range []struct{ change, want string }{
		{"command_id='09'", "missing marker"}, {"command_id='" + dispatchTrace + "'", "missing marker"},
		{"command_type=' " + wmSet + " '", errAckProtected.Error()}, {"binding_hash=''", errAckProtected.Error()}, {"intent_hash='bound'", errAckProtected.Error()},
		{"result='APPLIED'", "not pending"}, {"effect_key=NULL", "marker effect mismatch"}, {"originator=NULL", "marker actor mismatch"},
	} {
		o := newOwnerProbe(t, ownerPollRaw)
		o.h.b.historyExec(t, "UPDATE applied_commands SET "+tc.change)
		o.stop(t, tc.want)
	}
}

func TestSyncTransportOwnerAdmission(t *testing.T) {
	for _, id := range []string{"0", "-1", "1.5", "9007199254740992", `"` + dispatchTrace + `"`} {
		newOwnerProbe(t, strings.Replace(ownerPollRaw, `"commandId":9`, `"commandId":`+id, 1)).stop(t, "invalid delivery ID")
	}
	timed := strings.NewReplacer("VALVE_COMMAND", "SET_STREGA_TIMED_ACTION", "OPEN_FOR_DURATION", "OPEN").Replace(ownerPollRaw)
	newOwnerProbe(t, timed).stop(t, "outside manual valve proof")
	for _, kind := range []string{"UC512_OPEN_FOR_DURATION", "CLOSE", "OPEN_FOR_DURATION", "CANCEL_VALVE_ACTUATION", "SET_STREGA_PARTIAL_OPENING", "SET_STREGA_FLUSHING", "SET_LSN50_INTERVAL", wmSet} {
		want := "outside manual valve proof"
		if kind == wmSet {
			want = errAckProtected.Error()
		}
		newOwnerProbe(t, strings.Replace(ownerPollRaw, "VALVE_COMMAND", kind, 1)).stop(t, want)
	}
	for _, tc := range []struct{ old, next, want string }{
		{jwrTestGateway, "other", "lease mismatch"}, {grantAdmin, "", "missing actor"},
		{"abcdef01-", "INVALID-", "unbound effect"}, {manualCloudKey, "", "unbound effect"},
	} {
		newOwnerProbe(t, strings.ReplaceAll(ownerPollRaw, tc.old, tc.next)).stop(t, tc.want)
	}
}

func TestSyncTransportOwnerConversion(t *testing.T) {
	raw := strings.Replace(ownerPollRaw, `"device_eui":"`+dispatchDevice+`"`, `"device_eui":{"toString":null}`, 1)
	newOwnerProbe(t, raw).stop(t, jsvalue.PrimitiveConversionError)
}

func TestSyncTransportOwnerGuardTamper(t *testing.T) {
	for _, v := range []jsvalue.Value{jsvalue.Bool(false), jsvalue.Str("true")} {
		o := newOwnerProbe(t, ownerPollRaw)
		o.msg.Set(jsvalue.Property("_commandTypeRecognized", v))
		o.stop(t, "unrecognized delivery")
	}
	for _, action := range []bool{true, false} {
		o := newOwnerProbe(t, ownerPollRaw)
		item := o.msg.Get("payload")
		if action {
			env := item.Get(stationEnvelope)
			data := env.Get("payload")
			data.Set(jsvalue.Property("action", jsvalue.Str("CLOSE")))
			env.Set(jsvalue.Property("payload", data))
			item.Set(jsvalue.Property(stationEnvelope, env))
		} else {
			item.Set(jsvalue.Property("duration_seconds", jsvalue.Num(0)))
		}
		o.msg.Set(jsvalue.Property("payload", item))
		if action {
			o.stop(t, "action mismatch")
		} else {
			o.stop(t, "invalid duration")
		}
	}
}

func TestSyncTransportOwnerFraction(t *testing.T) {
	o := newOwnerProbe(t, strings.Replace(ownerPollRaw, "300", "301", 1))
	item := o.msg.Get("payload")
	item.Set(jsvalue.Property("duration_seconds", jsvalue.Num(300)))
	o.msg.Set(jsvalue.Property("payload", item))
	o.stop(t, "invalid duration")
	newOwnerProbe(t, strings.Replace(ownerPollRaw, "300", "301", 1)).stop(t, "invalid duration")
	newOwnerProbe(t, strings.Replace(ownerPollRaw, "300", `"300"`, 1)).stop(t, "invalid duration")
	newOwnerProbe(t, strings.Replace(ownerPollRaw, "300", "300.5", 1)).stop(t, "invalid duration")
}

func TestSyncTransportOwnerLink(t *testing.T) {
	o := newOwnerProbe(t, ownerPollRaw)
	ownerAccount(t, o.h, "43", ownerLinked)
	o.stop(t, "changed peer")
	ownerAccount(t, o.h, "42", ownerLinked)
	o.h.b.historyExec(t, "UPDATE sync_link_state SET link_attempt_json='{}'")
	o.stop(t, "link fence: gateway account linking is in progress")
	o.h.b.historyExec(t, "UPDATE sync_link_state SET link_attempt_json=NULL,linked=0")
	o.stop(t, "changed peer")
}

func TestSyncTransportOwnerValve(t *testing.T) {
	for _, change := range []string{"gateway_device_eui=NULL", "gateway_device_eui='0016C001F1000002'", "deleted_at='gone'", "type_id='KIWI_SENSOR'"} {
		o := newOwnerProbe(t, ownerPollRaw)
		o.h.b.historyExec(t, "INSERT INTO devices(deveui,name,type_id,gateway_device_eui,created_at,updated_at) VALUES('A840410000000099','Other','STREGA_VALVE','0016C001F1000001','then','then')")
		o.h.b.historyExec(t, "UPDATE devices SET "+change+" WHERE deveui='"+dispatchDevice+"'")
		o.stop(t, "unlinked valve")
	}
}

func TestSyncTransportOwnerAttempts(t *testing.T) {
	control := newOwnerProbe(t, ownerPollRaw)
	seedTransportOwner(t, control.h.b, "decoy", "A840410000000002", "09", "later", nil)
	control.stop(t, "reservation link generation unknown")
	for _, change := range []string{"effect_key=NULL", "device_eui='A840410000000002'", "commanded_duration_seconds=301", "command_id='09'"} {
		o := newOwnerProbe(t, ownerPollRaw)
		o.h.b.historyExec(t, "UPDATE valve_actuation_expectations SET "+change)
		if change == "command_id='09'" {
			o.stop(t, "missing expectation")
		} else {
			o.stop(t, "contradictory expectation")
		}
	}
	o := newOwnerProbe(t, ownerPollRaw)
	seedTransportOwner(t, o.h.b, "other", "A840410000000002", "9", "later", nil)
	o.h.b.historyExec(t, "UPDATE valve_actuation_expectations SET effect_key='"+manualCloudKey+"'")
	o.stop(t, "contradictory expectation")
}

func TestSyncTransportOwnerLookupFault(t *testing.T) {
	for _, tc := range []struct{ view, stage, column string }{
		{"users AS SELECT id,server_linked_at,server_sync_token FROM main.users", "peer", "server_url"},
		{"sync_link_state AS SELECT peer_node,linked,server_url,cloud_user_id,gateway_device_eui,installation_uuid,peer_capabilities_request_id,peer_capabilities_json,peer_capabilities_context_json,link_attempt_json FROM main.sync_link_state", "link", "updated_at"},
		{"applied_commands AS SELECT command_id,device_eui,command_type,result,effect_key,originator,intent_hash,applied_at FROM main.applied_commands", "marker", "binding_hash"},
		{"devices AS SELECT deveui,type_id,deleted_at,irrigation_zone_id FROM main.devices", "valve", "gateway_device_eui"},
		{"valve_actuation_expectations AS SELECT command_id,device_eui,effect_key FROM main.valve_actuation_expectations", "expectation", "commanded_duration_seconds"},
	} {
		o := newOwnerProbe(t, ownerPollRaw)
		b := o.h.b
		before := transportSnapshot(t, b, true)
		count := historyPreferenceChangeCount(t, b)
		b.writes.RLock()
		err := b.db.withImmediateTx(t.Context(), func(tx *farmConn) error {
			if _, err := tx.ExecContext(t.Context(), "CREATE TEMP VIEW "+tc.view); err != nil {
				return err
			}
			return o.inspect(t.Context(), tx)
		})
		b.writes.RUnlock()
		if err == nil || !strings.HasPrefix(err.Error(), tc.stage+" lookup:") || !strings.Contains(err.Error(), "no such column:") || !strings.Contains(err.Error(), tc.column) || count != historyPreferenceChangeCount(t, b) || !reflect.DeepEqual(before, transportSnapshot(t, b, true)) {
			t.Fatal("lookup fault not preserved", tc, err)
		}
		t.Logf("valve recovery withheld: %s lookup failed", tc.stage)
	}
}

func seedTransportOwner(t *testing.T, b *backend, id, device, command, created string, raw any) {
	t.Helper()
	_, err := b.db.Exec(`INSERT INTO valve_actuation_expectations(expectation_id,device_eui,command_id,commanded_at,commanded_duration_seconds,expected_close_at,volume_source,reconciliation_state,created_at,transport_json)
 VALUES(?,?,?,'then',300,'later','unknown','PENDING_OBSERVATION',?,?)`, id, device, command, created, raw)
	if err != nil {
		t.Fatal(err)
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
