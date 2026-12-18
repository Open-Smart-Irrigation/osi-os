package main

import (
	"cmp"
	"context"
	"crypto/sha256"
	"database/sql"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log"
	"math"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"osi-edge/internal/auth"
	"osi-edge/internal/httpbody"
	"osi-edge/internal/jsnum"
	"osi-edge/internal/jsvalue"
)

const analysisChannelsPath = "/api/analysis/channels"

func init() {
	registerWithCatch("GET", "/api/analysis/channels", (*backend).readAnalysisChannels,
		func(w http.ResponseWriter, err *jsvalue.JSError) { analysisChannelsError(w, 500, err.Message) })
}

func analysisChannelsRespond(w http.ResponseWriter, status int, fields ...jsvalue.Field) {
	headers := w.Header()
	headers.Set("Access-Control-Allow-Origin", "*")
	headers.Set("Access-Control-Allow-Methods", "GET,POST,PUT,DELETE,OPTIONS")
	headers.Set("Access-Control-Allow-Headers", "Content-Type,Authorization")
	sendJSON(w, status, jsvalue.Obj(fields...))
}

func analysisChannelsError(w http.ResponseWriter, status int, message string) {
	analysisChannelsRespond(w, status, jsvalue.Property("error", jsvalue.Str(message)))
}

// analysisAdmission is what the Analysis router does before it picks a route:
// the bearer, the token's account, the scoped-mode zone list, then the exact
// method and path. ok is false once it has answered.
func (b *backend) analysisAdmission(w http.ResponseWriter, r *http.Request, method, path string, resolveSecret func() (string, error)) (session auth.Session, scoped bool, zoneUUIDs []any, ok bool) {
	session, failure := auth.VerifyBearer(r.Header.Get("Authorization"), time.Now().UnixMilli(), resolveSecret)
	if failure != nil {
		if signedNullPayload(failure) {
			analysisChannelsError(w, 500, nullPayloadMessage)
		} else {
			analysisChannelsError(w, cmp.Or(failure.Status, 500), failure.Message)
		}
		return
	}
	ctx := r.Context()
	var ownerUUID storedValue
	err := b.db.QueryRowContext(ctx, "SELECT user_uuid FROM users WHERE id = ?", session.UserID).Scan(&ownerUUID)
	if errors.Is(err, sql.ErrNoRows) {
		analysisChannelsError(w, 401, "User not found")
		return
	}
	if err != nil {
		analysisChannelsError(w, 500, zoneDBMessage(err))
		return
	}

	// This read uses the token's ID to find its account, and the UUID to
	// assert that the account is enabled. Its zone list is account-wide.
	scoped = scopedAccess()
	if scoped {
		if problem := b.assertEnabledAccount(ctx, ownerUUID); problem != nil {
			analysisChannelsError(w, problem.status, problem.message)
			return
		}
		rows, err := analysisChannelsRows(ctx, b.db,
			"SELECT zone_uuid FROM irrigation_zones WHERE deleted_at IS NULL AND zone_uuid IS NOT NULL ORDER BY id ASC")
		if err != nil {
			analysisChannelsError(w, 500, zoneDBMessage(err))
			return
		}
		for _, row := range rows {
			if uuid := jsvalue.Trim(row["zone_uuid"].orString("")); uuid != "" {
				zoneUUIDs = append(zoneUUIDs, uuid)
			}
		}
	}
	if r.Method != method || requestTargetPath(r) != path {
		analysisChannelsError(w, 404, "Analysis endpoint not found")
		return
	}
	return session, scoped, zoneUUIDs, true
}

// analysisHub is the router's gatewayDeviceEui.
func analysisHub() string {
	return cmp.Or(upperTrim(cmp.Or(os.Getenv("DEVICE_EUI"), os.Getenv("GATEWAY_DEVICE_EUI"))), "UNKNOWN")
}

func (b *backend) readAnalysisChannels(w http.ResponseWriter, r *http.Request, _ params, _ httpbody.Body) {
	session, scoped, zoneUUIDs, ok := b.analysisAdmission(w, r, http.MethodGet, analysisChannelsPath, b.authSecret)
	if !ok {
		return
	}
	ctx := r.Context()
	if session.UserID <= 0 || math.Trunc(session.UserID) != session.UserID {
		analysisChannelsError(w, 400, "userId is required")
		return
	}

	catalog := analysisChannelsCatalog{hub: jsvalue.Str(analysisHub())}
	if err := catalog.load(ctx, b.db, session.UserID, scoped, zoneUUIDs); err != nil {
		analysisChannelsError(w, 500, zoneDBMessage(err))
		return
	}
	analysisChannelsRespond(w, 200,
		jsvalue.Property("generatedAt", jsvalue.Str(timestamp())),
		jsvalue.Property("channels", jsvalue.Arr(catalog.channels...)),
		jsvalue.Property("sources", jsvalue.Arr(catalog.sources...)),
	)
}

