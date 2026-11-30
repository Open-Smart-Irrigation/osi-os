package main

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"net/http"
	"os"
	"regexp"
	"strings"
	"time"

	"osi-edge/internal/auth"
	"osi-edge/internal/httpbody"
	"osi-edge/internal/jsnum"
	"osi-edge/internal/jsvalue"
)

const analysisViewsPath = "/api/analysis/views"

func init() {
	// Both routers use the same error envelope and HTTP response node.
	registerWithCatch(http.MethodGet, analysisViewsPath, (*backend).listAnalysisViews, historyRouterCatch)
}

func (b *backend) listAnalysisViews(w http.ResponseWriter, r *http.Request, _ params, _ httpbody.Body) {
	session, failure := auth.VerifyBearer(r.Header.Get("Authorization"), time.Now().UnixMilli(), b.authSecret)
	if failure != nil {
		historyAuthFailure(w, failure)
		return
	}
	ctx := r.Context()
	userID := session.UserID
	var ownerUUID storedValue
	err := b.db.QueryRowContext(ctx, "SELECT user_uuid FROM users WHERE id = ?", userID).Scan(&ownerUUID)
	if errors.Is(err, sql.ErrNoRows) {
		historyError(w, 401, "User not found")
		return
	}
	if err != nil {
		historyError(w, 500, zoneDBMessage(err))
		return
	}

	scoped := scopedAccess()
	var zoneUUIDs []any
	if scoped {
		if problem := b.assertEnabledAccount(ctx, ownerUUID); problem != nil {
			historyError(w, problem.status, problem.message)
			return
		}
		rows, err := analysisRows(ctx, b.db,
			"SELECT zone_uuid FROM irrigation_zones WHERE deleted_at IS NULL AND zone_uuid IS NOT NULL ORDER BY id ASC")
		if err != nil {
			historyError(w, 500, zoneDBMessage(err))
			return
		}
		for _, row := range rows {
			if uuid := jsvalue.Trim(row["zone_uuid"].value.orString("")); uuid != "" {
				zoneUUIDs = append(zoneUUIDs, uuid)
			}
		}
	}
	if r.Method != http.MethodGet || requestTargetPath(r) != analysisViewsPath {
		historyError(w, 404, "Analysis endpoint not found")
		return
	}
	if userID <= 0 || math.Trunc(userID) != userID {
		historyError(w, 400, "userId is required")
		return
	}

	// Migration 0007 and the supported seed provide analysis_views. The
	// oracle creates a missing table on first read. A database without the
	// migration returns its SQLite error here and needs the schema installed.
	rows, err := analysisRows(ctx, b.db,
		"SELECT * FROM analysis_views WHERE user_id = ? ORDER BY updated_at DESC, id DESC", userID)
	if err != nil {
		historyError(w, 500, zoneDBMessage(err))
		return
	}
	ids, err := b.analysisViewSeries(ctx, userID, scoped, zoneUUIDs)
	if err != nil {
		historyError(w, 500, zoneDBMessage(err))
		return
	}
	views := make([]jsvalue.Value, 0, len(rows))
	for _, row := range rows {
		views = append(views, analysisView(row, ids))
	}
	respond(w, 200,
		jsvalue.Property("generatedAt", jsvalue.Str(timestamp())),
		jsvalue.Property("views", jsvalue.Arr(views...)),
	)
}

type analysisRow map[string]historyColumn

func analysisRows(ctx context.Context, db *farmDB, query string, args ...any) ([]analysisRow, error) {
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	columns, err := rows.Columns()
	if err != nil {
		return nil, err
	}
	var result []analysisRow
	for rows.Next() {
		values := make([]storedValue, len(columns))
		dest := make([]any, len(columns))
		for i := range values {
			dest[i] = &values[i]
		}
		if err := rows.Scan(dest...); err != nil {
			return nil, err
		}
		row := make(analysisRow, len(columns))
		for i, column := range columns {
			row[column] = historyColumn{value: values[i], present: true}
		}
		result = append(result, row)
	}
	return result, rows.Err()
}

