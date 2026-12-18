package main

// SDI-12 Identify: handleIdentifyTrigger, handleIdentifyReply (FPort 100) and
// the first-join trigger of handleWrite. The downlink goes to the local
// ChirpStack broker at QoS 0 as sdi12-identify-mqtt-out sends it. Nothing here
// needs a cloud link.

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"log"
	"time"

	"osi-edge/internal/jsdate"
	"osi-edge/internal/jsvalue"
)

// sdi12IdentifyPlan is msg.sdi12Identify. An empty discovered address is null.
type sdi12IdentifyPlan struct {
	stage, command, discovered string
	preserve                   bool
}

// sdi12IdentifyRefusal is a thrown error of the trigger with its status.
type sdi12IdentifyRefusal struct {
	status        int
	message, code string
}

func (e *sdi12IdentifyRefusal) Error() string { return e.message }

func sdi12Refuse(message string) error { return &sdi12IdentifyRefusal{409, message, ""} }

var errSDI12Tensiomark = &sdi12IdentifyRefusal{409, "Use the saved Tensiomark sensor mapping", "tensiomark_layout_configured"}

// sdi12RawLayout is the trigger's rawLayout: the stored text, empty for NULL.
func sdi12RawLayout(value jsvalue.Value) string {
	if value.Kind == jsvalue.Null || value.Kind == jsvalue.Undefined {
		return ""
	}
	return value.MustString()
}

// sdi12PlanFor is the plan a request without one gets from the stored layout;
// false means the saved layout is malformed.
func sdi12PlanFor(rawLayout string) (*sdi12IdentifyPlan, bool) {
	if jsvalue.Trim(rawLayout) == "" {
		return &sdi12IdentifyPlan{stage: "discovering", command: "?!"}, true
	}
	layout, failure := sdi12SentekLayout(jsvalue.Str(rawLayout))
	if failure != "" {
		return nil, false
	}
	return &sdi12IdentifyPlan{stage: "identifying", command: layout.address + "I!"}, true
}

// sdi12TriggerIdentify is handleIdentifyTrigger: it records the attempt, marks
// the device pending_identify and sends the downlink. The error is the
// refusal the caller answers or logs.
func (b *backend) sdi12TriggerIdentify(ctx context.Context, eui, appID string, plan *sdi12IdentifyPlan) (err error) {
	defer jsvalue.CatchConversion(&err)
	eui = upperTrim(eui)
	if !hex16.MatchString(eui) {
		return sdi12Refuse("invalid device identity")
	}
	rows, err := queryValues(ctx, b.db, "SELECT type_id, chirpstack_app_id, sdi12_channel_layout_json FROM devices "+
		"WHERE deveui = ? AND deleted_at IS NULL LIMIT 1", eui)
	if err != nil {
		return err
	}
	if len(rows) == 0 || !sdi12Is(rows[0].Get("type_id"), "DRAGINO_SDI12") {
		return sdi12Refuse("device is not available for Identify")
	}
	stored := rows[0]
	if sdi12HasTensiomarkLayout(stored.Get("sdi12_channel_layout_json")) {
		return errSDI12Tensiomark
	}
	app := stored.Get("chirpstack_app_id")
	if !app.Truthy() {
		app = jsvalue.Str(appID)
	}
	appID = jsvalue.Trim(app.OrEmpty().MustString())
	if appID == "" {
		return sdi12Refuse("device is missing ChirpStack registration data; cannot identify")
	}
	rawLayout := sdi12RawLayout(stored.Get("sdi12_channel_layout_json"))
	if plan == nil {
		var ok bool
		if plan, ok = sdi12PlanFor(rawLayout); !ok {
			return sdi12Refuse("Saved SDI-12 layout is malformed")
		}
	}
	switch {
	case plan.stage == "discovering" && jsvalue.Trim(rawLayout) != "":
		return sdi12Refuse("saved layout changed before discovery")
	case plan.stage == "identifying" && plan.discovered == "":
		layout, failure := sdi12SentekLayout(jsvalue.Str(rawLayout))
		if failure != "" || plan.command != layout.address+"I!" {
			return sdi12Refuse("saved layout changed before Identify")
		}
	}
	if plan.preserve {
		attempts, err := queryValues(ctx, b.db, "SELECT stage, discovered_address FROM sdi12_identify_attempts WHERE deveui = ?", eui)
		if err != nil {
			return err
		}
		if len(attempts) == 0 || !sdi12Is(attempts[0].Get("stage"), "identifying") ||
			!sdi12Is(attempts[0].Get("discovered_address"), plan.discovered) {
			return sdi12Refuse("Identify attempt changed before downlink")
		}
	}
	frame, ok := sdi12IdentifyFrame(plan.command)
	if !ok {
		return sdi12Refuse("invalid Identify command")
	}
	now := sdi12ISO(eventTraceNow())
	err = b.db.withImmediateTx(ctx, func(tx *farmConn) error {
		current, _, err := sdi12Row(ctx, tx, "SELECT sdi12_channel_layout_json FROM devices WHERE deveui=?", eui)
		if err != nil {
			return err
		}
		if sdi12HasTensiomarkLayout(current.Get("sdi12_channel_layout_json")) {
			return errSDI12Tensiomark
		}
		if !plan.preserve {
			var discovered any
			if plan.discovered != "" {
				discovered = plan.discovered
			}
			if _, err := tx.ExecContext(ctx, "INSERT INTO sdi12_identify_attempts (deveui, stage, discovered_address, requested_at, updated_at) "+
				"VALUES (?, ?, ?, ?, ?) ON CONFLICT(deveui) DO UPDATE SET stage = excluded.stage, "+
				"discovered_address = excluded.discovered_address, requested_at = excluded.requested_at, updated_at = excluded.updated_at",
				eui, plan.stage, discovered, now, now); err != nil {
				return err
			}
		}
		_, err = tx.ExecContext(ctx, "UPDATE devices SET sdi12_probe_status = ?, updated_at = ? WHERE deveui = ?",
			"pending_identify", now, eui)
		return err
	})
	if err != nil {
		return err
	}
	b.sdi12SendIdentify(appID, eui, frame)
	return nil
}

