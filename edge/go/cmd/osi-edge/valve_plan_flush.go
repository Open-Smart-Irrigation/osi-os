package main

import (
	"context"
	"database/sql"
	"encoding/base64"
	"errors"
	"time"

	"github.com/chirpstack/chirpstack/api/go/v4/api"
	"github.com/google/uuid"

	"osi-edge/internal/jsvalue"
)

type planFlushResult struct {
	id             string
	ok, attempted  bool
	problem        error
	invalidatedIDs []jsvalue.Value
	intent         jsvalue.Value
}

func (f planFlushResult) failure() error {
	if f.problem == nil {
		return nil
	}
	return &scheduleError{status: 503, code: "transport_uncertain",
		message: "Valve transport did not confirm the write", details: f.failureWire()}
}

func (f planFlushResult) failureWire() jsvalue.Value {
	p := jsvalue.Property
	fields := []jsvalue.Field{p("ok", jsvalue.Bool(false)), p("phase", jsvalue.Str("UNKNOWN")),
		p("flush_id", jsvalue.Str(f.id)), p("error", jsvalue.Obj())}
	if f.attempted {
		fields = append(fields, p("invalidated_queue_ids", jsvalue.Arr(f.invalidatedIDs...)), p("replayed", jsvalue.Bool(false)))
	}
	return jsvalue.Obj(fields...)
}

type planQueueOwner struct {
	kind, id string
	state    jsvalue.Value
	row      jsvalue.Value
}

func (owner planQueueOwner) wire(eui string) jsvalue.Value {
	p := jsvalue.Property
	result := jsvalue.Obj(p("type", jsvalue.Str(owner.kind)), p("id", jsvalue.Str(owner.id)))
	if owner.kind == "opaque" {
		result.Set(p("device_eui", jsvalue.Str(eui)))
	}
	result.Set(p("queue_id", zoneFallback(owner.state.Get("queue_id"), jsvalue.Nil())))
	result.Set(p("phase", zoneFallback(owner.state.Get("phase"), jsvalue.Nil())))
	return result
}

