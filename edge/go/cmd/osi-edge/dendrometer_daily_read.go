package main

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"osi-edge/internal/auth"
	"osi-edge/internal/httpbody"
	"osi-edge/internal/jsvalue"
)

func init() {
	registerWithCatch(http.MethodGet, "/api/dendrometer/:deveui/daily", (*backend).readDendrometerDaily,
		func(w http.ResponseWriter, err *jsvalue.JSError) {
			dendrometerDailyError(w, 500, err.Message)
		})
}

// dendro-daily-fn at 7f6fd15b reads stored daily results plus an optional
// baseline. The inner join keeps only rows backed by a device record.
const dendrometerDailySelect = `SELECT d.id,d.deveui,d.date,d.d_max_um,d.d_min_um,d.mds_um,d.tgr_um,d.tgr_smoothed_um,
	d.twd_um,d.dr_um,d.recovery_delta_um,d.signal_intensity,
	d.twd_night_um,d.twd_day_um,d.twd_norm_night,d.twd_norm_day,d.mds_norm,
	d.recovery_ratio,d.recovery_ratio_smoothed,d.r_delta_5day,d.delta_twd_smoothed,
	d.d_max_running_um,d.d_max_time,d.d_min_time,d.twd_episode_active,d.twd_episode_start,d.twd_episode_max_um,
	d.envelope_ref_um,d.twd_method,d.confidence_score,d.qa_flags_json,d.low_confidence_day,d.tree_state_v5,
	d.stress_level,d.data_quality,d.valid_readings_count,d.computed_at,
	b.mds_max_reference_um,b.baseline_complete,b.baseline_days
	FROM dendrometer_daily d
	JOIN devices dv ON dv.deveui = d.deveui
	LEFT JOIN dendro_baselines b ON b.deveui = d.deveui
	WHERE d.deveui = ?`

const dendrometerDailyOrder = " ORDER BY d.date DESC LIMIT ?"

func (b *backend) readDendrometerDaily(w http.ResponseWriter, r *http.Request, p params, _ httpbody.Body) {
	session, failure := auth.VerifyBearer(r.Header.Get("Authorization"), time.Now().UnixMilli(), b.authSecret)
	if failure != nil {
		switch {
		case signedNullPayload(failure):
			dendrometerDailyError(w, 500, nullPayloadMessage)
		case failure.SignedPayload != nil:
			dendrometerDailyError(w, 500, legacyConfigTokenError(*failure.SignedPayload))
		default:
			dendrometerDailyError(w, failure.Status, failure.Message)
		}
		return
	}

	deveui := jsvalue.Upper(p["deveui"])
	days := dendrometerDailyLimit(httpbody.ParseQuery(r.URL.RawQuery).Get("days"))
	ctx := r.Context()
	query := dendrometerDailySelect
	args := []any{deveui}
	if scopedAccess() {
		// The scoped route calls assertEnabledAccount, including its cached
		// scope load. Every enabled role can read every device's daily data.
		var uuid storedValue
		err := b.db.QueryRowContext(ctx, "SELECT user_uuid FROM users WHERE id = ? AND username = ?",
			session.UserID, session.Username.MustString()).Scan(&uuid)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			dendrometerDailyError(w, 500, zoneDBMessage(err))
			return
		}
		if !uuid.truthy() {
			dendrometerDailyError(w, 403, "forbidden")
			return
		}
		if problem := b.assertEnabledAccount(ctx, uuid); problem != nil {
			dendrometerDailyError(w, problem.status, problem.message)
			return
		}
	} else {
		query += " AND dv.user_id = ?"
		args = append(args, legacyUserLookupID(session))
	}
	// The flow embeds an escaped SQL literal. Keep its NUL error while
	// binding the EUI itself.
	if err := splicedLiteralError(deveui); err != nil {
		dendrometerDailyError(w, 500, err.Error())
		return
	}
	data, err := b.queryDendrometerDaily(ctx, query+dendrometerDailyOrder, append(args, days)...)
	if err != nil {
		dendrometerDailyError(w, 500, zoneDBMessage(err))
		return
	}
	dendrometerDailyRespond(w, 200, data)
}