// sdi12SendIdentify publishes the Identify downlink on the local broker. Like
// the flow's mqtt out node, a failed publish does not undo the attempt.
func (b *backend) sdi12SendIdentify(appID, eui string, frame []byte) {
	lower := jsvalue.Lower(eui)
	p := jsvalue.Property
	payload := sdi12JSON(jsvalue.Obj(p("devEui", jsvalue.Str(lower)), p("confirmed", jsvalue.Bool(false)),
		p("fPort", jsvalue.Num(2)), p("data", jsvalue.Str(base64.StdEncoding.EncodeToString(frame)))))
	topic := "application/" + appID + "/device/" + lower + "/command/down"
	if b.ingest == nil {
		log.Printf("SDI12 identify downlink not sent: no local MQTT client")
		return
	}
	if err := b.ingest.Publish(topic, []byte(payload)); err != nil {
		log.Printf("SDI12 identify downlink not sent: %v", err)
	}
}

// sdi12TriggerFromUplink is the trigger reached without an HTTP request: the
// flow's error output only warns.
func (b *backend) sdi12TriggerFromUplink(ctx context.Context, eui, appID string, plan *sdi12IdentifyPlan) {
	err := b.sdi12TriggerIdentify(ctx, eui, appID, plan)
	if err == nil {
		return
	}
	text := sdi12TriggerFailure
	var refusal *sdi12IdentifyRefusal
	if errors.As(err, &refusal) {
		text = refusal.message
	}
	log.Printf("SDI12 identify trigger rejected a non-HTTP request: %s", text)
}

// sdi12ObservedAt is new Date(recordedAt || Date.now()).toISOString(); false
// is its RangeError.
func sdi12ObservedAt(recordedAt jsvalue.Value, now time.Time) (time.Time, bool) {
	switch {
	case !recordedAt.Truthy():
		return now, true
	case recordedAt.Kind == jsvalue.Number:
		return jsdate.FromMilliseconds(recordedAt.Num)
	}
	return jsdate.Parse(recordedAt.MustString(), jsdate.ProcessZone())
}

