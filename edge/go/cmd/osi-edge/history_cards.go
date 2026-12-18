package main

// Read-only port of the History API Router's two card summary branches at
// 86d3e16c: GET /api/history/zones/:zoneId/cards and
// GET /api/history/gateways/:gatewayEui/cards, with buildCardSummaries and
// osi-history-helper's deriveCardsForZone and classify*Status warning rules.
// Admission and card resolution are shared with the card data routes
// (history_card_data.go).

import (
	"cmp"
	"context"
	"math"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	"osi-edge/internal/auth"
	"osi-edge/internal/httpbody"
	"osi-edge/internal/jsdate"
	"osi-edge/internal/jsnum"
	"osi-edge/internal/jsvalue"
)

func init() {
	registerWithCatch("GET", "/api/history/zones/:zoneId/cards", (*backend).listZoneHistoryCards, historyRouterCatch)
	registerWithCatch("GET", "/api/history/gateways/:gatewayEui/cards", (*backend).listGatewayHistoryCards, historyRouterCatch)
}

var (
	historyZoneCardsPath    = regexp.MustCompile(`^/api/history/zones/[^/]+/cards$`)
	historyGatewayCardsPath = regexp.MustCompile(`^/api/history/gateways/[^/]+/cards$`)
	historyGatewayPrefix    = regexp.MustCompile(`^/api/history/gateways/[^/]+/`)
)

// historyCardsAdmit is verifyBearer, the refusal of the advanced view on a
// /data path, scopeCheckForRoute and the branch's own method and path match,
// in that order. It answers the request itself when ok is false. The card
// preference writes (history_card_preferences.go) are admitted here too.
func (b *backend) historyCardsAdmit(w http.ResponseWriter, r *http.Request, method string, path *regexp.Regexp) (session auth.Session, ok bool) {
	session, failure := auth.VerifyBearer(r.Header.Get("Authorization"), time.Now().UnixMilli(), recentActuationsSecret)
	if failure != nil {
		historyAuthFailure(w, failure)
		return session, false
	}
	ctx := r.Context()
	target := requestTargetPath(r)
	if strings.HasSuffix(target, "/data") && historyAdvancedView(r) {
		historyError(w, 404, "Not found")
		return session, false
	}
	if scopedAccess() {
		if problem := b.historyAccountProblem(ctx, session); problem != nil {
			historyError(w, problem.status, problem.text)
			return session, false
		}
		// Gateway history is for admins; assertSettingsAdmin is the same
		// assertAuthenticatedRole(db, principal, 'admin') call.
		if historyGatewayPrefix.MatchString(target) {
			if problem := b.assertSettingsAdmin(ctx, session); problem != nil {
				historyError(w, problem.status, problem.message)
				return session, false
			}
		}
	}
	if r.Method != method || !path.MatchString(target) {
		historyError(w, 404, "History endpoint not found")
		return session, false
	}
	return session, true
}

// historyCardsOwner filters zone and gateway resolution: the token's own rows
// when scoped access is off, account-wide reads when it is on.
func historyCardsOwner(session auth.Session) []any {
	if scopedAccess() {
		return nil
	}
	return []any{session.UserID}
}

type historyCard struct {
	id, kind string
	// sources is sourceDevicesForCard; the gateway card lists none.
	sources []analysisChannelsRow
}

// historyCardScope is the part of the router's scopeContext a summary reads.
// gateway is empty for a zone.
type historyCardScope struct {
	zoneID  storedValue
	gateway string
	// devices are a gateway's own, whose uplinks date its card.
	devices []analysisChannelsRow
	season  bool
}