// Static metadata from CHANNELS and DEVICE_HEALTH_CHANNELS (analysis.js),
// DEVICE_POLICIES and family lists (device-sources.js), and the ordered
// SOURCE_KINDS channels (analysis-sources.js) at the manifest's oracle commit.
// Dynamic configuration and visibility come from the request and SQLite.
//
//go:embed analysis_channels_data.json
var analysisChannelsManifestJSON []byte

type analysisChannelsMeta struct {
	Label     string
	Unit      *string
	EdgeField *string
}

type analysisChannelsPolicy struct {
	Families     []analysisChannelsFamily
	Presentation string
	Destination  string
	Limitation   string
}

type analysisChannelsFamily struct {
	Card string
	Keys []string
}

type analysisChannelsDescription struct {
	families     []analysisChannelsFamily
	current      map[string]bool
	presentation string
	destination  string
	limitation   string
}

type analysisChannelsData struct {
	Oracle                            string
	Channels                          map[string]analysisChannelsMeta
	Policies                          map[string]analysisChannelsPolicy
	SDI12, Strega, Rain, Flow, Dendro []string
	Weather                           map[string][]string
}

var analysisChannelsManifest = func() analysisChannelsData {
	var data analysisChannelsData
	if err := json.Unmarshal(analysisChannelsManifestJSON, &data); err != nil {
		panic(err)
	}
	return data
}()

type analysisChannelsRow map[string]storedValue

func analysisChannelsRows(ctx context.Context, db farmReadQueries, query string, args ...any) ([]analysisChannelsRow, error) {
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	columns, err := rows.Columns()
	if err != nil {
		return nil, err
	}
	var result []analysisChannelsRow
	for rows.Next() {
		values := make([]storedValue, len(columns))
		dest := make([]any, len(columns))
		for i := range dest {
			dest[i] = &values[i]
		}
		if err := rows.Scan(dest...); err != nil {
			return nil, err
		}
		row := make(analysisChannelsRow, len(columns))
		for i, column := range columns {
			row[column] = values[i]
		}
		result = append(result, row)
	}
	return result, rows.Err()
}

func (row analysisChannelsRow) either(keys ...string) storedValue {
	for _, key := range keys {
		if row[key].truthy() {
			return row[key]
		}
	}
	return storedValue{}
}

func (row analysisChannelsRow) eui() string {
	raw := row.either("deveui", "device_eui", "deviceEui").orString("")
	eui := analysisChannelsNonHex.ReplaceAllString(raw, "")
	if len(eui) != 16 {
		return ""
	}
	return jsvalue.Upper(eui)
}

var (
	analysisChannelsNonHex   = regexp.MustCompile(`[^0-9a-fA-F]`)
	analysisChannelsEUIName  = regexp.MustCompile(`\b[0-9a-fA-F]{16}\b`)
	analysisChannelsWord     = regexp.MustCompile(`\b\w`)
	analysisChannelsDepthKey = regexp.MustCompile(`^(?:vwc|soil_vic)_(\d+)$`)
	analysisChannelsAddress  = regexp.MustCompile(`^[0-9A-Za-z]$`)
	analysisChannelsIdentity = regexp.MustCompile(`^[0-9A-Za-z]11TENSIOMARK_2Vh_10A[0-9]{5}$`)
)

func (row analysisChannelsRow) deviceName(index int) string {
	if name := jsvalue.Trim(row["name"].orString("")); name != "" && !analysisChannelsEUIName.MatchString(name) {
		return name
	}
	if deviceType := jsvalue.Trim(row["type_id"].orString("")); deviceType != "" {
		words := jsvalue.Lower(strings.ReplaceAll(deviceType, "_", " "))
		return analysisChannelsWord.ReplaceAllStringFunc(words, jsvalue.Upper)
	}
	return "Source " + strconv.Itoa(index+1)
}

func (row analysisChannelsRow) flag(key, alias string) bool {
	value := row[key]
	if !value.notNull() {
		value = row[alias]
	}
	return value.json().Kind == jsvalue.Number && value.number() == 1 ||
		jsvalue.Lower(jsvalue.Trim(value.orString(""))) == "true"
}

func analysisChannelsPlaceholders(count int) string {
	return strings.Repeat("?,", count-1) + "?"
}