func dendrometerDailyRespond(w http.ResponseWriter, status int, value jsvalue.Value) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	sendJSON(w, status, value)
}

func dendrometerDailyError(w http.ResponseWriter, status int, message string) {
	dendrometerDailyRespond(w, status, jsvalue.Obj(jsvalue.Property("error", jsvalue.Str(message))))
}

var dendrometerDaysPrefix = regexp.MustCompile(`(?i)^([+-]?)(?:0x([0-9a-f]*)|([0-9]+))`)

// parseInt(days) infers hex from 0x and consumes a digit prefix after trimming
// JavaScript whitespace. Zero and NaN use 7 before the clamp to [1,90].
func dendrometerDailyLimit(days jsvalue.Value) int {
	prefix := dendrometerDaysPrefix.FindStringSubmatch(jsvalue.Trim(days.MustString()))
	if prefix == nil {
		return 7
	}
	digits, radix := prefix[3], 10
	if prefix[2] != "" {
		digits, radix = prefix[2], 16
	}
	// ParseUint saturates on overflow, which the clamp handles.
	n, _ := strconv.ParseUint(digits, radix, 64)
	if n == 0 {
		return 7
	}
	if prefix[1] == "-" {
		return 1
	}
	return int(min(n, 90))
}

func (b *backend) queryDendrometerDaily(ctx context.Context, query string, args ...any) (jsvalue.Value, error) {
	rows, err := b.db.QueryContext(ctx, query, args...)
	if err != nil {
		return jsvalue.Value{}, err
	}
	defer rows.Close()
	names, err := rows.Columns()
	if err != nil {
		return jsvalue.Value{}, err
	}
	values := make([]storedValue, len(names))
	scans := make([]any, len(values))
	for i := range values {
		scans[i] = &values[i]
	}
	data := jsvalue.Arr()
	for rows.Next() {
		if err := rows.Scan(scans...); err != nil {
			return jsvalue.Value{}, err
		}
		row := make(historyWorkspaceRow, len(names))
		for i, name := range names {
			row[name] = historyColumn{value: values[i], present: true}
		}
		data.List = append(data.List, normalizeDendrometerDaily(row))
	}
	return data, rows.Err()
}

// Key order follows the JavaScript object literal, including the placement
// of the baseline fields before stress_level.
var dendrometerDailyKeys = strings.Fields(`
	id deveui date d_max_um d_min_um mds_um tgr_um tgr_smoothed_um
	twd_um dr_um recovery_delta_um signal_intensity twd_night_um twd_day_um
	twd_norm_night twd_norm_day mds_norm recovery_ratio recovery_ratio_smoothed
	r_delta_5day delta_twd_smoothed d_max_running_um d_max_time d_min_time
	twd_episode_active twd_episode_start twd_episode_max_um envelope_ref_um
	twd_method confidence_score qa_flags_json low_confidence_day tree_state_v5
	baseline_complete baseline_days mds_max_reference_um
	stress_level data_quality valid_readings_count computed_at
`)

func normalizeDendrometerDaily(row historyWorkspaceRow) jsvalue.Value {
	fields := make([]jsvalue.Field, 0, len(dendrometerDailyKeys))
	for _, key := range dendrometerDailyKeys {
		value := row.column(key).passthrough()
		switch key {
		case "twd_episode_active", "low_confidence_day", "baseline_complete", "valid_readings_count":
			if value.Kind == jsvalue.Null || value.Kind == jsvalue.Undefined {
				value = jsvalue.Num(0)
			}
		case "tree_state_v5":
			value = zoneFallback(value, zoneFallback(row.column("stress_level").passthrough(), jsvalue.Str("none")))
		case "stress_level":
			value = zoneFallback(value, jsvalue.Str("none"))
		case "data_quality":
			value = zoneFallback(value, jsvalue.Str("insufficient"))
		}
		fields = append(fields, jsvalue.Property(key, value))
	}
	return jsvalue.Obj(fields...)
}
