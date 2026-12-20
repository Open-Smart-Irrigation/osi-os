package main

import (
	"context"
	"math"
	"slices"
	"time"

	"osi-edge/internal/jsvalue"
)

// planFindConflict is dispatch.js findConflict for a conditional candidate
// without an effect context, as push.js sendPreparedRevision (the clear,
// with the revision as id) and compileAndQueueLocked (the conversion, with
// 'conditional-mode-change') call it: the device's expectations ORDER BY
// rowid DESC, each with its linked occurrence, then the active occurrences
// without an expectation, then the opaque frames of the control. It returns
// the blocking owner as findConflict returns it: the expectation (with
// occurrence_state when it is linked), the occurrence row, or
// {command_id, transport_phase} for an opaque frame. Malformed persisted
// safety JSON is an error, as parsePersistedJson's throw is.
func planFindConflict(ctx context.Context, q scheduleQueryer, eui, id string, now time.Time) (jsvalue.Value, error) {
	var none jsvalue.Value
	expectations, err := queryZones(ctx, q, `SELECT * FROM valve_actuation_expectations WHERE UPPER(device_eui)=UPPER(?) ORDER BY rowid DESC`, eui)
	if err != nil {
		return none, err
	}
	// findConflict reads these without ORDER BY; the gateway's SQLite scans
	// idx_irrigation_occurrences_command, so by command_id (conditionalHoldOn).
	occurrenceRows, err := queryZones(ctx, q, `SELECT * FROM irrigation_occurrences WHERE UPPER(device_eui)=UPPER(?) AND command_id IS NOT NULL ORDER BY command_id`, eui)
	if err != nil {
		return none, err
	}
	key := func(v jsvalue.Value) string { return valveJSON(v) }
	occurrences := make(map[string]jsvalue.Value, len(occurrenceRows))
	for _, row := range occurrenceRows {
		occurrences[key(row.Get("command_id"))] = row
	}
	linked := make(map[string]bool, len(expectations))
	for _, row := range expectations {
		if command := row.Get("command_id"); command.Truthy() {
			linked[key(command)] = true
		}
	}
	isID := func(v jsvalue.Value) bool { return v.Kind == jsvalue.String && v.MustString() == id }
	for _, row := range expectations {
		command := row.Get("command_id")
		if isID(command) {
			continue
		}
		if occurrence, ok := occurrences[key(command)]; ok {
			if !planActiveOccurrence(occurrence) {
				continue
			}
			finite, err := planLinkedOccurrenceHolds(row, occurrence, now)
			if err != nil {
				return none, err
			}
			if finite == planHoldNo {
				continue
			}
			out := jsvalue.Obj(append([]jsvalue.Field(nil), row.Fields...)...)
			out.Set(jsvalue.Property("occurrence_state", occurrence.Get("state")))
			return out, nil
		}
		blocks, err := planActiveReservation(row, now)
		if err != nil {
			return none, err
		}
		if blocks {
			return row, nil
		}
	}
	for _, row := range occurrenceRows {
		command := row.Get("command_id")
		if !linked[key(command)] && !isID(command) && planActiveOccurrence(row) {
			return row, nil
		}
	}
	control, err := loadValveControl(ctx, q, eui)
	if err == nil {
		err = validatePlanControl(control)
	}
	if err != nil {
		return none, errPlanControlMalformed
	}
	for _, entry := range control.Get("opaque").List {
		if !planOpaqueMovesWater(entry) {
			continue
		}
		if planTransportBlocks(entry, entry, "opaque", now) {
			p := jsvalue.Property
			return jsvalue.Obj(p("command_id", entry.Get("queue_id")), p("transport_phase", entry.Get("phase"))), nil
		}
	}
	return none, nil
}

type planHold int

const (
	planHoldNo planHold = iota
	planHoldYes
	planHoldUnknown // finiteConditionalHorizon's null: it blocks
)

func planActiveOccurrence(row jsvalue.Value) bool {
	state := row.Get("state")
	if state.Kind != jsvalue.String {
		return false
	}
	switch state.MustString() {
	case "RESERVED", "ATTEMPTED", "SENT", "UNKNOWN":
		return true
	}
	return false
}

