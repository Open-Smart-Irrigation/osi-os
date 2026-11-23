package main

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"
	_ "time/tzdata"
	"unicode/utf16"

	"osi-edge/internal/httpbody"
	"osi-edge/internal/jsvalue"
)

// Keep the SELECT and response order aligned with the zone config/list flows.
const zoneConfigColumns = `iz.timezone, iz.latitude, iz.longitude, iz.phenological_stage, iz.calibration_key,
	iz.crop_type, iz.variety, iz.soil_type, iz.irrigation_method, iz.area_m2, iz.irrigation_efficiency_pct,
	COALESCE(iz.prediction_card_enabled,0) AS prediction_card_enabled, iz.scheduling_mode, iz.notes,
	iz.weather_source, iz.stage_started_on`

var zoneConfigFieldNames = []string{
	"timezone", "latitude", "longitude", "phenological_stage", "calibration_key", "crop_type", "variety",
	"soil_type", "irrigation_method", "area_m2", "irrigation_efficiency_pct", "scheduling_mode",
	"prediction_card_enabled", "notes", "weather_source", "stage_started_on",
}

func zoneConfigFields(row jsvalue.Value, forList bool) []jsvalue.Field {
	p := jsvalue.Property
	fields := make([]jsvalue.Field, 0, len(zoneConfigFieldNames)+1)
	for _, key := range zoneConfigFieldNames {
		value := row.Get(key)
		switch key {
		case "scheduling_mode":
			value = zoneFallback(value, jsvalue.Str("local"))
		case "prediction_card_enabled":
			value = jsvalue.Bool(zoneNumberOrZero(value).Truthy())
		case "weather_source":
			value = zoneFallback(value, jsvalue.Str("auto"))
		case "stage_started_on":
			value = zoneFallback(value, jsvalue.Nil())
		case "area_m2", "irrigation_efficiency_pct":
			if forList {
				value = zoneNullableNumber(value)
			}
		default:
			if forList {
				value = zoneFallback(value, jsvalue.Nil())
			}
		}
		fields = append(fields, p(key, value))
		if key == "weather_source" {
			provider := "open_meteo"
			if strings.EqualFold(jsvalue.Trim(os.Getenv("OSI_WEATHER_PROVIDER_DEFAULT")), "meteoswiss") {
				provider = "meteoswiss"
			}
			fields = append(fields, p("weather_source_default", jsvalue.Str(provider)))
		}
	}
	return fields
}

var (
	zoneConfigPath = regexp.MustCompile(`^/api/irrigation-zones/[^/]+/config$`)
	zoneIDPrefix   = regexp.MustCompile(`^[+-]?[0-9]+`)
	weatherSource  = regexp.MustCompile(`^[a-z_]{1,20}$`)
	stageStartDate = regexp.MustCompile(`^[0-9]{4}-[0-9]{2}-[0-9]{2}$`)
	zoneTZOffset   = regexp.MustCompile(`^([+-])([0-9]{2})(?::?([0-9]{2}))?$`)
)

func configResponseError(w http.ResponseWriter, status int, text string, fromHandler bool) {
	if fromHandler {
		w.Header().Set("Access-Control-Allow-Origin", "*")
	}
	sendJSON(w, status, jsvalue.Obj(jsvalue.Property("error", jsvalue.Str(text))))
}

