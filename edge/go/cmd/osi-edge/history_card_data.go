package main

// Read-only port of the History API Router's card data branches at 86d3e16c:
// GET /api/history/zones/:zoneId/cards/:cardId/data and
// GET /api/history/gateways/:gatewayEui/cards/:cardId/data, with
// buildCardData, the range, view and aggregation rules of osi-history-router
// and the calendar, interpretation and soil profile rules of
// osi-history-helper. Series are aggregated in history_card_aggregate.go.
// Only a stored active season is used: none is seeded and nothing is written.

import (
	"context"
	"errors"
	"math"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"osi-edge/internal/httpbody"
	"osi-edge/internal/jsdate"
	"osi-edge/internal/jsnum"
	"osi-edge/internal/jstimezone"
	"osi-edge/internal/jsvalue"
)

func init() {
	registerWithCatch("GET", "/api/history/zones/:zoneId/cards/:cardId/data", (*backend).readZoneHistoryCardData, historyRouterCatch)
	registerWithCatch("GET", "/api/history/gateways/:gatewayEui/cards/:cardId/data", (*backend).readGatewayHistoryCardData, historyRouterCatch)
}

var (
	historyZoneCardDataPath    = regexp.MustCompile(`^/api/history/zones/[^/]+/cards/[^/]+/data$`)
	historyGatewayCardDataPath = regexp.MustCompile(`^/api/history/gateways/[^/]+/cards/[^/]+/data$`)
	historySeasonDay           = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`)
)

const (
	historyMaxPointsPerSeries = 2000
	historyMaxPointsTotal     = 30000
	historyMaxEvents          = 200
	historyMaxInterpretations = 20
)

var historyCardMethods = map[string]string{
	"soil":        "soil-status-priority",
	"dendro":      "dendro-status-priority",
	"environment": "environment-status-priority",
	"irrigation":  "irrigation-event-priority",
	"gateway":     "gateway-status-priority",
}

// historyCardData is one card with the part of the router's scopeContext its
// data reads. zone is nil for the gateway card.
type historyCardData struct {
	card     historyCard
	zone     analysisChannelsRow
	gateway  string
	devices  []analysisChannelsRow
	timezone string
	season   analysisChannelsRow
}

// historyQueryText is the string of the first truthy query value; found is
// false when every value is falsy.
func historyQueryText(query jsvalue.Value, keys ...string) (text string, found bool, err error) {
	for _, key := range keys {
		if value := query.Get(key); value.Truthy() {
			text, err = value.CoerceString()
			return text, true, err
		}
	}
	return "", false, nil
}

// historyAdvancedView reports a view query of "advanced", trimmed.
func historyAdvancedView(r *http.Request) bool {
	text, _, err := historyQueryText(httpbody.ParseQuery(r.URL.RawQuery), "view")
	return err == nil && jsvalue.Trim(text) == "advanced"
}

func (b *backend) readZoneHistoryCardData(w http.ResponseWriter, r *http.Request, path params, _ httpbody.Body) {
	session, ok := b.historyCardsAdmit(w, r, http.MethodGet, historyZoneCardDataPath)
	if !ok {
		return
	}
	ctx := r.Context()
	zoneID, zone, cards, problem := b.historyZone(ctx, session, path["zoneId"])
	if problem != nil {
		historyError(w, problem.status, problem.text)
		return
	}
	seasons, err := analysisChannelsRows(ctx, b.db,
		"SELECT * FROM zone_seasons WHERE zone_id = ? AND is_active = 1 ORDER BY starts_on DESC, id DESC LIMIT 1", zoneID)
	if err != nil {
		historyError(w, 500, zoneDBMessage(err))
		return
	}
	data := historyCardData{zone: zone, timezone: zone["timezone"].orString("UTC")}
	if len(seasons) > 0 {
		data.season = seasons[0]
	}
	b.respondHistoryCardData(w, r, data, cards, path["cardId"])
}

func (b *backend) readGatewayHistoryCardData(w http.ResponseWriter, r *http.Request, path params, _ httpbody.Body) {
	session, ok := b.historyCardsAdmit(w, r, http.MethodGet, historyGatewayCardDataPath)
	if !ok {
		return
	}
	eui, devices, cards, problem := b.historyGateway(r.Context(), session, path["gatewayEui"])
	if problem != nil {
		historyError(w, problem.status, problem.text)
		return
	}
	timezone := os.Getenv("TZ")
	if timezone == "" {
		timezone = "UTC"
	}
	data := historyCardData{gateway: eui, devices: devices, timezone: timezone}
	b.respondHistoryCardData(w, r, data, cards, path["cardId"])
}

// respondHistoryCardData is findCard and buildCardData.
func (b *backend) respondHistoryCardData(w http.ResponseWriter, r *http.Request, data historyCardData, cards []historyCard, rawID string) {
	card, found := findHistoryCard(cards, rawID)
	if !found {
		historyError(w, 404, "History card not found")
		return
	}
	data.card = card
	build := b.historyDeviceCardData
	switch data.card.kind {
	case "irrigation":
		build = b.historyIrrigationCardData
	case "gateway":
		build = b.historyGatewayCardData
	}
	fields, err := build(r.Context(), data, httpbody.ParseQuery(r.URL.RawQuery), time.Now())
	var problem historyRequestError
	switch {
	case errors.As(err, &problem):
		historyError(w, problem.status, problem.text)
	case err != nil:
		historyError(w, 500, zoneDBMessage(err))
	default:
		respond(w, 200, fields...)
	}
}

// historyRequestError is HR.httpError.
type historyRequestError struct {
	status int
	text   string
}

func (e historyRequestError) Error() string { return e.text }

func historyBadRequest(text string) error { return historyRequestError{400, text} }

// historyRange is parseRangeSelection's result. from and to are the response's
// strings; start and end are their instants, and valid reports that both
// parse.
type historyRange struct {
	label, from, to, timezone string
	start, end                int64
	valid                     bool
	season                    analysisChannelsRow
}

func (r historyRange) json() jsvalue.Value {
	out := jsvalue.Obj(
		jsvalue.Property("label", jsvalue.Str(r.label)),
		jsvalue.Property("from", jsvalue.Str(r.from)),
		jsvalue.Property("to", jsvalue.Str(r.to)),
		jsvalue.Property("timezone", jsvalue.Str(r.timezone)),
	)
	if r.season != nil {
		out.Set(jsvalue.Property("seasonId", r.season["id"].json()))
		out.Set(jsvalue.Property("seasonUuid", r.season["season_uuid"].orNull()))
		out.Set(jsvalue.Property("seasonName", r.season["name"].orNull()))
	}
	return out
}

// historySeasonBoundary is seasonBoundaryIso. A calendar day is not checked
// further, so a stored impossible day passes through as text.
func historySeasonBoundary(value storedValue, clock string) (string, bool) {
	raw := jsvalue.Trim(value.orString(""))
	if raw == "" {
		return "", false
	}
	if historySeasonDay.MatchString(raw) {
		return raw + clock, true
	}
	at, ok := sensorHistoryInstant(jsvalue.Str(raw))
	if !ok {
		return "", false
	}
	return jsdate.ISOString(time.UnixMilli(at)), true
}

var historyRangeDurations = map[string]time.Duration{
	"12h": 12 * time.Hour, "24h": 24 * time.Hour, "7d": 7 * 24 * time.Hour, "30d": 30 * 24 * time.Hour,
}

// historyParseRange is parseRangeSelection. Only zone cards support a season,
// and only with a stored active one.
func historyParseRange(query jsvalue.Value, data historyCardData, now time.Time) (historyRange, error) {
	fail := func(err error) (historyRange, error) { return historyRange{}, err }
	config := historyCardConfigs[data.card.kind]
	raw, found, err := historyQueryText(query, "range")
	if err != nil {
		return fail(err)
	}
	if !found {
		raw = config.defaultRange
	}
	out := historyRange{label: jsvalue.Lower(jsvalue.Trim(raw)), timezone: data.timezone}
	_, relative := historyRangeDurations[out.label]
	seasonal := out.label == "season" && config.scope == "zone"
	if !relative && out.label != "custom" && !(seasonal && data.season != nil) {
		if seasonal {
			return fail(historyBadRequest("Season range is unavailable for this zone"))
		}
		return fail(historyBadRequest("Unsupported range"))
	}
	bounds := [2]string{}
	for i, key := range []string{"from", "to"} {
		text, _, err := historyQueryText(query, key)
		if err != nil {
			return fail(err)
		}
		bounds[i] = jsvalue.Trim(text)
	}
	if seasonal {
		if bounds[0] != "" || bounds[1] != "" {
			return fail(historyBadRequest("Season range uses zone season boundaries; use custom for explicit from/to"))
		}
		from, okFrom := historySeasonBoundary(data.season["starts_on"], "T00:00:00.000Z")
		to, okTo := historySeasonBoundary(data.season["ends_on"], "T23:59:59.999Z")
		start, startOK := sensorHistoryInstant(jsvalue.Str(from))
		end, endOK := sensorHistoryInstant(jsvalue.Str(to))
		if !okFrom || !okTo || (startOK && endOK && end <= start) {
			return fail(historyBadRequest("Season range is unavailable for this zone"))
		}
		out.from, out.to, out.start, out.end, out.valid = from, to, start, end, startOK && endOK
		out.season = data.season
		return out, nil
	}
	switch {
	case bounds[0] != "" || bounds[1] != "":
		if bounds[0] == "" || bounds[1] == "" {
			return fail(historyBadRequest("Both from and to are required when using an explicit range"))
		}
		start, startOK := sensorHistoryInstant(jsvalue.Str(bounds[0]))
		end, endOK := sensorHistoryInstant(jsvalue.Str(bounds[1]))
		if !startOK || !endOK || end <= start {
			return fail(historyBadRequest("Invalid from/to range"))
		}
		out.start, out.end = start, end
	case out.label == "custom":
		return fail(historyBadRequest("Custom range requires from and to"))
	default:
		out.end = now.UnixMilli()
		out.start = out.end - historyRangeDurations[out.label].Milliseconds()
	}
	out.from, out.to = jsdate.ISOString(time.UnixMilli(out.start)), jsdate.ISOString(time.UnixMilli(out.end))
	out.valid = true
	return out, nil
}

// historyParseSelection is the range, view and aggregation checks every card
// runs, in the router's order.
func historyParseSelection(query jsvalue.Value, data historyCardData, now time.Time) (selected historyRange, view, aggregation string, err error) {
	fail := func(err error) (historyRange, string, string, error) { return historyRange{}, "", "", err }
	config := historyCardConfigs[data.card.kind]
	if selected, err = historyParseRange(query, data, now); err != nil {
		return fail(err)
	}
	view, found, err := historyQueryText(query, "view")
	if err != nil {
		return fail(err)
	}
	if !found {
		view = config.defaultView
	}
	if view = jsvalue.Trim(view); !slices.Contains(config.views, view) {
		return fail(historyBadRequest("Unsupported view"))
	}
	aggregation, found, err = historyQueryText(query, "aggregation")
	if err != nil {
		return fail(err)
	}
	if !found {
		aggregation = "auto"
	}
	aggregation = jsvalue.Lower(jsvalue.Trim(aggregation))
	if !slices.Contains([]string{"auto", "raw", "15m", "hourly", "daily", "weekly"}, aggregation) {
		return fail(historyBadRequest("Unsupported aggregation"))
	}
	return selected, view, aggregation, nil
}

// historyAggregationLevel is resolveAggregation.
func historyAggregationLevel(requested string, r historyRange) string {
	if requested != "auto" {
		return requested
	}
	seconds := 0.0
	known := r.valid && r.end > r.start
	if known {
		seconds = float64(r.end-r.start) / 1000
	}
	const day = 24 * 60 * 60
	switch {
	case r.label == "7d":
		return "hourly"
	case r.label == "30d":
		return "daily"
	case r.label == "season":
		if known && seconds > 120*day {
			return "weekly"
		}
		return "daily"
	case !known || seconds <= day:
		return "raw"
	case seconds <= 2*day:
		return "15m"
	case seconds <= 8*day:
		return "hourly"
	case seconds <= 120*day:
		return "daily"
	}
	return "weekly"
}

func historyBucketSeconds(level string) jsvalue.Value {
	if step, ok := historyBucketSteps[level]; ok {
		return jsvalue.Num(step.Seconds())
	}
	return jsvalue.Nil()
}

// historyNumber serializes NaN, the port's missing number, as null.
func historyNumber(value float64) jsvalue.Value {
	if math.IsNaN(value) || math.IsInf(value, 0) {
		return jsvalue.Nil()
	}
	return jsvalue.Num(value)
}

func historyRound(value float64) float64 { return jsnum.Round(value*1000) / 1000 }

// historyLimits is the response's limits; only device cards name a total.
func historyLimits(total, truncated bool) jsvalue.Value {
	out := jsvalue.Obj(jsvalue.Property("maxPointsPerSeries", jsvalue.Num(historyMaxPointsPerSeries)))
	if total {
		out.Set(jsvalue.Property("maxPointsTotal", jsvalue.Num(historyMaxPointsTotal)))
	}
	out.Set(jsvalue.Property("maxEvents", jsvalue.Num(historyMaxEvents)))
	out.Set(jsvalue.Property("maxInterpretations", jsvalue.Num(historyMaxInterpretations)))
	out.Set(jsvalue.Property("truncated", jsvalue.Bool(truncated)))
	return out
}

// historyCardEnvelope is the leading members every card data response shares.
func historyCardEnvelope(data historyCardData, selected historyRange, view string) []jsvalue.Field {
	return []jsvalue.Field{
		jsvalue.Property("generatedAt", jsvalue.Str(timestamp())),
		jsvalue.Property("seriesIdentityVersion", jsvalue.Num(2)),
		jsvalue.Property("cardId", jsvalue.Str(data.card.id)),
		jsvalue.Property("cardType", jsvalue.Str(data.card.kind)),
		jsvalue.Property("view", jsvalue.Str(view)),
		jsvalue.Property("timezone", jsvalue.Str(selected.timezone)),
		jsvalue.Property("syncState", jsvalue.Str("local")),
		jsvalue.Property("range", selected.json()),
	}
}

func historyFreshness(dataAsOf jsvalue.Value) jsvalue.Value {
	return jsvalue.Obj(jsvalue.Property("dataAsOf", dataAsOf), jsvalue.Property("syncState", jsvalue.Str("local")))
}

// historyDeviceCardData is buildDeviceCardData for soil, dendro and
// environment cards. A card exists only with a source that has a usable
// DevEUI, so the router's answer without sources cannot occur.
func (b *backend) historyDeviceCardData(ctx context.Context, data historyCardData, query jsvalue.Value, now time.Time) ([]jsvalue.Field, error) {
	selected, view, requested, err := historyParseSelection(query, data, now)
	if err != nil {
		return nil, err
	}
	kind := data.card.kind
	devices := data.card.sources
	sourceKey, _, err := historyQueryText(query, "sourceKey", "source_key")
	if err != nil {
		return nil, err
	}
	if sourceKey = jsvalue.Trim(sourceKey); sourceKey != "" {
		if kind != "soil" && kind != "environment" {
			return nil, historyBadRequest("Source filtering is only available for merged Soil and Environment cards")
		}
		devices = slices.DeleteFunc(slices.Clone(devices), func(device analysisChannelsRow) bool {
			eui := device.eui()
			return eui == "" || kind+"-src-"+analysisChannelsHash(eui, 12) != sourceKey
		})
		if len(devices) == 0 {
			return nil, historyBadRequest("Unknown history source")
		}
	}
	// The season's days are the only bounds that can fail to parse.
	if !selected.valid {
		return nil, historyBadRequest("aggregateRows requires a valid start/end range for bucketed aggregation")
	}

	latest, err := b.historyCardLatestRows(ctx, "device_data", devices)
	if err != nil {
		return nil, err
	}
	seen := make([]storedValue, 0, len(latest))
	for _, row := range latest {
		seen = append(seen, row["recorded_at"])
	}
	dataAsOf := historyLatestStored(seen)

	channels, sources := historyCardChannelSources(kind, devices)
	aggregate, err := b.historyAggregateCard(ctx, historyAggregateInput{
		kind: kind, zoneID: data.zone["id"].arg(), channels: channels, sources: sources,
		level: historyAggregationLevel(requested, selected), timezone: selected.timezone,
		start: selected.start, end: selected.end, now: now.UnixMilli(),
		rollups: selected.label == "30d" || selected.label == "season" || requested == "daily" || requested == "weekly",
	})
	if err != nil {
		return nil, err
	}

	method := historyCardMethods[kind]
	series, calendarRows, truncated, pointCount, lastPoint := historySeries(kind, channels, sources, aggregate)
	availability := jsvalue.Obj(
		jsvalue.Property("available", jsvalue.Bool(len(aggregate.reasons) == 0)),
		jsvalue.Property("reasons", historyStrings(aggregate.reasons)),
	)
	profiles, calendar, interpretations := jsvalue.Arr(), jsvalue.Nil(), jsvalue.Arr()
	if len(aggregate.reasons) == 0 {
		if kind == "soil" {
			profiles = historySoilProfiles(latest, sources, aggregate, channels)
		}
		var state string
		calendar, state = historyCalendar(kind, selected, calendarRows, nil, aggregate.coverage, aggregate.confidence, now)
		interpretations = historyInterpretations(kind, state, selected, aggregate.coverage, aggregate.confidence, now)
	}
	if !dataAsOf.truthy() {
		dataAsOf = lastPoint
	}
	location := "UTC"
	alignment := "request_anchored"
	if aggregate.level == "daily" {
		location, alignment = historyZoneName(selected.timezone), "zone_calendar"
	}
	return append(historyCardEnvelope(data, selected, view),
		jsvalue.Property("availability", availability),
		jsvalue.Property("aggregation", jsvalue.Obj(
			jsvalue.Property("level", jsvalue.Str(aggregate.level)),
			jsvalue.Property("bucketTimezone", jsvalue.Str(location)),
			jsvalue.Property("bucketAlignment", jsvalue.Str(alignment)),
			jsvalue.Property("coveredFrom", jsvalue.Str(selected.from)),
			jsvalue.Property("coveredTo", jsvalue.Str(selected.to)),
			jsvalue.Property("bucketSizeSeconds", historyBucketSeconds(aggregate.level)),
			jsvalue.Property("coveragePct", historyNumber(aggregate.coverage)),
			jsvalue.Property("coverageConfidence", jsvalue.Str(aggregate.confidence)),
			jsvalue.Property("pointCount", jsvalue.Num(float64(pointCount))),
			jsvalue.Property("source", jsvalue.Str(aggregate.source)),
			jsvalue.Property("dominantStatusMethod", jsvalue.Str(method)),
		)),
		jsvalue.Property("limits", historyLimits(true, truncated)),
		jsvalue.Property("series", series),
		jsvalue.Property("profiles", profiles),
		jsvalue.Property("events", jsvalue.Arr()),
		jsvalue.Property("calendar", calendar),
		jsvalue.Property("interpretations", interpretations),
		jsvalue.Property("freshness", historyFreshness(dataAsOf.json())),
		jsvalue.Property("advancedFields", jsvalue.Obj()),
	), nil
}

// historyEventCardData is the response of the two cards without series.
func historyEventCardData(data historyCardData, selected historyRange, view, level string, truncated bool, events []jsvalue.Value, calendar jsvalue.Value, state string, dataAsOf jsvalue.Value, now time.Time) []jsvalue.Field {
	return append(historyCardEnvelope(data, selected, view),
		jsvalue.Property("aggregation", jsvalue.Obj(
			jsvalue.Property("level", jsvalue.Str(level)),
			jsvalue.Property("bucketSizeSeconds", historyBucketSeconds(level)),
			jsvalue.Property("coveragePct", jsvalue.Nil()),
			jsvalue.Property("coverageConfidence", jsvalue.Str("unknown")),
			jsvalue.Property("pointCount", jsvalue.Num(float64(len(events)))),
			jsvalue.Property("dominantStatusMethod", jsvalue.Str(historyCardMethods[data.card.kind])),
		)),
		jsvalue.Property("limits", historyLimits(false, truncated)),
		jsvalue.Property("series", jsvalue.Arr()),
		jsvalue.Property("profiles", jsvalue.Arr()),
		jsvalue.Property("events", jsvalue.Arr(events...)),
		jsvalue.Property("calendar", calendar),
		jsvalue.Property("interpretations", historyInterpretations(data.card.kind, state, selected, math.NaN(), "unknown", now)),
		jsvalue.Property("freshness", historyFreshness(dataAsOf)),
		jsvalue.Property("advancedFields", jsvalue.Obj()),
	)
}

// historyIrrigationCardData is buildIrrigationCardData. The bounds compare as
// text with created_at, as in the reference.
func (b *backend) historyIrrigationCardData(ctx context.Context, data historyCardData, query jsvalue.Value, now time.Time) ([]jsvalue.Field, error) {
	selected, view, requested, err := historyParseSelection(query, data, now)
	if err != nil {
		return nil, err
	}
	rows, err := analysisChannelsRows(ctx, b.db,
		"SELECT id, action, reason, duration_minutes, created_at, valve_deveui, payload_json FROM irrigation_events WHERE irrigation_zone_id = ? AND created_at >= ? AND created_at <= ? ORDER BY created_at ASC LIMIT ?",
		data.zone["id"].arg(), selected.from, selected.to, historyMaxEvents+1)
	if err != nil {
		return nil, err
	}
	truncated := len(rows) > historyMaxEvents
	if truncated {
		rows = rows[:historyMaxEvents]
	}
	events := make([]jsvalue.Value, 0, len(rows))
	times := make([]storedValue, 0, len(rows))
	for _, row := range rows {
		duration := jsvalue.Nil()
		if value := row["duration_minutes"]; value.notNull() {
			duration = historyNumber(value.number())
		}
		times = append(times, row["created_at"])
		events = append(events, jsvalue.Obj(
			jsvalue.Property("id", jsvalue.Str(row["id"].jsString())),
			jsvalue.Property("type", jsvalue.Str("irrigation")),
			jsvalue.Property("t", row["created_at"].json()),
			jsvalue.Property("end", jsvalue.Nil()),
			jsvalue.Property("label", jsvalue.Str(row["action"].orString("Irrigation"))),
			jsvalue.Property("severity", jsvalue.Str("info")),
			jsvalue.Property("metadata", jsvalue.Obj(
				jsvalue.Property("reason", row["reason"].orNull()),
				jsvalue.Property("durationMinutes", duration),
				jsvalue.Property("valveDeveui", row["valve_deveui"].orNull()),
				jsvalue.Property("payload", row["payload_json"].orNull()),
			)),
		))
	}
	calendar, state := historyCalendar("irrigation", selected, nil, times, math.NaN(), "unknown", now)
	return historyEventCardData(data, selected, view, historyAggregationLevel(requested, selected), truncated,
		events, calendar, state, historyLatestStored(times).json(), now), nil
}

// historyGatewayCardData is buildGatewayCardData: the calendar dates each
// owned device's latest uplink.
func (b *backend) historyGatewayCardData(ctx context.Context, data historyCardData, query jsvalue.Value, now time.Time) ([]jsvalue.Field, error) {
	selected, view, requested, err := historyParseSelection(query, data, now)
	if err != nil {
		return nil, err
	}
	latest, err := b.historyCardLatestRows(ctx, "device_data", data.devices)
	if err != nil {
		return nil, err
	}
	locations, err := analysisChannelsRows(ctx, b.db,
		"SELECT updated_at FROM gateway_locations WHERE gateway_device_eui = ? LIMIT 1", data.gateway)
	if err != nil {
		return nil, err
	}
	var rows []historyCalendarRow
	var seen []storedValue
	for _, row := range latest {
		rows = append(rows, historyCalendarRow{recordedAt: row["recorded_at"], coverage: math.NaN()})
		seen = append(seen, row["recorded_at"])
	}
	if len(locations) > 0 {
		seen = append(seen, locations[0]["updated_at"])
	}
	calendar, state := historyCalendar("gateway", selected, rows, nil, math.NaN(), "unknown", now)
	return historyEventCardData(data, selected, view, historyAggregationLevel(requested, selected), false,
		nil, calendar, state, historyLatestStored(seen).json(), now), nil
}

// historyStatus is statusForCardValue over one channel value.
func historyStatus(kind, channel string, value float64) jsvalue.Value {
	if math.IsNaN(value) {
		return jsvalue.Nil()
	}
	var status string
	switch kind {
	case "soil":
		status = historySoilStatus(value)
	case "dendro":
		switch channel {
		case "dendro_ratio":
			status = historyDendroStatus(value, math.NaN(), math.NaN())
		case "dendro_stem_change_um":
			status = historyDendroStatus(math.NaN(), math.NaN(), value)
		case "dendro_delta_mm":
			status = historyDendroStatus(math.NaN(), value*1000, math.NaN())
		}
	case "environment":
		switch channel {
		case "ambient_temperature":
			status = historyEnvironmentStatus(value, math.NaN(), math.NaN())
		case "relative_humidity":
			status = historyEnvironmentStatus(math.NaN(), value, math.NaN())
		case "rain_mm_per_hour":
			status = historyEnvironmentStatus(math.NaN(), math.NaN(), value)
		}
	}
	if status == "" {
		return jsvalue.Nil()
	}
	return jsvalue.Str(status)
}

// The classify*Status rules with their default thresholds. NaN is a missing
// value.
func historySoilStatus(kpa float64) string {
	switch {
	case math.IsNaN(kpa):
		return "no_data"
	case kpa > 50:
		return "dry_stress"
	case kpa < 22:
		return "wet_excess"
	}
	return "optimal"
}

func historyDendroStatus(ratio, shrinkageUm, growthUm float64) string {
	switch {
	case ratio < 0.5:
		return "incomplete_night_recovery"
	case shrinkageUm >= 400:
		return "high_shrinkage_stress"
	case growthUm <= 0:
		return "reduced_growth"
	case math.IsNaN(ratio) && math.IsNaN(shrinkageUm) && math.IsNaN(growthUm):
		return "no_data"
	}
	return "normal_growth"
}

func historyEnvironmentStatus(temperature, humidity, rain float64) string {
	switch {
	case temperature >= 35:
		return "heat_stress"
	case temperature <= 5:
		return "cold_stress"
	case humidity >= 90:
		return "high_humidity"
	case rain >= 1:
		return "rain_day"
	case math.IsNaN(temperature) && math.IsNaN(humidity) && math.IsNaN(rain):
		return "no_data"
	}
	return "normal"
}

// historyZoneName is normalizeTimezone: the stored name, or UTC when Intl
// refuses it.
func historyZoneName(timezone string) string {
	name := jsvalue.Trim(timezone)
	if name == "" || jstimezone.Canonical(name) == "" {
		return "UTC"
	}
	return name
}

// historyCalendarRow is one row of calendarRowsFromSeries, or a device's
// latest uplink on the gateway card. coverage is NaN when the row has none.
type historyCalendarRow struct {
	recordedAt storedValue
	values     map[string]float64
	coverage   float64
}

func (row historyCalendarRow) value(channel string) float64 {
	if value, ok := row.values[channel]; ok {
		return value
	}
	return math.NaN()
}

// historyCalendarInstant is localDateKey's reading of a stored time: a number
// is milliseconds, anything else is parsed.
func historyCalendarInstant(value storedValue) (int64, bool) {
	switch number := value.raw.(type) {
	case int64:
		return number, number != 0
	case float64:
		return int64(number), number != 0 && !math.IsNaN(number) && !math.IsInf(number, 0)
	}
	if !value.truthy() {
		return 0, false
	}
	return sensorHistoryInstant(value.json())
}

// historyDayStatus is one day's state and its marker states.
func historyDayStatus(kind string, rows []historyCalendarRow, events int, now time.Time) (state string, markers []string) {
	var statuses, priority []string
	switch kind {
	case "soil":
		sum, count := 0.0, 0.0
		for _, row := range rows {
			swt, n := 0.0, 0.0
			for _, channel := range []string{"swt_1", "swt_2", "swt_3"} {
				if value := row.value(channel); !math.IsNaN(value) {
					swt, n = swt+value, n+1
				}
			}
			if n > 0 {
				sum, count = sum+historyRound(swt/n), count+1
			}
		}
		state = "no_data"
		if count > 0 {
			state = historySoilStatus(sum / count)
		}
	case "dendro":
		for _, row := range rows {
			statuses = append(statuses, historyDendroStatus(row.value("dendro_ratio"), math.NaN(), row.value("dendro_stem_change_um")))
		}
		priority = []string{"incomplete_night_recovery", "high_shrinkage_stress", "reduced_growth", "normal_growth"}
	case "environment":
		for _, row := range rows {
			temperature := row.value("ambient_temperature")
			if math.IsNaN(temperature) {
				temperature = row.value("ext_temperature_c")
			}
			statuses = append(statuses, historyEnvironmentStatus(temperature, row.value("relative_humidity"), row.value("rain_mm_per_hour")))
		}
		priority = []string{"heat_stress", "cold_stress", "high_humidity", "rain_day", "normal"}
	case "irrigation":
		switch {
		case events >= 3:
			state = "high_irrigation_frequency"
		case events > 0:
			state = "irrigation_event"
		default:
			state = "no_irrigation"
		}
	case "gateway":
		var seen []string
		for _, row := range rows {
			if row.recordedAt.truthy() {
				seen = append(seen, row.recordedAt.jsString())
			}
		}
		state = "no_data"
		if len(seen) > 0 {
			slices.Sort(seen)
			if at, ok := sensorHistoryInstant(jsvalue.Str(seen[len(seen)-1])); ok {
				state = "normal"
				if jsnum.Round(float64(now.UnixMilli()-at)/1000) > 600 {
					state = "offline"
				}
			}
		}
	}
	if priority == nil {
		if state != "no_data" {
			markers = []string{state}
		}
		return state, markers
	}
	// Dendro and environment mark every distinct status of the day.
	for _, status := range statuses {
		if status != "no_data" && !slices.Contains(markers, status) {
			markers = append(markers, status)
		}
	}
	state = "no_data"
	for _, status := range priority {
		if slices.Contains(markers, status) {
			return status, markers
		}
	}
	return state, markers
}

func historyMarkerSeverity(status string) string {
	switch status {
	case "dry_stress", "wet_excess", "high_shrinkage_stress", "incomplete_night_recovery", "heat_stress",
		"cold_stress", "high_irrigation_frequency", "possible_ineffective_irrigation", "offline":
		return "warning"
	case "no_data":
		return "unknown"
	}
	return "info"
}

// historyCalendar is buildCardCalendar and buildCalendar over the zone's local
// dates of the range. coverage and confidence are the card's aggregate, filed
// under each row's text date. state is latestCalendarState.
func historyCalendar(kind string, selected historyRange, rows []historyCalendarRow, events []storedValue, coverage float64, confidence string, now time.Time) (calendar jsvalue.Value, state string) {
	timezone := historyZoneName(selected.timezone)
	loc := jstimezone.Location(timezone)
	dateOf := func(at int64) string { return time.UnixMilli(at).In(loc).Format("2006-01-02") }
	rowsByDate := map[string][]historyCalendarRow{}
	eventsByDate := map[string]int{}
	covered := map[string]bool{}
	observed := map[string]bool{}
	for _, row := range rows {
		if row.recordedAt.truthy() {
			text := row.recordedAt.jsString()
			covered[text[:min(10, len(text))]] = true
		}
		if at, ok := historyCalendarInstant(row.recordedAt); ok {
			key := dateOf(at)
			observed[key] = true
			rowsByDate[key] = append(rowsByDate[key], row)
		}
	}
	for _, event := range events {
		if at, ok := historyCalendarInstant(event); ok {
			key := dateOf(at)
			observed[key] = true
			eventsByDate[key]++
		}
	}
	var dates []string
	if selected.valid && selected.end > selected.start {
		first, errFirst := time.Parse("2006-01-02", dateOf(selected.start))
		last := dateOf(selected.end - 1)
		for date := first; errFirst == nil; date = date.AddDate(0, 0, 1) {
			key := date.Format("2006-01-02")
			if key > last {
				break
			}
			dates = append(dates, key)
			if key == last {
				break
			}
		}
	} else {
		for key := range observed {
			dates = append(dates, key)
		}
		slices.Sort(dates)
	}

	days := make([]jsvalue.Value, 0, len(dates))
	last, meaningful := "no_data", ""
	for _, date := range dates {
		dayRows, eventCount := rowsByDate[date], eventsByDate[date]
		status, markerStates := historyDayStatus(kind, dayRows, eventCount, now)
		pct, how := coverage, confidence
		if !covered[date] {
			sum, count := 0.0, 0.0
			for _, row := range dayRows {
				if !math.IsNaN(row.coverage) {
					sum, count = sum+row.coverage, count+1
				}
			}
			pct, how = math.NaN(), "unknown"
			if count > 0 {
				pct, how = historyRound(sum/count), "derived"
			}
		}
		counts := jsvalue.Obj(
			jsvalue.Property("sampleCount", jsvalue.Num(float64(len(dayRows)))),
			jsvalue.Property("eventCount", jsvalue.Num(float64(eventCount))),
		)
		markers := make([]jsvalue.Value, 0, len(markerStates))
		for _, marker := range markerStates {
			markers = append(markers, jsvalue.Obj(
				jsvalue.Property("type", jsvalue.Str("state")),
				jsvalue.Property("severity", jsvalue.Str(historyMarkerSeverity(marker))),
				jsvalue.Property("labelKey", jsvalue.Str("history.calendar.marker."+kind+"."+marker)),
				jsvalue.Property("params", counts),
			))
		}
		days = append(days, jsvalue.Obj(
			jsvalue.Property("date", jsvalue.Str(date)),
			jsvalue.Property("state", jsvalue.Str(status)),
			jsvalue.Property("coveragePct", historyNumber(pct)),
			jsvalue.Property("coverageConfidence", jsvalue.Str(how)),
			jsvalue.Property("summary", jsvalue.Obj(
				jsvalue.Property("key", jsvalue.Str("history.calendar.summary."+kind+"."+status)),
				jsvalue.Property("params", counts),
			)),
			jsvalue.Property("metrics", counts),
			jsvalue.Property("markers", jsvalue.Arr(markers...)),
		))
		last = status
		if status != "no_data" && status != "no_irrigation" {
			meaningful = status
		}
	}
	if meaningful != "" {
		last = meaningful
	}
	return jsvalue.Obj(
		jsvalue.Property("timezone", jsvalue.Str(timezone)),
		jsvalue.Property("days", jsvalue.Arr(days...)),
	), last
}

// historyInterpretations is buildCardInterpretations over
// buildLocalInterpretations. At most two rules apply, within the limit.
func historyInterpretations(kind, state string, selected historyRange, coverage float64, confidence string, now time.Time) jsvalue.Value {
	var items []jsvalue.Value
	add := func(rule, severity, key string, params, evidence jsvalue.Value) {
		items = append(items, jsvalue.Obj(
			jsvalue.Property("id", jsvalue.Str(rule)),
			jsvalue.Property("confidence", jsvalue.Nil()),
			jsvalue.Property("ruleId", jsvalue.Str(rule)),
			jsvalue.Property("severity", jsvalue.Str(severity)),
			jsvalue.Property("titleKey", jsvalue.Str("history.interpretation."+key+".title")),
			jsvalue.Property("bodyKey", jsvalue.Str("history.interpretation."+key+".body")),
			jsvalue.Property("params", params),
			jsvalue.Property("evidence", jsvalue.Arr(evidence)),
			jsvalue.Property("source", jsvalue.Str("local-rule")),
		))
	}
	if kind == "soil" && state == "dry_stress" {
		add("root-zone-dry", "warning", "rootZoneDry",
			jsvalue.Obj(jsvalue.Property("hoursDry", jsvalue.Nil())),
			jsvalue.Obj(
				jsvalue.Property("type", jsvalue.Str("status")),
				jsvalue.Property("status", jsvalue.Str("dry_stress")),
				jsvalue.Property("since", jsvalue.Nil()),
			))
	}
	future := selected.valid && selected.start >= now.UnixMilli()
	if !future && (confidence == "unknown" || coverage < 80) {
		severity := "warning"
		if confidence == "unknown" {
			severity = "info"
		}
		params := jsvalue.Obj(
			jsvalue.Property("coveragePct", historyNumber(coverage)),
			jsvalue.Property("coverageConfidence", jsvalue.Str(confidence)),
		)
		add("data-coverage-gap", severity, "dataCoverageGap", params, jsvalue.Obj(
			jsvalue.Property("type", jsvalue.Str("coverage")),
			jsvalue.Property("coveragePct", historyNumber(coverage)),
			jsvalue.Property("coverageConfidence", jsvalue.Str(confidence)),
		))
	}
	if state == "incomplete_night_recovery" {
		add("incomplete-night-recovery", "warning", "incompleteNightRecovery",
			jsvalue.Obj(jsvalue.Property("recoveryRatio", jsvalue.Nil())),
			jsvalue.Obj(
				jsvalue.Property("type", jsvalue.Str("dendro_status")),
				jsvalue.Property("status", jsvalue.Str("incomplete_night_recovery")),
			))
	}
	return jsvalue.Arr(items...)
}

// historySeries is buildSeriesFromAggregate over the per-source aggregates and
// truncateSeries, with the calendar rows of calendarRowsFromSeries and the
// latest point time.
func historySeries(kind string, channels []historyChannel, sources []historySource, aggregate historyAggregate) (series jsvalue.Value, rows []historyCalendarRow, truncated bool, count int, lastPoint storedValue) {
	method := jsvalue.Str(historyCardMethods[kind])
	byTime := map[string]*historyCalendarRow{}
	var times []storedValue
	var out []jsvalue.Value
	for i, slot := range aggregate.slots {
		source, channel := sources[slot.source], channels[slot.channel]
		points := aggregate.points[i]
		if len(points) > historyMaxPointsPerSeries {
			truncated = true
			points = points[len(points)-historyMaxPointsPerSeries:]
		}
		count += len(points)
		encoded := make([]jsvalue.Value, 0, len(points))
		for _, point := range points {
			value := point.latest
			if math.IsNaN(value) {
				value = point.mean
			}
			status := point.status
			if !status.Truthy() {
				status = historyStatus(kind, channel.id, value)
			}
			if point.raw {
				encoded = append(encoded, jsvalue.Obj(
					jsvalue.Property("t", jsvalue.Str(point.t)),
					jsvalue.Property("value", historyNumber(value)),
					jsvalue.Property("unit", channel.unitValue()),
					jsvalue.Property("dominantStatus", status),
					jsvalue.Property("dominantStatusMethod", method),
					jsvalue.Property("quality", jsvalue.Str("ok")),
				))
			} else {
				quality := "gap"
				if point.count > 0 || !math.IsNaN(value) {
					switch {
					case math.IsNaN(point.coverage):
						quality = "unknown"
					case point.coverage >= 90:
						quality = "ok"
					case point.coverage >= 50:
						quality = "partial"
					}
				}
				unit := point.unit
				if !unit.Truthy() {
					unit = channel.unitValue()
				}
				encoded = append(encoded, jsvalue.Obj(
					jsvalue.Property("t", jsvalue.Str(point.t)),
					jsvalue.Property("bucketStart", jsvalue.Str(point.t)),
					jsvalue.Property("bucketEnd", jsvalue.Str(point.end)),
					jsvalue.Property("value", historyNumber(value)),
					jsvalue.Property("min", historyNumber(point.min)),
					jsvalue.Property("max", historyNumber(point.max)),
					jsvalue.Property("mean", historyNumber(point.mean)),
					jsvalue.Property("median", historyNumber(point.median)),
					jsvalue.Property("latest", historyNumber(point.latest)),
					jsvalue.Property("dominantStatus", status),
					jsvalue.Property("dominantStatusMethod", method),
					jsvalue.Property("coveragePct", historyNumber(point.coverage)),
					jsvalue.Property("coverageConfidence", jsvalue.Str(point.confidence)),
					jsvalue.Property("count", jsvalue.Num(point.count)),
					jsvalue.Property("unit", unit),
					jsvalue.Property("quality", jsvalue.Str(quality)),
				))
			}
			if point.t == "" {
				continue
			}
			times = append(times, storedOf(point.t))
			// A missing value describes a gap, not a measurement.
			if math.IsNaN(value) {
				continue
			}
			key := point.t + "|" + source.id
			row := byTime[key]
			if row == nil {
				row = &historyCalendarRow{recordedAt: storedOf(point.t), values: map[string]float64{}, coverage: math.NaN()}
				byTime[key] = row
			}
			row.values[channel.id] = value
			if !point.raw {
				row.coverage = point.coverage
			}
		}
		depth := jsvalue.Nil()
		if kind == "soil" {
			depth = source.device.analysisChannelsDepth(channel.id)
		}
		label := channel.label
		// Only soil cards have swt_ channels.
		if number, ok := strings.CutPrefix(channel.id, "swt_"); ok {
			label = "Soil tension " + number
		}
		out = append(out, jsvalue.Obj(
			jsvalue.Property("id", jsvalue.Str(source.id+":"+channel.id)),
			jsvalue.Property("deviceSourceId", jsvalue.Str(source.id)),
			jsvalue.Property("sourceKey", jsvalue.Str(kind+"-src-"+analysisChannelsHash(source.eui, 12))),
			jsvalue.Property("channelKey", jsvalue.Str(channel.id)),
			jsvalue.Property("sourceLabel", jsvalue.Str(source.device.deviceName(source.index))),
			jsvalue.Property("label", jsvalue.Str(label)),
			jsvalue.Property("unit", channel.unitValue()),
			jsvalue.Property("depthCm", depth),
			jsvalue.Property("metadataBasis", jsvalue.Str("current_configuration")),
			jsvalue.Property("points", jsvalue.Arr(encoded...)),
		))
	}
	keys := make([]string, 0, len(byTime))
	for key := range byTime {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	for _, key := range keys {
		rows = append(rows, *byTime[key])
	}
	return jsvalue.Arr(out...), rows, truncated, count, historyLatestStored(times)
}

// historySoilProfiles is buildSoilProfiles: each source's latest stored value
// per depth, else the value of its latest series point.
func historySoilProfiles(latest []analysisChannelsRow, sources []historySource, aggregate historyAggregate, channels []historyChannel) jsvalue.Value {
	var out []jsvalue.Value
	for s, source := range sources {
		row := analysisChannelsRow{}
		for _, candidate := range latest {
			if rainHistoryEUI(candidate["deveui"].orString("")) == source.eui {
				row = candidate
				break
			}
		}
		// Labels number the channels of this source alone.
		number := 0
		for c, channel := range channels {
			if channel.id == "swt_3" && !source.swt3 {
				continue
			}
			number++
			value, ok := historyStoredNumber(row[channel.id])
			if !ok {
				for i, slot := range aggregate.slots {
					if slot.source == s && slot.channel == c {
						value, ok = historyLastValue(aggregate.points[i])
					}
				}
			}
			if !ok {
				continue
			}
			out = append(out, jsvalue.Obj(
				jsvalue.Property("id", jsvalue.Str(channel.id)),
				jsvalue.Property("deviceSourceId", jsvalue.Str(source.id)),
				jsvalue.Property("sourceKey", jsvalue.Str("soil-src-"+analysisChannelsHash(source.eui, 12))),
				jsvalue.Property("channelKey", jsvalue.Str(channel.id)),
				jsvalue.Property("label", jsvalue.Str("Soil "+strconv.Itoa(number))),
				jsvalue.Property("sourceLabel", jsvalue.Str(source.device.deviceName(source.index))),
				jsvalue.Property("depthCm", source.device.analysisChannelsDepth(channel.id)),
				jsvalue.Property("value", jsvalue.Num(value)),
				jsvalue.Property("unit", channel.unitValue()),
				jsvalue.Property("metadataBasis", jsvalue.Str("current_configuration")),
				jsvalue.Property("status", jsvalue.Str(historySoilStatus(value))),
			))
		}
	}
	return jsvalue.Arr(out...)
}

// historyLastValue is latestSeriesPoint's value: the point with the latest
// time, even when it has none.
func historyLastValue(points []historyPoint) (float64, bool) {
	best, bestAt := math.NaN(), int64(math.MinInt64)
	for _, point := range points {
		if at, ok := sensorHistoryInstant(jsvalue.Str(point.t)); ok && at > bestAt {
			best, bestAt = point.latest, at
		}
	}
	return best, !math.IsNaN(best)
}
