package main

import (
	"context"
	"strconv"
	"time"

	"osi-edge/internal/jsvalue"
)

func policyReason(reason string) jsvalue.Value {
	if reason == "" {
		return jsvalue.Nil()
	}
	return jsvalue.Str(reason)
}

func policyVWCGate(ctx context.Context, tx scheduleQueryer) bool {
	var setting storedValue
	gate := false
	if tx.QueryRowContext(ctx, "SELECT value FROM app_settings WHERE key='conditional_irrigation_vwc_enabled'").Scan(&setting) == nil {
		switch jsvalue.Lower(jsvalue.Trim(setting.jsString())) {
		case "1", "true", "yes", "on":
			gate = true
		}
	}
	return gate
}

func policySources(ctx context.Context, tx *farmConn, zone int64, kind string, existing bool, now time.Time) (bool, jsvalue.Value, jsvalue.Value, error) {
	gate := policyVWCGate(ctx, tx)
	devices, err := queryZones(ctx, tx, "SELECT * FROM devices WHERE irrigation_zone_id=? AND deleted_at IS NULL ORDER BY deveui", zone)
	if err != nil {
		return false, jsvalue.Value{}, jsvalue.Value{}, err
	}
	p := jsvalue.Property
	var swt, vwc, commissioned []jsvalue.Value
	for _, device := range devices {
		eui := jsvalue.Str(jsvalue.Upper(jsvalue.Trim(device.Get("deveui").MustString())))
		option := func(k, ch, reason string) jsvalue.Value {
			return jsvalue.Obj(p("kind", jsvalue.Str(k)), p("device_eui", eui), p("channel", jsvalue.Str(ch)), p("type_id", device.Get("type_id")), p("eligible", jsvalue.Bool(reason == "")), p("reason", policyReason(reason)))
		}
		reasons, err := policySWT(ctx, tx, device, now)
		if err != nil {
			return false, jsvalue.Value{}, jsvalue.Value{}, err
		}
		for i, r := range reasons {
			swt = append(swt, option("SWT", "swt_"+strconv.Itoa(i+1), r))
		}
		if device.Get("type_id").MustString() != "DRAGINO_SDI12" {
			continue
		}
		enabled := map[string]bool{}
		for _, ch := range policyVWC(device) {
			enabled[ch] = true
			commissioned = append(commissioned, option("VWC", ch, ""))
		}
		if gate {
			for i := 1; i <= 10; i++ {
				ch := "vwc_" + strconv.Itoa(i)
				reason := "channel_not_commissioned"
				if enabled[ch] {
					reason = ""
				}
				vwc = append(vwc, option("VWC", ch, reason))
			}
		}
	}
	dendro, err := policyDendro(ctx, tx, zone, now)
	if err != nil {
		return false, jsvalue.Value{}, jsvalue.Value{}, err
	}
	choices := jsvalue.Obj(p("SWT", jsvalue.Arr(swt...)), p("VWC", jsvalue.Arr(vwc...)), p("DENDRO", jsvalue.Arr(dendro)))
	options := jsvalue.Arr()
	switch {
	case !existing:
		options = jsvalue.Arr(append(append(swt, vwc...), dendro)...)
	case kind == "SWT" || kind == "DENDRO":
		options = choices.Get(kind)
	case kind == "VWC":
		options = jsvalue.Arr(commissioned...)
	}
	return gate, choices, options, nil
}

// Only these two profiles have non-provisional VWC mappings.
func policyVWC(device jsvalue.Value) []string {
	switch jsvalue.Lower(device.Get("sdi12_probe_status").MustString()) {
	case "identified", "manual":
	default:
		return nil
	}
	var channels []string
	switch device.Get("sdi12_probe_profile").MustString() {
	case "GENERIC_VWC":
		n, ok := sdi12LearnedCount(device)
		entries := sdi12Profiles["GENERIC_VWC"].values
		if !ok || n < 1 || n > len(entries) {
			return nil
		}
		for _, e := range entries[:n] {
			channels = append(channels, e.channel)
		}
	case "SENTEK_ENVIROSCAN":
		layout, reason := sdi12SentekLayout(device.Get("sdi12_channel_layout_json"))
		if reason != "" {
			return nil
		}
		for _, s := range layout.sensors {
			channels = append(channels, "vwc_"+strconv.Itoa(s.channel))
		}
	}
	return channels
}