func (b *backend) flushPlanQueue(ctx context.Context, eui, reason string, now time.Time) (planFlushResult, error) {
	p := jsvalue.Property
	at := jsvalue.Str(valveISO(now))
	result := planFlushResult{id: uuid.NewString()}
	control, err := loadValveControl(ctx, b.db, eui)
	if err != nil {
		return result, err
	}
	owners, err := b.planQueueOwners(ctx, eui, &control)
	if err != nil {
		return result, err
	}
	ownerValues := func() jsvalue.Value {
		list := make([]jsvalue.Value, 0, len(owners))
		for _, owner := range owners {
			list = append(list, owner.wire(eui))
		}
		return jsvalue.Arr(list...)
	}
	intent := jsvalue.Obj(p("flush_id", jsvalue.Str(result.id)), p("reason", jsvalue.Str(reason)),
		p("started_at", at), p("status", jsvalue.Str("PENDING")), p("capture_status", jsvalue.Str("PENDING")),
		p("attempt_status", jsvalue.Str("NOT_STARTED")), p("result_status", jsvalue.Str("PENDING")), p("owners", ownerValues()))
	result.intent = intent
	if err := b.savePlanFlush(ctx, eui, &control, intent); err != nil {
		return result, err
	}
	radio, readErr := openValveRadio()
	var items []*api.DeviceQueueItem
	readStarted := valveISO(time.Now())
	if readErr == nil {
		defer radio.conn.Close()
		items, readErr = radio.readValveQueue(ctx, eui)
	}
	readCompleted := valveISO(time.Now())
	if readErr != nil {
		result.problem = readErr
		intent.Set(p("status", jsvalue.Str("UNKNOWN")))
		intent.Set(p("capture_status", jsvalue.Str("UNKNOWN")))
		intent.Set(p("result_status", jsvalue.Str("UNKNOWN")))
		intent.Set(p("error", jsvalue.Str(readErr.Error())))
		intent.Set(p("failed_at", jsvalue.Str(readCompleted)))
		result.intent = intent
		return result, b.savePlanFlush(ctx, eui, &control, intent)
	}

	seen := make(map[string]bool)
	for _, owner := range owners {
		if id := owner.state.Get("queue_id"); id.Truthy() {
			seen[id.ToString()] = true
		}
	}
	var snapshot []jsvalue.Value
	opaque := control.Get("opaque").List
	for _, item := range items {
		id := item.GetId()
		data := jsvalue.Str(base64.StdEncoding.EncodeToString(item.GetData()))
		view := jsvalue.Obj(p("id", jsvalue.Str(id)), p("fPort", jsvalue.Num(float64(item.GetFPort()))),
			p("data", data), p("confirmed", jsvalue.Bool(item.GetConfirmed())),
			p("isPending", jsvalue.Bool(item.GetIsPending())), p("isEncrypted", jsvalue.Bool(item.GetIsEncrypted())))
		expiry := jsvalue.Nil()
		if item.GetExpiresAt() != nil {
			expiry = jsvalue.Str(valveISO(item.GetExpiresAt().AsTime()))
			view.Set(p("expiresAt", expiry))
		}
		snapshot = append(snapshot, view)
		if id == "" || seen[id] {
			continue
		}
		entry := jsvalue.Obj(p("owner_id", jsvalue.Str(id)), p("queue_id", jsvalue.Str(id)), p("device_eui", jsvalue.Str(eui)),
			p("phase", jsvalue.Str("ACCEPTED")), p("payload", zoneFallback(data, jsvalue.Nil())),
			p("data", zoneFallback(data, jsvalue.Nil())), p("fPort", view.Get("fPort")), p("confirmed", view.Get("confirmed")),
			p("expiresAt", expiry), p("isPending", view.Get("isPending")), p("captured_by_flush", jsvalue.Str(result.id)))
		opaque = append(opaque, entry)
		owners = append(owners, planQueueOwner{kind: "opaque", id: id, state: entry})
		seen[id] = true
	}
	control.Set(p("opaque", jsvalue.Arr(opaque...)))
	intent.Set(p("owners", ownerValues()))
	intent.Set(p("captured_snapshot", jsvalue.Arr(snapshot...)))
	intent.Set(p("captured_at", jsvalue.Str(readCompleted)))
	intent.Set(p("read_started_at", jsvalue.Str(readStarted)))
	intent.Set(p("read_completed_at", jsvalue.Str(readCompleted)))
	intent.Set(p("capture_status", jsvalue.Str("COMPLETE")))
	if err := b.savePlanFlush(ctx, eui, &control, intent); err != nil {
		return result, err
	}
	intent.Set(p("attempt_status", jsvalue.Str("STARTED")))
	intent.Set(p("attempt_started_at", at))
	if err := b.savePlanFlush(ctx, eui, &control, intent); err != nil {
		return result, err
	}

	result.attempted = true
	result.problem = radio.flushValveQueue(ctx, eui)
	result.ok = result.problem == nil
	status := "COMPLETE"
	if !result.ok {
		status = "UNKNOWN"
	}
	intent.Set(p("status", jsvalue.Str(status)))
	intent.Set(p("attempt_status", jsvalue.Str(status)))
	intent.Set(p("result_status", jsvalue.Str(status)))
	if result.ok {
		intent.Set(p("completed_at", jsvalue.Str(valveISO(time.Now()))))
	} else {
		intent.Set(p("error", jsvalue.Str(result.problem.Error())))
		intent.Set(p("failed_at", jsvalue.Str(valveISO(time.Now()))))
	}
	tx, err := b.db.BeginTx(ctx, nil)
	if err != nil {
		return result, err
	}
	defer tx.Rollback()
	for _, owner := range owners {
		state := owner.state
		state.Set(p("phase", jsvalue.Str("UNKNOWN")))
		state.Set(p("invalidated_by_flush", jsvalue.Str(result.id)))
		state.Set(p("invalidated_at", at))
		queueID := state.Get("queue_id")
		if result.ok && !state.Get("first_invalidated_by_flush").Truthy() {
			state.Set(p("first_invalidated_by_flush", jsvalue.Str(result.id)))
			unsent := false
			for _, item := range items {
				if item.GetId() == queueID.ToString() && !item.GetIsPending() {
					unsent = true
				}
			}
			state.Set(p("unsent_in_snapshot", jsvalue.Bool(unsent)))
		}
		if queueID.Truthy() {
			result.invalidatedIDs = append(result.invalidatedIDs, queueID)
		}
		switch owner.kind {
		case "expectation":
			_, err = tx.ExecContext(ctx, "UPDATE valve_actuation_expectations SET transport_json=? WHERE expectation_id=?", valveJSON(state), owner.id)
			if err == nil && owner.row.Get("command_id").Truthy() {
				_, err = tx.ExecContext(ctx, "UPDATE irrigation_occurrences SET state='UNKNOWN',updated_at=? WHERE command_id=? AND state IN ('ATTEMPTED','SENT')",
					at.ToString(), owner.row.Get("command_id").ToString())
			}
		case "push":
			_, err = tx.ExecContext(ctx, "UPDATE valve_schedule_pushes SET transport_json=? WHERE push_id=?", valveJSON(state), owner.id)
		case "opaque":
			for i, entry := range opaque {
				if entry.Get("owner_id").ToString() == owner.id || entry.Get("queue_id").ToString() == owner.id {
					opaque[i] = state
					break
				}
			}
		}
		if err != nil {
			return result, err
		}
	}
	control.Set(p("opaque", jsvalue.Arr(opaque...)))
	intent.Set(p("invalidated_queue_ids", jsvalue.Arr(result.invalidatedIDs...)))
	result.intent = intent
	setPlanFlush(&control, intent)
	if err := writeValveControl(ctx, tx, eui, control); err != nil {
		return result, err
	}
	return result, tx.Commit()
}