// historyZone is getOwnedZoneContext: the parsed zone ID, the live zone row
// the caller may read and its cards with their source devices.
func (b *backend) historyZone(ctx context.Context, session auth.Session, raw string) (zoneID float64, zone analysisChannelsRow, cards []historyCard, problem *historyProblem) {
	// Number.parseInt: leading digits count and the rest is ignored.
	zoneID = statsParseInt(raw)
	if math.IsNaN(zoneID) || math.IsInf(zoneID, 0) {
		return 0, nil, nil, &historyProblem{400, "Invalid zone ID"}
	}
	owner := historyCardsOwner(session)
	args := append([]any{zoneID}, owner...)
	zones, err := analysisChannelsRows(ctx, b.db, `SELECT id, zone_uuid, timezone, EXISTS (
		SELECT 1 FROM zone_seasons WHERE zone_id = irrigation_zones.id AND is_active = 1
	) AS has_season FROM irrigation_zones WHERE id = ?`+
		rainOwnerSQL("irrigation_zones", owner)+" AND deleted_at IS NULL LIMIT 1", args...)
	if err != nil {
		return 0, nil, nil, &historyProblem{500, zoneDBMessage(err)}
	}
	if len(zones) == 0 {
		return 0, nil, nil, &historyProblem{404, "Zone not found or access denied"}
	}
	zone = zones[0]
	devices, err := analysisChannelsDevices(ctx, b.db, " AND d.irrigation_zone_id = ?"+rainOwnerSQL("d", owner), args...)
	if err != nil {
		return 0, nil, nil, &historyProblem{500, zoneDBMessage(err)}
	}
	// The router lists sources in SQL deveui order.
	slices.SortStableFunc(devices, func(a, b analysisChannelsRow) int {
		return strings.Compare(a["deveui"].jsString(), b["deveui"].jsString())
	})
	return zoneID, zone, historyZoneCards(jsvalue.Trim(zone["zone_uuid"].orString("")), devices), nil
}

// historyGateway is getGatewayContext: the normalized EUI, the gateway's live
// devices the caller may read and its hub card.
func (b *backend) historyGateway(ctx context.Context, session auth.Session, raw string) (eui string, devices []analysisChannelsRow, cards []historyCard, problem *historyProblem) {
	eui = rainHistoryEUI(raw)
	if eui == "" {
		return "", nil, nil, &historyProblem{400, "Invalid gateway EUI"}
	}
	owner := historyCardsOwner(session)
	args := append([]any{eui}, owner...)
	zones, err := analysisChannelsRows(ctx, b.db, "SELECT id FROM irrigation_zones WHERE gateway_device_eui = ?"+
		rainOwnerSQL("irrigation_zones", owner)+" AND deleted_at IS NULL LIMIT 1", args...)
	if err != nil {
		return "", nil, nil, &historyProblem{500, zoneDBMessage(err)}
	}
	devices, err = analysisChannelsRows(ctx, b.db, "SELECT * FROM devices WHERE gateway_device_eui = ?"+
		rainOwnerSQL("devices", owner)+" AND deleted_at IS NULL ORDER BY deveui ASC", args...)
	if err != nil {
		return "", nil, nil, &historyProblem{500, zoneDBMessage(err)}
	}
	if len(zones) == 0 && len(devices) == 0 {
		return "", nil, nil, &historyProblem{404, "Gateway not found or access denied"}
	}
	return eui, devices, []historyCard{{id: eui + ":gateway:hub", kind: "gateway"}}, nil
}

// findHistoryCard is findCard: the card named by the trimmed id.
func findHistoryCard(cards []historyCard, rawID string) (historyCard, bool) {
	id := jsvalue.Trim(rawID)
	index := slices.IndexFunc(cards, func(card historyCard) bool { return card.id == id })
	if index < 0 {
		return historyCard{}, false
	}
	return cards[index], true
}

func (b *backend) listZoneHistoryCards(w http.ResponseWriter, r *http.Request, path params, _ httpbody.Body) {
	session, ok := b.historyCardsAdmit(w, r, http.MethodGet, historyZoneCardsPath)
	if !ok {
		return
	}
	ctx := r.Context()
	_, zone, cards, problem := b.historyZone(ctx, session, path["zoneId"])
	if problem != nil {
		historyError(w, problem.status, problem.text)
		return
	}
	scope := historyCardScope{zoneID: zone["id"], season: zone["has_season"].truthy()}
	generatedAt, summaries, err := b.historyCardSummaries(ctx, session.UserID, scope, cards)
	if err != nil {
		historyError(w, 500, zoneDBMessage(err))
		return
	}
	respond(w, 200,
		jsvalue.Property("zoneId", zone["id"].json()),
		jsvalue.Property("zoneUuid", zone["zone_uuid"].orNull()),
		jsvalue.Property("generatedAt", jsvalue.Str(generatedAt)),
		jsvalue.Property("cards", summaries),
	)
}