// planPersisted is parsePersistedJson(value, code, null): null or an empty string is no
// object, anything but a JSON object is the coded error.
func planPersisted(v jsvalue.Value, code string) (jsvalue.Value, bool, error) {
	if v.Kind == jsvalue.Null || v.Kind == jsvalue.Undefined || v.Kind == jsvalue.String && len(v.Text) == 0 {
		return jsvalue.Value{}, false, nil
	}
	if v.Kind != jsvalue.String {
		return jsvalue.Value{}, false, valveSafetyJSONError(code)
	}
	parsed, err := jsvalue.Parse([]byte(v.MustString()))
	if err != nil || parsed.Kind != jsvalue.Object {
		return jsvalue.Value{}, false, valveSafetyJSONError(code)
	}
	return parsed, true, nil
}

// planLinkedOccurrenceHolds is findConflict's `finite` for an expectation
// with an active occurrence.
func planLinkedOccurrenceHolds(row, occurrence jsvalue.Value, now time.Time) (planHold, error) {
	if row.Get("transport_json").Truthy() {
		state, ok, err := planPersisted(row.Get("transport_json"), "transport_state_malformed")
		if err != nil {
			return planHoldNo, err
		}
		if ok && state.Get("effect_snapshot").Truthy() {
			if planEffectBlocks(state.Get("effect_snapshot"), state, row) {
				return planHoldYes, nil
			}
			return planHoldNo, nil
		}
	}
	return planFiniteHorizon(occurrence, row, now)
}

// planFiniteHorizon is dispatch.js finiteConditionalHorizon.
func planFiniteHorizon(occurrence, expectation jsvalue.Value, now time.Time) (planHold, error) {
	if !occurrence.Get("expires_at").Truthy() || !occurrence.Get("reservation_end_at").Truthy() {
		return planHoldUnknown, nil
	}
	evidence, ok, err := planPersisted(occurrence.Get("decision_evidence_json"), "decision_evidence_malformed")
	if err != nil {
		return planHoldNo, err
	}
	gap := evidence.Get("minimum_gap_minutes")
	if !ok || !valveWhole(gap, 0, 1440) {
		return planHoldUnknown, nil
	}
	minutes := time.Duration(gap.Num) * time.Minute
	end := planInstant(occurrence.Get("reservation_end_at"))
	exclusion := planInstant(evidence.Get("exclusion_end_at"))
	if end.IsZero() || exclusion.IsZero() || !exclusion.Equal(end.Add(minutes)) {
		return planHoldUnknown, nil
	}
	openV, closeV := expectation.Get("observed_open_at"), expectation.Get("observed_close_at")
	if planPresent(openV) || planPresent(closeV) {
		open, close := planInstant(openV), planInstant(closeV)
		if open.IsZero() || close.IsZero() || close.Before(open) {
			return planHoldUnknown, nil
		}
		return planHoldOf(now.Before(close.Add(minutes))), nil
	}
	return planHoldOf(now.Before(exclusion)), nil
}

func planHoldOf(b bool) planHold {
	if b {
		return planHoldYes
	}
	return planHoldNo
}

// planPresent is `value != null`.
func planPresent(v jsvalue.Value) bool { return v.Kind != jsvalue.Null && v.Kind != jsvalue.Undefined }

// planInstant is instantMs for a stored instant; the zero time is not finite.
func planInstant(v jsvalue.Value) time.Time {
	if v.Kind != jsvalue.String {
		return time.Time{}
	}
	return valveInstant(v.MustString())
}

// planActiveReservation is dispatch.js activeReservation without an effect
// context.
func planActiveReservation(row jsvalue.Value, now time.Time) (bool, error) {
	if report, end := planPhysicalRun(row); report {
		if !planPresent(end) {
			return true, nil
		}
		at := planInstant(end)
		return !at.IsZero() && at.After(now), nil
	}
	transport, ok, err := planPersisted(row.Get("transport_json"), "transport_state_malformed")
	if err != nil {
		return false, err
	}
	if !ok {
		transport = jsvalue.Value{Kind: jsvalue.Null}
	}
	if planCancelledUnsent(row, transport) {
		return false, nil
	}
	if ok && transport.Get("effect_snapshot").Truthy() {
		return planEffectBlocks(transport.Get("effect_snapshot"), transport, row), nil
	}
	if planCompleteObservation(row) {
		return false, nil
	}
	switch row.Get("reconciliation_state").MustString() {
	case "PENDING_OBSERVATION", "OBSERVED_RUNNING":
		return true, nil
	}
	if planTransportBlocks(transport, row, "expectation", now) {
		return true, nil
	}
	end := zoneFallback(row.Get("reservation_end_at"), row.Get("expected_close_at"))
	if !planPresent(end) {
		return true, nil
	}
	at := planInstant(end)
	return at.IsZero() || at.After(now), nil
}