func analysisView(row analysisRow, ids analysisSeriesIDs) jsvalue.Value {
	text := "undefined"
	if column := row["view_json"]; column.present {
		text = column.value.jsString()
	}
	parsed, err := jsvalue.Parse([]byte(text))
	if err != nil {
		parsed = jsvalue.Obj(
			jsvalue.Property("schemaVersion", jsvalue.Num(1)),
			jsvalue.Property("name", row["name"].passthrough()),
			jsvalue.Property("selectors", jsvalue.Arr()),
		)
	}
	// Object spread preserves own properties and their original positions.
	// Array and string payloads contribute indexed properties too.
	view := jsvalue.Obj()
	switch parsed.Kind {
	case jsvalue.Object:
		view.Fields = parsed.Fields
	case jsvalue.Array:
		for i, value := range parsed.List {
			view.Fields = append(view.Fields, jsvalue.Property(fmt.Sprint(i), value))
		}
	case jsvalue.String:
		for i, unit := range parsed.Text {
			value := jsvalue.Value{Kind: jsvalue.String, Text: []uint16{unit}}
			view.Fields = append(view.Fields, jsvalue.Property(fmt.Sprint(i), value))
		}
	}
	for _, field := range []jsvalue.Field{
		jsvalue.Property("id", row["id"].passthrough()),
		jsvalue.Property("userId", row["user_id"].passthrough()),
		jsvalue.Property("ownerUserUuid", row["owner_user_uuid"].value.orNull()),
		jsvalue.Property("name", row["name"].passthrough()),
		jsvalue.Property("isDefault", jsvalue.Bool(row["is_default"].value.number() == 1)),
		jsvalue.Property("createdAt", row["created_at"].passthrough()),
		jsvalue.Property("updatedAt", row["updated_at"].passthrough()),
	} {
		view.Set(field)
	}

	var kept, dropped []jsvalue.Value
	selectors := view.Get("selectors")
	if selectors.Kind == jsvalue.Array {
		for _, selector := range selectors.List {
			seriesID := selector.Get("seriesId").OrEmpty().TrimmedString()
			if !seriesID.Truthy() {
				continue
			}
			if ids[seriesID.MustString()] {
				selector.Set(jsvalue.Property("seriesId", seriesID))
				kept = append(kept, selector)
			} else {
				dropped = append(dropped, seriesID)
			}
		}
	}
	view.Set(jsvalue.Property("selectors", jsvalue.Arr(kept...)))
	view.Set(jsvalue.Property("droppedSeriesIds", jsvalue.Arr(dropped...)))
	return view
}

type analysisSeriesIDs map[string]bool

func analysisHash(value string, digits int) string {
	sum := sha256.Sum256([]byte(value))
	return fmt.Sprintf("%x", sum[:digits/2])
}

func (ids analysisSeriesIDs) add(zone, card, source string, channels ...string) {
	for _, channel := range channels {
		ids[analysisHash(strings.Join([]string{zone, card, source, channel}, "|"), 16)] = true
	}
}

func analysisPlaceholders(count int) string {
	return strings.Repeat("?,", count-1) + "?"
}

// The saved-view helper checks entriesById even when there are no saved views.
// Only catalog membership is used here. Labels, metadata and series samples
// do not participate in selector resolution.
func (b *backend) analysisViewSeries(ctx context.Context, userID float64, scoped bool, zoneUUIDs []any) (analysisSeriesIDs, error) {
	var zones []analysisRow
	var err error
	switch {
	case !scoped:
		zones, err = analysisRows(ctx, b.db,
			"SELECT * FROM irrigation_zones WHERE deleted_at IS NULL AND user_id = ? ORDER BY id ASC", userID)
	case len(zoneUUIDs) != 0:
		zones, err = analysisRows(ctx, b.db,
			"SELECT * FROM irrigation_zones WHERE deleted_at IS NULL AND zone_uuid IN ("+
				analysisPlaceholders(len(zoneUUIDs))+") ORDER BY id ASC", zoneUUIDs...)
	}
	if err != nil {
		return nil, err
	}
	ids := make(analysisSeriesIDs)
	if len(zones) != 0 {
		if err := b.addAnalysisZoneSeries(ctx, ids, zones, userID, scoped); err != nil {
			return nil, err
		}
	}
	return ids, b.addAnalysisDeviceSeries(ctx, ids, "unassigned", "d.irrigation_zone_id IS NULL", nil, userID, scoped)
}