func (b *backend) listGatewayHistoryCards(w http.ResponseWriter, r *http.Request, path params, _ httpbody.Body) {
	session, ok := b.historyCardsAdmit(w, r, http.MethodGet, historyGatewayCardsPath)
	if !ok {
		return
	}
	ctx := r.Context()
	eui, devices, cards, problem := b.historyGateway(ctx, session, path["gatewayEui"])
	if problem != nil {
		historyError(w, problem.status, problem.text)
		return
	}
	scope := historyCardScope{gateway: eui, devices: devices}
	generatedAt, summaries, err := b.historyCardSummaries(ctx, session.UserID, scope, cards)
	if err != nil {
		historyError(w, 500, zoneDBMessage(err))
		return
	}
	respond(w, 200,
		jsvalue.Property("gatewayEui", jsvalue.Str(eui)),
		jsvalue.Property("generatedAt", jsvalue.Str(generatedAt)),
		jsvalue.Property("cards", summaries),
	)
}

// historyZoneCards is deriveCardsForZone: soil, one dendro card per device in
// DevEUI order, environment and irrigation. A merged card needs one source
// with a usable DevEUI. A zone without a uuid has no cards.
func historyZoneCards(zoneUUID string, devices []analysisChannelsRow) []historyCard {
	if zoneUUID == "" {
		return nil
	}
	sources := func(isSource func(analysisChannelsRow) bool) (matched []analysisChannelsRow, identified bool) {
		for _, device := range devices {
			if isSource(device) {
				matched = append(matched, device)
				identified = identified || device.eui() != ""
			}
		}
		return matched, identified
	}
	classified := func(kind string) func(analysisChannelsRow) bool {
		return func(device analysisChannelsRow) bool { return sensorHistorySource(device, kind, "") }
	}
	var cards []historyCard
	merged := func(kind, key string, isSource func(analysisChannelsRow) bool) {
		if matched, identified := sources(isSource); identified {
			cards = append(cards, historyCard{zoneUUID + ":" + kind + ":" + key, kind, matched})
		}
	}

	merged("soil", "root-zone", classified("soil"))
	dendro, _ := sources(classified("dendro"))
	slices.SortStableFunc(dendro, func(a, b analysisChannelsRow) int { return cmp.Compare(a.eui(), b.eui()) })
	for _, device := range dendro {
		eui := device.eui()
		if eui == "" {
			continue
		}
		var own []analysisChannelsRow
		for _, other := range dendro {
			if other.eui() == eui {
				own = append(own, other)
			}
		}
		cards = append(cards, historyCard{zoneUUID + ":dendro:dendro-src-" + analysisChannelsHash(eui, 12), "dendro", own})
	}
	merged("environment", "microclimate", classified("environment"))
	merged("irrigation", "zone-valves", func(device analysisChannelsRow) bool {
		return upperTrim(device["type_id"].orString("")) == "STREGA_VALVE"
	})
	return cards
}

var historyCardConfigs = map[string]struct {
	scope, title, subtitle, defaultView, defaultRange string
	views                                             []string
}{
	"soil": {"zone", "Soil Moisture", "Root-zone tension", "soil-profile", "24h",
		[]string{"soil-profile", "line-chart", "calendar", "irrigation-response"}},
	"dendro": {"zone", "Dendro - Growth Timeline", "Stem movement and recovery", "growth-timeline", "7d",
		[]string{"growth-timeline", "line-chart", "stress-events", "calendar"}},
	"environment": {"zone", "Environment - Microclimate", "Temperature, humidity, and rain context", "line-chart", "24h",
		[]string{"line-chart", "daily-min-max", "calendar"}},
	"irrigation": {"zone", "Irrigation - Events", "Valve actions and irrigation outcomes", "event-timeline", "7d",
		[]string{"event-timeline", "calendar"}},
	"gateway": {"gateway", "Gateway - Hub Status", "Local gateway connectivity", "status-overview", "24h",
		[]string{"status-overview"}},
}