const analysisChannelsDevicesSQL = "SELECT d.*, COALESCE(vs.strega_generation, 'GEN1') AS strega_generation FROM devices d LEFT JOIN valve_settings vs ON vs.device_eui = d.deveui WHERE d.deleted_at IS NULL"

const analysisChannelsWatermarkSQL = `WITH ids(eui) AS (VALUES %s)
SELECT eui, EXISTS (SELECT 1 FROM watermark_calibrations c WHERE c.deveui = ids.eui AND c.deleted_at IS NULL) AS calibration_retained
FROM ids WHERE EXISTS (SELECT 1 FROM watermark_calibrations c WHERE c.deveui = ids.eui AND c.deleted_at IS NULL)
OR EXISTS (SELECT 1 FROM watermark_readings r WHERE r.deveui = ids.eui)`

func analysisChannelsDevices(ctx context.Context, db *farmDB, where string, args ...any) ([]analysisChannelsRow, error) {
	devices, err := analysisChannelsRows(ctx, db, analysisChannelsDevicesSQL+where+" ORDER BY d.deveui ASC", args...)
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	var lsn50EUIs []any
	for _, device := range devices {
		if upperTrim(device.either("type_id", "typeId", "type").orString("")) == "DRAGINO_LSN50" {
			eui := device.eui()
			if eui != "" && !seen[eui] {
				seen[eui] = true
				lsn50EUIs = append(lsn50EUIs, eui)
			}
		}
	}
	var evidence []analysisChannelsRow
	if len(lsn50EUIs) != 0 {
		values := strings.Repeat("(?),", len(lsn50EUIs)-1) + "(?)"
		query := strings.Replace(analysisChannelsWatermarkSQL, "%s", values, 1)
		evidence, err = analysisChannelsRows(ctx, db, query, lsn50EUIs...)
		if err != nil {
			return nil, err
		}
	}

	retained := make(map[string]storedValue, len(evidence))
	for _, row := range evidence {
		retained[row["eui"].orString("")] = row["calibration_retained"]
	}
	for _, device := range devices {
		if upperTrim(device.either("type_id", "typeId", "type").orString("")) == "DRAGINO_LSN50" {
			calibration, found := retained[device.eui()]
			device["watermark_evidence"] = storedOf(int64(0))
			if found {
				device["watermark_evidence"] = storedOf(int64(1))
			}
			device["watermark_calibration_retained"] = storedOf(int64(0))
			if calibration.truthy() {
				device["watermark_calibration_retained"] = calibration
			}
		}
	}
	// Locale comparison of normalized uppercase ASCII hex and the empty
	// string has the same order as byte comparison. Preserve SQL order on ties.
	slices.SortStableFunc(devices, func(a, b analysisChannelsRow) int { return cmp.Compare(a.eui(), b.eui()) })
	return devices, nil
}

type analysisChannelsCatalog struct {
	hub               jsvalue.Value
	channels, sources []jsvalue.Value
	// entries is the reference's entriesById, filled only when not nil.
	entries        map[string]analysisSeriesEntry
	weatherMissing bool
}

func (catalog *analysisChannelsCatalog) load(ctx context.Context, db *farmDB, userID float64, scoped bool, zoneUUIDs []any) error {
	var zones []analysisChannelsRow
	var err error
	const zonesSQL = "SELECT * FROM irrigation_zones WHERE deleted_at IS NULL AND "
	if !scoped {
		zones, err = analysisChannelsRows(ctx, db, zonesSQL+"user_id = ? ORDER BY id ASC", userID)
	} else if len(zoneUUIDs) != 0 {
		zones, err = analysisChannelsRows(ctx, db, zonesSQL+"zone_uuid IN ("+analysisChannelsPlaceholders(len(zoneUUIDs))+") ORDER BY id ASC", zoneUUIDs...)
	}
	if err != nil {
		return err
	}
	weather, err := loadAnalysisChannelsWeather(ctx, db, zones, userID, scoped)
	if err != nil {
		return err
	}
	catalog.weatherMissing = len(zones) != 0 && !weather.available
	for _, zone := range zones {
		deviceWhere := " AND d.irrigation_zone_id = ?"
		args := []any{zone["id"].number()}
		if !scoped {
			deviceWhere += " AND d.user_id = ?"
			args = append(args, userID)
		}
		devices, err := analysisChannelsDevices(ctx, db, deviceWhere, args...)
		if err != nil {
			return err
		}
		catalog.appendDevices(zone, devices)
		catalog.appendWeather(zone, weather)
	}
	where := " AND d.irrigation_zone_id IS NULL AND d.user_id = ?"
	args := []any{userID}
	if scoped {
		where = " AND d.irrigation_zone_id IS NULL AND d.user_id IS NOT NULL"
		args = nil
	}
	devices, err := analysisChannelsDevices(ctx, db, where, args...)
	if err != nil {
		return err
	}
	catalog.appendDevices(nil, devices)
	return nil
}

