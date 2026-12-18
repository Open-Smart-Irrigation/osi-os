package main

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"time"

	"osi-edge/internal/auth"
	"osi-edge/internal/httpbody"
	"osi-edge/internal/jsvalue"
)

// PUT /api/irrigation-zones/:zone_id/{timezone,location,rain-source}:
// dendro-tz-fn, dendro-location-fn and zone-rain-source-fn behind
// scoped-zone-config-guard.

func init() {
	registerWithCatch("PUT", "/api/irrigation-zones/:zone_id/timezone", (*backend).putZoneTimezone, configCoercionCatch)
	registerWithCatch("PUT", "/api/irrigation-zones/:zone_id/location", (*backend).putZoneLocation, configCoercionCatch)
	registerWithCatch("PUT", "/api/irrigation-zones/:zone_id/rain-source", (*backend).putZoneRainSource, configCoercionCatch)
}

// zoneSettingsRoute is what differs between the nodes before their own work:
// the guard's case-sensitive path, how the node reads the zone id, and how it
// answers a refused token when scoped access is off.
type zoneSettingsRoute struct {
	path *regexp.Regexp
	id   func(string) float64
	deny func(http.ResponseWriter, *auth.AuthError)
}

var (
	zoneTimezoneRoute = zoneSettingsRoute{
		regexp.MustCompile(`^/api/irrigation-zones/[^/]+/timezone$`), zoneParseInt, denyZoneTimezone}
	zoneLocationRoute = zoneSettingsRoute{
		regexp.MustCompile(`^/api/irrigation-zones/[^/]+/location$`), zoneDecimalID, denyZoneLocation}
	zoneRainSourceRoute = zoneSettingsRoute{
		regexp.MustCompile(`^/api/irrigation-zones/[^/]+/rain-source$`), zoneNumberID, denyZoneRainSource}
)

type zoneSettingsAccess struct {
	session auth.Session
	id      float64 // as the node reads it; NaN when it cannot
	owner   float64 // msg._scopedZoneOwnerId, else auth.userId
}

// zoneSettingsAccess is scoped-zone-config-guard followed by the node's own
// bearer check. It has answered the request when it returns false.
func (b *backend) zoneSettingsAccess(w http.ResponseWriter, r *http.Request, rawID string, route zoneSettingsRoute) (zoneSettingsAccess, bool) {
	var access zoneSettingsAccess
	if !route.path.MatchString(requestTargetPath(r)) {
		configResponseError(w, 404, "Zone config route not found", false)
		return access, false
	}
	scoped := scopedAccess()
	session, failure := b.zoneBearer(r)
	if failure != nil {
		if scoped {
			configResponseError(w, failure.Status, failure.Message, false)
		} else {
			route.deny(w, failure)
		}
		return access, false
	}
	access = zoneSettingsAccess{session: session, id: route.id(rawID), owner: session.UserID}
	if !scoped {
		return access, true
	}
	owner, denied := b.scopedZoneOwner(r.Context(), session, rawID)
	if denied != nil {
		configResponseError(w, denied.status, denied.text, false)
		return access, false
	}
	// Deliberately stricter than the flows. The guard authorizes Number(raw),
	// while the timezone and location nodes write parseInt(raw): "10.0e-1" is
	// authorized as zone 1 and written as zone 10. No zone is written unless
	// the guard authorized that zone.
	if authorized, _ := zoneIntegerID(rawID); access.id != authorized {
		configResponseError(w, 400, "Invalid zone ID", false)
		return access, false
	}
	access.owner = owner
	return access, true
}

// zoneNodeAuthFailure is the verifyBearer copy of the timezone and location
// nodes: JSON.parse and payload.userId throw outside any local catch.
func zoneNodeAuthFailure(failure *auth.AuthError) (int, string) {
	switch {
	case signedNullPayload(failure):
		return 500, nullPayloadMessage
	case failure.SignedPayload != nil:
		return 500, legacyConfigTokenError(*failure.SignedPayload)
	}
	return failure.Status, failure.Message
}

// zoneTimezoneProblem is dendro-tz-fn's answer to an error below status 500.
func zoneTimezoneProblem(w http.ResponseWriter, status int, code, text string) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	sendJSON(w, status, jsvalue.Obj(jsvalue.Property("error", jsvalue.Str(code)),
		jsvalue.Property("message", jsvalue.Str(text))))
}

func denyZoneTimezone(w http.ResponseWriter, failure *auth.AuthError) {
	status, text := zoneNodeAuthFailure(failure)
	if status != 500 {
		zoneTimezoneProblem(w, status, "invalid_timezone", text)
		return
	}
	configResponseError(w, status, text, true)
}

func denyZoneLocation(w http.ResponseWriter, failure *auth.AuthError) {
	status, text := zoneNodeAuthFailure(failure)
	configResponseError(w, status, text, true)
}

func denyZoneRainSource(w http.ResponseWriter, failure *auth.AuthError) {
	if signedNullPayload(failure) {
		zoneRainSourceError(w, 500, nullPayloadMessage)
		return
	}
	zoneRainSourceError(w, failure.Status, failure.Message)
}