func policySWT(ctx context.Context, tx *farmConn, d jsvalue.Value, now time.Time) ([3]string, error) {
	all := func(r string) [3]string { return [3]string{r, r, r} }
	switch jsvalue.Upper(jsvalue.Trim(d.Get("type_id").MustString())) {
	case "KIWI_SENSOR":
		return [3]string{"", "", "channel_not_declared"}, nil
	case "DRAGINO_SDI12":
		if jsvalue.Upper(jsvalue.Trim(d.Get("sdi12_probe_profile").MustString())) != "TENSIOMARK" {
			break
		}
		layout, ok := sdi12TensiomarkLayout(d.Get("sdi12_channel_layout_json"))
		if !ok || len(layout.channels) == 0 {
			return all("channel_not_commissioned"), nil
		}
		reasons := all("channel_not_declared")
		for _, ch := range layout.channels {
			if ch == "1" {
				reasons[0] = ""
			} else if ch == "2" {
				reasons[1] = ""
			}
		}
		return reasons, nil
	case "DRAGINO_LSN50":
		if d.Get("chameleon_enabled").MustNumber() != 1 {
			break
		}
		rows, err := queryZones(ctx, tx, `SELECT calibration_status,CASE WHEN payload_version IS NULL OR payload_version IN (1,2) THEN 1 ELSE 0 END AS version_ok,
 i2c_missing,timeout,temp_fault,id_fault,ch1_open,ch2_open,ch3_open,data_invalid,comp_pending,recorded_at
 FROM chameleon_readings WHERE deveui=? AND (julianday(recorded_at)<=julianday(?) OR julianday(recorded_at) IS NULL)
 ORDER BY julianday(recorded_at) IS NULL DESC,julianday(recorded_at) DESC,id DESC LIMIT 1`, d.Get("deveui").MustString(), valveISO(now))
		if err != nil || len(rows) == 0 {
			return all("calibration_unavailable"), err
		}
		row := rows[0]
		if _, ok := policyTime(row.Get("recorded_at")); !ok {
			return all("invalid_health_timestamp"), nil
		}
		if row.Get("version_ok").Num == 0 {
			return all("payload_version_unqualified"), nil
		}
		if row.Get("calibration_status").MustString() != "calibrated" {
			return all("calibration_unavailable"), nil
		}
		for _, key := range []string{"i2c_missing", "timeout", "temp_fault", "id_fault", "data_invalid", "comp_pending"} {
			if row.Get(key).MustNumber() == 1 {
				return all("sensor_fault"), nil
			}
		}
		var reasons [3]string
		for i, k := range []string{"ch1_open", "ch2_open", "ch3_open"} {
			if row.Get(k).MustNumber() == 1 {
				reasons[i] = "sensor_fault"
			}
		}
		return reasons, nil
	}
	return all("sensor_not_enabled"), nil
}

func policyDendro(ctx context.Context, tx *farmConn, zone int64, now time.Time) (jsvalue.Value, error) {
	choice, _, err := policyDendroEvidence(ctx, tx, zone, now)
	return choice, err
}

func policyDendroEvidence(ctx context.Context, tx *farmConn, zone int64, now time.Time) (jsvalue.Value, jsvalue.Value, error) {
	detail := jsvalue.Nil()
	rows, err := queryZones(ctx, tx, "SELECT recommendation_json,computed_at FROM zone_daily_recommendations WHERE zone_id=? ORDER BY computed_at DESC,id DESC", zone)
	if err != nil {
		return jsvalue.Value{}, jsvalue.Value{}, err
	}
	var latest time.Time
	var row jsvalue.Value
	for _, r := range rows {
		t, ok := policyTime(r.Get("computed_at"))
		if ok && t.After(latest) && !t.After(now) && now.Sub(t) <= 36*time.Hour {
			latest, row = t, r
		}
	}
	p := jsvalue.Property
	kind := jsvalue.Str("DENDRO")
	sources := jsvalue.Arr()
	reason, state := "dendro_evidence_missing", "unavailable"
	if !latest.IsZero() {
		reason = "dendro_raw_evidence_missing"
		first := func(values ...jsvalue.Value) jsvalue.Value {
			for _, v := range values {
				if v.Truthy() {
					return v
				}
			}
			return jsvalue.Nil()
		}
		parsed, _ := jsvalue.Parse([]byte(row.Get("recommendation_json").MustString()))
		evidence := first(parsed.Get("raw_evidence"), parsed.Get("rawEvidence"))
		decision := first(parsed.Get("raw_decision"), parsed.Get("rawDecision"))
		if evidence.Truthy() && decision.Truthy() {
			reason, state = "", "available"
			analysis := first(evidence.Get("analysis"), evidence)
			version := analysis.Get("version")
			if version.Kind == jsvalue.Undefined {
				version = jsvalue.Num(first(evidence.Get("version"), decision.Get("version"), jsvalue.Num(1)).MustNumber())
			}
			computed := first(analysis.Get("computed_at"), decision.Get("computed_at"), row.Get("computed_at"))

			detail = analysis
			if detail.Kind != jsvalue.Object {
				detail = jsvalue.Obj()
			}
			detail.Set(p("version", version))
			detail.Set(p("computed_at", computed))
			detail.Set(p("action", first(analysis.Get("action"), decision.Get("action"))))
			detail.Set(p("stress", first(analysis.Get("stress"), decision.Get("stress"), parsed.Get("zone_stress"))))
			for _, src := range []jsvalue.Value{analysis, decision, parsed} {
				if count := src.Get("usable_tree_count"); count.Kind > jsvalue.Null {
					detail.Set(p("usable_tree_count", count))
					break
				}
			}
			sources = jsvalue.Arr(jsvalue.Obj(p("kind", kind), p("version", version), p("computed_at", computed)))
		}
	}
	return jsvalue.Obj(p("kind", kind), p("eligible", jsvalue.Bool(reason == "")), p("state", jsvalue.Str(state)), p("reason", policyReason(reason)), p("sources", sources)), detail, nil
}