func (b *backend) configureZone(w http.ResponseWriter, r *http.Request, path params, request httpbody.Body) {
	const handler, guard = true, false
	if !zoneConfigPath.MatchString(r.URL.EscapedPath()) {
		configResponseError(w, 404, "Zone config route not found", guard)
		return
	}
	scoped := scopedAccess()
	session, authFailure := b.zoneBearer(r)
	if authFailure != nil {
		if !scoped && authFailure.SignedPayload != nil {
			configResponseError(w, 500, legacyConfigTokenError(*authFailure.SignedPayload), handler)
		} else {
			configResponseError(w, authFailure.Status, authFailure.Message, !scoped)
		}
		return
	}

	ctx, rawID := r.Context(), path["zone_id"]
	owner := session.UserID
	if scoped {
		var failure *zoneFailure
		owner, failure = b.scopedZoneOwner(ctx, session, rawID)
		if failure != nil {
			configResponseError(w, failure.status, failure.text, guard)
			return
		}
	}
	// The handler has always used parseInt(..., 10), while the guard uses Number.
	id, err := strconv.ParseFloat(zoneIDPrefix.FindString(jsvalue.Trim(rawID)), 64)
	if err != nil {
		configResponseError(w, 400, "Invalid zone ID", handler)
		return
	}
	var timezone string
	err = b.db.QueryRowContext(ctx, `SELECT timezone FROM irrigation_zones
		WHERE id=? AND user_id=? AND deleted_at IS NULL`, id, owner).Scan(&timezone)
	if errors.Is(err, sql.ErrNoRows) {
		configResponseError(w, 404, "Zone not found or access denied", handler)
		return
	}
	if err != nil {
		configResponseError(w, 500, zoneDBMessage(err), handler)
		return
	}

	update, invalid := buildZoneConfigUpdate(request.Value, timezone, time.Now())
	if invalid != "" {
		configResponseError(w, 400, invalid, handler)
		return
	}
	if update.literalError != nil {
		configResponseError(w, 500, update.literalError.Error(), handler)
		return
	}
	if len(update.sets) > 0 {
		update.set("updated_at", timestamp())
		update.sets = append(update.sets, "sync_version=COALESCE(sync_version,0)+1")
		// The existing SQLite trigger owns payload_json. Its key order and
		// REAL rendering are part of the on-disk sync contract.
		_, err = b.db.ExecContext(ctx, "UPDATE irrigation_zones SET "+strings.Join(update.sets, ",")+" WHERE id=? AND user_id=?",
			append(update.args, id, owner)...)
		if err != nil {
			configResponseError(w, 500, zoneDBMessage(err), handler)
			return
		}
	}

	rows, err := queryZones(ctx, b.db, "SELECT iz.id, iz.name, "+zoneConfigColumns+" FROM irrigation_zones iz WHERE iz.id=? AND iz.user_id=?",
		id, owner)
	if err != nil {
		configResponseError(w, 500, zoneDBMessage(err), handler)
		return
	}
	if len(rows) == 0 {
		configResponseError(w, 404, "Zone not found", handler)
		return
	}
	row, p := rows[0], jsvalue.Property
	fields := append([]jsvalue.Field{p("id", row.Get("id")), p("name", row.Get("name"))}, zoneConfigFields(row, false)...)
	w.Header().Set("Access-Control-Allow-Origin", "*")
	sendJSON(w, 200, jsvalue.Obj(fields...))
}

type zoneConfigUpdate struct {
	sets         []string
	args         []any
	literalError error
}

func (u *zoneConfigUpdate) set(column string, value any) {
	u.sets = append(u.sets, column+"=?")
	u.args = append(u.args, value)
}

func (u *zoneConfigUpdate) text(column string, value jsvalue.Value) {
	switch value.Kind {
	case jsvalue.Undefined:
		return
	case jsvalue.Null:
		u.set(column, nil)
	default:
		text := value.ToString()
		if u.literalError == nil {
			u.literalError = zoneSQLLiteralError(text)
		}
		u.set(column, text)
	}
}

func configAlias(body jsvalue.Value, primary, alias string) jsvalue.Value {
	v := body.Get(primary)
	if v.Kind != jsvalue.Undefined {
		return v
	}
	return body.Get(alias)
}

// This route uses Number(value), but treats an explicit null and the exact
// empty string as a request to clear the corresponding column.
func (u *zoneConfigUpdate) positiveNumber(column string, v jsvalue.Value, max float64) bool {
	if v.Kind == jsvalue.Undefined {
		return true
	}
	if v.Kind == jsvalue.Null || (v.Kind == jsvalue.String && len(v.Text) == 0) {
		u.set(column, nil)
		return true
	}
	number := v.ToNumber()
	if math.IsNaN(number) || math.IsInf(number, 0) || number <= 0 || number > max {
		return false
	}
	// The old SQL writes String(number) as a literal. Bind the same decimal
	// spelling and let the REAL column apply SQLite's numeric conversion.
	u.set(column, jsvalue.Num(number).ToString())
	return true
}