func analysisChannelsHash(s string, length int) string {
	digest := sha256.Sum256([]byte(s))
	return hex.EncodeToString(digest[:])[:length]
}

func analysisChannelsNullable(text string) jsvalue.Value {
	if text == "" {
		return jsvalue.Nil()
	}
	return jsvalue.Str(text)
}

func (catalog *analysisChannelsCatalog) appendDevices(zone analysisChannelsRow, devices []analysisChannelsRow) {
	p := jsvalue.Property
	for index, device := range devices {
		eui := device.eui()
		if eui == "" {
			continue
		}
		digest := analysisChannelsHash(eui, 12)
		sourceID := "device-" + digest
		name := device.deviceName(index)
		description := device.describeAnalysisChannels()
		var ids []jsvalue.Value
		for _, family := range description.families {
			sourceKey := family.Card + "-src-" + digest
			for _, key := range family.Keys {
				label, depth := "", jsvalue.Nil()
				if family.Card == "soil" && key == "ext_temperature_c" {
					label = "Soil temperature"
				} else if family.Card == "soil" {
					depth = device.analysisChannelsDepth(key)
				}
				state := "other_supported"
				if description.current[key] {
					state = "current"
				}
				ids = append(ids, catalog.appendChannel(zone, family.Card, sourceKey, key, name, "device", sourceID, label, state, depth))
				catalog.keep(zone, storedOf(eui), "", device)
			}
		}
		catalog.sources = append(catalog.sources, jsvalue.Obj(
			p("id", jsvalue.Str(sourceID)), p("hubEui", catalog.hub),
			p("zoneId", zone["id"].json()), p("zoneName", zone["name"].orNull()),
			p("name", jsvalue.Str(name)), p("typeId", jsvalue.Str(upperTrim(device.either("type_id", "typeId").orString("")))),
			p("channelIds", jsvalue.Arr(ids...)), p("presentation", jsvalue.Str(description.presentation)),
			p("destination", analysisChannelsNullable(description.destination)), p("limitation", analysisChannelsNullable(description.limitation)),
		))
	}
}

func (catalog *analysisChannelsCatalog) appendChannel(zone analysisChannelsRow, card, sourceKey, key, name, kind, sourceID, label, state string, depth jsvalue.Value) jsvalue.Value {
	p := jsvalue.Property
	meta, ok := analysisChannelsManifest.Channels[key]
	if !ok {
		panic("analysis channels: no metadata for " + key)
	}
	zoneKey := "unassigned"
	if zone != nil {
		zoneKey = zone["id"].jsString()
	}
	id := jsvalue.Str(analysisChannelsHash(strings.Join([]string{zoneKey, card, sourceKey, key}, "|"), 16))
	unit, depthRef := jsvalue.Nil(), jsvalue.Nil()
	if meta.Unit != nil {
		unit = jsvalue.Str(*meta.Unit)
	}
	if depth.Kind != jsvalue.Null {
		depthRef = jsvalue.Str("current_layout")
	}
	availability := "available"
	if kind == "device" && (meta.EdgeField == nil || *meta.EdgeField == "") {
		availability = "unsupported"
	}
	catalog.channels = append(catalog.channels, jsvalue.Obj(
		p("seriesId", id), p("hubEui", catalog.hub), p("zoneId", zone["id"].json()), p("zoneName", zone["name"].orNull()),
		p("cardType", jsvalue.Str(card)), p("sourceKey", jsvalue.Str(sourceKey)), p("channelKey", jsvalue.Str(key)),
		p("displayName", jsvalue.Str(name+" - "+cmp.Or(label, meta.Label))), p("unit", unit),
		p("availability", jsvalue.Str(availability)), p("deviceName", jsvalue.Str(name)),
		p("depthCm", depth), p("depthReference", depthRef), p("sourceKind", jsvalue.Str(kind)),
		p("deviceSourceId", analysisChannelsNullable(sourceID)), p("configurationState", jsvalue.Str(state)),
	))
	return id
}