// planPhysicalRun is dispatch.js parsePhysicalRun: whether the row is a
// report-only physical run, and its latest_possible_end_at (undefined when
// the marker is malformed, which blocks).
func planPhysicalRun(row jsvalue.Value) (bool, jsvalue.Value) {
	if planPresent(row.Get("command_id")) {
		return false, jsvalue.Value{}
	}
	transport, ok, err := planPersisted(row.Get("transport_json"), "transport_state_malformed")
	if err != nil {
		return true, jsvalue.Value{}
	}
	if !ok {
		return false, jsvalue.Value{}
	}
	marker := transport.Get("physical_run")
	if !planPresent(marker) {
		return false, jsvalue.Value{}
	}
	has := func(key string) bool {
		for _, field := range marker.Fields {
			if slices.Equal(field.Key, jsvalue.Str(key).Text) {
				return true
			}
		}
		return false
	}
	version, source := marker.Get("version"), marker.Get("source")
	if marker.Kind != jsvalue.Object || version.Kind != jsvalue.Number || version.Num != 1 ||
		source.Kind != jsvalue.String || source.MustString() != "explicit_report" ||
		!has("earliest_possible_start_at") || !has("latest_possible_end_at") {
		return true, jsvalue.Value{}
	}
	valid := func(v jsvalue.Value) bool { return !planPresent(v) || !planInstant(v).IsZero() }
	if !valid(marker.Get("earliest_possible_start_at")) || !valid(marker.Get("latest_possible_end_at")) {
		return true, jsvalue.Value{}
	}
	latest := marker.Get("latest_possible_end_at")
	if !latest.Truthy() {
		latest = jsvalue.Nil()
	}
	return true, latest
}

func planCancelledUnsent(row, transport jsvalue.Value) bool {
	return row.Get("reconciliation_state").MustString() == "CANCELLED" && transport.Kind == jsvalue.Object &&
		(transport.Get("cancelled_unsent_at").Truthy() || transport.Get("cancelled_before_send_at").Truthy())
}

// planCompleteObservation is dispatch.js hasCompleteObservation.
func planCompleteObservation(row jsvalue.Value) bool {
	openV, closeV := row.Get("observed_open_at"), row.Get("observed_close_at")
	if !planPresent(openV) || !planPresent(closeV) {
		return false
	}
	open, close := planInstant(openV), planInstant(closeV)
	return !open.IsZero() && !close.IsZero() && !close.Before(open)
}

// planEffectBlocks is effects.effectBlocks without a current state or a
// qualification provider, as findConflict passes it here.
func planEffectBlocks(snapshot, transport, row jsvalue.Value) bool {
	openV, closeV := row.Get("observed_open_at"), row.Get("observed_close_at")
	return valveEffectHolds(snapshot, transport, valveDevice{}, planInstant(openV), planInstant(closeV), planPresent(openV), planPresent(closeV))
}

// planTransportBlocks is dispatch.js transportBlocks for an expectation or
// an opaque frame.
func planTransportBlocks(transport, row jsvalue.Value, kind string, now time.Time) bool {
	if kind == "expectation" && planCancelledUnsent(row, transport) {
		return false
	}
	if !transport.Truthy() {
		return false
	}
	if snapshot := transport.Get("effect_snapshot"); snapshot.Truthy() {
		return planEffectBlocks(snapshot, transport, row)
	}
	if kind == "expectation" && planCompleteObservation(row) {
		return false
	}
	phase := transport.Get("phase")
	name := ""
	if phase.Kind == jsvalue.String {
		name = phase.MustString()
	}
	switch name {
	case "INTENT", "ATTEMPTED", "UNKNOWN":
		return true
	}
	queued := transport.Get("queue_id").Truthy()
	if name == "ACCEPTED" && !queued {
		return true
	}
	if name != "ACCEPTED" || !queued {
		return false
	}
	if kind == "expectation" {
		return !planCompleteObservation(row)
	}
	return true
}

