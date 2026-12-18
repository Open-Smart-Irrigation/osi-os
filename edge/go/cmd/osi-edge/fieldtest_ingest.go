package main

// Field tester storage: the flows' "Build FT SQL" (48273b576d5b1b93) and its
// two sqlite nodes. Storage only: the tab's cs34 reply (field_tester_service to
// mqtt out) is not ported, so nothing is published.
//
// As in the flows, every uplink with an event id, a time, a DevEUI and a
// payload is stored, whatever the device. The flows ship the "Field testing"
// tab disabled.

import (
	"context"
	"encoding/hex"
	"fmt"

	"osi-edge/internal/ingest"
	"osi-edge/internal/jsvalue"
)

// The flows' plain INSERT fails on a repeated event id while the rxinfo inserts
// of the same message still run, which adds receivers heard late.
const fieldTestUplinkSQL = `INSERT INTO field_tester_uplinks (
	deduplication_id, ts, tenant_id, application_id, application_name,
	device_profile_id, device_profile_name, device_name, dev_eui, dev_addr,
	adr, dr, f_cnt, f_port, confirmed,
	region, frequency_hz, bandwidth_hz, spreading_factor, code_rate,
	payload_b64, payload_hex,
	latitude, longitude, altitude_m, hdop, sats, accuracy_m,
	decode_ok, decode_error
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(deduplication_id) DO NOTHING`

const fieldTestRxSQL = `INSERT OR IGNORE INTO field_tester_rxinfo (
	deduplication_id, gateway_id, uplink_id_num, ns_time,
	rssi_dbm, snr_db, channel, crc_status, context_b64
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`

// The history lane calls this handler serially in broker arrival order.
type fieldTestIngest struct{}

func (f *fieldTestIngest) handle(b *backend, ctx context.Context, uplink ingest.Uplink) (err error) {
	defer jsvalue.CatchConversion(&err)
	event, err := jsvalue.Parse(uplink.Payload)
	if err == nil && event.Kind == jsvalue.String {
		event, err = jsvalue.Parse([]byte(event.MustString()))
	}
	if err != nil {
		return fmt.Errorf("parse uplink: %w", err)
	}
	row, receivers := fieldTestParams(event)
	if row == nil {
		return nil
	}
	b.writes.RLock()
	defer b.writes.RUnlock()
	err = b.db.withImmediateTx(ctx, func(tx *farmConn) error {
		if _, err := tx.ExecContext(ctx, fieldTestUplinkSQL, row...); err != nil {
			return err
		}
		for _, receiver := range receivers {
			if _, err := tx.ExecContext(ctx, fieldTestRxSQL, receiver...); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("field tester rolled back: %w", err)
	}
	return nil
}

// fieldTestParams returns the uplink row and one row per receiver, or no row
// when a required column would be empty.
func fieldTestParams(event jsvalue.Value) (row []any, receivers [][]any) {
	info := event.Get("deviceInfo")
	// truthy is `value || null`, number is a typeof number check.
	truthy := func(values ...jsvalue.Value) any {
		for _, value := range values {
			if value.Truthy() {
				return chameleonResponseArg(value)
			}
		}
		return nil
	}
	number := func(value jsvalue.Value) any {
		if value.Kind != jsvalue.Number {
			return nil
		}
		return chameleonResponseArg(value)
	}
	isTrue := func(value jsvalue.Value) int {
		if value.Kind == jsvalue.Boolean && value.Bool {
			return 1
		}
		return 0
	}

	id := truthy(event.Get("deduplicationId"), event.Get("deduplication_id"))
	stamp := truthy(event.Get("time"))
	eui := truthy(info.Get("devEui"), event.Get("devEui"))
	data := event.Get("data")
	if id == nil || stamp == nil || eui == nil || data.Kind != jsvalue.String || !data.Truthy() {
		return nil, nil
	}
	payload := loRainBase64(data.MustString())
	tx := event.Get("txInfo")
	lora := tx.Get("modulation").Get("lora")

	gps := [6]any{} // latitude, longitude, altitude_m, hdop, sats, accuracy_m
	var decodeOK, decodeError any
	if port := event.Get("fPort"); port.Kind == jsvalue.Number && port.Num == 1 {
		if len(payload) < 10 {
			decodeOK, decodeError = 0, fmt.Sprintf("Payload too short (%d bytes)", len(payload))
		} else {
			// No quality gate here, unlike the radio capture.
			fix := radioCaptureTesterFix(payload)
			gps = [6]any{fix.latitude, fix.longitude, fix.altitude, fix.hdop, fix.satellites, fix.accuracy}
			decodeOK = 1
		}
	}

	row = []any{
		id, stamp,
		truthy(info.Get("tenantId")), truthy(info.Get("applicationId")), truthy(info.Get("applicationName")),
		truthy(info.Get("deviceProfileId")), truthy(info.Get("deviceProfileName")),
		truthy(info.Get("deviceName")), eui, truthy(event.Get("devAddr")),
		isTrue(event.Get("adr")), number(event.Get("dr")), number(event.Get("fCnt")), number(event.Get("fPort")), isTrue(event.Get("confirmed")),
		truthy(tx.Get("regionConfigId")), number(tx.Get("frequency")), number(lora.Get("bandwidth")), number(lora.Get("spreadingFactor")), truthy(lora.Get("codeRate")),
		data.MustString(), hex.EncodeToString(payload),
		gps[0], gps[1], gps[2], gps[3], gps[4], gps[5],
		decodeOK, decodeError,
	}

	list := event.Get("rxInfo")
	if list.Kind != jsvalue.Array {
		return row, nil
	}
	for _, rx := range list.List {
		gateway := rx.Get("gatewayId")
		if !gateway.Truthy() {
			continue
		}
		receivers = append(receivers, []any{
			id, chameleonResponseArg(gateway), number(rx.Get("uplinkId")), truthy(rx.Get("nsTime")),
			number(rx.Get("rssi")), number(rx.Get("snr")), number(rx.Get("channel")),
			truthy(rx.Get("crcStatus")), truthy(rx.Get("context")),
		})
	}
	return row, receivers
}
