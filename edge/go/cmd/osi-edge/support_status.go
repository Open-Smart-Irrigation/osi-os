package main

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"time"

	"osi-edge/internal/jsdate"
	"osi-edge/internal/jsvalue"
)

// Explicit handoff from the workStatus branch of a disposable poll.
// The recorder replaces the downstream ACK queue node.
type supportStatusAdapter struct {
	gateway string
	now     func() time.Time
	record  func(jsvalue.Value)
}

const supportAppliedReason = "work_request_status_applied"

func (b *backend) applySupportStatus(ctx context.Context, cmd jsvalue.Value, a supportStatusAdapter) (err error) {
	if a.now == nil || a.record == nil {
		return errors.New("missing support status adapter")
	}
	defer jsvalue.CatchConversion(&err)
	if cmd.Kind == jsvalue.String {
		cmd, err = jsvalue.Parse([]byte(cmd.MustString()))
		if err != nil {
			return err
		}
	}
	get, p, str := cmd.Get, jsvalue.Property, jsvalue.Str
	id := get("commandId")
	if id.Kind == jsvalue.Null || id.Kind == jsvalue.Undefined {
		id = get("command_id").OrEmpty()
	}
	commandID := jsvalue.Trim(id.MustString())
	request := jsvalue.Trim(commandFirst(get("request_id"), get("requestId")).OrEmpty().MustString())
	now := jsdate.ISOString(a.now())
	statusAt := jsvalue.Trim(commandFirst(get("updated_at"), get("updatedAt"), str(now)).MustString())
	if statusAt == "" {
		statusAt = now
	}
	gateway := upperTrim(a.gateway)
	if gateway == "" {
		gateway = "UNKNOWN"
	}
	version := get("appliedSyncVersion")
	if version.Kind == jsvalue.Undefined {
		version = jsvalue.Nil()
	}
	effect := commandFirst(get("effectKey"), get("effect_key"))
	ack := func(result, reason, at string) jsvalue.Value {
		payload := jsvalue.Obj(
			p("commandId", commandFirst(str(commandID))), p("eventUuid", commandFirst(get("eventUuid"))),
			p("aggregateType", commandFirst(get("aggregateType"), str("WORK_REQUEST"))),
			p("aggregateKey", commandFirst(get("aggregateKey"), str(request))),
			p("result", str(result)), p("status", str(result)), p("reason", commandFirst(str(reason))),
			p("commandType", str("WORK_REQUEST_STATUS")), p("appliedSyncVersion", version),
			p("gatewayDeviceEui", str(gateway)), p("effectKey", effect), p("timestamp", commandFirst(str(at), str(now))))
		return jsvalue.Obj(p("topic", str("devices/"+gateway+"/command_ack")), p("payload", payload), p("qos", jsvalue.Num(1)))
	}
	if request == "" || jsvalue.Trim(get("status").OrEmpty().MustString()) == "" {
		a.record(ack("REJECTED_PERMANENT", "missing_request_id_or_status", now))
		return nil
	}
	message, err := func() (out jsvalue.Value, err error) {
		b.writes.Lock()
		defer b.writes.Unlock()
		defer jsvalue.CatchConversion(&err)
		// The exclusive gate keeps account changes out until both writes end.
		if e := checkCommandPeer(ctx, b.db); e != nil {
			return jsvalue.Value{}, e
		}
		if commandID != "" {
			var applied sql.NullString
			e := b.db.QueryRowContext(ctx, "SELECT applied_at FROM applied_commands WHERE command_id = ?", commandID).Scan(&applied)
			if e == nil {
				return ack("APPLIED", supportAppliedReason, applied.String), nil
			}
			if !errors.Is(e, sql.ErrNoRows) {
				return jsvalue.Value{}, e
			}
		}
		// The flow commits this UPDATE independently. A failed marker insert
		// leaves visible status and permits the next attempt to update it again.
		res, e := b.db.ExecContext(ctx, `UPDATE improvement_requests SET cloud_status = ?, cloud_reason = ?, cloud_human_message = ?, released_version = ?, last_status_at = ?, updated_at = ? WHERE request_uuid = ?`,
			supportBounded(get("status"), 64).MustString(),
			rainArg(commandFirst(supportBounded(get("reason"), 240))),
			rainArg(commandFirst(supportBounded(commandFirst(get("human_message"), get("humanMessage")), 1000))),
			rainArg(commandFirst(supportBounded(commandFirst(get("released_version"), get("releasedVersion")), 80))),
			statusAt, now, request)
		if e != nil {
			return jsvalue.Value{}, e
		}
		n, e := res.RowsAffected()
		if e != nil {
			return jsvalue.Value{}, e
		}
		if n == 0 {
			return ack("REJECTED_PERMANENT", "request_not_found", now), nil
		}
		if commandID != "" {
			numeric := str(commandID)
			if number, parseErr := strconv.ParseUint(commandID, 10, 53); parseErr == nil && number > 0 {
				numeric = jsvalue.Num(float64(number))
			}
			detail := jsvalue.Obj(p("commandId", numeric), p("status", str("ACKED")), p("result", str("APPLIED")),
				p("appliedAt", str(now)), p("appliedSyncVersion", version), p("duplicate", jsvalue.Bool(false)),
				p("reason", str(supportAppliedReason)), p("detail", str(supportAppliedReason)))
			_, e = b.db.ExecContext(ctx, `INSERT INTO applied_commands (command_id,device_eui,command_type,effect_key,applied_at,result,originator,result_detail)
VALUES (?,?,'WORK_REQUEST_STATUS',?,?,'APPLIED','edge',?) ON CONFLICT(command_id) DO NOTHING`, commandID, gateway, rainArg(effect), now, rainJSON(detail))
			if e != nil {
				return jsvalue.Value{}, e
			}
		}
		return ack("APPLIED", supportAppliedReason, now), nil
	}()
	if errors.Is(err, errCommandPeerChanged) {
		return err
	}
	if err != nil {
		message = ack("FAILED_RETRYABLE", zoneDBMessage(err), now)
	}
	a.record(message)
	return nil
}
