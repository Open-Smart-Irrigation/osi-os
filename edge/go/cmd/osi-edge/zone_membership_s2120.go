package main

// lifecycle.js detachS2120WeatherPairTx: a weather station leaves one zone's
// (station, zone) pair, and its primary zone only when that is the same zone.
// The pair's versioned outbox event is checked before the transaction commits.

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"os"
	"regexp"
	"slices"

	"osi-edge/internal/jsvalue"
)

var membershipZoneUUID = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

const membershipMaxSafeInteger = float64(1<<53 - 1)

func weatherPairRefusal(status int, code, text string) error {
	return scheduleRefusal(status, code, code+": "+text)
}

func weatherPairVersion(n float64) (float64, error) {
	if n != math.Trunc(n) || n < 0 || n > membershipMaxSafeInteger {
		return 0, weatherPairRefusal(409, "invalid_version", "a stored sync version is not a safe non-negative integer")
	}
	return n, nil
}

func weatherPairNext(n float64) (float64, error) {
	current, err := weatherPairVersion(n)
	if err != nil {
		return 0, err
	}
	if current >= membershipMaxSafeInteger {
		return 0, weatherPairRefusal(409, "version_overflow", "the sync version cannot advance")
	}
	return current + 1, nil
}

// weatherPairGateway is a stored gateway binding: empty when absent.
func weatherPairGateway(value storedValue) (string, error) {
	if !value.notNull() || jsvalue.Trim(value.jsString()) == "" {
		return "", nil
	}
	eui := upperTrim(value.jsString())
	if !hex16.MatchString(eui) {
		return "", weatherPairRefusal(409, "invalid_gateway_binding", "a stored gateway binding is not a 16-hex EUI")
	}
	return eui, nil
}

// weatherPairGatewayContext checks that the station and zone belong to this
// gateway. It reports whether the gateway is linked, its trusted identity and
// the station's own binding.
func weatherPairGatewayContext(ctx context.Context, tx *farmConn, device membershipDevice,
	zoneGateway storedValue) (linked bool, runtime, bound string, err error) {
	var linkedValue, linkValue storedValue
	err = tx.QueryRowContext(ctx, "SELECT linked, gateway_device_eui FROM sync_link_state WHERE peer_node='cloud'").
		Scan(&linkedValue, &linkValue)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, "", "", err
	}
	linked = err == nil && linkedValue.number() == 1
	if runtime = upperTrim(os.Getenv("DEVICE_EUI")); !hex16.MatchString(runtime) {
		runtime = ""
	}
	if linked && runtime == "" {
		return false, "", "", weatherPairRefusal(503, "runtime_gateway_unavailable", "the trusted gateway identity is unavailable")
	}
	link, err := weatherPairGateway(linkValue)
	if err != nil {
		return false, "", "", err
	}
	if linked && link != "" && link != runtime {
		return false, "", "", weatherPairRefusal(503, "link_gateway_transition", "the gateway identity is changing")
	}
	bound, err = weatherPairGateway(device.gateway)
	if err != nil {
		return false, "", "", err
	}
	if bound != "" && runtime != "" && bound != runtime {
		return false, "", "", weatherPairRefusal(409, "device_gateway_mismatch", "the station belongs to another gateway")
	}
	zone, err := weatherPairGateway(zoneGateway)
	if err != nil {
		return false, "", "", err
	}
	if zone != "" && ((runtime != "" && zone != runtime) || (runtime == "" && bound != "" && bound != zone)) {
		return false, "", "", weatherPairRefusal(409, "zone_gateway_mismatch", "the zone belongs to another gateway")
	}
	return linked, runtime, bound, nil
}