func (b *backend) addAnalysisZoneSeries(ctx context.Context, ids analysisSeriesIDs, zones []analysisRow, userID float64, scoped bool) error {
	tables, err := analysisRows(ctx, b.db, "SELECT name FROM sqlite_master WHERE type = 'table' AND name IN "+
		"('weather_locations','weather_provider_hours','weather_station_hours','zone_daily_agronomy')")
	if err != nil {
		return err
	}
	weatherAvailable := len(tables) == 4
	var locations map[float64]string
	if weatherAvailable {
		locations, err = b.addAnalysisStationsAndLocations(ctx, ids, zones, userID, scoped)
		if err != nil {
			return err
		}
	}
	for _, zone := range zones {
		id := zone["id"].value
		if err := b.addAnalysisDeviceSeries(ctx, ids, id.jsString(), "d.irrigation_zone_id = ?", []any{id.number()}, userID, scoped); err != nil {
			return err
		}
		if weatherAvailable {
			if key := locations[id.number()]; key != "" {
				ids.add(id.jsString(), "environment", "weather-src-"+analysisHash(key, 12),
					"ambient_temperature", "relative_humidity", "rain_mm_per_hour", "wind_speed_mps", "global_radiation_wm2", "et0_mm")
			}
			ids.add(id.jsString(), "environment", "agronomy-src-zone", "et0_mm", "etc_mm")
		}
	}
	return nil
}

func (b *backend) addAnalysisStationsAndLocations(ctx context.Context, ids analysisSeriesIDs, zones []analysisRow, userID float64, scoped bool) (map[float64]string, error) {
	rows, err := analysisRows(ctx, b.db,
		"SELECT iz.id, iz.latitude, iz.longitude, iz.timezone, iz.weather_source, iz.crop_type, iz.phenological_stage, iz.gateway_device_eui, "+
			"gl.latitude AS gateway_latitude, gl.longitude AS gateway_longitude FROM irrigation_zones iz "+
			"LEFT JOIN gateway_locations gl ON gl.gateway_device_eui = iz.gateway_device_eui WHERE iz.deleted_at IS NULL ORDER BY iz.id")
	if err != nil {
		return nil, err
	}
	var keys []any
	seen := make(map[string]bool)
	locations := make(map[float64]string)
	for _, row := range rows {
		if key := analysisLocationKey(row); key != "" {
			locations[row["id"].value.number()] = key
			if !seen[key] {
				keys = append(keys, key)
				seen[key] = true
			}
		}
	}
	if len(keys) > 0 {
		stored, err := analysisRows(ctx, b.db,
			"SELECT location_key, provider, latitude, longitude, station_id, station_name, station_distance_km "+
				"FROM weather_locations WHERE location_key IN ("+analysisPlaceholders(len(keys))+")", keys...)
		if err != nil {
			return nil, err
		}
		present := make(map[string]bool)
		for _, row := range stored {
			if key, ok := row["location_key"].value.text(); ok {
				present[key] = true
			}
		}
		for zone, key := range locations {
			if !present[key] {
				delete(locations, zone)
			}
		}
	}
	args := make([]any, 0, len(zones)+1)
	for _, zone := range zones {
		args = append(args, zone["id"].value.number())
	}
	query := "SELECT wsz.zone_id AS zone_id, d.* FROM weather_station_zones wsz JOIN devices d ON d.deveui = wsz.deveui " +
		"WHERE d.deleted_at IS NULL AND d.type_id = 'SENSECAP_S2120' AND wsz.zone_id IN (" + analysisPlaceholders(len(args)) + ")"
	if !scoped {
		query += " AND d.user_id = ?"
		args = append(args, userID)
	}
	stations, err := analysisRows(ctx, b.db, query+" ORDER BY wsz.zone_id ASC, d.deveui ASC", args...)
	if err != nil {
		return nil, err
	}
	for _, row := range stations {
		eui := analysisEUI(row["deveui"].value.orString(""))
		if eui == "" {
			eui = "null"
		}
		ids.add(jsvalue.Num(row["zone_id"].value.number()).MustString(), "environment", "station-src-"+analysisHash(eui, 12),
			"ambient_temperature", "relative_humidity", "wind_speed_mps", "barometric_pressure_hpa", "light_lux", "global_radiation_wm2", "rain_mm_per_hour")
	}
	return locations, nil
}

