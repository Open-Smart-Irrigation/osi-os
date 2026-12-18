package main

import (
	"database/sql"
	"errors"
	"math"
	"net/http"

	"osi-edge/internal/auth"
	"osi-edge/internal/httpbody"
	"osi-edge/internal/jsnum"
	"osi-edge/internal/jsvalue"
)

var todayLitersRoutes = []route{{
	method: "GET", segments: split("/api/v1/devices/:deveui/today-liters"), handler: (*backend).todayLiters,
	catch: func(w http.ResponseWriter, _ *jsvalue.JSError) { todayLitersError(w, 500, "") },
}}

func todayLitersError(w http.ResponseWriter, status int, text string) {
	if status >= 500 {
		text = "Internal error"
	}
	sendJSON(w, status, jsvalue.Obj(jsvalue.Property("message", jsvalue.Str(text))))
}

// strega-today-liters-fn and osi-zone-env/run-projection.js at 86d3e16c.
// This read is account-wide. No owner, zone membership or device join.
func (b *backend) todayLiters(w http.ResponseWriter, r *http.Request, p params, _ httpbody.Body) {
	if b.todayLitersNow == nil {
		http.NotFound(w, r)
		return
	}
	now := b.todayLitersNow()
	session, failure := auth.VerifyBearer(r.Header.Get("Authorization"), now.UnixMilli(), recentActuationsSecret)
	if failure != nil {
		if signedNullPayload(failure) {
			todayLitersError(w, 500, "")
		} else {
			todayLitersError(w, failure.Status, failure.Message)
		}
		return
	}
	key := upperTrim(p["deveui"])
	if key == "" {
		todayLitersError(w, 400, "deveui required")
		return
	}
	ctx := r.Context()
	if scopedAccess() {
		var uuid storedValue
		err := b.db.QueryRowContext(ctx, "SELECT user_uuid FROM users WHERE id=? AND username=?", session.UserID, session.Username.MustString()).Scan(&uuid)
		if errors.Is(err, sql.ErrNoRows) || err == nil && !uuid.truthy() {
			todayLitersError(w, 403, "forbidden")
			return
		}
		if err != nil {
			todayLitersError(w, 500, "")
			return
		}
		if problem := b.assertEnabledAccount(ctx, uuid); problem != nil {
			todayLitersError(w, problem.status, problem.message)
			return
		}
	}

	// The reference uses local midnight, with no upper bound on commanded_at.
	start := rainISO(historyLocalDayStart(now, now.Location()))
	rows, err := b.db.QueryContext(ctx, `SELECT estimated_gross_liters,volume_source,command_id,transport_json
 FROM valve_actuation_expectations WHERE UPPER(device_eui)=? AND commanded_at>=?
 AND reconciliation_state NOT IN ('CANCELLED','STALE_NO_OBSERVATION')`, key, start)
	if err != nil {
		todayLitersError(w, 500, "")
		return
	}
	defer rows.Close()
	totals := make(map[string]float64)
	var sources []string
	for rows.Next() {
		var row recentActuationRow
		var source storedValue
		if err := rows.Scan(&row.liters, &source, &row.command, &row.transport); err != nil {
			todayLitersError(w, 500, "")
			return
		}
		if row.reportOnly() || !row.liters.notNull() {
			continue
		}
		n := row.liters.number()
		if math.IsNaN(n) || math.IsInf(n, 0) {
			continue
		}
		name := source.orString("unknown")
		if _, seen := totals[name]; !seen {
			sources = append(sources, name)
		}
		totals[name] += n
	}
	if rows.Err() != nil {
		todayLitersError(w, 500, "")
		return
	}

	// JS Map preserves insertion order and its stable sort keeps the first tie.
	liters, source := jsvalue.Nil(), "none"
	if len(sources) > 0 {
		source = sources[0]
		for _, name := range sources[1:] {
			if totals[name] > totals[source] {
				source = name
			}
		}
		liters = jsvalue.Num(jsnum.Round(totals[source]*10) / 10)
	}
	sendJSON(w, 200, jsvalue.Obj(jsvalue.Property("liters", liters), jsvalue.Property("source", jsvalue.Str(source))))
}