func buildZoneConfigUpdate(body jsvalue.Value, timezone string, now time.Time) (zoneConfigUpdate, string) {
	var update zoneConfigUpdate
	update.text("crop_type", body.Get("cropType"))
	update.text("variety", body.Get("variety"))
	update.text("soil_type", body.Get("soilType"))
	update.text("irrigation_method", body.Get("irrigationMethod"))
	if !update.positiveNumber("area_m2", configAlias(body, "areaM2", "area_m2"), math.MaxFloat64) {
		return update, "Area must be greater than 0"
	}
	if !update.positiveNumber("irrigation_efficiency_pct", configAlias(body, "irrigationEfficiencyPct", "irrigation_efficiency_pct"), 100) {
		return update, "Irrigation efficiency must be between 0 and 100"
	}
	if value := configAlias(body, "schedulingMode", "scheduling_mode"); value.Kind != jsvalue.Undefined {
		mode := normalizedConfigText(value)
		switch mode {
		case "", "local":
			mode = "local"
		case "server_preferred":
		default:
			return update, "Scheduling mode must be local or server_preferred"
		}
		update.set("scheduling_mode", mode)
	}
	if value := configAlias(body, "predictionCardEnabled", "prediction_card_enabled"); value.Kind != jsvalue.Undefined {
		enabled := value.Kind == jsvalue.Number && value.Num == 1 || strings.ToLower(value.ToString()) == "true"
		update.set("prediction_card_enabled", enabled)
	}
	if value := configAlias(body, "weatherSource", "weather_source"); value.Kind != jsvalue.Undefined {
		provider := normalizedConfigText(value)
		if provider == "" {
			provider = "auto"
		}
		if !weatherSource.MatchString(provider) {
			return update, "Weather provider must be 1 to 20 lower-case letters or underscores"
		}
		update.set("weather_source", provider)
	}
	update.text("notes", body.Get("notes"))
	update.text("timezone", body.Get("timezone"))
	stage := body.Get("phenologicalStage")
	update.text("phenological_stage", stage)

	start := configAlias(body, "stageStartedOn", "stage_started_on")
	var explicitDate any
	if start.Kind != jsvalue.Null && start.Kind != jsvalue.Undefined {
		date := jsvalue.Trim(start.ToString())
		if date != "" {
			parsed, err := time.Parse(time.DateOnly, date)
			if err != nil || !stageStartDate.MatchString(date) || parsed.Year() < 100 {
				return update, "stageStartedOn must be YYYY-MM-DD or null"
			}
			explicitDate = date
		}
	}
	if stage.Kind == jsvalue.Undefined {
		if start.Kind != jsvalue.Undefined {
			update.set("stage_started_on", explicitDate)
		}
	} else {
		update.setStageStart(body.Get("timezone"), timezone, stage, start, explicitDate, now)
	}
	update.text("calibration_key", body.Get("calibrationKey"))
	return update, ""
}

func normalizedConfigText(v jsvalue.Value) string {
	if v.Kind == jsvalue.Null || v.Kind == jsvalue.Undefined {
		return ""
	}
	// ECMAScript lowercases the dotted capital I to two code points.
	return strings.ToLower(strings.ReplaceAll(jsvalue.Trim(v.ToString()), "İ", "i\u0307"))
}

var zoneStages = [][2]string{
	{"initial", "initial"}, {"development", "development"}, {"mid_season", "mid_season"},
	{"late_season", "late_season"}, {"dormancy", "dormancy"}, {"budbreak", "initial"},
	{"bud_break", "initial"}, {"fruitset", "development"}, {"cell_division", "development"},
	{"cell_expansion", "development"}, {"veraison", "mid_season"}, {"fruit_maturation", "mid_season"},
	{"harvest", "late_season"}, {"post_harvest", "late_season"},
}

var storedZoneStage = func() string {
	var expression strings.Builder
	expression.WriteString("CASE lower(trim(COALESCE(phenological_stage,'')))")
	for _, pair := range zoneStages {
		fmt.Fprintf(&expression, " WHEN '%s' THEN '%s'", pair[0], pair[1])
	}
	expression.WriteString(" END")
	return expression.String()
}()

func (u *zoneConfigUpdate) setStageStart(requestTZ jsvalue.Value, timezone string, stage, start jsvalue.Value, explicitDate any, now time.Time) {
	var key string
	normalized := normalizedConfigText(stage)
	for _, pair := range zoneStages {
		if pair[0] == normalized {
			key = pair[1]
			break
		}
	}

	switch {
	case key == "" && start.Kind == jsvalue.Undefined:
		u.sets = append(u.sets, "stage_started_on=CASE WHEN ("+storedZoneStage+") IS NOT NULL THEN NULL ELSE stage_started_on END")
	case key == "":
		u.sets = append(u.sets, "stage_started_on=CASE WHEN ("+storedZoneStage+") IS NOT NULL THEN NULL ELSE ? END")
		u.args = append(u.args, explicitDate)
	case start.Kind != jsvalue.Undefined:
		u.set("stage_started_on", explicitDate)
	default:
		if requestTZ.Kind != jsvalue.Null && requestTZ.Kind != jsvalue.Undefined {
			if name := jsvalue.Trim(requestTZ.ToString()); name != "" {
				timezone = name
			}
		}
		u.sets = append(u.sets, "stage_started_on=CASE WHEN ("+storedZoneStage+")=? THEN stage_started_on ELSE ? END")
		u.args = append(u.args, key, now.In(zoneLocation(timezone)).Format(time.DateOnly))
	}
}