// historyCardSummaries is buildCardSummaries: the caller's own stored
// preferences over each card's latest uplinks. Nothing is written.
func (b *backend) historyCardSummaries(ctx context.Context, userID float64, scope historyCardScope, cards []historyCard) (string, jsvalue.Value, error) {
	fail := func(err error) (string, jsvalue.Value, error) { return "", jsvalue.Value{}, err }
	now := time.Now()
	clause, key := "scope_type = 'zone' AND zone_id = ?", scope.zoneID.arg()
	if scope.gateway != "" {
		clause, key = "scope_type = 'gateway' AND gateway_eui = ?", any(scope.gateway)
	}
	stored, err := analysisChannelsRows(ctx, b.db,
		"SELECT * FROM history_card_preferences WHERE user_id = ? AND "+clause, userID, key)
	if err != nil {
		return fail(err)
	}
	preferences := map[string]analysisChannelsRow{}
	var opened []string
	for _, row := range stored {
		id := row["card_id"].jsString()
		if _, seen := preferences[id]; !seen {
			opened = append(opened, id)
		}
		preferences[id] = row
	}
	opened = slices.DeleteFunc(opened, func(id string) bool { return !preferences[id]["last_opened_at"].truthy() })
	slices.SortStableFunc(opened, func(a, b string) int {
		return historyNewerFirst(preferences[a]["last_opened_at"], preferences[b]["last_opened_at"])
	})

	summaries := make([]jsvalue.Value, 0, len(cards))
	for _, card := range cards {
		devices := card.sources
		if card.kind == "gateway" {
			devices = scope.devices
		}
		latest, err := b.historyCardLatestRows(ctx, "device_data", devices)
		if err != nil {
			return fail(err)
		}
		seen := make([]storedValue, 0, len(latest)+1)
		for _, row := range latest {
			seen = append(seen, row["recorded_at"])
		}
		lastSeen := historyLatestStored(seen)
		battery := historyCardBattery(latest)
		unknown := jsvalue.Obj(jsvalue.Property("status", jsvalue.Str("unknown")))
		calibration := jsvalue.Nil()
		critical := false

		switch card.kind {
		case "soil":
			chameleons, err := b.historyCardLatestRows(ctx, "chameleon_readings", devices)
			if err != nil {
				return fail(err)
			}
			calibration = historyCalibrationStatus(devices, chameleons)
			critical = historySoilWarning(latest, devices)
		case "dendro":
			critical = slices.ContainsFunc(latest, func(row analysisChannelsRow) bool {
				ratio, ok := historyStoredNumber(row["dendro_ratio"])
				return ok && ratio < 0.5
			})
		case "environment":
			// Humidity and rain are informational; temperature alone warns.
			critical = slices.ContainsFunc(latest, func(row analysisChannelsRow) bool {
				temperature, ok := historyStoredNumber(row["ambient_temperature"])
				return ok && (temperature >= 35 || temperature <= 5)
			})
		case "irrigation":
			events, err := analysisChannelsRows(ctx, b.db,
				"SELECT MAX(created_at) AS last_event_at, COUNT(*) AS event_count FROM irrigation_events WHERE irrigation_zone_id = ?",
				scope.zoneID.arg())
			if err != nil {
				return fail(err)
			}
			lastSeen = historyLatestStored([]storedValue{lastSeen, events[0]["last_event_at"]})
			// Three or more events over the zone's whole history.
			critical = events[0]["event_count"].number() >= 3
			battery = unknown
		case "gateway":
			locations, err := analysisChannelsRows(ctx, b.db,
				"SELECT updated_at FROM gateway_locations WHERE gateway_device_eui = ? LIMIT 1", scope.gateway)
			if err != nil {
				return fail(err)
			}
			if len(locations) > 0 {
				lastSeen = historyLatestStored([]storedValue{lastSeen, locations[0]["updated_at"]})
			}
			// Offline after ten minutes; a gateway never seen is no warning.
			if at, ok := sensorHistoryInstant(lastSeen.json()); ok && lastSeen.truthy() {
				critical = jsnum.Round(float64(now.UnixMilli()-at)/1000) > 600
			}
			battery = unknown
		}

		summarySources := card.sources
		labels := make([]jsvalue.Value, 0, len(summarySources))
		items := make([]jsvalue.Value, 0, len(summarySources))
		for i, device := range summarySources {
			name := jsvalue.Str(device.deviceName(i))
			labels = append(labels, name)
			items = append(items, historySourceDevice(card.kind, name, device))
		}
		label := jsvalue.Nil()
		if len(labels) == 1 {
			label = labels[0]
		}

		config := historyCardConfigs[card.kind]
		ranges := []string{"12h", "24h", "7d", "30d"}
		// Only advertise a stored active season. This reader never seeds one.
		if scope.season {
			ranges = append(ranges, "season")
		}

		preference := preferences[card.id]
		score := 0.0
		if count := preference["open_count"]; count.truthy() {
			score = count.number()
		}
		if critical {
			score++
		}
		rank := jsvalue.Nil()
		if index := slices.Index(opened, card.id); index >= 0 {
			rank = jsvalue.Num(float64(index + 1))
		}
		order := jsvalue.Nil()
		if value := preference["manual_order"]; value.notNull() {
			order = jsvalue.Num(value.number())
		}
		pinned := historyColumn{value: preference["pinned"], present: true}.isDefault()

		summaries = append(summaries, jsvalue.Obj(
			jsvalue.Property("cardId", jsvalue.Str(card.id)),
			jsvalue.Property("cardType", jsvalue.Str(card.kind)),
			jsvalue.Property("scope", jsvalue.Str(config.scope)),
			jsvalue.Property("title", jsvalue.Str(config.title)),
			jsvalue.Property("subtitle", jsvalue.Str(config.subtitle)),
			jsvalue.Property("defaultView", jsvalue.Str(config.defaultView)),
			jsvalue.Property("views", historyStrings(config.views)),
			jsvalue.Property("supportedRanges", historyStrings(ranges)),
			jsvalue.Property("defaultRange", jsvalue.Str(config.defaultRange)),
			jsvalue.Property("sourceDeviceCount", jsvalue.Num(float64(len(summarySources)))),
			jsvalue.Property("sourceLabel", label),
			jsvalue.Property("sourceLabels", jsvalue.Arr(labels...)),
			jsvalue.Property("sourceDevices", jsvalue.Arr(items...)),
			jsvalue.Property("metadata", jsvalue.Obj(
				jsvalue.Property("lastSeenAt", lastSeen.json()),
				jsvalue.Property("battery", battery),
				jsvalue.Property("signal", unknown),
				jsvalue.Property("coveragePct", jsvalue.Nil()),
				jsvalue.Property("coverageConfidence", jsvalue.Str("unknown")),
				jsvalue.Property("syncState", jsvalue.Str("local")),
				jsvalue.Property("calibrationStatus", calibration),
			)),
			jsvalue.Property("availability", jsvalue.Obj(
				jsvalue.Property("available", jsvalue.Bool(true)),
				jsvalue.Property("reasons", jsvalue.Arr()),
			)),
			jsvalue.Property("ordering", jsvalue.Obj(
				jsvalue.Property("pinned", jsvalue.Bool(pinned)),
				jsvalue.Property("score", jsvalue.Num(score)),
				jsvalue.Property("recentRank", rank),
				jsvalue.Property("manualOrder", order),
				jsvalue.Property("criticalAlert", jsvalue.Bool(critical)),
			)),
		))
	}
	return jsdate.ISOString(now), jsvalue.Arr(summaries...), nil
}

