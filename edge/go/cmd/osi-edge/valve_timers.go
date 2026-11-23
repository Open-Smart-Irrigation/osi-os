package main

import (
	"context"
	"errors"
	"time"
)

func init() {
	registerTimer("valve-once-tick", (*backend).valveOnceTick)
	registerTimer("valve-clock-tick", (*backend).valveClockTick)
}

func (b *backend) valveOnceTick(ctx context.Context) error {
	valveWriter.Lock()
	defer valveWriter.Unlock()
	_, err := b.db.ExecContext(ctx, `UPDATE valve_once_dispatch_intents SET state='UNKNOWN', updated_at=datetime('now')
		WHERE state='ATTEMPTED' AND attempted_at IS NOT NULL AND julianday(attempted_at)<julianday('now','-1 second')`)
	if err != nil {
		return err
	}
	var due bool
	err = b.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM valve_schedules s JOIN devices d ON d.deveui=s.device_eui
		LEFT JOIN valve_once_dispatch_intents i ON i.schedule_uuid=s.schedule_uuid
		WHERE s.kind='ONCE' AND s.once_state='PENDING' AND s.enabled=1 AND s.deleted_at IS NULL AND d.deleted_at IS NULL
		AND (s.fire_at<=? OR i.state IN ('PENDING','UNKNOWN','ATTEMPTED','SENT')))`, valveISO(time.Now())).Scan(&due)
	if err == nil && due {
		return errors.New("dispatch of a due one-time schedule is outside this spike")
	}
	return err
}

func (b *backend) valveClockTick(ctx context.Context) error {
	valveWriter.Lock()
	defer valveWriter.Unlock()
	now := time.Now()
	_, err := b.db.ExecContext(ctx, `UPDATE valve_schedule_pushes SET state='FAILED',
		error=CASE WHEN purpose IN ('WEEKDAY_PLAN','DAYMASK_PLAN','SCHEDULER_STATUS') THEN 'stale_unconfirmed' ELSE 'no_ack_24h' END
		WHERE state='QUEUED' AND datetime(queued_at)<datetime(?)`, valveISO(now.Add(-24*time.Hour)))
	if err != nil {
		return err
	}
	var scheduled bool
	err = b.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM devices d JOIN valve_schedules s ON s.device_eui=d.deveui
		WHERE d.type_id='STREGA_VALVE' AND d.deleted_at IS NULL AND s.deleted_at IS NULL)`).Scan(&scheduled)
	if err == nil && scheduled {
		return errors.New("clock sync and plan pushes for scheduled valves are outside this spike")
	}
	return err
}
