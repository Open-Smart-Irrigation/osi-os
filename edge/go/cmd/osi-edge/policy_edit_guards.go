package main

import (
	"context"

	"math"
	"time"

	"osi-edge/internal/jsvalue"
)

// openClockStatus requires no boot marker. Scan selected channels in bounded
// pages because SQLite timestamp text sorts differently from offset instants.
// sample runs after the bounds are read and before they are checked (the
// due worker's runtimeClockStatus diagnostic).
func policyClock(ctx context.Context, db scheduleQueryer, zone int64, c jsvalue.Value, now time.Time, inTx bool, sample ...func()) error {
	p := jsvalue.Property
	refuse := func(bound string) error {
		details := jsvalue.Obj(p("reason", jsvalue.Str("clock_untrusted_lower_bound")))
		if inTx {
			details.Set(p("bound", jsvalue.Str(bound)))
		}
		return policyRefusal(503, "clock_untrusted", "conditional policy activation requires a trusted runtime clock", details)
	}
	rows, err := queryZones(ctx, db, "SELECT last_decided_due_at FROM irrigation_runtime_state WHERE singleton_id=1")
	if err != nil {
		return err
	}
	dueBad := false
	if len(rows) > 0 && rows[0].Get("last_decided_due_at").Truthy() {
		t, ok := policyTime(rows[0].Get("last_decided_due_at"))
		dueBad = !ok || t.After(now)
	}
	kind := jsvalue.Upper(c.Get("kind").MustString())
	sources := c.Get("sources").List
	if kind == "DENDRO" {
		sources, err = queryZones(ctx, db, "SELECT deveui AS device_eui FROM devices WHERE irrigation_zone_id=? AND type_id='DRAGINO_LSN50' AND dendro_enabled=1 AND deleted_at IS NULL ORDER BY deveui", zone)
		if err != nil {
			return err
		}
	}
	future := false
	for _, s := range sources {
		eui := valveWriterKey(s.Get("device_eui").MustString())
		if !hex16.MatchString(eui) {
			return scheduleRefusal(422, "invalid_device_eui", "source device_eui must be 16 hexadecimal characters")
		}
		query := "SELECT DISTINCT recorded_at FROM dendrometer_readings WHERE deveui=?"
		if kind != "DENDRO" {
			ch := policyChannel(s.Get("channel"))
			switch ch {
			case "swt_1":
				ch = "COALESCE(swt_1,swt_wm1)"
			case "swt_2":
				ch = "COALESCE(swt_2,swt_wm2)"
			case "swt_3", "vwc_1", "vwc_2", "vwc_3", "vwc_4", "vwc_5", "vwc_6", "vwc_7", "vwc_8", "vwc_9", "vwc_10":
			default:
				continue
			}
			query = "SELECT DISTINCT recorded_at FROM device_data WHERE deveui=? AND " + ch + " IS NOT NULL"
		}
		var after any
		for {
			page, e := queryZones(ctx, db, query+" AND (? IS NULL OR recorded_at>?) ORDER BY recorded_at COLLATE BINARY LIMIT 256", eui, after, after)
			if e != nil {
				return e
			}
			for _, r := range page {
				v := r.Get("recorded_at")
				t, ok := policyTime(v)
				if !ok && inTx {
					return refuse("latestSample")
				}
				if ok && t.After(now) {
					future = true
				}
				after = v.MustString()
			}
			if len(page) < 256 {
				break
			}
		}
	}
	for _, f := range sample {
		f()
	}
	if dueBad {
		return refuse("lastDue")
	}
	if future {
		return refuse("latestSample")
	}
	return nil
}

func editPeerGate(ctx context.Context, tx *farmConn, rows []jsvalue.Value) error {
	for _, r := range rows {
		if !r.Get("condition_policy_uuid").Truthy() || r.Get("deleted_at").Truthy() {
			continue
		}
		links, err := queryZones(ctx, tx, `SELECT s.server_url,s.cloud_user_id,s.gateway_device_eui,s.installation_uuid,s.peer_capabilities_request_id,s.peer_capabilities_json,s.peer_capabilities_context_json,
 i.current_gateway_device_eui AS gateway,i.installation_uuid AS installation
 FROM sync_link_state s LEFT JOIN installation_identity i ON i.singleton_id=1 WHERE s.peer_node='cloud' AND s.linked=1`)
		if err != nil || len(links) == 0 {
			return err
		}
		field := func(k string) string { return links[0].Get(k).OrEmpty().MustString() }
		peer := outboxPeer{server: field("server_url"), user: field("cloud_user_id"), gateway: valveWriterKey(field("gateway_device_eui")), installation: field("installation_uuid"), nonce: field("peer_capabilities_request_id"), captured: field("peer_capabilities_context_json"), capabilities: field("peer_capabilities_json")}
		if peer.server == "" || peer.user == "" || peer.gateway == "" || peer.installation == "" || peer.gateway != valveWriterKey(field("gateway")) || peer.installation != field("installation") || !peer.supportsConditional() {
			return scheduleRefusal(503, "conditional_irrigation_unsupported", "the linked cloud has not confirmed conditional irrigation support")
		}
		break
	}
	return nil
}

