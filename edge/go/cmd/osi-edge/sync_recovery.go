package main

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"math"
	"net/http"
	"time"

	"osi-edge/internal/auth"
	"osi-edge/internal/httpbody"
	"osi-edge/internal/jsdate"
	"osi-edge/internal/jsvalue"
)

const recoveryPath = "/api/sync/outbox/recover"

var recoveryRoutes = []route{{
	method: "POST", segments: split(recoveryPath), handler: (*backend).recoverOutbox,
	catch: func(w http.ResponseWriter, e *jsvalue.JSError) { message(w, 400, e.Message) },
}}

func (b *backend) recoverOutbox(w http.ResponseWriter, r *http.Request, _ params, body httpbody.Body) {
	if b.recoveryNow == nil {
		http.NotFound(w, r)
		return
	}
	ctx := r.Context()
	session, failure := auth.VerifyBearer(r.Header.Get("Authorization"), time.Now().UnixMilli(), recentActuationsSecret)
	if failure != nil {
		message(w, failure.Status, failure.Message)
		return
	}
	b.writes.RLock()
	defer b.writes.RUnlock()
	if scopedAccess() {
		if problem := b.gatewayLocationAdmin(ctx, session); problem != nil {
			message(w, problem.status, problem.message)
			return
		}
	}
	execute := body.Value.Get("execute").Bool
	dry := body.Value.Get("dryRun")
	if dry.Kind == jsvalue.Boolean && !dry.Bool && !execute {
		message(w, 400, "execute must be true when dryRun is false")
		return
	}
	ids, receipts, err := recoverySelection(body.Value)
	if err != nil {
		message(w, 400, err.Error())
		return
	}
	changed := 0
	if execute {
		err = b.db.withImmediateTx(ctx, func(tx *farmConn) error {
			items, err := validateRecoveryRows(ctx, tx, ids, receipts)
			if err != nil {
				return err
			}
			at := jsdate.ISOString(b.recoveryNow())
			for _, item := range items {
				if err := item.apply(ctx, tx, session.Username.MustString(), at); err != nil {
					return err
				}
			}
			return nil
		})
		changed = len(ids)
	} else {
		_, err = validateRecoveryRows(ctx, b.db, ids, receipts)
	}
	if err != nil {
		message(w, 400, err.Error())
		return
	}
	p := jsvalue.Property
	rows := make([]jsvalue.Value, 0, len(ids))
	for _, id := range ids {
		rows = append(rows, jsvalue.Obj(p("eventUuid", jsvalue.Str(id)), p("generationBefore", jsvalue.Num(0)), p("eligible", jsvalue.Bool(true))))
	}
	respond(w, 200, p("dryRun", jsvalue.Bool(!execute)), p("execute", jsvalue.Bool(execute)), p("selected", jsvalue.Num(float64(len(ids)))), p("changed", jsvalue.Num(float64(changed))), p("rows", jsvalue.Arr(rows...)))
}

type recoveryItem struct {
	id, digest, receipt string
	reason              jsvalue.Value
}

// SQLite text affinity still permits blobs. Don't let the generic row
// decoder silently promote a blob to a valid envelope string.
const recoveryRowsSQL = `SELECT event_uuid,
 CASE WHEN typeof(aggregate_type)='text' THEN aggregate_type END AS aggregate_type,
 CASE WHEN typeof(aggregate_key)='text' THEN aggregate_key END AS aggregate_key,
 CASE WHEN typeof(op)='text' THEN op END AS op,
 CASE WHEN typeof(occurred_at)='text' THEN occurred_at END AS occurred_at,
 CASE WHEN typeof(gateway_device_eui)='text' THEN gateway_device_eui END AS gateway_device_eui,
 CASE WHEN typeof(payload_json)='text' THEN payload_json END AS payload_json,
 sync_version,delivered_at,rejected_at,rejection_reason,recovery_generation,
 rejection_code=? AND rejection_class=? AS repairable
 FROM sync_outbox WHERE event_uuid IN (SELECT value FROM json_each(?))`