func analysisLocationKey(row analysisRow) string {
	coordinate := func(name string) float64 {
		value := row[name].value
		if !value.notNull() || value.is("") {
			return math.NaN()
		}
		return value.number()
	}
	valid := func(value float64) bool { return !math.IsNaN(value) && !math.IsInf(value, 0) }
	lat, lon := coordinate("latitude"), coordinate("longitude")
	if !valid(lat) || !valid(lon) {
		lat, lon = coordinate("gateway_latitude"), coordinate("gateway_longitude")
		if !valid(lat) || !valid(lon) {
			return ""
		}
	}
	provider := strings.ToLower(jsvalue.Trim(row["weather_source"].value.orString("")))
	switch provider {
	case "local":
		return ""
	case "open_meteo", "meteoswiss":
	default:
		provider = strings.ToLower(jsvalue.Trim(os.Getenv("OSI_WEATHER_PROVIDER_DEFAULT")))
		if provider != "meteoswiss" {
			provider = "open_meteo"
		}
	}
	fixed := func(value float64) string {
		text, _ := jsnum.ToFixed(jsnum.Round(value*100)/100, 2)
		if text == "-0.00" {
			return "0.00"
		}
		return text
	}
	return provider + ":" + fixed(lat) + ":" + fixed(lon)
}

var analysisNonHex = regexp.MustCompile("[^0-9a-fA-F]")

func analysisEUI(value string) string {
	eui := strings.ToUpper(analysisNonHex.ReplaceAllString(value, ""))
	if len(eui) != 16 {
		return ""
	}
	return eui
}

func analysisDeviceType(row analysisRow) string {
	for _, key := range []string{"type_id", "typeId", "type"} {
		if value := row[key].value; value.truthy() {
			return strings.ToUpper(jsvalue.Trim(value.jsString()))
		}
	}
	return ""
}

func (b *backend) addAnalysisDeviceSeries(ctx context.Context, ids analysisSeriesIDs, zone, clause string, args []any, userID float64, scoped bool) error {
	if !scoped {
		clause += " AND d.user_id = ?"
		args = append(args, userID)
	} else if zone == "unassigned" {
		clause += " AND d.user_id IS NOT NULL"
	}
	devices, err := analysisRows(ctx, b.db,
		"SELECT d.*, COALESCE(vs.strega_generation, 'GEN1') AS strega_generation FROM devices d "+
			"LEFT JOIN valve_settings vs ON vs.device_eui = d.deveui WHERE d.deleted_at IS NULL AND "+clause+" ORDER BY d.deveui ASC", args...)
	if err != nil {
		return err
	}
	evidence, err := b.analysisWatermarkEvidence(ctx, devices)
	if err != nil {
		return err
	}
	for _, device := range devices {
		eui := analysisEUI(analysisDeviceEUIText(device, "deveui", "device_eui"))
		if eui != "" {
			ids.addAnalysisDevice(zone, eui, device, evidence)
		}
	}
	return nil
}

func analysisDeviceEUIText(row analysisRow, keys ...string) string {
	for _, key := range keys {
		if value := row[key].value; value.truthy() {
			return value.jsString()
		}
	}
	return ""
}

func (b *backend) analysisWatermarkEvidence(ctx context.Context, devices []analysisRow) (map[string]bool, error) {
	var euis []any
	seen := make(map[string]bool)
	for _, row := range devices {
		// The annotator uses the first present type property, even if falsy.
		for _, key := range []string{"type_id", "typeId", "type"} {
			column := row[key]
			if !column.present {
				continue
			}
			if strings.ToUpper(jsvalue.Trim(column.value.orString(""))) == "DRAGINO_LSN50" {
				eui := analysisEUI(analysisDeviceEUIText(row, "deveui", "device_eui", "deviceEui"))
				if eui != "" && !seen[eui] {
					euis = append(euis, eui)
					seen[eui] = true
				}
			}
			break
		}
	}
	retained := make(map[string]bool)
	if len(euis) == 0 {
		return retained, nil
	}
	rows, err := analysisRows(ctx, b.db,
		"WITH ids(eui) AS (VALUES "+strings.Repeat("(?),", len(euis)-1)+"(?)) "+
			"SELECT eui, EXISTS (SELECT 1 FROM watermark_calibrations c WHERE c.deveui = ids.eui AND c.deleted_at IS NULL) AS calibration_retained "+
			"FROM ids WHERE EXISTS (SELECT 1 FROM watermark_calibrations c WHERE c.deveui = ids.eui AND c.deleted_at IS NULL) "+
			"OR EXISTS (SELECT 1 FROM watermark_readings r WHERE r.deveui = ids.eui)", euis...)
	if err != nil {
		return nil, err
	}
	for _, row := range rows {
		retained[row["eui"].value.jsString()] = row["calibration_retained"].value.number() == 1
	}
	return retained, nil
}

