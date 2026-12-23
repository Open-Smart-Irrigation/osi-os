package main

// The OSI Server bundle: its cache and refresh, its precedence over local
// values, the display status, the recommendation drift and the local irrigation
// overlay.

import (
	"context"
	"errors"
	"math"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"time"

	"osi-edge/internal/auth"
	"osi-edge/internal/jsnum"
	"osi-edge/internal/jsvalue"
)

// zoneEnvBundle is one zone_shared_environment row; the zero value is none.
type zoneEnvBundle struct {
	summary, generatedAt, observedAt, lastReceivedAt jsvalue.Value
}

func (b *backend) zoneEnvShared(ctx context.Context, zoneUUID jsvalue.Value) (zoneEnvBundle, error) {
	none := zoneEnvBundle{generatedAt: jsvalue.Nil(), observedAt: jsvalue.Nil(), lastReceivedAt: jsvalue.Nil()}
	uuid := zoneEnvString(zoneUUID)
	if uuid == "" {
		return none, nil
	}
	row, err := b.zoneEnvRow(ctx, "SELECT summary_json,shared_generated_at,shared_observed_at,last_received_at FROM zone_shared_environment WHERE zone_uuid=? LIMIT 1", uuid)
	if err != nil {
		return none, err
	}
	summary := zoneEnvJSON(row.Get("summary_json"))
	if !summary.Truthy() {
		return none, nil
	}
	return zoneEnvBundle{summary, zoneEnvTrim(row.Get("shared_generated_at")),
		zoneEnvTrim(row.Get("shared_observed_at")), zoneEnvTrim(row.Get("last_received_at"))}, nil
}

// zoneEnvLink is the account's server link; the zero value is unlinked.
type zoneEnvLink struct {
	user          float64
	server, token string
}

// zoneEnvLinked is getLinkedServerTarget: auth_mode, server_url and sync token.
func (b *backend) zoneEnvLinked(ctx context.Context, session auth.Session) (zoneEnvLink, error) {
	row, err := b.zoneEnvRow(ctx, "SELECT auth_mode,server_url,server_sync_token FROM users WHERE id=? LIMIT 1", session.UserID)
	if err != nil {
		return zoneEnvLink{}, err
	}
	server := strings.TrimSuffix(zoneEnvString(row.Get("server_url")), "/")
	token := zoneEnvString(row.Get("server_sync_token"))
	if jsvalue.Lower(zoneEnvString(row.Get("auth_mode"))) != "server" || server == "" || token == "" {
		return zoneEnvLink{}, nil
	}
	return zoneEnvLink{session.UserID, server, token}, nil
}

// zoneEnvPeer is the session account's link as the current cloud peer
// (calibrationPeer): the newest linked account under a stable gateway
// identity, with the server and token the account row still holds. 0.9 asks
// for any linked account; here an account that is not the peer sends nothing
// and is served as after a failed request.
func (b *backend) zoneEnvPeer(ctx context.Context, link zoneEnvLink) (refreshTarget, error) {
	peer, ok, err := calibrationPeer(ctx, b.db)
	if err != nil {
		return refreshTarget{}, errForecastRequest
	}
	if !ok || float64(peer.id) != link.user || peer.peer.token != link.token ||
		strings.TrimSuffix(jsvalue.Trim(peer.url), "/") != link.server {
		return refreshTarget{}, errCalibrationPeerStale
	}
	return peer, nil
}

// zoneEnvSharedClient is requestJson with the bundle's 5 s limit, behind the
// gate of the other cloud requests (cloudGate): nothing leaves while an
// account or identity change is active or pending.
func (b *backend) zoneEnvSharedClient() forecastClient {
	gate := cloudGate{next: b.forecastHTTP, busy: func() bool {
		return b.accountChanges != nil && b.accountChanges.active.Load() || diagnosticRestartPending()
	}}
	return forecastClient{gate, forecastAgentTimeout, 5 * time.Second, forecastCeiling}
}

// zoneEnvCloudEndpoint is cloudEndpointRefusal's rule: TLS, or plain HTTP to a
// loopback host.
func zoneEnvCloudEndpoint(u *url.URL) bool {
	host := jsvalue.Lower(u.Hostname())
	if host == "" {
		return false
	}
	addr, err := netip.ParseAddr(host)
	return u.Scheme == "https" || u.Scheme == "http" &&
		(host == "localhost" || host == "::1" || err == nil && addr.Is4() && addr.IsLoopback())
}