func (device analysisChannelsRow) describeAnalysisChannels() analysisChannelsDescription {
	deviceType := upperTrim(device.either("type_id", "typeId", "type").orString(""))
	manifest := &analysisChannelsManifest
	chameleon := device.flag("chameleon_enabled", "chameleonEnabled")
	var desc analysisChannelsDescription
	var current []string
	switch deviceType {
	case "DRAGINO_LSN50":
		temp := device.flag("temp_enabled", "tempEnabled")
		rain := device.flag("rain_gauge_enabled", "rainGaugeEnabled")
		flow := device.flag("flow_meter_enabled", "flowMeterEnabled")
		dendro := device.flag("dendro_enabled", "dendroEnabled")
		watermark := device.flag("watermark_evidence", "watermarkEvidence")
		retained := device.flag("watermark_calibration_retained", "watermarkCalibrationRetained")
		soilTemp := watermark && !dendro && !rain && !flow && (!chameleon || retained)
		soilKeys := []string{"swt_1", "swt_2", "swt_3"}
		environmentKeys := []string{"ext_temperature_c"}
		if soilTemp {
			soilKeys = append(soilKeys, "ext_temperature_c")
			environmentKeys = nil
		}
		desc.families = []analysisChannelsFamily{
			{"soil", soilKeys},
			{"environment", append(append(environmentKeys, manifest.Rain...), manifest.Flow...)},
			{"dendro", manifest.Dendro},
			{"device_health", []string{"bat_v"}},
		}
		current = []string{"bat_v"}
		switch {
		case soilTemp:
			current = append(current, "swt_1", "swt_2")
		case chameleon:
			current = append(current, soilKeys...)
		case watermark || (!temp && !rain && !flow && !dendro):
			current = append(current, "swt_1", "swt_2")
		}
		if temp || soilTemp {
			current = append(current, "ext_temperature_c")
		}
		if rain {
			current = append(current, manifest.Rain...)
		}
		if flow {
			current = append(current, manifest.Flow...)
		}
		if dendro {
			current = append(current, manifest.Dendro...)
		}
	case "DRAGINO_SDI12":
		desc.families = []analysisChannelsFamily{{"soil", manifest.SDI12}, {"device_health", []string{"bat_v"}}}
		current = append(device.analysisChannelsSDI12(), "bat_v")
	case "STREGA_VALVE":
		desc.families = []analysisChannelsFamily{{"device_health", manifest.Strega}}
		desc.limitation = "valve_events"
		current = []string{"bat_pct", "ambient_temperature", "relative_humidity"}
		if upperTrim(device.either("valve_generation", "strega_generation", "generation").orString("GEN1")) == "GEN2" {
			current = []string{"bat_v"}
		}
	default:
		policy, found := manifest.Policies[deviceType]
		if !found {
			return analysisChannelsDescription{presentation: "unsupported", limitation: "unsupported_type"}
		}
		desc.families = policy.Families
		desc.presentation, desc.destination, desc.limitation = policy.Presentation, policy.Destination, policy.Limitation
		if chameleon && deviceType == "KIWI_SENSOR" {
			desc.families = slices.Clone(desc.families)
			desc.families[0].Keys = append(slices.Clone(desc.families[0].Keys), "swt_3")
		}
		for _, family := range desc.families {
			current = append(current, family.Keys...)
		}
	}
	if desc.presentation == "" {
		desc.presentation = "timeseries"
	}
	desc.current = make(map[string]bool, len(current))
	for _, key := range current {
		desc.current[key] = true
	}
	return desc
}

func analysisChannelsParseConfig(value storedValue) jsvalue.Value {
	raw, ok := value.text()
	if !ok {
		return jsvalue.Value{}
	}
	parsed, err := jsvalue.Parse([]byte(raw))
	if err != nil {
		return jsvalue.Value{}
	}
	return parsed
}

func (device analysisChannelsRow) analysisChannelsSDI12() []string {
	depths := analysisChannelsParseConfig(device.either("soil_moisture_probe_depths_json", "soilMoistureProbeDepthsJson"))
	layout := analysisChannelsParseConfig(device.either("sdi12_channel_layout_json", "sdi12ChannelLayoutJson"))
	if layout.Get("kind").Kind == jsvalue.String && layout.Get("kind").MustString() == "tensiomark" {
		return analysisChannelsTensiomark(layout)
	}
	var current []string
	for _, key := range analysisChannelsManifest.SDI12 {
		if depths.Get(key).Kind != jsvalue.Undefined {
			current = append(current, key)
		}
	}
	if len(current) != 0 {
		return current
	}
	for _, sensor := range layout.Get("sensors").List {
		channel := sensor.Get("channel").MustNumber()
		if math.IsNaN(channel) || math.Trunc(channel) != channel || channel < 1 || channel > 10 {
			continue
		}
		suffix := strconv.Itoa(int(channel))
		current = append(current, "vwc_"+suffix)
		if kind := sensor.Get("type"); kind.Truthy() && jsvalue.Upper(kind.MustString()) == "TRISCAN" {
			current = append(current, "soil_vic_"+suffix)
		}
	}
	if len(current) != 0 {
		return current
	}
	switch upperTrim(device.either("sdi12_probe_profile", "sdi12ProbeProfile").orString("")) {
	case "TENSIOMARK":
		return []string{"swt_1", "soil_temp_1"}
	case "IMKO_PICO64":
		return []string{"vwc_1", "soil_temp_1"}
	case "HYDRASCOUT":
		return []string{"vwc_1", "soil_temp_1", "soil_ec_1", "vwc_2", "soil_temp_2", "soil_ec_2"}
	}
	return nil
}