// Channel families are the declared families of osi-history-helper's
// device-sources.js. Membership includes other_supported channels as well as
// current channels. Only KIWI chameleon and LSN50 WATERMARK change the set.
func (ids analysisSeriesIDs) addAnalysisDevice(zone, eui string, row analysisRow, evidence map[string]bool) {
	source := "-src-" + analysisHash(eui, 12)
	add := func(card string, channels ...string) { ids.add(zone, card, card+source, channels...) }
	flag := func(snake, camel string) bool {
		value := row[snake].value
		if !value.notNull() {
			value = row[camel].value
		}
		return (value.json().Kind == jsvalue.Number && value.number() == 1) ||
			strings.EqualFold(jsvalue.Trim(value.orString("")), "true")
	}
	climate := []string{"ambient_temperature", "relative_humidity", "light_lux"}
	rain := []string{"rain_count_cumulative", "rain_tips_delta", "rain_gauge_cumulative_mm",
		"rain_mm_per_hour", "rain_mm_per_10min", "rain_mm_today", "rain_mm_delta"}
	switch analysisDeviceType(row) {
	case "KIWI_SENSOR":
		add("soil", "swt_1", "swt_2")
		if flag("chameleon_enabled", "chameleonEnabled") {
			add("soil", "swt_3")
		}
		add("environment", climate...)
		add("device_health", "bat_v", "bat_pct")
	case "TEKTELIC_CLOVER":
		add("environment", climate...)
		add("device_health", "bat_v", "bat_pct")
	case "SENSECAP_S2120":
		add("environment", climate...)
		add("environment", rain...)
		add("environment", "wind_speed_mps", "wind_gust_mps", "barometric_pressure_hpa", "uv_index", "wind_direction_deg")
		add("device_health", "bat_v")
	case "AQUASCOPE_LORAIN":
		add("environment", "ambient_temperature", "rain_tips_delta", "rain_mm_delta", "rain_mm_today")
		add("device_health", "bat_v")
	case "MILESIGHT_UC512":
		add("environment", "pipe_pressure_kpa")
		add("device_health", "bat_pct", "valve_1_pulse", "valve_2_pulse")
	case "STREGA_VALVE":
		add("device_health", "ambient_temperature", "relative_humidity", "bat_v", "bat_pct")
	case "DRAGINO_SDI12":
		for n := 1; n <= 10; n++ {
			add("soil", fmt.Sprintf("vwc_%d", n), fmt.Sprintf("soil_vic_%d", n))
		}
		add("soil", "swt_1", "swt_2", "soil_temp_1", "soil_temp_2", "soil_ec_1", "soil_ec_2")
		add("device_health", "bat_v")
	case "DRAGINO_LSN50":
		calibrated, hasEvidence := evidence[eui]
		soilTemp := hasEvidence && (calibrated || !flag("chameleon_enabled", "chameleonEnabled")) &&
			!flag("dendro_enabled", "dendroEnabled") && !flag("rain_gauge_enabled", "rainGaugeEnabled") &&
			!flag("flow_meter_enabled", "flowMeterEnabled")
		add("soil", "swt_1", "swt_2", "swt_3")
		if soilTemp {
			add("soil", "ext_temperature_c")
		} else {
			add("environment", "ext_temperature_c")
		}
		add("environment", rain...)
		add("environment", "flow_liters_per_min", "flow_liters_per_10min", "flow_liters_today",
			"flow_liters_delta", "flow_count_cumulative", "flow_pulses_delta")
		add("dendro", "dendro_stem_change_um", "dendro_position_mm", "dendro_position_raw_mm",
			"dendro_delta_mm", "dendro_ratio", "adc_ch0v", "adc_ch1v")
		add("device_health", "bat_v")
	}
}