// zoneEnvFetchShared is fetchSharedBundle: the summary of the zone's entry,
// else of the first one; a falsy Value without an error when there is none.
func (b *backend) zoneEnvFetchShared(ctx context.Context, link zoneEnvLink, gateway, uuid string) (summary jsvalue.Value, err error) {
	defer jsvalue.CatchConversion(&err)
	// encodeURIComponent: a space is %20, not the form encoding's plus.
	component := func(s string) string { return strings.ReplaceAll(url.QueryEscape(s), "+", "%20") }
	target := link.server + "/api/v1/sync/gateways/" + component(jsvalue.Upper(gateway)) +
		"/environment-bundles?zoneUuid=" + component(uuid)
	// The token leaves only for an allowed endpoint.
	endpoint, err := url.Parse(target)
	if err != nil || !zoneEnvCloudEndpoint(endpoint) {
		return summary, errForecastRequest
	}
	response, err := b.zoneEnvSharedClient().request(ctx, http.MethodGet, target,
		http.Header{"Authorization": {"Bearer " + link.token}}, "")
	if err != nil || response.Kind != jsvalue.Array || len(response.List) == 0 {
		return summary, err
	}
	entry := response.List[0]
	for _, item := range response.List {
		if zoneEnvString(item.Get("zoneUuid")) == uuid {
			entry = item
			break
		}
	}
	return entry.Get("summary"), nil
}