func setPlanFlush(control *jsvalue.Value, intent jsvalue.Value) {
	flushes := control.Get("flushes").List
	for i, existing := range flushes {
		if existing.Get("flush_id").ToString() == intent.Get("flush_id").ToString() {
			flushes[i] = intent
			return
		}
	}
	flushes = append(flushes, intent)
	control.Set(jsvalue.Property("flushes", jsvalue.Arr(flushes[max(0, len(flushes)-20):]...)))
}

func (b *backend) savePlanFlush(ctx context.Context, eui string, control *jsvalue.Value, intent jsvalue.Value) error {
	setPlanFlush(control, intent)
	tx, err := b.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := writeValveControl(ctx, tx, eui, *control); err != nil {
		return err
	}
	return tx.Commit()
}

func (b *backend) planQueueOwners(ctx context.Context, eui string, control *jsvalue.Value) ([]planQueueOwner, error) {
	var owners []planQueueOwner
	for _, source := range []struct{ kind, id, table string }{
		{"expectation", "expectation_id", "valve_actuation_expectations"},
		{"push", "push_id", "valve_schedule_pushes"},
	} {
		rows, err := queryZones(ctx, b.db, "SELECT * FROM "+source.table+" WHERE UPPER(device_eui)=? ORDER BY rowid", eui)
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			state, err := valveStoredJSON(row.Get("transport_json").OrEmpty().ToString())
			if err != nil {
				return nil, err
			}
			if planOwnerBlocks(source.kind, row, state) {
				owners = append(owners, planQueueOwner{source.kind, row.Get(source.id).ToString(), state, row})
			}
		}
	}
	opaque := control.Get("opaque").List
	for i, entry := range opaque {
		if !planOwnerBlocks("opaque", entry, entry) {
			continue
		}
		id := zoneFallback(entry.Get("owner_id"), entry.Get("queue_id"))
		if !id.Truthy() {
			id = jsvalue.Str("opaque:" + eui + ":" + jsvalue.Num(float64(i)).ToString())
			entry.Set(jsvalue.Property("owner_id", id))
		}
		if !entry.Get("device_eui").Truthy() {
			entry.Set(jsvalue.Property("device_eui", jsvalue.Str(eui)))
		}
		opaque[i] = entry
		owners = append(owners, planQueueOwner{"opaque", id.ToString(), entry, entry})
	}
	return owners, nil
}

