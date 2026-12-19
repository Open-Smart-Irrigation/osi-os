package main

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"osi-edge/internal/jsvalue"
)

// Already mapped by the trusted caller. No wire flag can select this path.
type stationUnclaim struct {
	eui, gateway  string
	expectedOwner sql.NullInt64
	target        float64
	now           time.Time
}

type stationDecision struct {
	hold, result, code string
	version            float64
	duplicate          bool
	mutation           jsvalue.Value
}

// The disposable caller owns the writers and SQLite transaction. Holds and
// conflicts are read-only. Any error requires rollback of the whole operation.
func (u stationUnclaim) applyTx(ctx context.Context, tx *farmConn, held map[string]struct{}) (stationDecision, error) {
	var out stationDecision
	if !hex16.MatchString(u.eui) || !hex16.MatchString(u.gateway) || u.target <= 0 || !deliveryInteger(jsvalue.Num(u.target)) {
		return out, errors.New("invalid mapped station unclaim")
	}
	if check, err := u.linkTx(ctx, tx); err != nil || check.hold != "" {
		return check, err
	}
	return u.decideTx(ctx, tx, held, "")
}

func (u stationUnclaim) linkTx(ctx context.Context, tx *farmConn) (stationDecision, error) {
	var out stationDecision
	var linked, link storedValue
	err := tx.QueryRowContext(ctx, "SELECT linked,gateway_device_eui FROM sync_link_state WHERE peer_node='cloud'").Scan(&linked, &link)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return out, err
	}
	if linked.number() != 1 {
		return stationDecision{hold: "link_inactive"}, nil
	}
	if gw := upperTrim(link.orString("")); gw != "" && gw != u.gateway {
		return stationDecision{hold: "link_gateway_transition"}, nil
	}
	if err := membershipLinkFence(ctx, tx); err != nil {
		var refusal *scheduleError
		if errors.As(err, &refusal) && refusal.code == "link_in_progress" {
			return stationDecision{hold: refusal.code}, nil
		}
		return out, err
	}
	return out, nil
}

func (u stationUnclaim) decideTx(ctx context.Context, tx *farmConn, held map[string]struct{}, invalid string) (stationDecision, error) {
	var out stationDecision
	device, err := liveUnclaimDevice(ctx, tx, u.eui)
	if err != nil {
		return out, err
	}
	if jsvalue.Upper(device.Get("type_id").OrEmpty().MustString()) != membershipWeatherStation {
		return stationDecision{hold: "type_changed_or_missing"}, nil
	}
	current, err := weatherPairVersion(device.Get("sync_version").MustNumber())
	if err != nil {
		return stationDecision{result: "REJECTED_PERMANENT", code: "invalid_version"}, nil
	}
	if invalid != "" {
		return stationDecision{result: "REJECTED_PERMANENT", code: invalid, version: current}, nil
	}
	id := device.Get("deveui").MustString()
	zones, err := queryZones(ctx, tx, `SELECT z.gateway_device_eui FROM weather_station_zones w LEFT JOIN irrigation_zones z ON z.id=w.zone_id WHERE w.deveui=? ORDER BY w.zone_id`, id)
	if err != nil {
		return out, err
	}
	conflict := func(code string) (stationDecision, error) {
		return stationDecision{result: "CONFLICT", code: code, version: current}, nil
	}
	binding := func(row jsvalue.Value, code string) string {
		gateway, err := weatherPairGateway(storedOfJS(row.Get("gateway_device_eui")))
		if err != nil {
			return "invalid_gateway_binding"
		}
		if gateway != "" && gateway != u.gateway {
			return code
		}
		return ""
	}
	if code := binding(device, "device_gateway_mismatch"); code != "" {
		return conflict(code)
	}
	for _, zone := range zones {
		if code := binding(zone, "zone_gateway_mismatch"); code != "" {
			return conflict(code)
		}
	}
	owner := device.Get("user_id")
	attached := len(zones) > 0 || device.Get("irrigation_zone_id").Kind != jsvalue.Null
	switch {
	case u.target < current:
		return conflict("stale_sync_version")
	case u.target == current:
		if owner.Kind != jsvalue.Null || attached {
			return conflict("equal_version_postcondition_failed")
		}
		return stationDecision{result: "APPLIED", version: current, duplicate: true}, nil
	case current >= membershipMaxSafeInteger || u.target != current+1:
		return conflict("version_gap")
	case owner.Kind == jsvalue.Null:
		if attached {
			return conflict("orphaned_weather_links")
		}
		return conflict("version_gap")
	case !u.expectedOwner.Valid || float64(u.expectedOwner.Int64) != owner.MustNumber():
		return conflict("stale_device_state")
	}
	var start int64
	if err := tx.QueryRowContext(ctx, "SELECT COALESCE(MAX(rowid),0) FROM sync_outbox").Scan(&start); err != nil {
		return out, err
	}
	mutation, err := mutateUnclaimTx(ctx, tx, device, jsvalue.Str(u.gateway), u.target, u.now, held, true)
	if err != nil {
		return out, err
	}
	after := mutation.Get("device")
	var left int
	if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM weather_station_zones WHERE deveui=?", id).Scan(&left); err != nil {
		return out, err
	}
	if left != 0 || after.Get("user_id").Kind != jsvalue.Null || after.Get("irrigation_zone_id").Kind != jsvalue.Null || after.Get("sync_version").MustNumber() != u.target || after.Get("gateway_device_eui").MustString() != u.gateway {
		return out, errors.New("unclaim_postcondition_failed")
	}
	events, err := queryZones(ctx, tx, `SELECT op,payload_json FROM sync_outbox WHERE rowid>? AND aggregate_key=? AND op IN ('WEATHER_STATION_ZONES_REPLACED','DEVICE_UNCLAIMED') ORDER BY rowid`, start, id)
	if err != nil {
		return out, err
	}
	valid := len(events) == 1 && events[0].Get("op").MustString() == "DEVICE_UNCLAIMED"
	if len(zones) > 0 {
		valid = len(events) == 2 && events[0].Get("op").MustString() == "WEATHER_STATION_ZONES_REPLACED" && events[1].Get("op").MustString() == "DEVICE_UNCLAIMED"
		if valid {
			payload, e := jsvalue.Parse([]byte(events[0].Get("payload_json").MustString()))
			ids := payload.Get("zone_uuids")
			valid = e == nil && ids.Kind == jsvalue.Array && len(ids.List) == 0
		}
	}
	if !valid {
		return out, errors.New("unclaim_outbox_postcondition_failed")
	}
	return stationDecision{result: "APPLIED", version: u.target, mutation: mutation}, nil
}

