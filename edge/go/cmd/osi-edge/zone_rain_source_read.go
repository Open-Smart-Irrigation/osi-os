package main

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"net/http"
	"slices"
	"strings"

	"osi-edge/internal/auth"
	"osi-edge/internal/httpbody"
	"osi-edge/internal/jscollate"
	"osi-edge/internal/jsvalue"
)

const zoneRainSourcePath = "/api/irrigation-zones/:zone_id/rain-source"

func init() {
	registerWithCatch(http.MethodGet, zoneRainSourcePath, (*backend).readZoneRainSource,
		func(w http.ResponseWriter, err *jsvalue.JSError) {
			zoneRainSourceError(w, http.StatusInternalServerError, err.Message)
		})
}

func zoneRainSourceError(w http.ResponseWriter, status int, text string) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	sendJSON(w, status, jsvalue.Obj(jsvalue.Property("error", jsvalue.Str(text))))
}

func (b *backend) readZoneRainSource(w http.ResponseWriter, r *http.Request, path params, _ httpbody.Body) {
	session, failure := b.zoneBearer(r)
	if failure != nil {
		if signedNullPayload(failure) {
			zoneRainSourceError(w, http.StatusInternalServerError, nullPayloadMessage)
		} else {
			zoneRainSourceError(w, failure.Status, failure.Message)
		}
		return
	}

	id, valid := zoneIntegerID(path["zone_id"])
	if !valid {
		zoneRainSourceError(w, http.StatusBadRequest, "Invalid zone ID")
		return
	}

	ctx := r.Context()
	if failure := b.zoneRainSourceAccess(ctx, id, session); failure != nil {
		zoneRainSourceError(w, failure.status, failure.text)
		return
	}

	view, err := b.zoneRainSourceView(ctx, id)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		zoneRainSourceError(w, http.StatusNotFound, "Zone not found")
	case err != nil:
		zoneRainSourceError(w, http.StatusInternalServerError, zoneDBMessage(err))
	default:
		w.Header().Set("Access-Control-Allow-Origin", "*")
		sendJSON(w, http.StatusOK, view)
	}
}

func (b *backend) zoneRainSourceAccess(ctx context.Context, id float64, session auth.Session) *zoneFailure {
	missing := &zoneFailure{http.StatusNotFound, "Zone not found"}
	if !scopedAccess() {
		err := b.db.QueryRowContext(ctx, `SELECT id FROM irrigation_zones
			WHERE id = ? AND user_id = ? AND deleted_at IS NULL`, id, session.UserID).Scan(new(storedValue))
		switch {
		case errors.Is(err, sql.ErrNoRows):
			return missing
		case err != nil:
			return &zoneFailure{http.StatusInternalServerError, zoneDBMessage(err)}
		default:
			return nil
		}
	}

	// zone-rain-source-fn uses the W1 account-wide read rule. A live
	// zone UUID is required before the enabled-account check.
	forbidden := &zoneFailure{http.StatusForbidden, "Forbidden"}
	var userUUID storedValue
	err := b.db.QueryRowContext(ctx, "SELECT user_uuid FROM users WHERE id = ? AND username = ?",
		session.UserID, session.Username.MustString()).Scan(&userUUID)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && !userUUID.truthy()) {
		return forbidden
	}
	if err != nil {
		return &zoneFailure{http.StatusInternalServerError, zoneDBMessage(err)}
	}

	var zoneUUID storedValue
	err = b.db.QueryRowContext(ctx, "SELECT zone_uuid FROM irrigation_zones WHERE id = ? AND deleted_at IS NULL", id).
		Scan(&zoneUUID)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && !zoneUUID.truthy()) {
		return missing
	}
	if err != nil {
		return &zoneFailure{http.StatusInternalServerError, zoneDBMessage(err)}
	}

	scope, err := b.resolveScope(ctx, userUUID)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && scope.disabled) {
		return forbidden
	}
	if err != nil {
		return &zoneFailure{http.StatusInternalServerError, zoneDBMessage(err)}
	}
	return nil
}

