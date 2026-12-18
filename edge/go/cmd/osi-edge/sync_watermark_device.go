package main

import (
	"context"
	"errors"
	"slices"

	"osi-edge/internal/jsvalue"
)

func (c localDelivery) wmNormalize(ctx context.Context, tx *farmConn) (string, error) {
	w := c.wm
	v := c.payload.Get("values")
	switch c.kind {
	case wmDelete:
		w.intent = v
		if v.Kind != jsvalue.Object {
			w.intent = jsvalue.Obj()
		}
	case wmSet:
		var ok bool
		w.intent, ok = wmCalibrationInput(v)
		if !ok {
			return "invalid_calibration", nil
		}
	case wmChameleon:
		enabled := v.Get("chameleon_enabled")
		if enabled.Kind != jsvalue.String && enabled.Kind != jsvalue.Number && enabled.Kind != jsvalue.Boolean {
			return "invalid_values", nil
		}
		var on bool
		switch enabled.MustString() {
		case "true", "1":
			on = true
		case "false", "0":
		default:
			return "invalid_values", nil
		}
		w.intent = jsvalue.Obj(jsvalue.Property("chameleon_enabled", jsvalue.Bool(on)))
	case wmDepths:
		const depths = "soil_moisture_probe_depths_json"
		const configured = "soil_moisture_probe_depths_configured"
		raw := v.Get(depths)
		if raw.Kind != jsvalue.Object || !v.Get(configured).Bool {
			return "invalid_values", nil
		}
		// Validate paired channels before normalization drops null or zero.
		row, err := rainRow(ctx, tx, "SELECT type_id FROM devices WHERE deveui=?", w.device)
		if err != nil {
			return "", err
		}
		if row.Get("type_id").MustString() == "DRAGINO_SDI12" && !deviceSoilTensiomarkDepths(raw) {
			return "invalid_values", nil
		}
		out := jsvalue.Obj()
		for _, f := range raw.Fields {
			key := jsvalue.Lower(jsvalue.Trim((jsvalue.Value{Kind: jsvalue.String, Text: f.Key}).MustString()))
			if key == "" {
				return "invalid_values", nil
			}
			n := f.Value
			if n.Kind == jsvalue.Null || n.Kind == jsvalue.Number && n.Num == 0 {
				continue
			}
			if !deliveryInteger(n) || n.Num < 1 || n.Num > 1000 {
				return "invalid_values", nil
			}
			if key != "__proto__" {
				out.Set(jsvalue.Property(key, n))
			}
		}
		slices.SortFunc(out.Fields, func(a, b jsvalue.Field) int { return slices.Compare(a.Key, b.Key) })
		w.intent = jsvalue.Obj(jsvalue.Property(depths, out), jsvalue.Property(configured, jsvalue.Bool(true)))
	}
	return "", nil
}

func (c localDelivery) wmApply(ctx context.Context, tx *farmConn) (string, error) {
	w := c.wm
	row, found, err := networkWriteRow(ctx, tx, `SELECT d.*, z.id AS zone_id,z.user_id AS zone_owner,z.gateway_device_eui AS zone_gateway,z.deleted_at AS zone_deleted,
 EXISTS(SELECT 1 FROM user_zone_assignments a WHERE a.user_uuid=? AND a.zone_uuid=z.zone_uuid AND a.deleted_at IS NULL) AS granted
 FROM devices d LEFT JOIN irrigation_zones z ON z.id=d.irrigation_zone_id
 WHERE upper(d.deveui)=? AND d.deleted_at IS NULL`, w.actor, w.device)
	if err != nil {
		return "", err
	}
	if !found {
		return "device_not_found", nil
	}
	if jsvalue.Upper(row.Get("gateway_device_eui").MustString()) != c.gateway {
		return "binding_mismatch", nil
	}
	typ := row.Get("type_id").MustString()
	tensio := typ == "DRAGINO_SDI12" && row.Get("sdi12_probe_profile").MustString() == "TENSIOMARK"
	if typ != "DRAGINO_LSN50" && !(c.kind == wmDepths && (tensio || typ == "KIWI_SENSOR" || typ == "TEKTELIC_CLOVER")) {
		return "unsupported_device_type", nil
	}
	actor, ok, err := networkWriteRow(ctx, tx, "SELECT id,role,disabled_at FROM users WHERE user_uuid=?", w.actor)
	if err != nil {
		return "", err
	}
	if !ok || actor.Get("disabled_at").Truthy() {
		return "actor_missing_or_disabled", nil
	}
	id := actor.Get("id").Num
	owner := row.Get("user_id").Num == id
	if !scopedAccess() {
		if !owner {
			return "forbidden", nil
		}
	} else {
		// readRefreshTarget has already checked the live cloud link in this tx.
		role := actor.Get("role").MustString()
		if role != "admin" && role != "researcher" {
			return "forbidden", nil
		}
		if row.Get("irrigation_zone_id").Kind != jsvalue.Null {
			if !row.Get("zone_id").Truthy() || row.Get("zone_deleted").Truthy() || jsvalue.Upper(row.Get("zone_gateway").MustString()) != c.gateway {
				return "device_not_found", nil
			}
			if row.Get("zone_owner").Num != id && !row.Get("granted").Truthy() {
				return "forbidden", nil
			}
		} else if !owner && role != "admin" {
			return "forbidden", nil
		}
	}
	if c.kind == wmSet || c.kind == wmDelete {
		return c.wmSaveCalibration(ctx, tx)
	}
	if row.Get("sync_version").Num != float64(c.base) {
		return "stale_sync_version", nil
	}
	depths := w.intent.Get("soil_moisture_probe_depths_json")
	if tensio {
		r := deviceSoilRow{typeID: storedOfJS(row.Get("type_id")), profile: storedOfJS(row.Get("sdi12_probe_profile")), layout: storedOfJS(row.Get("sdi12_channel_layout_json")), version: storedOfJS(row.Get("sync_version"))}
		err = deviceSoilSaveTensiomark(ctx, tx, w.device, r, depths)
		var problem *deviceSoilProblem
		if errors.As(err, &problem) {
			return problem.code, nil
		}
	} else {
		const suffix = `,sync_version=sync_version+1,updated_at=strftime('%Y-%m-%dT%H:%M:%fZ','now') WHERE deveui=? AND sync_version=?`
		if c.kind == wmChameleon {
			_, err = tx.ExecContext(ctx, "UPDATE devices SET chameleon_enabled=?"+suffix, w.intent.Get("chameleon_enabled").Bool, w.device, c.base)
		} else {
			_, err = tx.ExecContext(ctx, "UPDATE devices SET soil_moisture_probe_depths_json=?,soil_moisture_probe_depths_configured=1"+suffix, rainJSON(depths), w.device, c.base)
		}
	}
	if err != nil {
		return "", err
	}
	updated, err := rainRow(ctx, tx, "SELECT sync_version FROM devices WHERE deveui=?", w.device)
	if err != nil {
		return "", err
	}
	if updated.Get("sync_version").Num != float64(c.base+1) {
		return "stale_sync_version", nil
	}
	return "", nil
}
