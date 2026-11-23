package main

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/google/uuid"

	"osi-edge/internal/jsvalue"
)

func emitPlanRuntime(ctx context.Context, tx *sql.Tx, eui string) error {
	var gateway sql.NullString
	err := tx.QueryRowContext(ctx, `SELECT COALESCE(NULLIF(trim(
		(SELECT d.gateway_device_eui FROM devices d WHERE UPPER(d.deveui)=? AND d.deleted_at IS NULL)), ''),
		NULLIF(trim(l.gateway_device_eui),''))
		FROM sync_link_state l WHERE l.peer_node='cloud' AND l.linked=1`, eui).Scan(&gateway)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if gateway.String == "" {
		return errors.New("no gateway EUI for valve runtime event")
	}

	now := time.Now()
	pushes, err := valvePushSummary(ctx, tx, eui, now)
	if err != nil {
		return err
	}
	p := jsvalue.Property
	push := jsvalue.Obj(p("queued", pushes.Get("queued")), p("acked", pushes.Get("acked")),
		p("failed", pushes.Get("failed")), p("lost", pushes.Get("lost")),
		p("scheduler_status_lost", pushes.Get("scheduler_status_lost")),
		p("last_plan_acked_at", zoneFallback(pushes.Get("last_plan_acked_at"), jsvalue.Nil())))
	settings, err := planSettings(ctx, tx, eui)
	if err != nil {
		return err
	}
	if settings.Get("strega_generation").ToString() == "GEN1" {
		rows, err := planWeekdayStates(ctx, tx, eui)
		if err != nil {
			return err
		}
		var slots [7]jsvalue.Value
		for _, row := range rows {
			if row.Get("purpose").ToString() != "WEEKDAY_PLAN" {
				continue
			}
			weekday := row.Get("weekday")
			if !valveWhole(weekday, 0, 6) || slots[int(weekday.Num)].Truthy() {
				continue
			}
			state, lost := row.Get("state"), jsvalue.Value{}
			if state.ToString() == "LOST" {
				state, lost = jsvalue.Str("FAILED"), jsvalue.Bool(true)
			}
			slots[int(weekday.Num)] = jsvalue.Obj(p("weekday", weekday), p("state", state),
				p("acked_at", zoneFallback(row.Get("acked_at"), jsvalue.Nil())), p("lost", lost))
		}
		var days []jsvalue.Value
		for _, slot := range slots {
			if slot.Truthy() {
				days = append(days, slot)
			}
		}
		push.Set(p("weekday_states", jsvalue.Arr(days...)))
	}

	candidates, err := queryZones(ctx, tx, `SELECT expectation_id,reconciliation_state,commanded_at,expected_close_at,
		commanded_duration_seconds AS duration_seconds,trigger,transport_json
		FROM valve_actuation_expectations WHERE UPPER(device_eui)=? AND commanded_duration_seconds>0
		AND reconciliation_state IN ('PENDING_OBSERVATION','OBSERVED_RUNNING') ORDER BY commanded_at DESC`, eui)
	if err != nil {
		return err
	}
	active := jsvalue.Nil()
	for _, row := range candidates {
		state, err := valveStoredJSON(row.Get("transport_json").OrEmpty().ToString())
		reports := state.Get("untrusted_report")
		if err != nil || state.Get("physical_run").Truthy() || (reports.Get("open").Truthy() && reports.Get("closed").Truthy()) {
			continue
		}
		active = jsvalue.Obj(row.Fields[:6]...)
		active.Set(p("trigger", zoneFallback(row.Get("trigger"), jsvalue.Nil())))
		break
	}
	var stale sql.NullString
	err = tx.QueryRowContext(ctx, `SELECT reconciliation_state FROM valve_actuation_expectations
		WHERE UPPER(device_eui)=? AND reconciliation_state LIKE 'STALE_%' AND datetime(commanded_at)>datetime('now','-1 day')
		ORDER BY commanded_at DESC LIMIT 1`, eui).Scan(&stale)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	nowText := valveISO(time.Now())
	payload := jsvalue.Obj(p("contract_version", jsvalue.Num(1)), p("device_eui", jsvalue.Str(eui)),
		p("active_actuation", active), p("recent_stale_state", nullableText(stale)), p("push_state", push),
		p("as_of", jsvalue.Str(nowText)))
	_, err = tx.ExecContext(ctx, `INSERT INTO sync_outbox(event_uuid,aggregate_type,aggregate_key,op,payload_json,
		sync_version,occurred_at,gateway_device_eui) VALUES (?,'VALVE_RUNTIME',?,'VALVE_RUNTIME_CHANGED',?,0,?,?)`,
		uuid.NewString(), eui, valveJSON(payload), nowText, gateway.String)
	return err
}