func planOwnerBlocks(kind string, row, state jsvalue.Value) bool {
	phase := state.Get("phase").ToString()
	if phase == "UNKNOWN" && state.Get("first_invalidated_by_flush").Truthy() && state.Get("invalidated_by_flush").Truthy() {
		return false
	}
	switch kind {
	case "expectation":
		if row.Get("reconciliation_state").ToString() == "CANCELLED" &&
			(state.Get("cancelled_unsent_at").Truthy() || state.Get("cancelled_before_send_at").Truthy()) {
			return false
		}
		open := valveInstant(row.Get("observed_open_at").ToString())
		close := valveInstant(row.Get("observed_close_at").ToString())
		if effect := state.Get("effect_snapshot"); effect.Truthy() {
			return valveEffectHolds(effect, state, valveDevice{}, open, close, !open.IsZero(), !close.IsZero())
		}
		if !open.IsZero() && !close.IsZero() && !close.Before(open) {
			return false
		}
	case "push":
		if row.Get("state").ToString() == "ACKED" {
			return false
		}
	}
	return phase == "INTENT" || phase == "ATTEMPTED" || phase == "UNKNOWN" || phase == "ACCEPTED"
}

func supersedePlanClock(ctx context.Context, tx *sql.Tx, eui string, flush planFlushResult) error {
	result, err := tx.ExecContext(ctx, `UPDATE valve_schedule_pushes SET state='SUPERSEDED'
		WHERE UPPER(device_eui)=? AND state='QUEUED' AND purpose='CLOCK_SYNC'
		AND (? OR json_extract(CASE WHEN json_valid(transport_json) THEN transport_json END,'$.invalidated_by_flush')=?)`,
		eui, flush.ok, flush.id)
	if err != nil {
		return err
	}
	if n, err := result.RowsAffected(); err != nil || n == 0 {
		return err
	}
	_, err = tx.ExecContext(ctx, "UPDATE valve_settings SET last_clock_sync_queued_at=NULL,updated_at=datetime('now') WHERE device_eui=?", eui)
	return err
}

func (b *backend) savePlanControl(ctx context.Context, eui string, control jsvalue.Value) error {
	tx, err := b.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := writePlanControl(ctx, tx, eui, control); err != nil {
		return err
	}
	return tx.Commit()
}

func (b *backend) planConversionConflict(ctx context.Context, eui string, now time.Time) (jsvalue.Value, error) {
	rows, err := queryZones(ctx, b.db, `SELECT * FROM valve_actuation_expectations WHERE UPPER(device_eui)=? ORDER BY rowid DESC`, eui)
	if err != nil {
		return jsvalue.Value{}, err
	}
	for _, row := range rows {
		state, err := valveStoredJSON(row.Get("transport_json").OrEmpty().ToString())
		if err != nil {
			return jsvalue.Value{}, err
		}
		reconciliation := row.Get("reconciliation_state").ToString()
		deadline := valveInstant(zoneFallback(row.Get("reservation_end_at"), row.Get("expected_close_at")).ToString())
		if planOwnerBlocks("expectation", row, state) || (state.Get("effect_snapshot").Kind == jsvalue.Undefined &&
			(reconciliation == "PENDING_OBSERVATION" || reconciliation == "OBSERVED_RUNNING" || deadline.After(now))) {
			return zoneFallback(row.Get("command_id"), zoneFallback(row.Get("expectation_id"), jsvalue.Str("active_open"))), nil
		}
	}
	var command sql.NullString
	err = b.db.QueryRowContext(ctx, `SELECT command_id FROM irrigation_occurrences WHERE UPPER(device_eui)=?
		AND command_id IS NOT NULL AND state IN ('RESERVED','ATTEMPTED','SENT','UNKNOWN') LIMIT 1`, eui).Scan(&command)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return jsvalue.Value{}, err
	}
	if command.Valid {
		return jsvalue.Str(command.String), nil
	}
	control, err := loadValveControl(ctx, b.db, eui)
	if err != nil {
		return jsvalue.Value{}, err
	}
	for _, entry := range control.Get("opaque").List {
		port := zoneFallback(entry.Get("fPort"), entry.Get("fport")).ToNumber()
		data, _ := base64.StdEncoding.DecodeString(zoneFallback(entry.Get("data"), entry.Get("payload")).ToString())
		if planOwnerBlocks("opaque", entry, entry) &&
			(port != port || port == 2 || port == 28 || (port == 27 && (len(data) == 0 || data[0] == 0x31))) {
			return zoneFallback(entry.Get("queue_id"), jsvalue.Str("active_open")), nil
		}
	}
	return jsvalue.Value{}, nil
}