// zoneParseInt is parseInt(raw) without a radix: a 0x prefix reads as hex.
func zoneParseInt(raw string) float64 {
	match := dendrometerDaysPrefix.FindStringSubmatch(jsvalue.Trim(raw))
	if match == nil {
		return math.NaN()
	}
	digits := match[3]
	if match[2] != "" {
		digits = "0x" + match[2] + "p0"
	}
	if digits == "" { // "0x" with no digit
		return math.NaN()
	}
	n, _ := strconv.ParseFloat(digits, 64) // overflow is Infinity, as parseInt
	if match[1] == "-" {
		return -n
	}
	return n
}

// zoneDecimalID is parseInt(raw, 10), NaN unless it is finite.
func zoneDecimalID(raw string) float64 {
	if n, ok := zoneEnvID(raw); ok {
		return n
	}
	return math.NaN()
}

// zoneNumberID is Number(raw), NaN unless it is an integer.
func zoneNumberID(raw string) float64 {
	if n, ok := zoneIntegerID(raw); ok {
		return n
	}
	return math.NaN()
}

var zoneFloatPrefix = regexp.MustCompile(`^[+-]?(?:Infinity|(?:[0-9]+(?:\.[0-9]*)?|\.[0-9]+)(?:[eE][+-]?[0-9]+)?)`)

// zoneParseFloat is parseFloat(value).
func zoneParseFloat(value jsvalue.Value) float64 {
	prefix := zoneFloatPrefix.FindString(jsvalue.Trim(value.MustString()))
	if prefix == "" {
		return math.NaN()
	}
	n, _ := strconv.ParseFloat(prefix, 64) // overflow is Infinity, as parseFloat
	return n
}

// ownedZone is the nodes' `WHERE id=... AND user_id=...` with both numbers
// spelled into the SQL text: NaN stays a column name, as in the flow.
func ownedZone(id, owner float64) (string, []any) {
	idSQL, idArgs := sqliteNumberText(id)
	ownerSQL, ownerArgs := sqliteNumberText(owner)
	return "id=" + idSQL + " AND user_id=" + ownerSQL, slices.Concat(idArgs, ownerArgs)
}

// writeOwnedZone runs the select and the single UPDATE of the timezone and
// location nodes. The UPDATE and its sync_outbox trigger are one statement.
func (b *backend) writeOwnedZone(ctx context.Context, w http.ResponseWriter, access zoneSettingsAccess, set string, args ...any) bool {
	where, whereArgs := ownedZone(access.id, access.owner)
	err := b.db.QueryRowContext(ctx, "SELECT id FROM irrigation_zones WHERE "+where+" AND deleted_at IS NULL",
		whereArgs...).Scan(new(storedValue))
	if errors.Is(err, sql.ErrNoRows) {
		configResponseError(w, 404, "Zone not found or access denied", true)
		return false
	}
	if err == nil {
		_, err = b.db.ExecContext(ctx, "UPDATE irrigation_zones SET "+set+
			",updated_at=?,sync_version=COALESCE(sync_version,0)+1 WHERE "+where,
			slices.Concat(args, []any{timestamp()}, whereArgs)...)
	}
	if err != nil {
		configResponseError(w, 500, zoneDBMessage(err), true)
		return false
	}
	return true
}

func zoneSettingsSaved(w http.ResponseWriter, id float64, fields ...jsvalue.Field) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	sendJSON(w, 200, jsvalue.Obj(append([]jsvalue.Field{
		jsvalue.Property("success", jsvalue.Bool(true)), jsvalue.Property("zone_id", jsvalue.Num(id))}, fields...)...))
}

func (b *backend) putZoneTimezone(w http.ResponseWriter, r *http.Request, path params, request httpbody.Body) {
	access, ok := b.zoneSettingsAccess(w, r, path["zone_id"], zoneTimezoneRoute)
	if !ok {
		return
	}
	// The node validates before it looks for the zone.
	timezone, problem := validateTimezone(request.Value.Get("timezone"), "timezone")
	if problem != nil {
		if problem.status == 500 {
			configResponseError(w, 500, problem.message, true)
		} else {
			zoneTimezoneProblem(w, problem.status, problem.code, problem.message)
		}
		return
	}
	if !b.writeOwnedZone(r.Context(), w, access, "timezone=?", timezone) {
		return
	}
	zoneSettingsSaved(w, access.id, jsvalue.Property("timezone", jsvalue.Str(timezone)))
}

func (b *backend) putZoneLocation(w http.ResponseWriter, r *http.Request, path params, request httpbody.Body) {
	access, ok := b.zoneSettingsAccess(w, r, path["zone_id"], zoneLocationRoute)
	if !ok {
		return
	}
	latitude := zoneParseFloat(request.Value.Get("latitude"))
	longitude := zoneParseFloat(request.Value.Get("longitude"))
	switch {
	case math.IsNaN(access.id):
		configResponseError(w, 400, "Invalid zone ID", true)
		return
	case math.IsNaN(latitude) || latitude < -90 || latitude > 90:
		configResponseError(w, 400, "Invalid latitude", true)
		return
	case math.IsNaN(longitude) || longitude < -180 || longitude > 180:
		configResponseError(w, 400, "Invalid longitude", true)
		return
	}
	if !b.writeOwnedZone(r.Context(), w, access, "latitude=?,longitude=?",
		sqliteNumberLiteral(latitude), sqliteNumberLiteral(longitude)) {
		return
	}
	zoneSettingsSaved(w, access.id, jsvalue.Property("latitude", jsvalue.Num(latitude)),
		jsvalue.Property("longitude", jsvalue.Num(longitude)))
}