// historyCardLatestRows is the newest row of table for each source DevEUI, in
// DevEUI order. table is device_data or chameleon_readings.
func (b *backend) historyCardLatestRows(ctx context.Context, table string, devices []analysisChannelsRow) ([]analysisChannelsRow, error) {
	var euis []string
	for _, device := range devices {
		if eui := device.eui(); eui != "" {
			euis = append(euis, eui)
		}
	}
	slices.Sort(euis)
	var latest []analysisChannelsRow
	for _, eui := range slices.Compact(euis) {
		rows, err := analysisChannelsRows(ctx, b.db,
			"SELECT * FROM "+table+" WHERE deveui = ? ORDER BY recorded_at DESC, id DESC LIMIT 1", eui)
		if err != nil {
			return nil, err
		}
		latest = append(latest, rows...)
	}
	return latest, nil
}

// historyNewerFirst is the reference's Date.parse(right) - Date.parse(left); a
// value that does not parse compares equal.
func historyNewerFirst(left, right storedValue) int {
	a, okLeft := sensorHistoryInstant(left.json())
	b, okRight := sensorHistoryInstant(right.json())
	if !okLeft || !okRight {
		return 0
	}
	return cmp.Compare(b, a)
}

// historyLatestStored is HR.latestIso: the newest truthy value as it is
// stored, or null.
func historyLatestStored(values []storedValue) storedValue {
	values = slices.DeleteFunc(slices.Clone(values), func(value storedValue) bool { return !value.truthy() })
	if len(values) == 0 {
		return storedValue{}
	}
	slices.SortStableFunc(values, historyNewerFirst)
	return values[0]
}

// historyStoredNumber is toFiniteNumber: null and an empty string are missing,
// not zero.
func historyStoredNumber(value storedValue) (float64, bool) {
	if !value.notNull() || value.is("") {
		return 0, false
	}
	number := value.number()
	return number, !math.IsNaN(number) && !math.IsInf(number, 0)
}