func editValveGuard(ctx context.Context, tx *farmConn, eui string, now time.Time) error {
	return policyValveGuard(ctx, tx, eui, now, nil)
}
func policyValveGuard(ctx context.Context, tx *farmConn, eui string, now time.Time, h *policyHorizon) error {
	busy := func(row jsvalue.Value) error {
		return policyRefusal(409, "valve_busy", "valve has an active or unresolved actuation", jsvalue.Obj(jsvalue.Property("conflict", row)), eui)
	}
	const id = "conditional-policy-edit"
	held, err := conditionalHoldWithHorizon(ctx, tx, valveDevice{eui: eui}, id, now, h)
	if err != nil {
		return err
	}
	if held {
		rows, e := queryZones(ctx, tx, "SELECT * FROM irrigation_occurrences WHERE UPPER(device_eui)=? AND command_id<>? AND state IN ('RESERVED','ATTEMPTED','SENT','UNKNOWN') LIMIT 1", eui, id)
		if e != nil {
			return e
		}
		return busy(rows[0])
	}
	rows, err := queryZones(ctx, tx, `SELECT e.* FROM valve_actuation_expectations e WHERE UPPER(device_eui)=? AND (command_id IS NULL OR command_id<>?)
 AND NOT EXISTS(SELECT 1 FROM irrigation_occurrences o WHERE o.command_id=e.command_id AND UPPER(o.device_eui)=?) ORDER BY e.rowid DESC`, eui, id, eui)
	if err != nil {
		return err
	}
	for _, r := range rows {
		state, e := valveStoredJSON(r.Get("transport_json").OrEmpty().MustString())
		report := r.Get("command_id").Kind == jsvalue.Null
		if e != nil {
			if report {
				return busy(r)
			}
			return e
		}
		if marker := state.Get("physical_run"); report && marker.Kind != jsvalue.Null && marker.Kind != jsvalue.Undefined {
			start, end := marker.Get("earliest_possible_start_at"), marker.Get("latest_possible_end_at")
			until := valveEffectInstant(end)
			if !valveWhole(marker.Get("version"), 1, 1) || marker.Get("source").Kind != jsvalue.String ||
				marker.Get("source").MustString() != "explicit_report" ||
				(start.Kind != jsvalue.Null && valveEffectInstant(start).IsZero()) ||
				!end.Truthy() || until.IsZero() || until.After(now) {
				return busy(r)
			}
			continue
		}
		status := r.Get("reconciliation_state").MustString()
		if status == "CANCELLED" && (state.Get("cancelled_unsent_at").Truthy() || state.Get("cancelled_before_send_at").Truthy()) {
			continue
		}
		if editTransportBlocks(r, state, true, h) {
			return busy(r)
		}
		if state.Get("effect_snapshot").Truthy() || editObserved(r) {
			continue
		}
		end := valveInstant(zoneFallback(r.Get("reservation_end_at"), r.Get("expected_close_at")).MustString())
		if end.IsZero() || end.After(now) || status == "PENDING_OBSERVATION" || status == "OBSERVED_RUNNING" {
			return busy(r)
		}
	}
	control, err := loadValveControl(ctx, tx, eui)
	if err != nil {
		return err
	}
	for _, entry := range control.Get("opaque").List {
		if editOpaqueMovesWater(entry) && editTransportBlocks(entry, entry, false, h) {
			return busy(jsvalue.Obj(jsvalue.Property("command_id", entry.Get("queue_id")), jsvalue.Property("transport_phase", entry.Get("phase"))))
		}
	}
	pending, err := planBlockingObservation(ctx, tx, eui)
	if err == nil && pending {
		return policyRefusal(409, "valve_busy", "valve has a pending observation", jsvalue.Value{}, eui)
	}
	return err
}

func editObserved(row jsvalue.Value) bool {
	open, close := valveEffectInstant(row.Get("observed_open_at")), valveEffectInstant(row.Get("observed_close_at"))
	return !open.IsZero() && !close.IsZero() && !close.Before(open)
}

// Dispatch checks effect evidence even after a queue flush invalidated an
// UNKNOWN owner. The plan flush settlement rule does not apply to edits.
func editTransportBlocks(row, state jsvalue.Value, expectation bool, h *policyHorizon) bool {
	if effect := state.Get("effect_snapshot"); effect.Truthy() {
		open, close := row.Get("observed_open_at"), row.Get("observed_close_at")
		return h.holds(effect, state, valveDevice{}, valveEffectInstant(open), valveEffectInstant(close), open.Kind > jsvalue.Null, close.Kind > jsvalue.Null)
	}
	if expectation && editObserved(row) {
		return false
	}
	phase := state.Get("phase")
	if phase.Kind != jsvalue.String {
		return false
	}
	switch phase.MustString() {
	case "INTENT", "ATTEMPTED", "UNKNOWN", "ACCEPTED":
		return true
	}
	return false
}

func editOpaqueMovesWater(entry jsvalue.Value) bool {
	raw := entry.Get("fPort")
	if raw.Kind == jsvalue.Null || raw.Kind == jsvalue.Undefined {
		raw = entry.Get("fport")
	}
	if raw.Kind == jsvalue.Null || raw.Kind == jsvalue.Undefined {
		return true
	}
	port := raw.MustNumber()
	if port != 27 {
		return math.IsNaN(port) || math.IsInf(port, 0) || port == 2 || port == 28
	}
	data := entry.Get("data")
	if !data.Truthy() {
		data = entry.Get("payload")
	}
	if data.Kind == jsvalue.Null || data.Kind == jsvalue.Undefined {
		return true
	}
	frame := loRainBase64(data.MustString())
	return len(frame) > 0 && frame[0] == 0x31
}