// zoneRainReprojectDays is osi-rain's SELECTION_REPROJECT_DAYS.
const zoneRainReprojectDays = 30

var errZoneRainNotCandidate = errors.New("not_a_candidate")

func (b *backend) putZoneRainSource(w http.ResponseWriter, r *http.Request, path params, request httpbody.Body) {
	access, ok := b.zoneSettingsAccess(w, r, path["zone_id"], zoneRainSourceRoute)
	if !ok {
		return
	}
	if math.IsNaN(access.id) {
		zoneRainSourceError(w, 400, "Invalid zone ID")
		return
	}
	ctx := r.Context()
	// This node binds both ids.
	err := b.db.QueryRowContext(ctx, "SELECT id FROM irrigation_zones WHERE id = ? AND user_id = ? AND deleted_at IS NULL",
		access.id, access.owner).Scan(new(storedValue))
	if errors.Is(err, sql.ErrNoRows) {
		zoneRainSourceError(w, 404, "Zone not found")
		return
	}
	if err != nil {
		zoneRainSourceError(w, 500, zoneDBMessage(err))
		return
	}

	// null clears the choice (eui ""); a choice is a non-blank string.
	var eui string
	switch value := request.Value.Get("deveui"); {
	case value.Kind == jsvalue.Null:
	case value.Kind == jsvalue.String && len(value.Text) <= 64 && jsvalue.Trim(value.MustString()) != "":
		eui = jsvalue.Upper(jsvalue.Trim(value.MustString()))
	default:
		zoneRainSourceError(w, 400, "deveui must be a rain gauge DevEUI or null")
		return
	}

	var actor storedValue
	err = b.db.QueryRowContext(ctx, "SELECT user_uuid FROM users WHERE id = ?", access.session.UserID).Scan(&actor)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		zoneRainSourceError(w, 500, zoneDBMessage(err))
		return
	}

	view, err := b.setZoneRainSource(ctx, access.id, eui, actor)
	switch {
	case errors.Is(err, errZoneRainNotCandidate):
		w.Header().Set("Access-Control-Allow-Origin", "*")
		sendJSON(w, 400, jsvalue.Obj(
			jsvalue.Property("error", jsvalue.Str("This device is not a rain gauge of the zone")),
			jsvalue.Property("reason", jsvalue.Str(err.Error()))))
	case errors.Is(err, sql.ErrNoRows):
		zoneRainSourceError(w, 404, "Zone not found")
	case err != nil:
		zoneRainSourceError(w, 500, zoneDBMessage(err))
	default:
		w.Header().Set("Access-Control-Allow-Origin", "*")
		sendJSON(w, 200, view)
	}
}

// setZoneRainSource is osi-rain's: the choice, the re-projection of the last
// farm days (existing zone days only) and the returned view are one
// transaction.
func (b *backend) setZoneRainSource(ctx context.Context, id float64, eui string, actor storedValue) (jsvalue.Value, error) {
	var view jsvalue.Value
	err := b.db.withImmediateTx(ctx, func(tx *farmConn) error {
		zone, found, err := rainZone(ctx, tx, id)
		if err != nil {
			return err
		}
		if !found {
			return sql.ErrNoRows
		}
		now := time.Now().UnixMilli()
		var selected, selectedAt, selectedBy any
		if eui != "" {
			candidates, err := zoneRainCandidates(ctx, tx, id)
			if err != nil {
				return err
			}
			if !slices.ContainsFunc(candidates, func(c zoneRainCandidate) bool { return c.eui == eui }) {
				return errZoneRainNotCandidate
			}
			selected, selectedAt = eui, rainISO(now)
		}
		if actor.truthy() {
			selectedBy = actor.jsString()
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO zone_rain_source (zone_id, selected_deveui, selected_at, selected_by_uuid, updated_at)
			VALUES (?, ?, ?, ?, ?) ON CONFLICT(zone_id) DO UPDATE SET selected_deveui = excluded.selected_deveui,
			selected_at = excluded.selected_at, selected_by_uuid = excluded.selected_by_uuid, updated_at = excluded.updated_at`,
			id, selected, selectedAt, selectedBy, rainISO(now)); err != nil {
			return err
		}
		today, err := time.Parse(time.DateOnly, rainDateKey(now, zone.timezone))
		if err != nil {
			return err
		}
		for day := range zoneRainReprojectDays {
			date := today.AddDate(0, 0, -day).Format(time.DateOnly)
			if err := recomputeRainZoneDay(ctx, tx, id, date, "selection", 0, 0, now); err != nil {
				return err
			}
		}
		view, err = b.zoneRainSourceView(ctx, tx, id)
		return err
	})
	return view, err
}