func detachZoneWeatherPair(ctx context.Context, tx *farmConn, change zoneMembership, current membershipDevice,
	states map[int64]*membershipZone, at string) ([]membershipRetirement, jsvalue.Value, error) {
	var none jsvalue.Value
	fail := func(err error) ([]membershipRetirement, jsvalue.Value, error) { return nil, none, err }
	deveui := current.deveui.jsString()
	if jsvalue.Upper(current.typeID.orString("")) != membershipWeatherStation {
		return fail(weatherPairRefusal(404, "device_not_found", "the device is not a weather station"))
	}
	zoneID := change.zoneID
	if zoneID != math.Trunc(zoneID) || zoneID <= 0 || zoneID > membershipMaxSafeInteger {
		return fail(weatherPairRefusal(400, "invalid_zone_id", "the zone id must be a positive integer"))
	}
	var zoneUUID, zoneGateway storedValue
	err := tx.QueryRowContext(ctx, "SELECT zone_uuid, gateway_device_eui FROM irrigation_zones WHERE id=? AND deleted_at IS NULL",
		zoneID).Scan(&zoneUUID, &zoneGateway)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && !membershipZoneUUID.MatchString(zoneUUID.orString(""))) {
		return fail(weatherPairRefusal(404, "zone_not_found", "the zone does not exist"))
	}
	if err != nil {
		return fail(err)
	}
	var pairs int64
	if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM weather_station_zones WHERE deveui=? AND zone_id=?",
		deveui, zoneID).Scan(&pairs); err != nil {
		return fail(err)
	}
	pair := pairs != 0
	primary := current.zone.notNull() && current.zone.number() == zoneID
	if !pair && !primary {
		return fail(weatherPairRefusal(404, "device_not_found", "the station is not assigned to this zone"))
	}
	linked, runtime, bound, err := weatherPairGatewayContext(ctx, tx, current, zoneGateway)
	if err != nil {
		return fail(err)
	}
	oldVersion, err := weatherPairVersion(current.version.number())
	if err != nil {
		return fail(err)
	}
	var stored storedValue
	err = tx.QueryRowContext(ctx, "SELECT sync_version FROM weather_station_zone_state WHERE deveui=?", deveui).Scan(&stored)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return fail(err)
	}
	hasState := err == nil
	if hasState {
		if _, err := weatherPairVersion(stored.number()); err != nil {
			return fail(err)
		}
	}
	if linked && bound == "" {
		if _, err := tx.ExecContext(ctx, `UPDATE devices SET gateway_device_eui=? WHERE deveui=?
			AND (gateway_device_eui IS NULL OR trim(gateway_device_eui)='') AND deleted_at IS NULL`, runtime, deveui); err != nil {
			return fail(err)
		}
		var written storedValue
		if err := tx.QueryRowContext(ctx, "SELECT gateway_device_eui FROM devices WHERE deveui=?", deveui).Scan(&written); err != nil {
			return fail(err)
		}
		if upperTrim(written.orString("")) != runtime {
			return fail(weatherPairRefusal(500, "gateway_postcondition_failed", "the station gateway binding did not persist"))
		}
	}

	// The station leaves the selected zone, so only that zone's policy changes.
	var retired []membershipRetirement
	var policyID jsvalue.Value
	if selected := states[int64(zoneID)]; selected.policyAffected(jsvalue.Upper(deveui)) {
		policyID = selected.policy.Get("policy_uuid")
		if err := pauseMembershipPolicy(ctx, tx, policyID.MustString(), "source_removed", at); err != nil {
			return fail(err)
		}
		retired = groupMembershipRetirements(selected.policySchedules(""))
	}

	var start int64
	if err := tx.QueryRowContext(ctx, "SELECT COALESCE(MAX(rowid),0) FROM sync_outbox").Scan(&start); err != nil {
		return fail(err)
	}
	if pair {
		if _, err := tx.ExecContext(ctx, "DELETE FROM weather_station_zones WHERE deveui=? AND zone_id=?", deveui, zoneID); err != nil {
			return fail(err)
		}
	}
	deviceVersion := oldVersion
	if primary {
		if deviceVersion, err = weatherPairNext(oldVersion); err != nil {
			return fail(err)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE devices SET irrigation_zone_id=NULL,sync_version=?,updated_at=?
			WHERE deveui=? AND COALESCE(sync_version,0)=? AND irrigation_zone_id=? AND deleted_at IS NULL`,
			deviceVersion, at, deveui, oldVersion, zoneID); err != nil {
			return fail(err)
		}
	}
	weatherVersion := 0.0
	switch {
	case pair && !hasState:
		// The insert trigger advances 0 to 1, which emits the set event.
		weatherVersion = 1
		_, err = tx.ExecContext(ctx, `INSERT INTO weather_station_zone_state(deveui,sync_version,last_applied_at,updated_at)
			VALUES (?,0,NULL,?)`, deveui, at)
	case pair:
		if weatherVersion, err = weatherPairNext(stored.number()); err != nil {
			return fail(err)
		}
		_, err = tx.ExecContext(ctx, `UPDATE weather_station_zone_state SET sync_version=?,last_applied_at=NULL,updated_at=?
			WHERE deveui=? AND sync_version=?`, weatherVersion, at, deveui, stored.arg())
	case hasState:
		weatherVersion, err = stored.number(), nil
	default:
		err = nil
	}
	if err != nil {
		return fail(err)
	}

	var version, zone storedValue
	err = tx.QueryRowContext(ctx, "SELECT sync_version,irrigation_zone_id FROM devices WHERE deveui=? AND deleted_at IS NULL",
		deveui).Scan(&version, &zone)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return fail(err)
	}
	gone := err != nil
	var still int64
	if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM weather_station_zones WHERE deveui=? AND zone_id=?",
		deveui, zoneID).Scan(&still); err != nil {
		return fail(err)
	}
	var after storedValue
	err = tx.QueryRowContext(ctx, "SELECT sync_version FROM weather_station_zone_state WHERE deveui=?", deveui).Scan(&after)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return fail(err)
	}
	zoneKept := !zone.notNull()
	if !primary {
		zoneKept = zone.notNull() == current.zone.notNull() && zone.number() == current.zone.number()
	}
	if gone || version.number() != deviceVersion || still != 0 || !zoneKept || after.number() != weatherVersion {
		return fail(weatherPairRefusal(500, "detach_postcondition_failed", "the selected weather pair detach did not persist"))
	}

	remaining, err := queryZones(ctx, tx, `SELECT iz.zone_uuid FROM weather_station_zones wsz
		JOIN irrigation_zones iz ON iz.id=wsz.zone_id WHERE wsz.deveui=? AND iz.deleted_at IS NULL ORDER BY iz.zone_uuid`, deveui)
	if err != nil {
		return fail(err)
	}
	events, err := queryZones(ctx, tx, `SELECT payload_json FROM sync_outbox
		WHERE rowid>? AND aggregate_key=? AND op='WEATHER_STATION_ZONES_REPLACED' ORDER BY rowid`, start, deveui)
	if err != nil {
		return fail(err)
	}
	expected := 0
	if pair && linked {
		expected = 1
	}
	if len(events) != expected {
		return fail(weatherPairRefusal(500, "weather_outbox_postcondition_failed", "the weather set event count is wrong"))
	}
	if expected == 1 {
		payload, err := jsvalue.Parse([]byte(events[0].Get("payload_json").MustString()))
		if err != nil {
			return fail(err)
		}
		listed := payload.Get("zone_uuids")
		if listed.Kind != jsvalue.Array || !slices.EqualFunc(listed.List, remaining, func(uuid, row jsvalue.Value) bool {
			return uuid.MustString() == row.Get("zone_uuid").MustString()
		}) {
			return fail(weatherPairRefusal(500, "weather_set_postcondition_failed", "the weather set event does not list the remaining zones"))
		}
	}
	return retired, policyID, nil
}
