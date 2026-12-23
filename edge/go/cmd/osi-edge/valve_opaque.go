package main

import (
	"context"
	"database/sql"
	"encoding/base64"
	"errors"
	"time"

	"osi-edge/internal/jsvalue"
)

// loadValveControl reads the stored conditional control. Text that is not
// JSON, or not a JSON object, is store.js parseControl's
// conditional_control_malformed; the parser's own message never leaves here.
func loadValveControl(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *farmRow
}, eui string) (jsvalue.Value, error) {
	var raw sql.NullString
	err := q.QueryRowContext(ctx, "SELECT conditional_control_json FROM valve_settings WHERE device_eui=?", eui).Scan(&raw)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return jsvalue.Value{}, err
	}
	control, err := valveStoredJSON(raw.String)
	if err != nil {
		return jsvalue.Value{}, errPlanControlMalformed
	}
	return control, nil
}

func writeValveControl(ctx context.Context, tx *farmTx, eui string, control jsvalue.Value) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO valve_settings(device_eui, conditional_control_json) VALUES (?,?)
		ON CONFLICT(device_eui) DO UPDATE SET conditional_control_json=excluded.conditional_control_json`, eui, valveJSON(control))
	return err
}

// errOpaquePort is osi-chirpstack-helper enqueueDownlink's port refusal
// (index.js:752-755 at de8abaa0), thrown after the owner claim.
var errOpaquePort = errors.New("fPort must be an integer between 1 and 255")

// dispatchValveOpaque is enqueueValveCommand with an opaque owner
// (dispatch.js:1130-1229). claimOpaqueValveOwner records the attempt unless
// the owner already has a phase; then nothing is sent and the stored phase
// and queue id come back with replayed set (claimOwnerAttemptTx,
// dispatch.js:1039-1043). The helper's port check runs after the claim, so a
// refused port leaves its owner at enqueue_failed_before_acceptance. claim,
// when set, runs first in the claim's transaction; its error stops before
// any write.
func (b *backend) dispatchValveOpaque(ctx context.Context, radio *valveRadio, eui, owner string, port float64, frame []byte,
	claim func(context.Context, *farmTx) error) (phase, queueID string, replayed bool, err error) {
	data := jsvalue.Str(base64.StdEncoding.EncodeToString(frame))
	entry := jsvalue.Obj(
		jsvalue.Property("owner_id", jsvalue.Str(owner)),
		jsvalue.Property("queue_id", jsvalue.Nil()),
		jsvalue.Property("device_eui", jsvalue.Str(eui)),
		jsvalue.Property("original_payload", data),
		jsvalue.Property("payload", data),
		jsvalue.Property("data", data),
		jsvalue.Property("fPort", jsvalue.Num(port)),
		jsvalue.Property("confirmed", jsvalue.Bool(false)),
		jsvalue.Property("encrypted", jsvalue.Bool(false)),
		jsvalue.Property("provenance", jsvalue.Obj(jsvalue.Property("source", jsvalue.Str("local_encoder")))),
		jsvalue.Property("expiresAt", jsvalue.Nil()),
	)
	// claimContext (dispatch.js:1135): read before the owner transaction,
	// replays and claim refusals included. Only the rejection records depend
	// on it; an opaque owner stores no receipt or trusted stamp.
	b.checkValveObservationClock()
	valveAttemptAt(&entry, time.Now())
	stored, err := b.claimOpaqueValveOwner(ctx, eui, owner, entry, opaqueClaimMayOpen(entry, frame), claim)
	if err != nil {
		return "write_failed", "", false, err
	}
	if stored.Kind == jsvalue.Object {
		phase = "UNKNOWN"
		if v := stored.Get("phase"); v.Kind == jsvalue.String {
			phase = v.MustString()
		}
		if v := stored.Get("queue_id"); v.Kind == jsvalue.String {
			queueID = v.MustString()
		}
		return phase, queueID, true, nil
	}
	if !jsInteger(port) || port < 1 || port > 255 {
		phase = "enqueue_failed_before_acceptance"
		entry.Set(jsvalue.Property("failure_code", jsvalue.Str(phase)))
		entry.Set(jsvalue.Property("failed_at", jsvalue.Str(valveISO(eventTraceNow()))))
		entry.Set(jsvalue.Property("phase", jsvalue.Str(phase)))
		return phase, "", false, errors.Join(errOpaquePort, b.storeOpaqueValveAttempt(ctx, eui, owner, entry))
	}
	phase, queueID, err = radio.enqueueValveFrame(ctx, eui, uint32(port), frame, &entry)
	return phase, queueID, false, errors.Join(err, b.storeOpaqueValveAttempt(ctx, eui, owner, entry))
}

// claimOpaqueValveOwner is ensureOpaqueOwnerTx and claimOwnerAttemptTx in
// one transaction: an owner found by owner_id or queue_id that already has a
// phase is returned unchanged; otherwise entry, already marked ATTEMPTED, is
// stored in its place, on disk if the frame mayOpen, and Nil is returned.
func (b *backend) claimOpaqueValveOwner(ctx context.Context, eui, id string, entry jsvalue.Value, mayOpen bool,
	claim func(context.Context, *farmTx) error) (jsvalue.Value, error) {
	tx, err := b.db.beginValveClaim(ctx, mayOpen)
	if err != nil {
		return jsvalue.Nil(), err
	}
	defer tx.Rollback()
	if claim != nil {
		if err := claim(ctx, tx); err != nil {
			return jsvalue.Nil(), err
		}
	}
	control, err := loadValveControl(ctx, tx, eui)
	if err != nil {
		return jsvalue.Nil(), err
	}
	if err := validatePlanControl(control); err != nil {
		return jsvalue.Nil(), err
	}
	owners := control.Get("opaque").List
	index := len(owners)
	for i, owner := range owners {
		if v := owner.Get("owner_id"); v.Kind == jsvalue.String && v.MustString() == id {
			index = i
			break
		}
		if v := owner.Get("queue_id"); v.Kind == jsvalue.String && v.MustString() == id {
			index = i
			break
		}
	}
	if index < len(owners) && owners[index].Get("phase").Truthy() {
		return owners[index], nil
	}
	if index == len(owners) {
		owners = append(owners, entry)
	} else {
		owners[index] = entry
	}
	control.Set(jsvalue.Property("opaque", jsvalue.Arr(owners...)))
	if err := writeValveControl(ctx, tx, eui, control); err != nil {
		return jsvalue.Nil(), err
	}
	return jsvalue.Nil(), tx.Commit()
}

func (b *backend) storeOpaqueValveAttempt(ctx context.Context, eui, id string, entry jsvalue.Value) error {
	tx, err := b.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	control, err := loadValveControl(ctx, tx, eui)
	if err != nil {
		return err
	}
	if err := validatePlanControl(control); err != nil {
		return err
	}
	owners := control.Get("opaque").List
	index := len(owners)
	for i, owner := range owners {
		if owner.Get("owner_id").MustString() == id {
			index = i
			break
		}
	}
	if index == len(owners) {
		owners = append(owners, entry)
	} else {
		owners[index] = entry
	}
	control.Set(jsvalue.Property("opaque", jsvalue.Arr(owners...)))
	if err := writeValveControl(ctx, tx, eui, control); err != nil {
		return err
	}
	return tx.Commit()
}