// The weather trigger needs a bound station. Emit the empty set while the
// station is still claimed, before the shared device UPDATE clears its owner.
func clearStationLinksTx(ctx context.Context, tx *farmConn, id, gateway, at string) error {
	if _, err := tx.ExecContext(ctx, `UPDATE devices SET gateway_device_eui=? WHERE deveui=? AND deleted_at IS NULL AND (gateway_device_eui IS NULL OR trim(gateway_device_eui)='')`, gateway, id); err != nil {
		return err
	}
	var bound storedValue
	if err := tx.QueryRowContext(ctx, "SELECT gateway_device_eui FROM devices WHERE deveui=?", id).Scan(&bound); err != nil {
		return err
	}
	if upperTrim(bound.orString("")) != gateway {
		return errors.New("gateway_postcondition_failed")
	}
	var state storedValue
	err := tx.QueryRowContext(ctx, `SELECT s.sync_version FROM weather_station_zones w LEFT JOIN weather_station_zone_state s ON s.deveui=w.deveui WHERE w.deveui=? LIMIT 1`, id).Scan(&state)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	next, err := weatherPairNext(state.number())
	if err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, "DELETE FROM weather_station_zones WHERE deveui=?", id); err != nil {
		return err
	}
	if state.notNull() {
		_, err = tx.ExecContext(ctx, `UPDATE weather_station_zone_state SET sync_version=?,last_applied_at=NULL,updated_at=? WHERE deveui=? AND sync_version=?`, next, at, id, state.arg())
	} else {
		// The seed trigger promotes a new zero version to one.
		_, err = tx.ExecContext(ctx, `INSERT INTO weather_station_zone_state(deveui,sync_version,last_applied_at,updated_at) VALUES (?,0,NULL,?)`, id, at)
	}
	if err != nil {
		return err
	}
	var version storedValue
	var left int
	if err = tx.QueryRowContext(ctx, "SELECT sync_version,(SELECT count(*) FROM weather_station_zones WHERE deveui=?) FROM weather_station_zone_state WHERE deveui=?", id, id).Scan(&version, &left); err != nil {
		return err
	}
	if left != 0 || version.number() != next {
		return errors.New("weather_postcondition_failed")
	}
	return nil
}