// The display policy uses the same qualification as
// osi-sdi12-normalize/tensiomark-live.js validateTensiomarkLayout. It needs
// only the validated channel membership from that result.
func analysisChannelsTensiomark(layout jsvalue.Value) []string {
	if len(layout.Fields) != 6 || layout.Get("version").Kind != jsvalue.Number || layout.Get("version").Num != 1 ||
		!analysisChannelsStringIs(layout.Get("source_unit"), "pF") ||
		!analysisChannelsStringIs(layout.Get("field_order"), "temperature_pf") ||
		!analysisChannelsStringIs(layout.Get("qualification"), "bench_observed") {
		return nil
	}
	sensors := layout.Get("sensors").List
	if len(sensors) < 1 || len(sensors) > 2 {
		return nil
	}
	addresses := map[string]bool{}
	channels := map[float64]bool{}
	var current []string
	for _, sensor := range sensors {
		address, channel := sensor.Get("address"), sensor.Get("channel")
		identity, depth := sensor.Get("identity"), sensor.Get("depth_cm")
		if len(sensor.Fields) != 5 || address.Kind != jsvalue.String ||
			channel.Kind != jsvalue.Number || (channel.Num != 1 && channel.Num != 2) ||
			identity.Kind != jsvalue.String ||
			(depth.Kind != jsvalue.Null && (depth.Kind != jsvalue.Number || depth.Num < 1 || depth.Num > 1000 || math.Trunc(depth.Num) != depth.Num)) ||
			!analysisChannelsStringIs(sensor.Get("calibration_range"), "unverified") {
			return nil
		}
		addr, code := address.MustString(), identity.MustString()
		if !analysisChannelsAddress.MatchString(addr) || !analysisChannelsIdentity.MatchString(code) ||
			!strings.HasPrefix(code, addr) || addresses[addr] || channels[channel.Num] {
			return nil
		}
		addresses[addr], channels[channel.Num] = true, true
		suffix := channel.MustString()
		current = append(current, "swt_"+suffix, "soil_temp_"+suffix)
	}
	return current
}

func analysisChannelsStringIs(value jsvalue.Value, want string) bool {
	return value.Kind == jsvalue.String && value.MustString() == want
}

func analysisChannelsFinite(value jsvalue.Value) jsvalue.Value {
	if value.Kind == jsvalue.Null || value.Kind == jsvalue.Undefined || analysisChannelsStringIs(value, "") {
		return jsvalue.Nil()
	}
	number := value.MustNumber()
	if math.IsNaN(number) || math.IsInf(number, 0) {
		return jsvalue.Nil()
	}
	return jsvalue.Num(number)
}

func analysisChannelsStoredFinite(value storedValue) jsvalue.Value {
	if !value.notNull() || value.is("") {
		return jsvalue.Nil()
	}
	number := value.number()
	if math.IsNaN(number) || math.IsInf(number, 0) {
		return jsvalue.Nil()
	}
	return jsvalue.Num(number)
}

