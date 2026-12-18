package main

import (
	"context"
	"database/sql"
	"errors"

	"osi-edge/internal/jsvalue"
)

// Station conflicts are terminal. The ordinary ACK normalizer would turn a
// CONFLICT into a retryable response and replace a competing pending ACK.
func (c stationCommand) ackBody(d stationDecision) string {
	p, str := jsvalue.Property, jsvalue.Str
	key, event, typ := c.env.Get("aggregateKey"), c.env.Get("eventUuid"), c.env.Get("aggregateType")
	if stationEUI(key) != c.eui {
		key = jsvalue.Nil()
	}
	if event.Kind != jsvalue.String || !membershipZoneUUID.MatchString(event.MustString()) {
		event = jsvalue.Nil()
	}
	if !stationString(typ, "DEVICE") {
		typ = jsvalue.Nil()
	}
	status := "NACKED"
	if d.result == "APPLIED" {
		status = "ACKED"
	} else if d.result == "CONFLICT" {
		status = "CONFLICT"
	}
	code := storedOf(d.code).orNull()
	cleanup := (unclaimCommand{eui: c.eui}).cleanup(d.mutation, d.code)
	return rainJSON(jsvalue.Obj(p("commandId", c.env.Get("commandId")), p("status", str(status)), p("result", str(d.result)), p("appliedAt", str(valveISO(c.now))),
		p("appliedSyncVersion", jsvalue.Num(d.version)), p("duplicate", jsvalue.Bool(d.duplicate)), p("reason", code), p("detail", jsvalue.Nil()),
		p("eventUuid", event), p("commandType", str(unclaimCommandType)), p("aggregateType", typ), p("aggregateKey", key), p("effectKey", jsvalue.Nil()),
		p("gatewayDeviceEui", str(c.gateway)), p("resourceUuid", key), p("payloadHash", jsvalue.Nil()), p("reasonCode", code), p("valveCleanup", cleanup)))
}

func (c stationCommand) priorTx(ctx context.Context, tx *farmConn) (string, error) {
	var body, kind, origin, device, gateway, hash, result sql.NullString
	err := tx.QueryRowContext(ctx, `SELECT result_detail,command_type,originator,device_eui,gateway_device_eui,binding_hash,result FROM applied_commands WHERE command_id=?`, c.id).Scan(&body, &kind, &origin, &device, &gateway, &hash, &result)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	conflict := errors.New("command_id_binding_conflict")
	if kind.String != unclaimCommandType || origin.String != "cloud" || device.String != c.eui || gateway.String != c.gateway || hash.String != c.hash {
		return "", conflict
	}
	switch result.String {
	case "APPLIED", "CONFLICT", "REJECTED_PERMANENT":
	default:
		return "", conflict
	}
	ack, err := jsvalue.Parse([]byte(body.String))
	id := ack.Get("commandId")
	if err != nil || id.Kind != jsvalue.Number || id.Num != c.env.Get("commandId").Num || !stationString(ack.Get("commandType"), unclaimCommandType) || !stationString(ack.Get("result"), result.String) {
		return "", conflict
	}
	for _, key := range []string{"aggregateKey", "eventUuid"} {
		value := ack.Get(key)
		if value.Kind != jsvalue.Null && (value.Kind != jsvalue.String || !stationString(c.env.Get(key), value.MustString())) {
			return "", conflict
		}
	}
	return body.String, nil
}

func (c stationCommand) storeTx(ctx context.Context, tx *farmConn, body, result string) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO applied_commands(command_id,device_eui,command_type,effect_key,applied_at,result,result_detail,originator,binding_hash,resource_type,resource_id,gateway_device_eui)
 VALUES(?,?,?,NULL,?,?,?,'cloud',?,'DEVICE',?,?)`, c.id, c.eui, unclaimCommandType, valveISO(c.now), result, body, c.hash, c.eui, c.gateway)
	if err != nil {
		return err
	}
	stored, err := c.priorTx(ctx, tx)
	if err != nil {
		return err
	}
	if stored != body {
		return errors.New("ledger_postcondition_failed")
	}
	return nil
}

func (c stationCommand) queueTx(ctx context.Context, tx *farmConn, body string) error {
	pending := func() (int, int, error) {
		var count, matches int
		err := tx.QueryRowContext(ctx, `SELECT count(*),count(CASE WHEN payload_json=? THEN 1 END) FROM command_ack_outbox WHERE command_id=? AND delivered_at IS NULL`, body, c.id).Scan(&count, &matches)
		return count, matches, err
	}
	n, same, err := pending()
	if err != nil {
		return err
	}
	if n == 1 && same == 1 {
		return nil
	}
	if n != 0 {
		return errors.New("ack_outbox_binding_conflict")
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO command_ack_outbox(command_id,payload_json,created_at) VALUES(?,?,?)`, c.id, body, valveISO(c.now)); err != nil {
		return err
	}
	n, same, err = pending()
	if err != nil {
		return err
	}
	if n != 1 || same != 1 {
		return errors.New("ack_outbox_postcondition_failed")
	}
	return nil
}
