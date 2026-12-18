package main

import (
	"context"
	"database/sql"
	"errors"
	"slices"

	"osi-edge/internal/jsvalue"
)

// osi-sdi12-commissioning saveTensiomarkDepths, as far as the soil depth route
// uses it: a depth edit derives the layout from the stored one and cannot
// change probe identity, address or calibration qualification. The layout
// validator is the SDI-12 ingest's.

func deviceSoilTensiomarkProblem(status int, code string) error {
	return &deviceSoilProblem{status, "tensiomark_configuration_error", code}
}

// deviceSoilTensiomarkDepths is validateTensiomarkDepthMap: swt_N and
// soil_temp_N come in pairs with one whole depth from 1 to 1000 cm.
func deviceSoilTensiomarkDepths(depths jsvalue.Value) bool {
	for _, field := range depths.Fields {
		switch (jsvalue.Value{Kind: jsvalue.String, Text: field.Key}).MustString() {
		case "swt_1", "swt_2", "soil_temp_1", "soil_temp_2":
		default:
			return false
		}
	}
	for _, channel := range []string{"1", "2"} {
		swt, temp := depths.Get("swt_"+channel), depths.Get("soil_temp_"+channel)
		if swt.Kind == jsvalue.Undefined && temp.Kind == jsvalue.Undefined {
			continue
		}
		if !sdi12Range(swt, 1, 1000) || temp.Kind != jsvalue.Number || temp.Num != swt.Num {
			return false
		}
	}
	return true
}

// deviceSoilProjectTensiomark is projectTensiomarkDepths: the stored layout
// with the requested depths, and the depth map it implies.
func deviceSoilProjectTensiomark(row deviceSoilRow, depths jsvalue.Value) (layout, depthMap jsvalue.Value, err error) {
	current, ok := sdi12TensiomarkLayout(row.layout.json())
	if !row.typeID.is("DRAGINO_SDI12") || !row.profile.is("TENSIOMARK") || !ok {
		return layout, depthMap, deviceSoilTensiomarkProblem(400, "unsupported_device_type")
	}
	if !deviceSoilTensiomarkDepths(depths) {
		return layout, depthMap, deviceSoilTensiomarkProblem(400, "invalid_values")
	}
	var allowed []string
	sensors := slices.Clone(current.layout.Get("sensors").List)
	for i, sensor := range sensors {
		channel := current.channels[i]
		allowed = append(allowed, "swt_"+channel, "soil_temp_"+channel)
		depth := depths.Get("swt_" + channel)
		if depth.Kind == jsvalue.Undefined {
			depth = jsvalue.Nil()
		}
		sensor.Fields = slices.Clone(sensor.Fields)
		sensor.Set(jsvalue.Property("depth_cm", depth))
		sensors[i] = sensor
	}
	for _, field := range depths.Fields {
		if !slices.Contains(allowed, (jsvalue.Value{Kind: jsvalue.String, Text: field.Key}).MustString()) {
			return layout, depthMap, deviceSoilTensiomarkProblem(400, "invalid_values")
		}
	}
	layout = current.layout
	layout.Fields = slices.Clone(layout.Fields)
	layout.Set(jsvalue.Property("sensors", jsvalue.Arr(sensors...)))
	depthMap = jsvalue.Obj()
	for i, sensor := range sensors {
		if depth := sensor.Get("depth_cm"); depth.Kind == jsvalue.Number {
			depthMap.Set(jsvalue.Property("swt_"+current.channels[i], depth))
			depthMap.Set(jsvalue.Property("soil_temp_"+current.channels[i], depth))
		}
	}
	return layout, depthMap, nil
}

// deviceSoilSaveTensiomark is updateTensiomarkDepthsTx on the row the caller
// read in this transaction.
func deviceSoilSaveTensiomark(ctx context.Context, conn *farmConn, deveui string, row deviceSoilRow, depths jsvalue.Value) error {
	layout, depthMap, err := deviceSoilProjectTensiomark(row, depths)
	if err != nil {
		return err
	}
	var status storedValue
	err = conn.QueryRowContext(ctx, "SELECT status FROM sdi12_recipe_deployments WHERE deveui = ?", deveui).Scan(&status)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if status.is("queueing") || status.is("queued") {
		return deviceSoilTensiomarkProblem(409, "deployment_in_progress")
	}
	layoutText, err := jsvalue.Stringify(layout)
	if err != nil {
		return err
	}
	depthText, err := jsvalue.Stringify(depthMap)
	if err != nil {
		return err
	}
	expected := 0.0
	if row.version.truthy() {
		expected = row.version.number()
	}
	result, err := conn.ExecContext(ctx, "UPDATE devices SET sdi12_channel_layout_json = ?, "+
		"soil_moisture_probe_depths_json = ?, soil_moisture_probe_depths_configured = 1, "+
		"sync_version = COALESCE(sync_version,0)+1, updated_at = strftime('%Y-%m-%dT%H:%M:%fZ','now') "+
		"WHERE deveui = ? AND COALESCE(sync_version,0) = ?",
		string(layoutText), string(depthText), deveui, expected)
	if err != nil {
		return err
	}
	changed, err := result.RowsAffected()
	if err == nil && changed != 1 {
		err = deviceSoilTensiomarkProblem(409, "stale_sync_version")
	}
	return err
}
