package main

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"log"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"osi-edge/internal/jsvalue"
)

func valveRuntimeGateway(ctx context.Context, db scheduleQueryer, eui string) (string, error) {
	var gateway sql.NullString
	err := db.QueryRowContext(ctx, `SELECT COALESCE(NULLIF(trim(
		(SELECT d.gateway_device_eui FROM devices d WHERE UPPER(d.deveui)=? AND d.deleted_at IS NULL)), ''),
		NULLIF(trim(l.gateway_device_eui),''))
		FROM sync_link_state l WHERE l.peer_node='cloud' AND l.linked=1`, eui).Scan(&gateway)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if gateway.String == "" {
		return "", errors.New("no gateway EUI for valve runtime event")
	}

	return gateway.String, nil
}

func emitPlanRuntime(ctx context.Context, tx *sql.Tx, eui string) error {
	gateway, err := valveRuntimeGateway(ctx, tx, eui)
	if err != nil || gateway == "" {
		return err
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
		uuid.NewString(), eui, valveJSON(payload), nowText, gateway)
	return err
}

func (b *backend) emitValveRuntime(ctx context.Context, eui string) {
	if err := func() error {
		tx, err := b.db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		if err := emitPlanRuntime(ctx, tx, eui); err != nil {
			return err
		}
		return tx.Commit()
	}(); err != nil {
		log.Printf("valve runtime %s: %v", eui, err)
	}
}

func (b *backend) emitValveCancelEvents(ctx context.Context, eui, id string) {
	b.emitValveRuntime(ctx, eui)
	if id != "" {
		if err := b.archiveCancelledValve(ctx, eui, id); err != nil {
			log.Printf("archive valve cancellation %s: %v", eui, err)
		}
	}
}

func (b *backend) archiveCancelledValve(ctx context.Context, eui, id string) error {
	gateway, err := valveRuntimeGateway(ctx, b.db, eui)
	if err != nil || gateway == "" {
		return err
	}
	rows, err := queryZones(ctx, b.db, `SELECT vae.*, COALESCE(z.zone_uuid,'') AS zone_uuid, ac.result_detail AS command_result_detail
		FROM valve_actuation_expectations vae
		LEFT JOIN irrigation_zones z ON z.id=vae.zone_id AND z.deleted_at IS NULL
		LEFT JOIN applied_commands ac ON ac.command_id=vae.command_id
		WHERE vae.expectation_id=? AND vae.reconciliation_state='CANCELLED'`, id)
	if err != nil || len(rows) == 0 {
		return err
	}
	row := rows[0]
	p := jsvalue.Property
	nullIfEmpty := func(key string) jsvalue.Value { return zoneFallback(row.Get(key), jsvalue.Nil()) }
	archivedAt := zoneFallback(row.Get("observed_close_at"), row.Get("commanded_at"))
	payload := jsvalue.Obj(p("contract_version", jsvalue.Num(1)), p("expectation_id", jsvalue.Str(id)),
		p("device_eui", jsvalue.Str(strings.ToUpper(row.Get("device_eui").ToString()))),
		p("zone_uuid", nullIfEmpty("zone_uuid")), p("status", jsvalue.Str("CANCELLED")), p("trigger", nullIfEmpty("trigger")),
		p("commanded_at", row.Get("commanded_at")), p("observed_open_at", nullIfEmpty("observed_open_at")),
		p("observed_close_at", nullIfEmpty("observed_close_at")), p("expected_close_at", nullIfEmpty("expected_close_at")),
		p("duration_seconds", row.Get("commanded_duration_seconds")), p("estimated_gross_liters", row.Get("estimated_gross_liters")),
		p("volume_source", nullIfEmpty("volume_source")), p("cancel_reason", nullIfEmpty("cancel_reason")),
		p("command_result_detail", nullIfEmpty("command_result_detail")), p("archived_at", archivedAt))
	// The archive ID sorts the flat payload's keys before hashing, with
	// the original JSON string and number encodings.
	sorted := jsvalue.Obj(slices.Clone(payload.Fields)...)
	slices.SortFunc(sorted.Fields, func(a, b jsvalue.Field) int { return slices.Compare(a.Key, b.Key) })
	digest := sha256.Sum256([]byte(id + "\x00" + valveJSON(sorted)))
	digest[6] = digest[6]&0x0f | 0x80
	digest[8] = digest[8]&0x0f | 0x80
	event := uuid.UUID(digest[:16]).String()
	_, err = b.db.ExecContext(ctx, `INSERT INTO sync_outbox(event_uuid,aggregate_type,aggregate_key,op,payload_json,
		sync_version,occurred_at,gateway_device_eui) VALUES (?,'VALVE_ACTUATION',?,'VALVE_ACTUATION_ARCHIVED',?,0,?,?)
		ON CONFLICT(event_uuid) DO NOTHING`, event, id, valveJSON(payload), archivedAt.ToString(), gateway)
	return err
}