// historyCardBattery is HR.latestBatteryMetric: volts before percent, from the
// newest row that has either.
func historyCardBattery(latest []analysisChannelsRow) jsvalue.Value {
	rows := slices.Clone(latest)
	slices.SortStableFunc(rows, func(a, b analysisChannelsRow) int {
		return historyNewerFirst(a["recorded_at"], b["recorded_at"])
	})
	for _, row := range rows {
		for _, metric := range [][2]string{{"bat_v", "V"}, {"bat_pct", "%"}} {
			if value, ok := historyStoredNumber(row[metric[0]]); ok {
				return jsvalue.Obj(
					jsvalue.Property("status", jsvalue.Str("ok")),
					jsvalue.Property("latest", jsvalue.Num(value)),
					jsvalue.Property("unit", jsvalue.Str(metric[1])),
				)
			}
		}
	}
	return jsvalue.Obj(jsvalue.Property("status", jsvalue.Str("unknown")))
}

// historyChameleonFlag is Number(device.chameleon_enabled || 0) === 1.
func historyChameleonFlag(device analysisChannelsRow) bool {
	value := device["chameleon_enabled"]
	return value.truthy() && value.number() == 1
}

// historyCalibrationStatus is calibrationStatusForCard: null without a
// Chameleon source, else pending before unknown before the first stored one.
func historyCalibrationStatus(devices, readings []analysisChannelsRow) jsvalue.Value {
	if !slices.ContainsFunc(devices, historyChameleonFlag) {
		return jsvalue.Nil()
	}
	var statuses []string
	for _, row := range readings {
		if status := jsvalue.Trim(row["calibration_status"].orString("")); status != "" {
			statuses = append(statuses, status)
		}
	}
	switch {
	case len(statuses) == 0:
		return jsvalue.Str("unknown")
	case slices.Contains(statuses, "pending"):
		return jsvalue.Str("pending")
	case slices.Contains(statuses, "unknown"):
		return jsvalue.Str("unknown")
	}
	return jsvalue.Str(statuses[0])
}

// historySoilWarning is soilRowsHaveWarning: a row whose mean tension is above
// 50 kPa or below 22 kPa. SWT3 of an LSN50 without Chameleon does not count.
func historySoilWarning(latest, devices []analysisChannelsRow) bool {
	third := map[string]bool{}
	for _, device := range devices {
		third[device.eui()] = upperTrim(device["type_id"].orString("")) != "DRAGINO_LSN50" ||
			device.flag("chameleon_enabled", "chameleon_enabled")
	}
	for _, row := range latest {
		columns := []string{"swt_1", "swt_2", "swt_3"}
		if !third[row["deveui"].jsString()] {
			columns = columns[:2]
		}
		sum, count := 0.0, 0.0
		for _, column := range columns {
			if value, ok := historyStoredNumber(row[column]); ok {
				sum, count = sum+value, count+1
			}
		}
		if count > 0 && (sum/count > 50 || sum/count < 22) {
			return true
		}
	}
	return false
}

// historySourceDevice is one displaySourceDevices entry. The DevEUI itself is
// not sent, only its hashed source key.
func historySourceDevice(kind string, name jsvalue.Value, device analysisChannelsRow) jsvalue.Value {
	typeID := jsvalue.Trim(device["type_id"].orString(""))
	wireType, sourceKey := jsvalue.Nil(), jsvalue.Nil()
	if typeID != "" {
		wireType = jsvalue.Str(typeID)
	}
	if eui := device.eui(); eui != "" {
		sourceKey = jsvalue.Str(kind + "-src-" + analysisChannelsHash(eui, 12))
	}
	item := jsvalue.Obj(
		jsvalue.Property("name", name),
		jsvalue.Property("typeId", wireType),
		jsvalue.Property("role", jsvalue.Str(kind)),
		jsvalue.Property("sourceKey", sourceKey),
	)
	if kind == "soil" && jsvalue.Upper(typeID) == "DRAGINO_LSN50" {
		item.Set(jsvalue.Property("chameleonEnabled", jsvalue.Bool(historyChameleonFlag(device))))
	}
	return item
}

func historyStrings(values []string) jsvalue.Value {
	out := make([]jsvalue.Value, len(values))
	for i, value := range values {
		out[i] = jsvalue.Str(value)
	}
	return jsvalue.Arr(out...)
}