// identifyReply is handleIdentifyReply for an FPort 100 uplink.
func (s *sdi12Ingest) identifyReply(b *backend, ctx context.Context, up *sdi12Uplink, now time.Time) (err error) {
	defer jsvalue.CatchConversion(&err)
	response := ""
	if sum := up.decoded.Get("datas_sum"); sum.Truthy() {
		response = jsvalue.Trim(sum.MustString())
	}
	eui := upperTrim(up.eui)
	key := up.key()
	b.writes.RLock()
	defer b.writes.RUnlock()
	rows, err := queryValues(ctx, b.db, "SELECT ia.stage, ia.discovered_address, d.chirpstack_app_id, d.sdi12_channel_layout_json "+
		"FROM sdi12_identify_attempts ia INNER JOIN devices d ON d.deveui = ia.deveui WHERE ia.deveui = ?", eui)
	if err != nil {
		return fmt.Errorf("SDI12 identify response failed: %w", err)
	}
	if len(rows) == 0 {
		log.Print("ingest sdi12: sdi12 identify: response without a current attempt")
		return nil
	}
	row := rows[0]
	if sdi12HasTensiomarkLayout(row.Get("sdi12_channel_layout_json")) {
		err := b.db.withImmediateTx(ctx, func(tx *farmConn) error {
			claimed, err := sdi12Claim(ctx, tx, eui, key, "sdi12-identify")
			if err == nil && claimed {
				_, err = tx.ExecContext(ctx, "DELETE FROM sdi12_identify_attempts WHERE deveui=?", eui)
			}
			return err
		})
		if err != nil {
			return fmt.Errorf("SDI12 identify response failed: %w", err)
		}
		return nil
	}
	at, ok := sdi12ObservedAt(up.recordedAt, now)
	if !ok {
		return fmt.Errorf("SDI12 identify response failed: Invalid time value")
	}
	observedAt := sdi12ISO(at)
	if sdi12Is(row.Get("stage"), "discovering") {
		if !sdi12Address.MatchString(response) {
			log.Printf("ingest sdi12: sdi12 discovery: expected exactly one address for %s", eui)
			return nil
		}
		advanced := false
		err := b.db.withImmediateTx(ctx, func(tx *farmConn) error {
			claimed, err := sdi12Claim(ctx, tx, eui, key, "sdi12-identify")
			if err != nil || !claimed {
				return err
			}
			current, found, err := sdi12Row(ctx, tx, "SELECT ia.stage, d.sdi12_channel_layout_json FROM sdi12_identify_attempts ia "+
				"INNER JOIN devices d ON d.deveui = ia.deveui WHERE ia.deveui = ?", eui)
			if err != nil || !found || !sdi12Is(current.Get("stage"), "discovering") ||
				jsvalue.Trim(sdi12RawLayout(current.Get("sdi12_channel_layout_json"))) != "" {
				return err
			}
			changed, err := sdi12Changed(tx.ExecContext(ctx,
				"UPDATE sdi12_identify_attempts SET stage = ?, discovered_address = ?, updated_at = ? WHERE deveui = ? AND stage = ?",
				"identifying", response, observedAt, eui, "discovering"))
			advanced = changed == 1
			return err
		})
		if err != nil {
			return fmt.Errorf("SDI12 identify response failed: %w", err)
		}
		if !advanced {
			log.Printf("ingest sdi12: sdi12 discovery: attempt changed before address persistence for %s", eui)
			return nil
		}
		app := ""
		if value := row.Get("chirpstack_app_id"); value.Truthy() {
			app = jsvalue.Trim(value.MustString())
		}
		b.sdi12TriggerFromUplink(ctx, eui, app, &sdi12IdentifyPlan{
			stage: "identifying", command: response + "I!", discovered: response, preserve: true})
		return nil
	}
	hit := sdi12MatchProfile(jsvalue.Str(response))
	err = b.db.withImmediateTx(ctx, func(tx *farmConn) error {
		claimed, err := sdi12Claim(ctx, tx, eui, key, "sdi12-identify")
		if err != nil || !claimed {
			return err
		}
		current, _, err := sdi12Row(ctx, tx, "SELECT sdi12_channel_layout_json FROM devices WHERE deveui=?", eui)
		if err != nil {
			return err
		}
		if sdi12HasTensiomarkLayout(current.Get("sdi12_channel_layout_json")) {
			_, err = tx.ExecContext(ctx, "DELETE FROM sdi12_identify_attempts WHERE deveui=?", eui)
			return err
		}
		if hit != "" {
			_, err = tx.ExecContext(ctx, "UPDATE devices SET sdi12_probe_profile = ?, sdi12_probe_status = ?, sdi12_identity = ?, "+
				"sync_version = COALESCE(sync_version, ?) + ?, updated_at = ? WHERE deveui = ? AND sdi12_probe_status = ?",
				hit, "identified", response, 0, 1, observedAt, eui, "pending_identify")
		} else {
			_, err = tx.ExecContext(ctx, "UPDATE devices SET sdi12_probe_status = ?, sdi12_identity = ?, updated_at = ? "+
				"WHERE deveui = ? AND sdi12_probe_status = ?", "unmatched", response, observedAt, eui, "pending_identify")
		}
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, "UPDATE sdi12_identify_attempts SET updated_at = ? WHERE deveui = ? AND stage = ?",
			observedAt, eui, "identifying")
		return err
	})
	if err != nil {
		return fmt.Errorf("SDI12 identify response failed: %w", err)
	}
	if hit == "" {
		log.Printf("ingest sdi12: sdi12 identify: no profile match for %s", eui)
	}
	return nil
}

// sdi12FirstJoin is handleWrite's second output: an unconfigured Sentek probe
// with no Identify status starts discovery on its first stored reading.
func (b *backend) sdi12FirstJoin(ctx context.Context, eui string, row jsvalue.Value) {
	if row.Get("sdi12_probe_status").Truthy() || row.Get("sdi12_channel_layout_json").Truthy() ||
		!sdi12Is(row.Get("sdi12_probe_profile"), "SENTEK_ENVIROSCAN") {
		return
	}
	app := ""
	if value := row.Get("chirpstack_app_id"); value.Truthy() {
		app = jsvalue.Trim(value.MustString())
	}
	if app == "" {
		return
	}
	b.sdi12TriggerFromUplink(ctx, jsvalue.Upper(eui), app, nil)
}