func (device analysisChannelsRow) analysisChannelsDepth(key string) jsvalue.Value {
	deviceType := upperTrim(device.either("type_id", "typeId", "type").orString(""))
	if key == "swt_3" && deviceType == "DRAGINO_LSN50" {
		flag, present := device["chameleon_enabled"]
		if !present {
			flag = device["chameleonEnabled"]
		}
		if flag.number() != 1 && jsvalue.Lower(jsvalue.Trim(flag.orString(""))) != "true" {
			return jsvalue.Nil()
		}
	}
	swtIndex := slices.Index([]string{"swt_1", "swt_2", "swt_3"}, key)
	if swtIndex >= 0 {
		direct := "chameleon_swt" + strconv.Itoa(swtIndex+1) + "_depth_cm"
		if depth := analysisChannelsStoredFinite(device[direct]); depth.Kind != jsvalue.Null {
			return depth
		}
	}
	depths := analysisChannelsParseConfig(device["soil_moisture_probe_depths_json"])
	probeKey := analysisChannelsDepthKey.FindStringSubmatch(key)
	if depths.Kind == jsvalue.Array {
		if swtIndex >= 0 && swtIndex < len(depths.List) {
			return analysisChannelsFinite(depths.List[swtIndex])
		}
		return jsvalue.Nil()
	}
	for _, candidate := range []string{key, strings.Replace(key, "_", "", 1), jsvalue.Upper(key)} {
		mapped := depths.Get(candidate)
		if mapped.Kind == jsvalue.Undefined || mapped.Kind == jsvalue.Null {
			continue
		}
		if depth := analysisChannelsFinite(mapped); depth.Kind != jsvalue.Null && (probeKey == nil || depth.Num > 0) {
			return depth
		}
		break
	}
	if deviceType == "DRAGINO_SDI12" && probeKey != nil {
		layout := analysisChannelsParseConfig(device["sdi12_channel_layout_json"])
		if layout.Kind == jsvalue.Object && layout.Get("kind").Kind == jsvalue.Undefined {
			channel := jsvalue.Str(probeKey[1]).MustNumber()
			for _, sensor := range layout.Get("sensors").List {
				if sensor.Truthy() && sensor.Get("channel").MustNumber() == channel {
					depth := analysisChannelsFinite(sensor.Get("depth_cm"))
					if depth.Num > 0 {
						return depth
					}
					break
				}
			}
		}
	}
	return jsvalue.Nil()
}

type analysisChannelsWeather struct {
	available bool
	provider  map[float64]analysisChannelsRow
	stations  map[float64][]analysisChannelsRow
}

var analysisChannelsWeatherWarning sync.Once

func loadAnalysisChannelsWeather(ctx context.Context, db *farmDB, zones []analysisChannelsRow, userID float64, scoped bool) (analysisChannelsWeather, error) {
	var weather analysisChannelsWeather
	if len(zones) == 0 {
		return weather, nil
	}
	rows, err := analysisChannelsRows(ctx, db, `SELECT name FROM sqlite_master WHERE type = 'table'
		AND name IN ('weather_locations', 'weather_provider_hours', 'weather_station_hours', 'zone_daily_agronomy')`)
	if err != nil {
		return weather, err
	}
	if len(rows) != 4 {
		analysisChannelsWeatherWarning.Do(func() {
			log.Print("analysis channels: weather tables missing (deploy the schema migration); the catalogue lists device sources only")
		})
		return weather, nil
	}
	weather.available = true
	weather.provider, err = analysisChannelsProviderLocations(ctx, db)
	if err != nil {
		return weather, err
	}

	args := make([]any, 0, len(zones)+1)
	for _, zone := range zones {
		args = append(args, zone["id"].number())
	}
	query := `SELECT wsz.zone_id AS zone_id, d.* FROM weather_station_zones wsz JOIN devices d ON d.deveui = wsz.deveui
		WHERE d.deleted_at IS NULL AND d.type_id = 'SENSECAP_S2120' AND wsz.zone_id IN (` + analysisChannelsPlaceholders(len(zones)) + ")"
	if !scoped {
		query += " AND d.user_id = ?"
		args = append(args, userID)
	}
	stations, err := analysisChannelsRows(ctx, db, query+" ORDER BY wsz.zone_id ASC, d.deveui ASC", args...)
	if err != nil {
		return weather, err
	}
	weather.stations = make(map[float64][]analysisChannelsRow)
	for _, station := range stations {
		id := station["zone_id"].number()
		weather.stations[id] = append(weather.stations[id], station)
	}
	return weather, nil
}