// planOpaqueMovesWater is dispatch.js opaqueMovesWater.
func planOpaqueMovesWater(row jsvalue.Value) bool {
	port := row.Get("fPort")
	if !planPresent(port) {
		port = row.Get("fport")
	}
	if !planPresent(port) {
		return true
	}
	n := port.MustNumber()
	if math.IsNaN(n) || math.IsInf(n, 0) {
		return true
	}
	switch n {
	case 2, 28:
		return true
	case 27:
	default:
		return false
	}
	data := zoneFallback(row.Get("data"), row.Get("payload"))
	if !planPresent(data) {
		return true
	}
	first, ok := nodeBase64FirstByte(data.MustString())
	return ok && first == 0x31
}

// nodeBase64FirstByte is Buffer.from(s, 'base64')[0]: Node skips characters
// outside the base64 and base64url alphabets.
func nodeBase64FirstByte(s string) (byte, bool) {
	var digits []byte
	for i := 0; i < len(s) && len(digits) < 2; i++ {
		c := s[i]
		switch {
		case c >= 'A' && c <= 'Z':
			digits = append(digits, c-'A')
		case c >= 'a' && c <= 'z':
			digits = append(digits, c-'a'+26)
		case c >= '0' && c <= '9':
			digits = append(digits, c-'0'+52)
		case c == '+' || c == '-':
			digits = append(digits, 62)
		case c == '/' || c == '_':
			digits = append(digits, 63)
		}
	}
	if len(digits) < 2 {
		return 0, false
	}
	return digits[0]<<2 | digits[1]>>4, true
}

// planConflictUnion is the conflict the policy and plan paths act on: 0.9's
// findConflict first, with its owner object; when it finds none, the
// stronger existing Go rule (planConversionConflictRow) still holds. It
// returns the id compileAndQueueLocked reports (command_id || expectation_id
// || 'active_open') and the owner.
//
// One exception to the Go rule follows 0.9: findConflict passes over an
// expectation whose occurrence has left the active states (dispatch.js:428).
// The Go rule keeps that pass-over only for an EXPIRED occurrence whose
// expectation holds a valid effect snapshot: the policy worker captured the
// frame (worker.js:676) and the open provably never reached ChirpStack
// (pre-acceptance failure, dispatch.js:1181/1435, or command_expired before
// the claim, worker.js:696-699). An EXPIRED expectation without a valid
// snapshot still refuses.
func (b *backend) planConflictUnion(ctx context.Context, eui, id string, now time.Time) (jsvalue.Value, jsvalue.Value, error) {
	conflict, err := planFindConflict(ctx, b.db, eui, id, now)
	if err != nil {
		return jsvalue.Value{}, jsvalue.Value{}, err
	}
	if conflict.Kind == jsvalue.Object {
		waits := zoneFallback(conflict.Get("command_id"), zoneFallback(conflict.Get("expectation_id"), jsvalue.Str("active_open")))
		return waits, conflict, nil
	}
	expired, err := queryZones(ctx, b.db, `SELECT command_id FROM irrigation_occurrences
		WHERE UPPER(device_eui)=? AND command_id IS NOT NULL AND state='EXPIRED'`, eui)
	if err != nil {
		return jsvalue.Value{}, jsvalue.Value{}, err
	}
	ids := make(map[string]bool, len(expired))
	for _, row := range expired {
		ids[row.Get("command_id").MustString()] = true
	}
	return b.planConversionConflictRowSkip(ctx, eui, now, func(row, state jsvalue.Value) bool {
		snapshot := state.Get("effect_snapshot")
		command := row.Get("command_id")
		return command.Kind == jsvalue.String && ids[command.MustString()] && snapshot.Kind == jsvalue.Object &&
			validReleasableValveEffect(snapshot, snapshot.Get("effect_class").MustString())
	})
}