// zoneEnvPutShared is putSharedBundle; only an object is stored, and only
// while peer, which answered it, is still the current one.
func (b *backend) zoneEnvPutShared(ctx context.Context, peer refreshTarget, id float64, uuid string, gateway, summary jsvalue.Value, nowIso string) (err error) {
	if summary.Kind != jsvalue.Object && summary.Kind != jsvalue.Array {
		return nil
	}
	defer jsvalue.CatchConversion(&err)
	display := summary.Get("display")
	generated := zoneEnvOr(zoneEnvTrim(display.Get("sharedGeneratedAt")), zoneEnvTrim(summary.Get("generatedAt")), jsvalue.Str(nowIso))
	observed := zoneEnvOr(zoneEnvTrim(display.Get("sharedObservedAt")), zoneEnvTrim(summary.Get("water").Get("observedAt")),
		zoneEnvTrim(summary.Get("online").Get("observedAt")), zoneEnvTrim(summary.Get("local").Get("observedAt")))
	var observedAt any
	if observed.Truthy() {
		observedAt = observed.MustString()
	}
	data, err := jsvalue.Stringify(summary)
	if err != nil {
		return err
	}
	b.writes.RLock()
	defer b.writes.RUnlock()
	return b.db.withImmediateTx(ctx, func(tx *farmConn) error {
		if err := peer.current(ctx, tx); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO zone_shared_environment(zone_uuid,zone_id,gateway_device_eui,summary_json,shared_generated_at,shared_observed_at,last_received_at)
		VALUES(?,?,?,?,?,?,?)
		ON CONFLICT(zone_uuid) DO UPDATE SET zone_id=excluded.zone_id,gateway_device_eui=excluded.gateway_device_eui,summary_json=excluded.summary_json,shared_generated_at=excluded.shared_generated_at,shared_observed_at=excluded.shared_observed_at,last_received_at=excluded.last_received_at`,
			uuid, id, gateway.MustString(), string(data), generated.MustString(), observedAt, nowIso)
		return err
	})
}

// zoneEnvRefreshShared asks OSI Server for a linked zone's bundle when the
// cached one is not current. failed is the chooser's answer, which is also the
// one for a failed request. shared keeps the cached row's times, except that a
// stored bundle was received now.
func (b *backend) zoneEnvRefreshShared(ctx context.Context, id float64, zone jsvalue.Value, link zoneEnvLink,
	shared zoneEnvBundle, failed zoneEnvChoice, nowIso string) (zoneEnvBundle, zoneEnvChoice) {
	gateway, uuid := zoneEnvString(zone.Get("gateway_device_eui")), zoneEnvString(zone.Get("zone_uuid"))
	if gateway == "" || uuid == "" {
		return shared, failed
	}
	var summary jsvalue.Value
	peer, err := b.zoneEnvPeer(ctx, link)
	if err == nil {
		summary, err = b.zoneEnvFetchShared(ctx, link, gateway, uuid)
	}
	if err != nil {
		zoneForecastWarn("OSI Server", "shared bundle", err)
		return shared, failed
	}
	// An answer without a bundle is local fallback: the cache is not used.
	if !summary.Truthy() {
		return shared, zoneEnvChoice{reason: jsvalue.Nil(), mode: "local_fallback"}
	}
	fetched := zoneEnvChoice{summary: summary, reason: jsvalue.Nil(), mode: "shared_server"}
	if err := b.zoneEnvPutShared(ctx, peer, id, uuid, zone.Get("gateway_device_eui"), summary, nowIso); err != nil {
		if errors.Is(err, errCalibrationPeerStale) {
			// The link changed while the request ran: its answer is dropped.
			zoneForecastWarn("OSI Server", "shared bundle", err)
			return shared, failed
		}
		zoneForecastWarn("OSI Server", "shared bundle cache write", err)
		// Node's one catch covers the write too: a usable cache wins, else the
		// fetched bundle is served with the fallback reason.
		if failed.mode == "shared_server_stale" {
			return shared, failed
		}
		fetched.reason = failed.reason
		return shared, fetched
	}
	shared.lastReceivedAt = jsvalue.Str(nowIso)
	return shared, fetched
}

type zoneEnvChoice struct {
	summary, reason jsvalue.Value
	mode            string
}

// zoneEnvChooseShared keeps a bundle up to 5 minutes old as current. For an
// older one it gives what Node serves when its fetch fails, which is also the
// answer without a transport: stale up to 180 minutes, local values after that.
func zoneEnvChooseShared(shared zoneEnvBundle, linked bool, zone jsvalue.Value, now time.Time) zoneEnvChoice {
	age := math.Inf(1)
	if shared.lastReceivedAt.Truthy() {
		if at, ok := zoneEnvMs(shared.lastReceivedAt); ok {
			age = (float64(now.UnixMilli()) - at) / 60000
		}
	}
	gateway := zoneEnvString(zone.Get("gateway_device_eui")) != ""
	choice := zoneEnvChoice{reason: jsvalue.Nil(), mode: "unlinked_local"}
	if linked && gateway {
		choice.mode = "local_fallback"
	}
	switch {
	case shared.summary.Truthy() && age <= 5:
		choice.summary, choice.mode = shared.summary, "shared_server"
	case linked && gateway && zoneEnvString(zone.Get("zone_uuid")) != "":
		if shared.summary.Truthy() && age <= 180 {
			choice.summary, choice.mode = shared.summary, "shared_server_stale"
			choice.reason = jsvalue.Str("Using last synced OSI Server values.")
		} else {
			choice.reason = jsvalue.Str("Using local fallback because the OSI Server bundle is unavailable.")
		}
	}
	return choice
}

func zoneEnvSchedulingMode(v jsvalue.Value) string {
	if jsvalue.Lower(zoneEnvString(v)) == "server_preferred" {
		return "server_preferred"
	}
	return "local"
}

// zoneEnvDisplay is buildDisplayStatus. A reason code is derived only for this
// edge's own two sentences under their own mode.
func zoneEnvDisplay(mode, schedulingMode, label string, generatedAt, observedAt, receivedAt, fallback jsvalue.Value) jsvalue.Value {
	p := jsvalue.Property
	reason := zoneEnvTrim(fallback)
	code := jsvalue.Nil()
	switch {
	case mode == "shared_server_stale" && reason.MustString() == "Using last synced OSI Server values.":
		code = jsvalue.Str("using_last_synced")
	case mode == "local_fallback" && reason.MustString() == "Using local fallback because the OSI Server bundle is unavailable.":
		code = jsvalue.Str("bundle_unavailable")
	}
	return jsvalue.Obj(
		p("mode", jsvalue.Str(mode)),
		p("schedulingMode", jsvalue.Str(schedulingMode)),
		p("sourceLabel", jsvalue.Str(label)),
		p("sharedGeneratedAt", zoneEnvTrim(generatedAt)),
		p("sharedObservedAt", zoneEnvTrim(observedAt)),
		p("lastReceivedAt", zoneEnvTrim(receivedAt)),
		p("fallbackReason", reason),
		p("fallbackReasonCode", code),
	)
}

// zoneEnvDrift is computeRecommendationDrift.
func zoneEnvDrift(zone, local, shared jsvalue.Value, schedulingMode string) jsvalue.Value {
	if !shared.Truthy() {
		return jsvalue.Nil()
	}
	p := jsvalue.Property
	localCode, serverCode := zoneEnvTrim(local.Get("action").Get("code")), zoneEnvTrim(shared.Get("action").Get("code"))
	mismatch := localCode.Truthy() && serverCode.Truthy() && localCode.MustString() != serverCode.MustString()
	irrigates := func(code string) bool {
		return slices.Contains([]string{"irrigate_today", "increase_10", "increase_20", "emergency_irrigate", "maintain", "decrease_10", "decrease_20"}, code)
	}
	suppresses := func(code string) bool {
		return slices.Contains([]string{"delay_irrigation", "monitor_today", "maintain_rain_suppression", "maintain_recovery_hold"}, code)
	}
	left, right := localCode.MustString(), serverCode.MustString()
	severe := mismatch && ((irrigates(left) && suppresses(right)) || (suppresses(left) && irrigates(right)))

	var reasons []string
	var codes []jsvalue.Value
	add := func(reason, code string) {
		reasons = append(reasons, reason)
		codes = append(codes, jsvalue.Str(code))
	}
	if severe {
		add("Local and OSI Server recommendations disagree on whether to irrigate.", "irrigation_action_conflict")
	} else if mismatch {
		add("Local and OSI Server recommendations differ.", "recommendation_action_difference")
	}
	exceeds := false
	var deltas [3]jsvalue.Value
	for i, spec := range []struct{ key, text, code string }{
		{"waterNeededTodayMm", "Estimated water need differs by ", "water_need_difference"},
		{"next24hRainMm", "Forecast rain differs by ", "forecast_rain_difference"},
		{"balanceTodayMm", "Water balance differs by ", "water_balance_difference"},
	} {
		deltas[i] = jsvalue.Nil()
		a, aok := zoneEnvNumber(local.Get(spec.key))
		c, cok := zoneEnvNumber(shared.Get(spec.key))
		if !aok || !cok {
			continue
		}
		deltas[i] = zoneEnvNum(math.Abs(a-c), 2)
		if deltas[i].Kind == jsvalue.Number && deltas[i].Num >= 2 {
			exceeds = true
			text, err := jsnum.ToFixed(deltas[i].Num, 1)
			if err != nil {
				text = jsnum.String(deltas[i].Num)
			}
			add(spec.text+text+" mm.", spec.code)
		}
	}
	if !mismatch && !exceeds {
		return jsvalue.Nil()
	}
	severity := "medium"
	if severe {
		severity = "high"
	}
	dendro := jsvalue.Upper(zoneEnvOr(zone.Get("schedule_trigger_metric"), jsvalue.Str("")).MustString()) == "DENDRO"
	return jsvalue.Obj(
		p("active", jsvalue.Bool(true)),
		p("severity", jsvalue.Str(severity)),
		p("reason", jsvalue.Str(strings.Join(reasons, " "))),
		p("localActionCode", localCode),
		p("serverActionCode", serverCode),
		p("waterNeededDeltaMm", deltas[0]),
		p("next24hRainDeltaMm", deltas[1]),
		p("balanceDeltaMm", deltas[2]),
		p("canSwitchScheduling", jsvalue.Bool(dendro && schedulingMode != "server_preferred")),
		p("reasonCodes", jsvalue.Arr(codes...)),
	)
}

var zoneEnvSplitFields = []string{"irrigationLiters", "irrigationNetMm", "measuredIrrigationLiters", "estimatedIrrigationLiters",
	"measuredIrrigationNetMm", "estimatedIrrigationNetMm", "estimatedTotalWaterMm"}

var zoneEnvDemandFields = []string{"demandMm", "demandSource", "demandComputedBy", "et0Mm", "et0Source", "et0Tier", "et0StationId",
	"et0StationName", "kc", "kcSource", "cropType", "phenologicalStage", "stageOverrun", "hoursPresent", "expectedHours", "nullReason"}

// zoneEnvSpread is {...base} followed by the given assignments.
func zoneEnvSpread(base jsvalue.Value, fields ...jsvalue.Field) jsvalue.Value {
	out := jsvalue.Obj(slices.Clone(base.Fields)...)
	for _, field := range fields {
		out.Set(field)
	}
	return out
}

// zoneEnvMergeDaily is mergeDailyIrrigationSplit.
func zoneEnvMergeDaily(shared, local jsvalue.Value, today string) []jsvalue.Value {
	if shared.Kind != jsvalue.Array {
		return local.List
	}
	byDate := zoneEnvByDate(local.List)
	merged := make([]jsvalue.Value, 0, len(shared.List)+1)
	hasToday := false
	for _, row := range shared.List {
		if row.Truthy() && row.Get("date").Truthy() {
			date := row.Get("date").MustString()
			if own, ok := byDate[date]; ok {
				// The gateway's demand wins for days it computed, for today,
				// and for a cloud that predates the daily record.
				fields := zoneEnvSplitFields
				computedBy := own.Get("demandComputedBy")
				if (computedBy.Kind == jsvalue.String && computedBy.MustString() == "edge") || date == today ||
					row.Get("demandComputedBy").Kind == jsvalue.Undefined {
					fields = slices.Concat(zoneEnvSplitFields, zoneEnvDemandFields)
				}
				for _, name := range fields {
					if value := own.Get(name); value.Kind != jsvalue.Undefined {
						row = zoneEnvSpread(row, jsvalue.Property(name, value))
					}
				}
			}
		}
		hasToday = hasToday || (row.Get("date").Kind == jsvalue.String && row.Get("date").MustString() == today)
		merged = append(merged, row)
	}
	if own, ok := byDate[today]; ok && !hasToday {
		merged = append(merged, own)
	}
	return merged[max(0, len(merged)-7):]
}

// zoneEnvOverlayWater is overlayLocalWaterIrrigationSplit: irrigation is the
// gateway's, and a bundle that ends before today gives up its "today" fields.
func zoneEnvOverlayWater(shared, local jsvalue.Value) jsvalue.Value {
	if shared.Kind != jsvalue.Object {
		return local
	}
	p := jsvalue.Property
	today := local.Get("todayDate").MustString()
	isToday := func(row jsvalue.Value) bool {
		return row.Get("date").Kind == jsvalue.String && row.Get("date").MustString() == today
	}
	sharedDaily := shared.Get("daily").List
	current := len(sharedDaily) > 0 && isToday(sharedDaily[len(sharedDaily)-1])
	demand := shared.Get("waterNeededTodayMm")
	daily := slices.Clone(zoneEnvMergeDaily(shared.Get("daily"), local.Get("daily"), today))
	for i, row := range daily {
		if !isToday(row) {
			continue
		}
		if !current {
			daily[i] = zoneEnvSpread(row, p("kcSource", jsvalue.Str("local")))
			continue
		}
		n := jsvalue.Nil()
		source, reason := jsvalue.Nil(), jsvalue.Str("demand_unknown")
		if value, ok := zoneEnvNumber(demand); ok {
			n, source, reason = jsvalue.Num(value), jsvalue.Str("forecast"), jsvalue.Nil()
		}
		daily[i] = zoneEnvSpread(row, p("demandMm", n), p("demandSource", source), p("kcSource", jsvalue.Str("server")),
			p("et0Mm", jsvalue.Nil()), p("kc", jsvalue.Nil()), p("nullReason", reason))
	}

	var fields []jsvalue.Field
	if current {
		if shared.Get("rainTodayCoverage").Kind == jsvalue.Undefined && shared.Get("rainCoverage").Kind != jsvalue.Undefined {
			fields = append(fields, p("rainTodayCoverage", shared.Get("rainCoverage")))
		}
	} else {
		for _, key := range []string{"rainTodayMm", "rainTodayStatus", "rainSource", "rainTodayCoverage", "rainTodayReceivedMm"} {
			fields = append(fields, p(key, zoneEnvCoalesce(local.Get(key))))
		}
		reasons := local.Get("rainTodayReasons")
		if reasons.Kind != jsvalue.Array {
			reasons = jsvalue.Arr()
		}
		fields = append(fields, p("rainTodayReasons", reasons), p("balanceTodayMm", local.Get("balanceTodayMm")),
			p("next24hRainMm", local.Get("next24hRainMm")), p("action", local.Get("action")))
		demand = local.Get("waterNeededTodayMm")
	}
	fields = append(fields, p("available", zoneEnvOr(shared.Get("available"), local.Get("available"))))
	for _, key := range []string{"irrigationTodayLiters", "irrigationTodayNetMm", "irrigationTodayMeasuredLiters",
		"irrigationTodayEstimatedLiters", "measuredIrrigationNetMm", "estimatedIrrigationNetMm"} {
		fields = append(fields, p(key, local.Get(key)))
	}
	fields = append(fields, p("waterNeededTodayMm", demand), p("todayDate", jsvalue.Str(today)), p("daily", jsvalue.Arr(daily...)))
	return zoneEnvSpread(shared, fields...)
}