// Intl accepts explicit offsets and ignores the case of IANA zone names.
// Use embedded IANA data on the gateway, whose image lacks zoneinfo packages.
func zoneLocation(name string) *time.Location {
	if offset := zoneTZOffset.FindStringSubmatch(name); offset != nil {
		hours, _ := strconv.Atoi(offset[2])
		minutes, _ := strconv.Atoi(offset[3])
		if hours < 24 && minutes < 60 {
			seconds := (hours*60 + minutes) * 60
			if offset[1] == "-" {
				seconds = -seconds
			}
			return time.FixedZone(name, seconds)
		}
	}
	if name == "" || strings.EqualFold(name, "Local") {
		return time.UTC
	}
	for _, candidate := range []string{name, strings.ToUpper(name), canonicalZoneCase(name)} {
		if zone, err := time.LoadLocation(candidate); err == nil {
			return zone
		}
	}
	return time.UTC
}

func canonicalZoneCase(name string) string {
	wordStart := true
	titleCase := strings.Map(func(r rune) rune {
		if r == '/' || r == '_' || r == '-' {
			wordStart = true
		} else if wordStart {
			wordStart = false
			if r >= 'a' && r <= 'z' {
				return r - 'a' + 'A'
			}
		}
		return r
	}, strings.ToLower(name))
	return zoneCaseSpelling.Replace(titleCase)
}

var zoneCaseSpelling = strings.NewReplacer(
	"Dar_Es_Salaam", "Dar_es_Salaam", "Comodrivadavia", "ComodRivadavia", "Knox_In", "Knox_IN",
	"Port-Au-Prince", "Port-au-Prince", "Port_Of_Spain", "Port_of_Spain", "Isle_Of_Man", "Isle_of_Man",
	"Dumontdurville", "DumontDUrville", "Mcmurdo", "McMurdo", "Denoronha", "DeNoronha",
	"Easterisland", "EasterIsland", "Bajanorte", "BajaNorte", "Bajasur", "BajaSur",
	"Australia/Act", "Australia/ACT", "Australia/Lhi", "Australia/LHI", "Australia/Nsw", "Australia/NSW",
	"Etc/Gmt", "Etc/GMT", "Etc/Uct", "Etc/UCT", "Etc/Utc", "Etc/UTC", "Gb-Eire", "GB-Eire", "Us/", "US/",
)

// The flag-off flow lets V8's exception escape bearer parsing. These
// messages are surfaced only after the token signature has been checked.
func legacyConfigTokenError(raw string) string {
	trimmed := jsvalue.Trim(raw)
	if trimmed == "null" {
		return "Cannot read properties of null (reading 'userId')"
	}
	var payload json.RawMessage
	err := json.Unmarshal([]byte(raw), &payload)
	var syntax *json.SyntaxError
	if !errors.As(err, &syntax) {
		return "Invalid token"
	}
	pos := int(syntax.Offset) - 1
	detail := syntax.Error()
	if detail == "unexpected end of JSON input" {
		if !strings.HasSuffix(trimmed, "{") && !strings.HasSuffix(trimmed, ",") {
			return "Unexpected end of JSON input"
		}
		pos = len(raw)
	}
	if pos < 0 {
		return "Unexpected end of JSON input"
	}
	before := raw[:pos]
	where := fmt.Sprintf(" in JSON at position %d (line %d column %d)",
		len(utf16.Encode([]rune(before))), 1+strings.Count(before, "\n"),
		1+len(utf16.Encode([]rune(before[strings.LastIndexByte(before, '\n')+1:]))))
	switch {
	case strings.HasSuffix(jsvalue.Trim(before), "{"):
		return "Expected property name or '}'" + where
	case strings.Contains(detail, "looking for beginning of object key string"):
		return "Expected double-quoted property name" + where
	case strings.Contains(detail, "after object key"):
		return "Expected ':' after property name" + where
	case strings.Contains(detail, "after top-level value"):
		return "Unexpected non-whitespace character after JSON at position " + strings.TrimPrefix(where, " in JSON at position ")
	}
	return "Unexpected end of JSON input"
}