func analysisChannelsProviderLocations(ctx context.Context, db *farmDB) (map[float64]analysisChannelsRow, error) {
	zones, err := analysisChannelsRows(ctx, db, `SELECT iz.id, iz.latitude, iz.longitude, iz.timezone, iz.weather_source,
		iz.crop_type, iz.phenological_stage, iz.gateway_device_eui, gl.latitude AS gateway_latitude, gl.longitude AS gateway_longitude
		FROM irrigation_zones iz LEFT JOIN gateway_locations gl ON gl.gateway_device_eui = iz.gateway_device_eui
		WHERE iz.deleted_at IS NULL ORDER BY iz.id`)
	if err != nil {
		return nil, err
	}
	deploymentDefault := jsvalue.Lower(jsvalue.Trim(os.Getenv("OSI_WEATHER_PROVIDER_DEFAULT")))
	if deploymentDefault != "meteoswiss" {
		deploymentDefault = "open_meteo"
	}
	byZone := make(map[float64]string)
	keysSeen := make(map[string]bool)
	var keys []any
	for _, zone := range zones {
		lat := analysisChannelsStoredFinite(zone["latitude"])
		lon := analysisChannelsStoredFinite(zone["longitude"])
		if lat.Kind == jsvalue.Null || lon.Kind == jsvalue.Null {
			lat = analysisChannelsStoredFinite(zone["gateway_latitude"])
			lon = analysisChannelsStoredFinite(zone["gateway_longitude"])
		}
		if lat.Kind == jsvalue.Null || lon.Kind == jsvalue.Null {
			continue
		}
		provider := jsvalue.Lower(jsvalue.Trim(zone["weather_source"].orString("")))
		switch provider {
		case "local":
			continue
		case "open_meteo", "meteoswiss":
		default:
			provider = deploymentDefault
		}
		key := provider + ":" + analysisChannelsLocationCoordinate(lat.Num) + ":" + analysisChannelsLocationCoordinate(lon.Num)
		byZone[zone["id"].number()] = key
		if !keysSeen[key] {
			keysSeen[key] = true
			keys = append(keys, key)
		}
	}
	if len(keys) == 0 {
		return nil, nil
	}
	locations, err := analysisChannelsRows(ctx, db, `SELECT location_key, provider, latitude, longitude, station_id,
		station_name, station_distance_km FROM weather_locations WHERE location_key IN (`+analysisChannelsPlaceholders(len(keys))+")", keys...)
	if err != nil {
		return nil, err
	}
	byKey := make(map[string]analysisChannelsRow, len(locations))
	for _, location := range locations {
		if key, ok := location["location_key"].text(); ok {
			byKey[key] = location
		}
	}
	result := make(map[float64]analysisChannelsRow, len(byZone))
	for id, key := range byZone {
		result[id] = byKey[key]
	}
	return result, nil
}

func analysisChannelsLocationCoordinate(value float64) string {
	rounded := jsnum.Round(value*100) / 100
	fixed, _ := jsnum.ToFixed(rounded, 2)
	if fixed == "-0.00" {
		return "0.00"
	}
	return fixed
}

func analysisChannelsProviderName(row analysisChannelsRow) string {
	coordinate := func(number float64, positive, negative string) string {
		direction := positive
		if number < 0 {
			direction = negative
		}
		fixed, _ := jsnum.ToFixed(math.Abs(number), 2)
		return fixed + "°" + direction
	}
	coords := coordinate(row["latitude"].number(), "N", "S") + " " + coordinate(row["longitude"].number(), "E", "W")
	switch {
	case row["provider"].is("meteoswiss"):
		station := jsvalue.Trim(row["station_id"].orString(""))
		if station == "" {
			return "MeteoSwiss " + coords
		}
		name := "MeteoSwiss " + station
		if stationName := jsvalue.Trim(row["station_name"].orString("")); stationName != "" {
			name += " " + stationName
		}
		if distance := analysisChannelsStoredFinite(row["station_distance_km"]); distance.Kind != jsvalue.Null {
			name += " (" + jsvalue.Num(jsnum.Round(distance.Num)).MustString() + " km)"
		}
		return name
	case row["provider"].is("open_meteo"):
		return "Open-Meteo " + coords
	default:
		if provider := jsvalue.Trim(row["provider"].orString("")); provider != "" {
			return provider + " " + coords
		}
		return coords
	}
}

func (catalog *analysisChannelsCatalog) appendWeather(zone analysisChannelsRow, weather analysisChannelsWeather) {
	if !weather.available {
		return
	}
	zoneID := zone["id"].number()
	add := func(kind, sourceKey, name string, owner storedValue, provider string) {
		for _, key := range analysisChannelsManifest.Weather[kind] {
			catalog.appendChannel(zone, "environment", sourceKey, key, name, kind, "", "", "current", jsvalue.Nil())
			catalog.keep(zone, owner, provider, nil)
		}
	}
	if location := weather.provider[zoneID]; location != nil {
		sourceKey := "weather-src-" + analysisChannelsHash(location["location_key"].jsString(), 12)
		add("weather_provider", sourceKey, analysisChannelsProviderName(location), location["location_key"], location["provider"].orString(""))
	}
	for i, station := range weather.stations[zoneID] {
		sourceKey := "station-src-" + analysisChannelsHash(cmp.Or(station.eui(), "null"), 12)
		add("weather_station", sourceKey, station.deviceName(i)+" (hourly)", station["deveui"], "")
	}
	name := cmp.Or(jsvalue.Trim(zone["name"].orString("")), "Zone "+zone["id"].jsString())
	add("zone_daily_agronomy", "agronomy-src-zone", name+" daily agronomy", zone["id"], "")
}