// zoneRainSourceView mirrors osi-rain's undated view at the pinned oracle.
// It reads the candidates for selection and again for the displayed list,
// which can differ when another connection updates the zone between reads.
func (b *backend) zoneRainSourceView(ctx context.Context, id float64) (jsvalue.Value, error) {
	var deleted storedValue
	err := b.db.QueryRowContext(ctx, "SELECT id, timezone, deleted_at FROM irrigation_zones WHERE id = ?", id).
		Scan(new(storedValue), new(storedValue), &deleted)
	if err != nil {
		return jsvalue.Value{}, err
	}
	if deleted.truthy() {
		return jsvalue.Value{}, sql.ErrNoRows
	}

	choices, err := b.zoneRainCandidates(ctx, id)
	if err != nil {
		return jsvalue.Value{}, err
	}
	var storedChoice storedValue
	err = b.db.QueryRowContext(ctx, "SELECT selected_deveui FROM zone_rain_source WHERE zone_id = ?", id).Scan(&storedChoice)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return jsvalue.Value{}, err
	}
	state, selected, basis, suggested := zoneRainSelection(choices, zoneRainEUI(storedChoice))

	candidates, err := b.zoneRainCandidates(ctx, id)
	if err != nil {
		return jsvalue.Value{}, err
	}
	names, err := b.zoneRainCandidateNames(ctx, candidates)
	if err != nil {
		return jsvalue.Value{}, err
	}

	p := jsvalue.Property
	items := make([]jsvalue.Value, 0, len(candidates))
	for _, candidate := range candidates {
		name := jsvalue.Nil()
		if value := names[candidate.eui]; value.notNull() {
			name = jsvalue.Str(value.jsString())
		}
		via := "weather_station"
		if candidate.direct {
			via = "direct"
		}
		items = append(items, jsvalue.Obj(
			p("deveui", jsvalue.Str(candidate.eui)),
			p("name", name),
			p("type_id", jsvalue.Str(candidate.typeID)),
			p("via", jsvalue.Str(via)),
		))
	}
	return jsvalue.Obj(
		p("state", jsvalue.Str(state)),
		p("selected_deveui", selected),
		p("basis", basis),
		p("candidates", jsvalue.Arr(items...)),
		p("suggested_deveui", suggested),
	), nil
}

func zoneRainSelection(candidates []zoneRainCandidate, explicit string) (state string, selected, basis, suggested jsvalue.Value) {
	if explicit != "" {
		for _, candidate := range candidates {
			if candidate.eui == explicit {
				return "selected", jsvalue.Str(explicit), jsvalue.Str("explicit"), jsvalue.Nil()
			}
		}
	}
	switch len(candidates) {
	case 0:
		return "none", jsvalue.Nil(), jsvalue.Nil(), jsvalue.Nil()
	case 1:
		return "selected", jsvalue.Str(candidates[0].eui), jsvalue.Str("only_candidate"), jsvalue.Nil()
	default:
		return "ambiguous", jsvalue.Nil(), jsvalue.Nil(), jsvalue.Str(candidates[0].eui)
	}
}

type zoneRainCandidate struct {
	eui, typeID string
	direct      bool
}

const (
	zoneRainLoRainType = "AQUASCOPE_LORAIN"
	zoneRainS2120Type  = "SENSECAP_S2120"
)

func zoneRainTypePriority(typeID string) int {
	switch typeID {
	case zoneRainLoRainType:
		return 0
	case zoneRainS2120Type:
		return 1
	default:
		return 2
	}
}

func zoneRainEUI(raw storedValue) string {
	return jsvalue.Upper(jsvalue.Trim(raw.orString("")))
}

func (b *backend) zoneRainCandidates(ctx context.Context, id float64) ([]zoneRainCandidate, error) {
	rows, err := b.db.QueryContext(ctx, `SELECT d.deveui, d.type_id, CASE WHEN d.irrigation_zone_id = ? THEN 1 ELSE 0 END AS direct
		FROM devices d WHERE d.deleted_at IS NULL
		AND (d.irrigation_zone_id = ? OR EXISTS (SELECT 1 FROM weather_station_zones w WHERE w.deveui = d.deveui AND w.zone_id = ?))
		AND (d.type_id IN ('`+zoneRainLoRainType+`','`+zoneRainS2120Type+`') OR d.rain_gauge_enabled = 1)`, id, id, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var candidates []zoneRainCandidate
	indexByEUI := make(map[string]int)
	for rows.Next() {
		var rawEUI, typeID storedValue
		var direct int
		if err := rows.Scan(&rawEUI, &typeID, &direct); err != nil {
			return nil, err
		}
		eui := zoneRainEUI(rawEUI)
		candidate := zoneRainCandidate{eui: eui, typeID: jsvalue.Upper(typeID.orString("")), direct: direct == 1}
		if i, exists := indexByEUI[eui]; exists {
			candidates[i] = candidate
		} else {
			indexByEUI[eui] = len(candidates)
			candidates = append(candidates, candidate)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	slices.SortStableFunc(candidates, func(a, b zoneRainCandidate) int {
		if a.direct != b.direct {
			if a.direct {
				return -1
			}
			return 1
		}
		if n := cmp.Compare(zoneRainTypePriority(a.typeID), zoneRainTypePriority(b.typeID)); n != 0 {
			return n
		}
		return jscollate.Compare(a.eui, b.eui)
	})
	return candidates, nil
}

func (b *backend) zoneRainCandidateNames(ctx context.Context, candidates []zoneRainCandidate) (map[string]storedValue, error) {
	if len(candidates) == 0 {
		return nil, nil
	}
	args := make([]any, len(candidates))
	for i, candidate := range candidates {
		args[i] = candidate.eui
	}
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(args)), ",")
	rows, err := b.db.QueryContext(ctx, `SELECT deveui, name FROM devices WHERE deleted_at IS NULL
		AND upper(deveui) IN (`+placeholders+`)`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	names := make(map[string]storedValue, len(candidates))
	for rows.Next() {
		var eui, name storedValue
		if err := rows.Scan(&eui, &name); err != nil {
			return nil, err
		}
		names[zoneRainEUI(eui)] = name
	}
	return names, rows.Err()
}
