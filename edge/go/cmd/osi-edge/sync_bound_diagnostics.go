package main

import (
	"context"
	"database/sql"
	"log"
	"regexp"
	"time"

	"osi-edge/internal/jsdate"
	"osi-edge/internal/jsvalue"
)

var missingExpectationTable = regexp.MustCompile(`(?i)no such table:\s*valve_actuation_expectations\b`)

// Evidence explains an uncertain answer. Only provenRejection, which copies
// osi-command-ledger provenRejection (index.js:258-293 at de8abaa0), may turn
// it into a rejection. SQL faults still abort, including faults after the
// first row.
func (c boundDelivery) diagnose(ctx context.Context, tx *farmConn, o boundOwner) error {
	note := func(reason string) { log.Printf("ordinary command=%s uncertain: %s", c.id, reason) }
	if !c.chronology(o.at) {
		note("reservation chronology")
	}
	// A malformed diagnostic timestamp must not throw during recovery.
	timestamp := func(v jsvalue.Value) string {
		if v.Kind != jsvalue.String {
			return ""
		}
		return v.MustString()
	}
	created, e := time.Parse(time.RFC3339Nano, timestamp(c.raw.Get("createdAt")))
	expires, f := time.Parse(time.RFC3339Nano, timestamp(c.raw.Get("expiresAt")))
	at, g := time.Parse(time.RFC3339Nano, o.at)
	if e != nil || f != nil || g != nil || at.Before(created) || !at.Before(expires) {
		note("reservation outside delivery window or invalid time")
	}
	var live int
	var zone sql.NullInt64
	if err := tx.QueryRowContext(ctx, `SELECT count(*),max(CASE WHEN typeof(irrigation_zone_id)='integer' THEN irrigation_zone_id END) FROM devices
 WHERE deveui=? AND type_id='STREGA_VALVE' AND gateway_device_eui=? AND deleted_at IS NULL`, c.device, c.peer.gateway).Scan(&live, &zone); err != nil {
		return err
	}
	if live != 1 {
		note("valve no longer linked")
	}
	data := c.raw.Get("payload")
	z := data.Get("zone_id")
	if z.Kind == jsvalue.Undefined {
		z = data.Get("zoneId")
	}
	if !zone.Valid || !deliveryInteger(z) || z.Num != float64(zone.Int64) {
		note("delivery zone absent or changed")
	}
	rows, err := tx.QueryContext(ctx, `SELECT device_eui,effect_key,CASE WHEN typeof(zone_id)='integer' THEN zone_id END,
 created_at,commanded_at,CASE WHEN typeof(commanded_duration_seconds)='integer' THEN commanded_duration_seconds END,
 observed_open_at IS NOT NULL OR observed_close_at IS NOT NULL OR cancel_reason IS NOT NULL OR reconciliation_state<>'PENDING_OBSERVATION',transport_json
 FROM valve_actuation_expectations WHERE command_id=?`, c.id)
	if err != nil {
		if missingExpectationTable.MatchString(err.Error()) {
			note("missing expectation table")
			return nil
		}
		return err
	}
	defer rows.Close()
	seen, allRejected := false, true
	for rows.Next() {
		seen = true
		var device, key, reserved, commanded, raw sql.NullString
		var observed bool
		var area, duration sql.NullInt64
		if err := rows.Scan(&device, &key, &area, &reserved, &commanded, &duration, &observed, &raw); err != nil {
			return err
		}
		if device.String != c.device || key.String != c.key || reserved.String != o.at || commanded.String != o.at || observed {
			note("contradictory or observed expectation")
		}
		if !area.Valid || area != zone {
			note("expectation zone mismatch")
		}
		if !duration.Valid || c.seconds.Kind != jsvalue.Number || float64(duration.Int64) != c.seconds.Num {
			note("duration missing or rounded")
		}
		v, err := jsvalue.Parse([]byte(raw.String))
		if err != nil || v.Kind != jsvalue.Object {
			allRejected = false
			if raw.Valid {
				note("unreadable transport")
			} else {
				note("no transport record yet")
			}
			continue
		}
		// The expiry the fence chooses, not the delivery's rounded one. An
		// unreadable one leaves no expiresAt and is noted too.
		chosen, _ := valveCommandExpiry(c.raw, c.kind, valveISO(c.now))
		sent, sentErr := time.Parse(time.RFC3339Nano, timestamp(chosen.Get("expiresAt")))
		stamp, parseErr := time.Parse(time.RFC3339Nano, timestamp(v.Get("explicit_expiry_at")))
		if sentErr != nil || parseErr != nil || stamp.UnixMilli() != sent.UnixMilli() {
			note("stored expiry differs")
		}
		accepted, phase := v.Get("accepted"), v.Get("phase")
		if accepted.Kind != jsvalue.Undefined && accepted.Kind != jsvalue.Boolean || accepted.Bool ||
			nullish(v.Get("queue_id")).Kind != jsvalue.Null || nullish(v.Get("accepted_at")).Kind != jsvalue.Null {
			allRejected = false
			note("acceptance evidence or invalid marker")
		}
		if phase.Kind != jsvalue.String {
			allRejected = false
			note("missing or non-string phase")
		} else if s := upperTrim(phase.MustString()); s != "ENQUEUE_REJECTED" && s != "ENQUEUE_FAILED_BEFORE_ACCEPTANCE" {
			allRejected = false
			note("unresolved transport phase")
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if !seen {
		note("missing expectation")
	} else if allRejected {
		note("pre-acceptance rejections only")
	}
	return nil
}

// 0.9's pattern. Through answerBound only the table arm is reachable:
// diagnose() selects these columns first and aborts on a missing one.
var missingTableOrColumn = regexp.MustCompile(`(?i)no such (table|column)`)

// provenRejection returns enqueue_rejected or enqueue_failed_before_acceptance
// only for 0.9's single, matching, unobserved, pre-acceptance record; any
// other evidence returns "". Non-text keys and states read as NULL, as a
// Buffer fails 0.9's strict compare. An owner without a key proves nothing: an
// empty key on the record is not the same as none.
func (c boundDelivery) provenRejection(ctx context.Context, tx *farmConn, o boundOwner) (string, error) {
	rows, err := tx.QueryContext(ctx, `SELECT device_eui,
 CASE WHEN typeof(effect_key)='text' THEN effect_key END,
 observed_open_at IS NULL AND observed_close_at IS NULL,
 CASE WHEN typeof(reconciliation_state)='text' THEN reconciliation_state END,
 transport_json
 FROM valve_actuation_expectations WHERE command_id=? LIMIT 2`, o.id)
	if err != nil {
		if missingTableOrColumn.MatchString(err.Error()) {
			return "", nil
		}
		return "", err
	}
	defer rows.Close()
	var device, key, state, raw sql.NullString
	var unobserved bool
	count := 0
	for rows.Next() {
		count++
		if err := rows.Scan(&device, &key, &unobserved, &state, &raw); err != nil {
			return "", err
		}
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	if count != 1 || !device.Valid || jsvalue.Upper(device.String) != jsvalue.Upper(o.device) ||
		!o.key.Valid || !key.Valid || key.String != o.key.String || state.String != "PENDING_OBSERVATION" || !unobserved || !raw.Valid {
		return "", nil
	}
	v, err := jsvalue.Parse([]byte(raw.String))
	if err != nil || v.Kind != jsvalue.Object {
		return "", nil
	}
	phase, accepted, failedAt := v.Get("phase"), v.Get("accepted"), v.Get("failed_at")
	if phase.Kind != jsvalue.String ||
		nullish(accepted).Kind != jsvalue.Null && (accepted.Kind != jsvalue.Boolean || accepted.Bool) ||
		nullish(v.Get("queue_id")).Kind != jsvalue.Null || nullish(v.Get("accepted_at")).Kind != jsvalue.Null ||
		nullish(v.Get("unknown_at")).Kind != jsvalue.Null ||
		!stationString(v.Get("failure_code"), phase.MustString()) || failedAt.Kind != jsvalue.String {
		return "", nil
	}
	if at, ok := jsdate.Parse(failedAt.MustString(), time.UTC); !ok || jsdate.ISOString(at) != failedAt.MustString() {
		return "", nil
	}
	if s := v.Get("effect_snapshot"); nullish(s).Kind != jsvalue.Null && !stationString(s.Get("device_eui"), o.device) {
		return "", nil
	}
	switch p := phase.MustString(); p {
	case "enqueue_rejected", "enqueue_failed_before_acceptance":
		return p, nil
	}
	return "", nil
}