func validateRecoveryRows(ctx context.Context, db farmReadQueries, ids []string, receipts map[string]jsvalue.Value) ([]recoveryItem, error) {
	keys := make([]jsvalue.Value, len(ids))
	for i, id := range ids {
		keys[i] = jsvalue.Str(id)
	}
	rows, err := queryValues(ctx, db, recoveryRowsSQL, recoveryCode, recoveryClass, rainJSON(jsvalue.Arr(keys...)))
	if err != nil {
		return nil, err
	}
	byID := make(map[string]jsvalue.Value, len(rows))
	for _, row := range rows {
		byID[row.Get("event_uuid").MustString()] = row
	}
	items := make([]recoveryItem, 0, len(ids))
	for _, id := range ids {
		row, ok := byID[id]
		if !ok {
			return nil, fmt.Errorf("event UUID not found: %s", id)
		}
		item, err := validateRecoveryItem(id, row, receipts[id])
		if err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	return items, nil
}

func validateRecoveryItem(id string, row, receipt jsvalue.Value) (recoveryItem, error) {
	var item recoveryItem
	for _, key := range []string{"event_uuid", "aggregate_type", "aggregate_key", "op", "occurred_at", "gateway_device_eui"} {
		if !recoveryText(row.Get(key)) {
			return item, fmt.Errorf("%s must be a non-empty string", key)
		}
	}
	version := row.Get("sync_version").MustNumber()
	switch {
	case math.IsNaN(version) || math.IsInf(version, 0) || version < 0:
		return item, fmt.Errorf("event %s has an incomplete outbox envelope", id)
	case row.Get("delivered_at").Kind != jsvalue.Null:
		return item, fmt.Errorf("event %s is already delivered", id)
	case row.Get("rejected_at").Kind == jsvalue.Null:
		return item, fmt.Errorf("event %s is not rejected", id)
	case !row.Get("repairable").Truthy():
		return item, fmt.Errorf("event %s does not have the fixed repairable rejection policy", id)
	case row.Get("recovery_generation").Truthy():
		return item, fmt.Errorf("event %s has already consumed recovery generation %s", id, row.Get("recovery_generation").MustString())
	}
	raw := row.Get("payload_json")
	if !recoveryText(raw) {
		return item, errors.New("outbox payload_json is empty")
	}
	payload, err := jsvalue.Parse([]byte(raw.MustString()))
	if err != nil {
		return item, fmt.Errorf("outbox payload_json is invalid JSON: %w", err)
	}
	if payload.Kind != jsvalue.Object {
		return item, errors.New("outbox payload_json must decode to an object")
	}
	if err := checkRecoveryReceipt(receipt, id, row.Get("gateway_device_eui").MustString()); err != nil {
		return item, err
	}
	p := jsvalue.Property
	envelope := jsvalue.Obj(p("eventUuid", jsvalue.Str(id)), p("aggregateType", row.Get("aggregate_type")), p("aggregateKey", row.Get("aggregate_key")), p("op", row.Get("op")), p("syncVersion", row.Get("sync_version")), p("occurredAt", row.Get("occurred_at")), p("payload", payload))
	// Recovery sorts UTF-16 keys recursively but retains JSON.stringify
	// numbers and literal strings, including the original occurrence time.
	digest := sha256.Sum256([]byte(rainCanonicalJSON(envelope)))
	return recoveryItem{id, fmt.Sprintf("%x", digest), rainJSON(receipt), row.Get("rejection_reason")}, nil
}

func (item recoveryItem) apply(ctx context.Context, tx *farmConn, actor, at string) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO sync_outbox_recovery_audit
 (event_uuid,generation,actor,attempted_at,previous_rejection_code,previous_rejection_class,previous_rejection_reason,envelope_sha256,receipt_json)
 VALUES (?,1,?,?,?,?,?,?,?)`, item.id, actor, at, recoveryCode, recoveryClass, rainArg(item.reason), item.digest, item.receipt)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE sync_outbox SET rejected_at=NULL,rejection_reason=NULL,rejection_code=NULL,rejection_class=NULL,
 last_retryable_failure_at=NULL,retry_count=0,recovery_generation=1
 WHERE event_uuid=? AND delivered_at IS NULL AND rejected_at IS NOT NULL AND rejection_code=? AND rejection_class=? AND COALESCE(recovery_generation,0)=0`, item.id, recoveryCode, recoveryClass)
	if err != nil {
		return err
	}
	var updated int
	err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sync_outbox WHERE event_uuid=? AND recovery_generation=1 AND rejected_at IS NULL)`, item.id).Scan(&updated)
	if err != nil {
		return err
	}
	if updated != 1 {
		return fmt.Errorf("event changed while recovery was running: %s", item.id)
	}
	return nil
}
