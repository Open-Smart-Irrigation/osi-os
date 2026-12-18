package main

// Draft, final, correction, batch and void paths of osi-journal/lifecycle.js.
// No command ledger: cloud commands never reach these local routes.

import (
	"crypto/sha256"
	"encoding/hex"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"osi-edge/internal/canon"
	"osi-edge/internal/jsdate"
	"osi-edge/internal/jsnum"
	"osi-edge/internal/jstimezone"
	"osi-edge/internal/jsvalue"
)

var jweEntryColumns = []string{
	"entry_uuid", "owner_user_uuid", "user_id", "author_principal_uuid", "author_label", "plot_uuid", "zone_id",
	"zone_uuid", "device_eui", "season_uuid", "season_crop", "season_variety", "campaign_uuid", "protocol_code",
	"protocol_version", "observation_unit_code", "pass_uuid", "batch_uuid", "activity_code", "template_code",
	"template_version", "layout_code", "layout_version", "catalog_version", "occurred_start", "occurred_end",
	"occurred_timezone", "occurred_utc_offset_minutes", "recorded_at", "origin", "status", "voided_at",
	"voided_by_principal_uuid", "void_reason", "note", "context_json", "sync_version", "gateway_device_eui",
	"created_at", "updated_at", "deleted_at",
}

// jweKeptColumns survive every rewrite of an existing entry.
var jweKeptColumns = []string{
	"owner_user_uuid", "user_id", "author_principal_uuid", "author_label", "recorded_at", "origin", "created_at",
	"gateway_device_eui",
}

var jweCorrectionColumns = slices.DeleteFunc(slices.Clone(jweEntryColumns), func(column string) bool {
	switch column {
	case "entry_uuid", "owner_user_uuid", "user_id", "author_principal_uuid", "author_label", "recorded_at",
		"origin", "created_at", "deleted_at":
		return true
	}
	return false
})

type jwePlot struct {
	plotUUID, zoneUUID, zoneID, zoneTimezone, cropHint jsvalue.Value
	userID                                             float64
	owner, gateway                                     string
}

type jweTime struct {
	instant   string
	offset    float64
	localDate string
}

type jweOccurrence struct {
	timezone string
	start    jweTime
	end      *jweTime
}

func (o jweOccurrence) endValue() jsvalue.Value {
	if o.end == nil {
		return jsvalue.Nil()
	}
	return jsvalue.Str(o.end.instant)
}

type jweSeason struct{ uuid, crop, variety jsvalue.Value }

type jweOptions struct {
	createOnly       bool
	acknowledgements map[string]bool
	eventUUID        string
	contexts         map[string]jsvalue.Value
}

func jweNow() string { return jsdate.ISOString(time.Now()) }

// ---- principal-bound reads ----

func (j journalWrite) jwePlotContext(plotValue jsvalue.Value) (jwePlot, error) {
	null := jsvalue.Nil()
	owner := j.p.owner.jsString()
	if jweNil(plotValue) {
		return jwePlot{plotUUID: null, zoneUUID: null, zoneID: null, zoneTimezone: null, cropHint: null,
			userID: j.p.userID, owner: owner, gateway: j.p.gateway}, nil
	}
	plot, found, err := j.row("SELECT p.plot_uuid,p.owner_user_uuid AS plot_owner_user_uuid,p.gateway_device_eui,"+
		"p.zone_uuid AS plot_zone_uuid,p.crop_hint,"+
		"z.id AS zone_id,z.zone_uuid,z.user_id AS zone_user_id,z.timezone AS zone_timezone,"+
		"u.user_uuid AS zone_owner_user_uuid "+
		"FROM journal_plots AS p "+
		"LEFT JOIN irrigation_zones AS z ON z.zone_uuid=p.zone_uuid "+
		"AND (z.gateway_device_eui=p.gateway_device_eui OR z.gateway_device_eui IS NULL) "+
		"AND z.deleted_at IS NULL "+
		"LEFT JOIN users AS u ON u.id=z.user_id "+
		"WHERE p.plot_uuid=? AND p.owner_user_uuid=? AND p.gateway_device_eui=? "+
		"AND p.active=? AND p.deleted_at IS NULL", jweArg(plotValue), owner, j.p.gateway, int64(1))
	if err != nil {
		return jwePlot{}, err
	}
	if !found {
		return jwePlot{}, jwError(404, "plot_not_found", "Plot is not owned by this gateway")
	}
	linked := !jweNil(plot.Get("zone_id"))
	if !jweNil(plot.Get("plot_zone_uuid")) && !linked {
		return jwePlot{}, jwError(404, "zone_not_found", "Plot has no gateway-owned linked zone")
	}
	userID := jsvalue.Num(j.p.userID)
	if linked {
		userID = plot.Get("zone_user_id")
	}
	plotOwner := plot.Get("plot_owner_user_uuid")
	if jweNil(userID) || !plotOwner.Truthy() {
		return jwePlot{}, jwError(404, "ownership", "A gateway-owned plot owner could not be resolved")
	}
	if (linked && !jweEqual(plot.Get("zone_owner_user_uuid"), plotOwner)) || jweNumber(userID) != j.p.userID ||
		!jweEqual(plotOwner, jsvalue.Str(owner)) {
		return jwePlot{}, jwError(404, "ownership", "Plot belongs to another user")
	}
	out := jwePlot{plotUUID: plot.Get("plot_uuid"), zoneUUID: null, zoneID: null, zoneTimezone: null,
		cropHint: jweNullable(plot.Get("crop_hint")), userID: jweNumber(userID), owner: jweText(plotOwner),
		gateway: jweText(plot.Get("gateway_device_eui"))}
	if linked {
		out.zoneID = jsvalue.Num(jweNumber(plot.Get("zone_id")))
		out.zoneUUID, out.zoneTimezone = plot.Get("zone_uuid"), plot.Get("zone_timezone")
	}
	return out, nil
}

var jweLocalTimestamp = regexp.MustCompile(`^([0-9]{4})-([0-9]{2})-([0-9]{2})T([0-9]{2}):([0-9]{2})(?::([0-9]{2})(?:\.([0-9]{1,3}))?)?$`)

// jweResolveLocalTime turns a wall-clock time into one instant in the zone.
// A nonexistent time, an ambiguous time without an offset and a mismatching
// offset all fail.
func jweResolveLocalTime(raw jsvalue.Value, loc *time.Location, explicit jsvalue.Value) (jweTime, error) {
	text, ok := jweString(raw)
	var match []string
	if ok {
		match = jweLocalTimestamp.FindStringSubmatch(text)
	}
	if match == nil {
		return jweTime{}, jweInternal()
	}
	number := func(s string) int {
		n, _ := strconv.Atoi(s)
		return n
	}
	year, month, day := number(match[1]), number(match[2]), number(match[3])
	hour, minute, second := number(match[4]), number(match[5]), number(match[6])
	milli := number((match[7] + "000")[:3])
	naive := time.Date(year, time.Month(month), day, hour, minute, second, milli*1e6, time.UTC)
	if naive.Year() != year || int(naive.Month()) != month || naive.Day() != day || naive.Hour() != hour ||
		naive.Minute() != minute || naive.Second() != second {
		return jweTime{}, jweInternal()
	}
	if !jweNil(explicit) && !jweInteger(explicit) {
		return jweTime{}, jweInternal()
	}
	offsetAt := func(at time.Time) int {
		_, seconds := at.In(loc).Zone()
		return int(jsnum.Round(float64(seconds) / 60))
	}
	var offsets []int
	for _, delta := range []time.Duration{-36 * time.Hour, 0, 36 * time.Hour} {
		if offset := offsetAt(naive.Add(delta)); !slices.Contains(offsets, offset) {
			offsets = append(offsets, offset)
		}
	}
	type candidate struct {
		at     time.Time
		offset int
	}
	var matches []candidate
	for _, offset := range offsets {
		at := naive.Add(-time.Duration(offset) * time.Minute)
		wall := at.In(loc)
		if wall.Year() == year && int(wall.Month()) == month && wall.Day() == day && wall.Hour() == hour &&
			wall.Minute() == minute && wall.Second() == second {
			matches = append(matches, candidate{at, offset})
		}
	}
	if len(matches) == 0 {
		return jweTime{}, jweInternal()
	}
	selected := matches[0]
	if !jweNil(explicit) {
		index := slices.IndexFunc(matches, func(c candidate) bool { return float64(c.offset) == explicit.Num })
		if index < 0 {
			return jweTime{}, jweInternal()
		}
		selected = matches[index]
	} else if len(matches) > 1 {
		return jweTime{}, jweInternal()
	}
	return jweTime{instant: jsdate.ISOString(selected.at), offset: float64(selected.offset),
		localDate: match[1] + "-" + match[2] + "-" + match[3]}, nil
}

func jweOccurrenceFor(input jsvalue.Value, plot jwePlot) (jweOccurrence, error) {
	zone := input.Get("occurred_timezone")
	if !zone.Truthy() {
		zone = plot.zoneTimezone
	}
	name, ok := jweString(zone)
	if !ok || name == "" || jstimezone.Canonical(name) == "" {
		return jweOccurrence{}, jweInternal()
	}
	loc := jstimezone.Location(name)
	if loc == nil {
		return jweOccurrence{}, jweInternal()
	}
	start, err := jweResolveLocalTime(input.Get("occurred_start_local"), loc, input.Get("occurred_utc_offset_minutes"))
	if err != nil {
		return jweOccurrence{}, err
	}
	out := jweOccurrence{timezone: name, start: start}
	if jweNil(input.Get("occurred_end_local")) {
		if !jweNil(input.Get("occurred_end_utc_offset_minutes")) {
			return jweOccurrence{}, jweInternal()
		}
		return out, nil
	}
	end, err := jweResolveLocalTime(input.Get("occurred_end_local"), loc, input.Get("occurred_end_utc_offset_minutes"))
	if err != nil {
		return jweOccurrence{}, err
	}
	if start.instant > end.instant {
		return jweOccurrence{}, jweInternal()
	}
	out.end = &end
	return out, nil
}

func (j journalWrite) jweDeviceEUI(value jsvalue.Value, plot jwePlot) (jsvalue.Value, error) {
	if jweNil(value) {
		return jsvalue.Nil(), nil
	}
	eui, ok := jweString(value)
	if !ok || !jweEUI64.MatchString(eui) {
		return jsvalue.Value{}, jweInternal()
	}
	device, found, err := j.row("SELECT d.deveui,d.user_id,d.irrigation_zone_id,d.gateway_device_eui,"+
		"u.user_uuid,z.id AS linked_zone_id,z.user_id AS zone_user_id,"+
		"z.gateway_device_eui AS zone_gateway_device_eui "+
		"FROM devices AS d "+
		"LEFT JOIN users AS u ON u.id=d.user_id "+
		"LEFT JOIN irrigation_zones AS z ON z.id=d.irrigation_zone_id AND z.deleted_at IS NULL "+
		"WHERE UPPER(d.deveui)=UPPER(?) AND d.deleted_at IS NULL "+
		"AND (d.irrigation_zone_id IS NULL OR z.id IS NOT NULL)", eui)
	if err != nil {
		return jsvalue.Value{}, err
	}
	if !found {
		return jsvalue.Value{}, jwError(404, "not_found", "Journal device was not found")
	}
	gateway := jsvalue.Str(j.p.gateway)
	owned := jweEqual(device.Get("gateway_device_eui"), gateway) && jweNumber(device.Get("user_id")) == j.p.userID &&
		jweEqual(device.Get("user_uuid"), jsvalue.Str(j.p.owner.jsString()))
	zoneMatches := jweNil(plot.zoneID) ||
		(jweNumber(device.Get("irrigation_zone_id")) == jweNumber(plot.zoneID) &&
			jweNumber(device.Get("zone_user_id")) == j.p.userID &&
			(jweEqual(device.Get("zone_gateway_device_eui"), gateway) || jweNil(device.Get("zone_gateway_device_eui"))))
	if !owned || !zoneMatches {
		return jsvalue.Value{}, jwError(404, "ownership", "Journal device belongs to another owner or zone")
	}
	return jsvalue.Str(jsvalue.Upper(jweText(device.Get("deveui")))), nil
}

// jweAttribute is findAttributeValue: the first ungrouped observed value of
// the attribute as text.
func jweAttribute(values jsvalue.Value, code string) (string, bool) {
	for _, value := range values.List {
		group := value.Get("group_index")
		status := value.Get("value_status")
		if text, ok := jweString(value.Get("attribute_code")); !ok || text != code || group.Truthy() {
			continue
		}
		if !jweNil(status) && jweText(status) != "observed" {
			continue
		}
		semantic := jweCoalesce(value.Get("value"), value.Get("value_text"))
		if jweNil(semantic) {
			return "", false
		}
		return jweText(semantic), true
	}
	return "", false
}

func jweSeeding(activity string) bool {
	return activity == "seeding" || activity == "planting_transplanting"
}

func (j journalWrite) jweResolveSeason(plot jwePlot, localDate string, input jsvalue.Value, explicitRequired bool) (*jweSeason, error) {
	covered, err := j.jweOpenCycles(plot.plotUUID, localDate)
	if err != nil || len(covered) != 0 {
		return nil, err
	}
	activity, _ := jweString(input.Get("activity_code"))
	if _, ok := jweAttribute(input.Get("values"), "attr.crop"); ok && jweSeeding(activity) {
		return nil, nil
	}
	nonBlank := func(v jsvalue.Value) bool {
		text, ok := jweString(v)
		return ok && jsvalue.Trim(text) != ""
	}
	if crop := input.Get("season_crop"); nonBlank(crop) {
		return &jweSeason{jsvalue.Nil(), crop, jweNullable(input.Get("season_variety"))}, nil
	}
	var covering *jweSeason
	if !jweNil(plot.zoneID) {
		row, found, err := j.row("SELECT season_uuid,crop_type,variety FROM zone_seasons "+
			"WHERE zone_id=? AND starts_on<=? AND (ends_on IS NULL OR ends_on>=?) "+
			"ORDER BY starts_on DESC,season_uuid LIMIT ?", jweArg(plot.zoneID), localDate, localDate, int64(1))
		if err != nil {
			return nil, err
		}
		if found {
			covering = &jweSeason{row.Get("season_uuid"), jweNullable(row.Get("crop_type")), jweNullable(row.Get("variety"))}
		}
	}
	if covering != nil && !jweNil(covering.crop) {
		return covering, nil
	}
	if nonBlank(plot.cropHint) {
		return &jweSeason{jsvalue.Nil(), plot.cropHint, jsvalue.Nil()}, nil
	}
	if covering != nil {
		return covering, nil
	}
	if explicitRequired && !jweNil(plot.plotUUID) {
		return nil, jwError(422, "season_required", "A crop is required when no covering season exists")
	}
	return nil, nil
}

func (j journalWrite) jweCatalogVersion(catalog *jweCatalog) (jsvalue.Value, error) {
	state, found, err := j.row("SELECT catalog_version,catalog_hash FROM journal_catalog_state WHERE id=?", int64(1))
	if err != nil {
		return jsvalue.Value{}, err
	}
	if !found || jweNumber(state.Get("catalog_version")) != catalog.version ||
		!jweEqual(state.Get("catalog_hash"), catalog.hash) {
		return jsvalue.Value{}, jweInternal()
	}
	return jsvalue.Num(catalog.version), nil
}

func (j journalWrite) jweEntryRow(input jsvalue.Value, label jsvalue.Value, plot jwePlot, season *jweSeason,
	occurrence jweOccurrence, version jsvalue.Value) jsvalue.Value {
	now := jsvalue.Str(jweNow())
	null := jsvalue.Nil()
	if season == nil {
		season = &jweSeason{null, null, null}
	}
	row := map[string]jsvalue.Value{
		"owner_user_uuid": jsvalue.Str(plot.owner), "user_id": jsvalue.Num(plot.userID),
		"author_principal_uuid": jsvalue.Str(j.p.actor), "author_label": label,
		"plot_uuid": plot.plotUUID, "zone_id": plot.zoneID, "zone_uuid": plot.zoneUUID,
		"season_uuid": season.uuid, "season_crop": season.crop, "season_variety": season.variety,
		"catalog_version": version,
		"occurred_start":  jsvalue.Str(occurrence.start.instant), "occurred_end": occurrence.endValue(),
		"occurred_timezone":           jsvalue.Str(occurrence.timezone),
		"occurred_utc_offset_minutes": jsvalue.Num(occurrence.start.offset),
		"recorded_at":                 now, "origin": jsvalue.Str("edge-ui"), "created_at": now, "updated_at": now,
		"gateway_device_eui": jsvalue.Str(plot.gateway),
		"voided_at":          null, "voided_by_principal_uuid": null, "void_reason": null, "deleted_at": null,
		"context_json": null,
	}
	fields := make([]jsvalue.Field, len(jweEntryColumns))
	for i, column := range jweEntryColumns {
		value, ok := row[column]
		if !ok {
			value = input.Get(column)
		}
		fields[i] = jsvalue.Property(column, jweNullable(value))
	}
	return jsvalue.Obj(fields...)
}

func (j journalWrite) jweInsert(row jsvalue.Value) error {
	args := make([]any, len(jweEntryColumns))
	for i, column := range jweEntryColumns {
		args[i] = jweArg(row.Get(column))
	}
	return j.exec("INSERT INTO journal_entries ("+strings.Join(jweEntryColumns, ",")+") VALUES ("+
		journalPlaceholders(len(jweEntryColumns))+")", args...)
}

// jweRewrite keeps the immutable columns of existing and replaces the rest.
func (j journalWrite) jweRewrite(existing, row jsvalue.Value) (jsvalue.Value, error) {
	row = jweClone(row)
	for _, column := range jweKeptColumns {
		jweSet(&row, column, existing.Get(column))
	}
	args := make([]any, 0, len(jweCorrectionColumns)+2)
	for _, column := range jweCorrectionColumns {
		args = append(args, jweArg(row.Get(column)))
	}
	args = append(args, jweArg(existing.Get("entry_uuid")), jweArg(existing.Get("sync_version")))
	err := j.exec("UPDATE journal_entries SET "+strings.Join(jweCorrectionColumns, "=?,")+
		"=? WHERE entry_uuid=? AND sync_version=?", args...)
	if err != nil {
		return row, err
	}
	return row, j.exec("DELETE FROM journal_entry_values WHERE entry_uuid=?", jweArg(existing.Get("entry_uuid")))
}

func jweStoredValue(catalog *jweCatalog, value jsvalue.Value) jsvalue.Value {
	status := jweCoalesce(value.Get("value_status"), jsvalue.Str("observed"))
	attribute := catalog.term(value.Get("attribute_code"))
	semantic := value.Get("value")
	if jweNil(semantic) {
		semantic = jweCoalesce(value.Get("value_num"), value.Get("value_text"))
	}
	number, text := jsvalue.Nil(), jsvalue.Nil()
	if jweText(status) == "observed" {
		kind, _ := jweString(attribute.Get("value_type"))
		switch {
		case kind == "boolean":
			number = jsvalue.Num(0)
			if semantic.Truthy() {
				number = jsvalue.Num(1)
			}
		case kind == "number" || semantic.Kind == jsvalue.Number:
			number = jweNullable(semantic)
		case !jweNil(semantic):
			text = jsvalue.Str(jweText(semantic))
		}
	}
	return jsvalue.Obj(
		jsvalue.Property("attribute_code", value.Get("attribute_code")),
		jsvalue.Property("group_index", jweCoalesce(value.Get("group_index"), jsvalue.Num(0))),
		jsvalue.Property("value_status", status),
		jsvalue.Property("value_num", number),
		jsvalue.Property("value_text", text),
		jsvalue.Property("unit_code", jweNullable(value.Get("unit_code"))),
		jsvalue.Property("entered_value_num", jweNullable(value.Get("entered_value_num"))),
		jsvalue.Property("entered_unit_code", jweNullable(value.Get("entered_unit_code"))))
}

// jweCompareValues is the group_index, attribute_code order.
func jweCompareValues(a, b jsvalue.Value) int {
	left, right := jweNumber(a.Get("group_index")), jweNumber(b.Get("group_index"))
	switch {
	case left < right:
		return -1
	case left > right:
		return 1
	}
	return slices.Compare(a.Get("attribute_code").Text, b.Get("attribute_code").Text)
}

func (j journalWrite) jwePersistValues(catalog *jweCatalog, entryUUID string, values jsvalue.Value, incomplete bool) error {
	stored := make([]jsvalue.Value, len(values.List))
	for i, value := range values.List {
		stored[i] = jweStoredValue(catalog, value)
	}
	slices.SortStableFunc(stored, jweCompareValues)
	for _, v := range stored {
		if incomplete && jweText(v.Get("value_status")) == "observed" && jweNil(v.Get("value_num")) &&
			jweNil(v.Get("value_text")) {
			continue
		}
		args := append([]any{entryUUID}, jweArgs(v.Get("attribute_code"), v.Get("group_index"), v.Get("value_status"),
			v.Get("value_num"), v.Get("value_text"), v.Get("unit_code"), v.Get("entered_value_num"),
			v.Get("entered_unit_code"))...)
		err := j.exec("INSERT INTO journal_entry_values ("+
			"entry_uuid,attribute_code,group_index,value_status,value_num,value_text,"+
			"unit_code,entered_value_num,entered_unit_code"+
			") VALUES (?,?,?,?,?,?,?,?,?)", args...)
		if err != nil {
			return err
		}
	}
	return nil
}

func (j journalWrite) jweLiveEntry(entryUUID string) (jsvalue.Value, bool, error) {
	return j.row("SELECT * FROM journal_entries WHERE entry_uuid=? AND deleted_at IS NULL", entryUUID)
}

// jweResult is {entry_uuid, sync_version, ...receipt}.
func jweResult(entryUUID string, version float64, emission jsvalue.Value) jsvalue.Value {
	fields := []jsvalue.Field{
		jsvalue.Property("entry_uuid", jsvalue.Str(entryUUID)),
		jsvalue.Property("sync_version", jsvalue.Num(version)),
	}
	return jsvalue.Obj(append(fields, jwReceipt(emission).Fields...)...)
}

// ---- drafts ----

func jweDraftLimits(input jsvalue.Value) error {
	size, err := jweBytes(input)
	if err != nil {
		return err
	}
	if size > jweBodyLimit {
		return jweTooLarge("Journal request exceeds the 256 KiB limit")
	}
	if note := input.Get("note"); !jweNil(note) {
		text, ok := jweString(note)
		if !ok {
			return jweInternal()
		}
		if len([]rune(text)) > 4000 {
			return jweTooLarge("Draft note exceeds 4000 characters")
		}
	}
	values := input.Get("values")
	if values.Kind != jsvalue.Array {
		return jweInternal()
	}
	if len(values.List) > 128 {
		return jweTooLarge("Draft exceeds the 128 value limit")
	}
	groups, keys := map[float64]bool{}, map[string]bool{}
	for i, value := range values.List {
		if value.Kind != jsvalue.Object {
			return jweInternal()
		}
		group := jweCoalesce(value.Get("group_index"), jsvalue.Num(0))
		if !jweInteger(group) || group.Num < 0 {
			return jweInternal()
		}
		groups[group.Num] = true
		if len(groups) > 32 {
			return jweTooLarge("Draft exceeds the 32 group limit")
		}
		code := ""
		if attribute := value.Get("attribute_code"); attribute.Truthy() {
			code = jweText(attribute)
		}
		key := jsnum.String(group.Num) + ":" + code
		if keys[key] {
			return jwError(422, "duplicate_value", "Attribute is duplicated in this group", jsvalue.Obj(
				jsvalue.Property("field", jsvalue.Str("values["+strconv.Itoa(i)+"].attribute_code"))))
		}
		keys[key] = true
		status := jweCoalesce(value.Get("value_status"), jsvalue.Str("observed"))
		statusText, ok := jweString(status)
		if !ok || !slices.Contains([]string{"observed", "not_observed", "not_applicable", "below_detection"}, statusText) {
			return jweInternal()
		}
		generic, text := value.Get("value"), value.Get("value_text")
		malformed := (!jweNil(generic) && generic.Kind != jsvalue.String && generic.Kind != jsvalue.Number &&
			generic.Kind != jsvalue.Boolean) ||
			(generic.Kind == jsvalue.Number && !jweFinite(generic)) ||
			(!jweNil(text) && text.Kind != jsvalue.String)
		for _, field := range []string{"value_num", "entered_value_num"} {
			if n := value.Get(field); !jweNil(n) && !jweFinite(n) {
				malformed = true
			}
		}
		if malformed {
			return jweInternal()
		}
		if statusText == "observed" {
			for _, candidate := range []jsvalue.Value{generic, text} {
				if s, ok := jweString(candidate); ok && len(s) > 4096 {
					return jweTooLarge("Draft text value exceeds the 4096 byte limit")
				}
			}
		}
	}
	return nil
}

func (j journalWrite) jweSaveDraft(catalog *jweCatalog, input jsvalue.Value) (jsvalue.Value, error) {
	none := jsvalue.Value{}
	if err := jweDraftLimits(input); err != nil {
		return none, err
	}
	input, err := jweNormalizeIdentities(input)
	if err != nil {
		return none, err
	}
	if err := j.jweValidatePrincipal(); err != nil {
		return none, err
	}
	entryUUID, _ := jweString(input.Get("entry_uuid"))
	if entryUUID == "" {
		entryUUID = uuid.NewString()
	}
	existing, found, err := j.jweLiveEntry(entryUUID)
	if err != nil {
		return none, err
	}
	plot, err := j.jwePlotContext(input.Get("plot_uuid"))
	if err != nil {
		return none, err
	}
	occurrence, err := jweOccurrenceFor(input, plot)
	if err != nil {
		return none, err
	}
	device, err := j.jweDeviceEUI(input.Get("device_eui"), plot)
	if err != nil {
		return none, err
	}
	draft := jweClone(input)
	jweSet(&draft, "device_eui", device)
	season, err := j.jweResolveSeason(plot, occurrence.start.localDate, draft, false)
	if err != nil {
		return none, err
	}
	version, err := j.jweCatalogVersion(catalog)
	if err != nil {
		return none, err
	}
	label, err := j.jweLabel()
	if err != nil {
		return none, err
	}
	jweSet(&draft, "entry_uuid", jsvalue.Str(entryUUID))
	row := j.jweEntryRow(draft, label, plot, season, occurrence, version)
	jweSet(&row, "status", jsvalue.Str("draft"))
	jweSet(&row, "sync_version", jsvalue.Num(0))
	result := jsvalue.Obj(
		jsvalue.Property("entry_uuid", jsvalue.Str(entryUUID)),
		jsvalue.Property("sync_version", jsvalue.Num(0)))
	if found {
		if err := j.jweAssertOwned(existing); err != nil {
			return none, err
		}
		base := input.Get("base_sync_version")
		if jweNumber(existing.Get("sync_version")) != 0 || !(base.Kind == jsvalue.Number && base.Num == 0) {
			return none, jweStale("Only version-zero drafts can be updated")
		}
		if jweText(existing.Get("status")) != "draft" {
			return none, jwError(409, "invalid_state", "Only a draft journal entry can be saved as a draft")
		}
		if _, err := j.jweRewrite(existing, row); err != nil {
			return none, err
		}
	} else if err := j.jweInsert(row); err != nil {
		return none, err
	}
	return result, j.jwePersistValues(catalog, entryUUID, input.Get("values"), true)
}

// ---- finals ----

func (j journalWrite) jwePrepare(input jsvalue.Value) (jsvalue.Value, error) {
	size, err := jweBytes(input)
	if err != nil {
		return input, err
	}
	if size > jweBodyLimit {
		return input, jweTooLarge("Journal request exceeds the 256 KiB limit")
	}
	return jweNormalizeIdentities(input)
}

func (j journalWrite) jweFinalize(catalog *jweCatalog, input jsvalue.Value, createOnly bool) (jsvalue.Value, error) {
	input, err := j.jwePrepare(input)
	if err != nil {
		return jsvalue.Value{}, err
	}
	return j.jweCreateFinal(catalog, input, jweOptions{createOnly: createOnly})
}

func (j journalWrite) jweCreateFinal(catalog *jweCatalog, input jsvalue.Value, options jweOptions) (jsvalue.Value, error) {
	none := jsvalue.Value{}
	if err := j.jweValidatePrincipal(); err != nil {
		return none, err
	}
	entryUUID, _ := jweString(input.Get("entry_uuid"))
	existing, found, err := j.jweLiveEntry(entryUUID)
	if err != nil {
		return none, err
	}
	switch {
	case found && options.createOnly:
		return none, jwError(409, "already_exists", "Journal entry already exists")
	case found && jweText(existing.Get("status")) == "draft":
		return j.jwePromote(catalog, input, existing, options)
	case found:
		return j.jweCorrect(catalog, input, existing)
	}
	if base := input.Get("base_sync_version"); !(base.Kind == jsvalue.Number && base.Num == 0) {
		return none, jwError(404, "not_found", "Journal entry to correct was not found")
	}
	plot, err := j.jwePlotContext(input.Get("plot_uuid"))
	if err != nil {
		return none, err
	}
	occurrence, err := jweOccurrenceFor(input, plot)
	if err != nil {
		return none, err
	}
	if err := j.jweAssertNoDuplicate(input, plot, occurrence, jsvalue.Nil(), options.acknowledgements); err != nil {
		return none, err
	}
	device, err := j.jweDeviceEUI(input.Get("device_eui"), plot)
	if err != nil {
		return none, err
	}
	label, err := j.jweLabel()
	if err != nil {
		return none, err
	}
	candidate := jweClone(input)
	jweSet(&candidate, "owner_user_uuid", jsvalue.Str(plot.owner))
	jweSet(&candidate, "user_id", jsvalue.Num(plot.userID))
	jweSet(&candidate, "author_principal_uuid", jsvalue.Str(j.p.actor))
	jweSet(&candidate, "author_label", label)
	jweSet(&candidate, "gateway_device_eui", jsvalue.Str(plot.gateway))
	jweSet(&candidate, "device_eui", device)
	jweSet(&candidate, "origin", jsvalue.Str("edge-ui"))
	jweSet(&candidate, "occurred_timezone", jsvalue.Str(occurrence.timezone))
	jweSet(&candidate, "context", jsvalue.Nil())
	jweSet(&candidate, "context_json", jsvalue.Nil())
	jweDelete(&candidate, "duplicate_guard_ack_entry_uuid", "duplicate_guard_ack_entry_uuids")
	normalized, err := j.jweValidateFinal(catalog, candidate, candidate, plot, nil,
		"Journal entry validation failed")
	if err != nil {
		return none, err
	}
	season, err := j.jweResolveSeason(plot, occurrence.start.localDate, normalized, true)
	if err != nil {
		return none, err
	}
	version, err := j.jweCatalogVersion(catalog)
	if err != nil {
		return none, err
	}
	contextJSON, err := j.jweGeneratedContext(plot, device, occurrence, options.contexts)
	if err != nil {
		return none, err
	}
	row := j.jweEntryRow(normalized, label, plot, season, occurrence, version)
	jweSet(&row, "entry_uuid", jsvalue.Str(entryUUID))
	jweSet(&row, "batch_uuid", jweNullable(input.Get("batch_uuid")))
	jweSet(&row, "status", jsvalue.Str("final"))
	jweSet(&row, "context_json", contextJSON)
	jweSet(&row, "sync_version", jsvalue.Num(1))
	if err := j.jweInsert(row); err != nil {
		return none, err
	}
	if err := j.jwePersistValues(catalog, entryUUID, normalized.Get("values"), false); err != nil {
		return none, err
	}
	if err := j.jweCascade(plot, occurrence, entryUUID, normalized, input); err != nil {
		return none, err
	}
	emission, err := j.emitEntry(entryUUID, "JOURNAL_ENTRY_UPSERTED", options.eventUUID)
	if err != nil {
		return none, err
	}
	current, err := j.jweSyncVersion(entryUUID)
	if err != nil {
		return none, err
	}
	return jweResult(entryUUID, current, emission), nil
}

func (j journalWrite) jweSyncVersion(entryUUID string) (float64, error) {
	row, found, err := j.row("SELECT sync_version FROM journal_entries WHERE entry_uuid=?", entryUUID)
	if err != nil {
		return 0, err
	}
	if !found {
		return 0, jweInternal()
	}
	return jweNumber(row.Get("sync_version")), nil
}

// jweValidateFinal runs the catalog validator with the definitions pinned by
// pins and, for a correction, against the original entry.
func (j journalWrite) jweValidateFinal(catalog *jweCatalog, candidate, pins jsvalue.Value, plot jwePlot,
	original *jsvalue.Value, message string) (jsvalue.Value, error) {
	layout, err := j.jweDefinition("journal_layouts", pins.Get("layout_code"), pins.Get("layout_version"))
	if err != nil {
		return jsvalue.Value{}, err
	}
	template, err := j.jweDefinition("journal_templates", pins.Get("template_code"), pins.Get("template_version"))
	if err != nil {
		return jsvalue.Value{}, err
	}
	var actuations []jsvalue.Value
	if !jweNil(plot.zoneID) {
		rows, err := j.rows("SELECT vae.expectation_id FROM valve_actuation_expectations AS vae "+
			"JOIN devices AS d ON UPPER(d.deveui)=UPPER(vae.device_eui) "+
			"WHERE vae.zone_id=? AND d.user_id=? AND d.gateway_device_eui=? "+
			"AND d.deleted_at IS NULL ORDER BY vae.expectation_id",
			jweArg(plot.zoneID), jweArg(jsvalue.Num(j.p.userID)), j.p.gateway)
		if err != nil {
			return jsvalue.Value{}, err
		}
		for _, row := range rows {
			actuations = append(actuations, row.Get("expectation_id"))
		}
	}
	references := map[string][]jsvalue.Value{"valve_actuation_expectations.expectation_id": actuations}
	normalized, issues := jweValidateEntry(catalog, layout, template, candidate, original, references)
	if len(issues) == 0 {
		return normalized, nil
	}
	code := "validation_failed"
	details := make([]jsvalue.Value, len(issues))
	for i, issue := range issues {
		details[i] = issue.value()
		if issue.code == "missing_custom_dependency" {
			code = "missing_custom_dependency"
		}
	}
	return jsvalue.Value{}, jwError(422, code, message, jsvalue.Arr(details...))
}

func (j journalWrite) jweResolveOwned(input, existing jsvalue.Value, move string) (jwePlot, jweOccurrence, error) {
	plot, err := j.jwePlotContext(input.Get("plot_uuid"))
	if err != nil {
		return jwePlot{}, jweOccurrence{}, err
	}
	if !jweEqual(existing.Get("gateway_device_eui"), jsvalue.Str(plot.gateway)) ||
		!jweEqual(existing.Get("owner_user_uuid"), jsvalue.Str(plot.owner)) ||
		plot.userID != jweNumber(existing.Get("user_id")) {
		return jwePlot{}, jweOccurrence{}, jwError(404, "ownership", move+" would move the entry outside its owner and gateway")
	}
	occurrence, err := jweOccurrenceFor(input, plot)
	return plot, occurrence, err
}

func (j journalWrite) jweBaseVersion(existing, input jsvalue.Value) error {
	base := input.Get("base_sync_version")
	if !jweInteger(base) || jweNumber(existing.Get("sync_version")) != base.Num {
		return jweStale("Journal entry version is stale")
	}
	return nil
}

// jweExistingCandidate is the validator input for a rewrite of existing.
func jweExistingCandidate(input, existing, device jsvalue.Value, occurrence jweOccurrence) jsvalue.Value {
	candidate := jweClone(input)
	for _, column := range []string{"owner_user_uuid", "user_id", "author_principal_uuid", "author_label",
		"gateway_device_eui", "origin"} {
		jweSet(&candidate, column, existing.Get(column))
	}
	jweSet(&candidate, "device_eui", device)
	jweSet(&candidate, "occurred_timezone", jsvalue.Str(occurrence.timezone))
	jweSet(&candidate, "context", jsvalue.Nil())
	jweSet(&candidate, "context_json", jsvalue.Nil())
	jweDelete(&candidate, "duplicate_guard_ack_entry_uuid")
	return candidate
}

func (j journalWrite) jwePromote(catalog *jweCatalog, input, existing jsvalue.Value, options jweOptions) (jsvalue.Value, error) {
	none := jsvalue.Value{}
	if err := j.jweAssertOwned(existing); err != nil {
		return none, err
	}
	if err := j.jweBaseVersion(existing, input); err != nil {
		return none, err
	}
	if jweText(existing.Get("status")) != "draft" || jweNumber(existing.Get("sync_version")) != 0 {
		return none, jwError(409, "invalid_state", "Only a version-zero draft can be finalized")
	}
	plot, occurrence, err := j.jweResolveOwned(input, existing, "Draft promotion")
	if err != nil {
		return none, err
	}
	entryUUID := jweText(existing.Get("entry_uuid"))
	if err := j.jweAssertNoDuplicate(input, plot, occurrence, existing.Get("entry_uuid"), options.acknowledgements); err != nil {
		return none, err
	}
	device, err := j.jweDeviceEUI(input.Get("device_eui"), plot)
	if err != nil {
		return none, err
	}
	candidate := jweExistingCandidate(input, existing, device, occurrence)
	normalized, err := j.jweValidateFinal(catalog, candidate, candidate, plot, nil,
		"Journal draft finalization validation failed")
	if err != nil {
		return none, err
	}
	season, err := j.jweResolveSeason(plot, occurrence.start.localDate, normalized, true)
	if err != nil {
		return none, err
	}
	version, err := j.jweCatalogVersion(catalog)
	if err != nil {
		return none, err
	}
	contextJSON, err := j.jweGeneratedContext(plot, device, occurrence, nil)
	if err != nil {
		return none, err
	}
	emission, err := j.jweReplaceFinal(catalog, existing, normalized, plot, season, occurrence, version, contextJSON, 1)
	if err != nil {
		return none, err
	}
	// A first finalization is a create for the crop-cycle effects.
	if err := j.jweCascade(plot, occurrence, entryUUID, normalized, input); err != nil {
		return none, err
	}
	current, err := j.jweSyncVersion(entryUUID)
	if err != nil {
		return none, err
	}
	return jweResult(entryUUID, current, emission), nil
}

func (j journalWrite) jweReplaceFinal(catalog *jweCatalog, existing, normalized jsvalue.Value, plot jwePlot,
	season *jweSeason, occurrence jweOccurrence, version, contextJSON jsvalue.Value, next float64) (jsvalue.Value, error) {
	row := j.jweEntryRow(normalized, existing.Get("author_label"), plot, season, occurrence, version)
	jweSet(&row, "entry_uuid", existing.Get("entry_uuid"))
	jweSet(&row, "status", jsvalue.Str("final"))
	jweSet(&row, "context_json", contextJSON)
	jweSet(&row, "sync_version", jsvalue.Num(next))
	if _, err := j.jweRewrite(existing, row); err != nil {
		return jsvalue.Value{}, err
	}
	entryUUID := jweText(existing.Get("entry_uuid"))
	if err := j.jwePersistValues(catalog, entryUUID, normalized.Get("values"), false); err != nil {
		return jsvalue.Value{}, err
	}
	return j.emitEntry(entryUUID, "JOURNAL_ENTRY_UPSERTED", "")
}

func (j journalWrite) jweCorrect(catalog *jweCatalog, input, existing jsvalue.Value) (jsvalue.Value, error) {
	none := jsvalue.Value{}
	if err := j.jweAssertOwned(existing); err != nil {
		return none, err
	}
	entryUUID := jweText(existing.Get("entry_uuid"))
	values, err := j.rows("SELECT * FROM journal_entry_values WHERE entry_uuid=? ORDER BY group_index,attribute_code", entryUUID)
	if err != nil {
		return none, err
	}
	if err := j.jweBaseVersion(existing, input); err != nil {
		return none, err
	}
	if jweText(existing.Get("status")) != "final" {
		return none, jwError(409, "invalid_state", "Only a final journal entry can be corrected")
	}
	plot, occurrence, err := j.jweResolveOwned(input, existing, "Correction")
	if err != nil {
		return none, err
	}
	if err := j.jweAssertNoDuplicate(input, plot, occurrence, existing.Get("entry_uuid"), nil); err != nil {
		return none, err
	}
	device, err := j.jweDeviceEUI(input.Get("device_eui"), plot)
	if err != nil {
		return none, err
	}
	batch := jweNullable(existing.Get("batch_uuid"))
	if jweHas(input, "batch_uuid") && !jweEqual(jweNullable(input.Get("batch_uuid")), batch) {
		return none, jweInternal()
	}
	candidate := jweExistingCandidate(input, existing, device, occurrence)
	jweSet(&candidate, "batch_uuid", batch)
	original := jweClone(existing)
	jweSet(&original, "values", jsvalue.Arr(values...))
	normalized, err := j.jweValidateFinal(catalog, candidate, existing, plot, &original,
		"Journal correction validation failed")
	if err != nil {
		return none, err
	}
	if err := j.jweAssertCycleSync(existing, occurrence, normalized); err != nil {
		return none, err
	}
	var season *jweSeason
	frozen := jweEqual(jweNullable(existing.Get("plot_uuid")), plot.plotUUID) &&
		jweEqual(jweNullable(existing.Get("zone_uuid")), plot.zoneUUID) &&
		jweEqual(existing.Get("occurred_start"), jsvalue.Str(occurrence.start.instant)) &&
		jweEqual(existing.Get("occurred_timezone"), jsvalue.Str(occurrence.timezone))
	if frozen {
		if !jweNil(existing.Get("season_uuid")) || !jweNil(existing.Get("season_crop")) ||
			!jweNil(existing.Get("season_variety")) {
			season = &jweSeason{jweNullable(existing.Get("season_uuid")), jweNullable(existing.Get("season_crop")),
				jweNullable(existing.Get("season_variety"))}
		}
	} else if season, err = j.jweResolveSeason(plot, occurrence.start.localDate, normalized, true); err != nil {
		return none, err
	}
	version, err := j.jweCatalogVersion(catalog)
	if err != nil {
		return none, err
	}
	same := jweEqual(jweNullable(existing.Get("plot_uuid")), plot.plotUUID) &&
		jweEqual(jweNullable(existing.Get("zone_uuid")), plot.zoneUUID) &&
		jweEqual(jweNullable(existing.Get("zone_id")), plot.zoneID) &&
		jweEqual(jweNullable(existing.Get("device_eui")), device) &&
		jweEqual(existing.Get("occurred_start"), jsvalue.Str(occurrence.start.instant)) &&
		jweEqual(jweNullable(existing.Get("occurred_end")), occurrence.endValue())
	contextJSON := jweNullable(existing.Get("context_json"))
	if !same {
		if contextJSON, err = j.jweGeneratedContext(plot, device, occurrence, nil); err != nil {
			return none, err
		}
	}
	next := jweNumber(existing.Get("sync_version")) + 1
	emission, err := j.jweReplaceFinal(catalog, existing, normalized, plot, season, occurrence, version, contextJSON, next)
	if err != nil {
		return none, err
	}
	if err := j.jweCorrectCycle(existing, plot, normalized); err != nil {
		return none, err
	}
	return jweResult(entryUUID, next, emission), nil
}

// ---- duplicates ----

// jweDuplicate returns the nearest final entry of the same activity on the
// plot within an hour, as the API's duplicateCandidate object.
func (j journalWrite) jweDuplicate(input jsvalue.Value, plot jwePlot, occurrence jweOccurrence,
	exclude jsvalue.Value) (jsvalue.Value, string, bool, error) {
	none := jsvalue.Value{}
	if !plot.plotUUID.Truthy() {
		return none, "", false, nil
	}
	at, ok := jsdate.Parse(occurrence.start.instant, nil)
	if !ok {
		return none, "", false, jweInternal()
	}
	pass := jweArg(jweNullable(input.Get("pass_uuid")))
	skip := jweArg(jweNullable(exclude))
	row, found, err := j.row("SELECT entry_uuid,occurred_start,activity_code,plot_uuid FROM journal_entries "+
		"WHERE plot_uuid=? AND activity_code=? AND status='final' AND deleted_at IS NULL "+
		"AND (? IS NULL OR entry_uuid<>?) "+
		"AND (? IS NULL OR pass_uuid IS NULL OR pass_uuid<>?) "+
		"AND occurred_start BETWEEN ? AND ? "+
		"ORDER BY ABS(julianday(occurred_start)-julianday(?)),entry_uuid LIMIT 1",
		jweArg(plot.plotUUID), jweArg(input.Get("activity_code")), skip, skip, pass, pass,
		jsdate.ISOString(at.Add(-time.Hour)), jsdate.ISOString(at.Add(time.Hour)), occurrence.start.instant)
	if err != nil || !found {
		return none, "", false, err
	}
	return jsvalue.Obj(
		jsvalue.Property("entryUuid", row.Get("entry_uuid")),
		jsvalue.Property("occurredStart", row.Get("occurred_start")),
		jsvalue.Property("activityCode", row.Get("activity_code")),
		jsvalue.Property("plotUuid", row.Get("plot_uuid"))), jweText(row.Get("entry_uuid")), true, nil
}

func (j journalWrite) jweAssertNoDuplicate(input jsvalue.Value, plot jwePlot, occurrence jweOccurrence,
	exclude jsvalue.Value, acknowledged map[string]bool) error {
	candidate, id, found, err := j.jweDuplicate(input, plot, occurrence, exclude)
	if err != nil || !found {
		return err
	}
	if ack := input.Get("duplicate_guard_ack_entry_uuid"); !jweNil(ack) {
		single, err := jweUUIDValue(ack)
		if err != nil {
			return err
		}
		if single == id {
			return nil
		}
	}
	if acknowledged[id] {
		return nil
	}
	return jwError(409, "duplicate_candidate", "A similar final journal entry already exists",
		jsvalue.Obj(jsvalue.Property("duplicateCandidate", candidate)))
}

// ---- batches ----

var jweIntentFields = []string{
	"status", "activity_code", "template_code", "template_version", "layout_code", "layout_version",
	"occurred_start_local", "occurred_end_local", "occurred_timezone", "occurred_utc_offset_minutes",
	"occurred_end_utc_offset_minutes", "device_eui", "season_crop", "season_variety", "campaign_uuid",
	"protocol_code", "protocol_version", "observation_unit_code", "pass_uuid", "note", "values",
}

// jweMemberEventUUID derives the member's outbox identity from its write
// intent, so a retried batch is recognised by content.
func jweMemberEventUUID(input, member jsvalue.Value) (string, error) {
	intent := jsvalue.Obj(
		jsvalue.Property("intent_version", jsvalue.Num(1)),
		jsvalue.Property("entry_uuid", member.Get("entry_uuid")),
		jsvalue.Property("plot_uuid", member.Get("plot_uuid")))
	for _, field := range jweIntentFields {
		if jweHas(input, field) {
			jweSet(&intent, field, input.Get(field))
		}
	}
	own := member.Get("values")
	if own.Kind != jsvalue.Array {
		own = intent.Get("values")
	}
	if own.Kind == jsvalue.Array {
		values := make([]jsvalue.Value, len(own.List))
		for i, value := range own.List {
			copied := jweClone(value)
			jweSet(&copied, "group_index", jweCoalesce(value.Get("group_index"), jsvalue.Num(0)))
			jweSet(&copied, "value_status", jweCoalesce(value.Get("value_status"), jsvalue.Str("observed")))
			values[i] = copied
		}
		slices.SortStableFunc(values, jweCompareValues)
		jweSet(&intent, "values", jsvalue.Arr(values...))
	}
	text, err := canon.Canonicalize(intent)
	if err != nil || len(text) > jweBodyLimit {
		return "", jweInternal()
	}
	sum := sha256.Sum256([]byte(text))
	id := sum[:16]
	id[6] = id[6]&0x0f | 0x40
	id[8] = id[8]&0x3f | 0x80
	h := hex.EncodeToString(id)
	return h[:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:], nil
}

func jweConflict(message string) error { return jwError(409, "idempotency_conflict", message) }

// jweReceipt rebuilds the answer of one member of an already applied batch.
func (j journalWrite) jweReceipt(entry jsvalue.Value, expected string) (jsvalue.Value, error) {
	none := jsvalue.Value{}
	entryUUID := entry.Get("entry_uuid")
	mutation, found, err := j.row("SELECT mutation_uuid,operation,resource_uuid,payload_json FROM journal_edge_mutations "+
		"WHERE mutation_uuid=?", expected)
	if err != nil {
		return none, err
	}
	if found {
		payload, err := jweParse(mutation.Get("payload_json"))
		if err != nil {
			return none, jweConflict("A persisted journal entry has an invalid mutation receipt")
		}
		candidate := payload.Get("candidate").Get("entry")
		if jweText(mutation.Get("operation")) != "ENTRY_CREATE" || !jweEqual(mutation.Get("resource_uuid"), entryUUID) ||
			!jweEqual(candidate.Get("entry_uuid"), entryUUID) ||
			jweNumber(candidate.Get("sync_version")) != jweNumber(entry.Get("sync_version")) {
			return none, jweConflict("A batch retry does not match the original write intent")
		}
		return jsvalue.Obj(
			jsvalue.Property("entry_uuid", entryUUID),
			jsvalue.Property("outbox_event_uuid", jsvalue.Nil()),
			jsvalue.Property("mutation_uuid", mutation.Get("mutation_uuid")),
			jsvalue.Property("sync_version", entry.Get("sync_version"))), nil
	}
	receipt, found, err := j.row("SELECT event_uuid FROM sync_outbox WHERE aggregate_type='JOURNAL_ENTRY' "+
		"AND aggregate_key=? AND op='JOURNAL_ENTRY_UPSERTED' AND sync_version=? "+
		"ORDER BY rowid DESC LIMIT 1", jweArg(entryUUID), jweArg(entry.Get("sync_version")))
	if err != nil {
		return none, err
	}
	event, ok := jweString(receipt.Get("event_uuid"))
	if !found || !ok || event == "" {
		return none, jweConflict("A persisted journal entry is missing its current outbox receipt")
	}
	if event != expected {
		return none, jweConflict("A batch retry does not match the original write intent")
	}
	return jsvalue.Obj(
		jsvalue.Property("entry_uuid", entryUUID),
		jsvalue.Property("outbox_event_uuid", jsvalue.Str(event)),
		jsvalue.Property("sync_version", entry.Get("sync_version"))), nil
}

func jweBatchResult(batchUUID jsvalue.Value, entries []jsvalue.Value) jsvalue.Value {
	return jsvalue.Obj(
		jsvalue.Property("batch_uuid", batchUUID),
		jsvalue.Property("entries", jsvalue.Arr(entries...)))
}

func jweMemberResult(plotUUID, result jsvalue.Value) jsvalue.Value {
	return jsvalue.Obj(append([]jsvalue.Field{jsvalue.Property("plot_uuid", plotUUID)}, result.Fields...)...)
}

func (j journalWrite) jweBatchRetry(input jsvalue.Value, members []jsvalue.Value, existing map[string]jsvalue.Value) (jsvalue.Value, error) {
	none := jsvalue.Value{}
	for _, member := range members {
		if jweText(existing[jweText(member.Get("entry_uuid"))].Get("status")) != "final" {
			return none, jweConflict("A batch retry requires final persisted entries")
		}
	}
	for _, member := range members {
		if jweNumber(existing[jweText(member.Get("entry_uuid"))].Get("sync_version")) != 1 {
			return none, jweConflict("A batch retry requires the original version-one batch state")
		}
	}
	batch := existing[jweText(members[0].Get("entry_uuid"))].Get("batch_uuid")
	for _, member := range members {
		if other := existing[jweText(member.Get("entry_uuid"))].Get("batch_uuid"); jweNil(other) || !jweEqual(batch, other) {
			return none, jweConflict("A batch retry requires one non-null persisted batch UUID")
		}
	}
	persisted, err := j.rows("SELECT entry_uuid,plot_uuid FROM journal_entries WHERE batch_uuid=? AND status='final' "+
		"AND deleted_at IS NULL", jweArg(batch))
	if err != nil {
		return none, err
	}
	key := func(row jsvalue.Value) string {
		return jweText(row.Get("entry_uuid")) + "\x00" + jweText(row.Get("plot_uuid"))
	}
	requested := map[string]bool{}
	for _, member := range members {
		requested[key(member)] = true
	}
	stored := map[string]bool{}
	for _, row := range persisted {
		if !requested[key(row)] {
			return none, jweConflict("A batch retry must match the persisted final batch members exactly")
		}
		stored[key(row)] = true
	}
	if len(stored) != len(requested) {
		return none, jweConflict("A batch retry must match the persisted final batch members exactly")
	}
	entries := make([]jsvalue.Value, len(members))
	for i, member := range members {
		expected, err := jweMemberEventUUID(input, member)
		if err != nil {
			return none, err
		}
		receipt, err := j.jweReceipt(existing[jweText(member.Get("entry_uuid"))], expected)
		if err != nil {
			return none, err
		}
		entries[i] = jweMemberResult(member.Get("plot_uuid"), receipt)
	}
	return jweBatchResult(batch, entries), nil
}

func (j journalWrite) jweFinalizeBatch(catalog *jweCatalog, input jsvalue.Value, members []jsvalue.Value) (jsvalue.Value, error) {
	none := jsvalue.Value{}
	input, err := j.jwePrepare(input)
	if err != nil {
		return none, err
	}
	passBatch := input.Get("pass_uuid").Truthy()
	acknowledged := map[string]bool{}
	for _, value := range input.Get("duplicate_guard_ack_entry_uuids").List {
		acknowledged[jweText(value)] = true
	}
	existing := map[string]jsvalue.Value{}
	var fresh []jsvalue.Value
	var plots []jwePlot
	for _, member := range members {
		id := jweText(member.Get("entry_uuid"))
		row, found, err := j.row("SELECT * FROM journal_entries WHERE entry_uuid=?", id)
		if err != nil {
			return none, err
		}
		if found {
			if err := j.jweAssertOwned(row); err != nil {
				return none, err
			}
			if !jweNil(row.Get("deleted_at")) {
				return none, jweConflict("A batch retry cannot replay a deleted journal entry")
			}
			if !jweEqual(row.Get("plot_uuid"), member.Get("plot_uuid")) {
				return none, jweConflict("Entry UUID is already assigned to another plot")
			}
			// An autosaved draft is promoted with the new members, not retried.
			if jweText(row.Get("status")) != "draft" {
				existing[id] = row
				continue
			}
		}
		plot, err := j.jwePlotContext(member.Get("plot_uuid"))
		if err != nil {
			return none, err
		}
		fresh, plots = append(fresh, member), append(plots, plot)
	}
	if len(existing) != 0 {
		if len(existing) != len(members) {
			return none, jweConflict("A batch retry cannot mix existing and new member UUIDs")
		}
		return j.jweBatchRetry(input, members, existing)
	}
	var candidates, unacknowledged []jsvalue.Value
	candidateIDs := map[string]bool{}
	for i, member := range fresh {
		candidateInput := jweClone(input)
		jweSet(&candidateInput, "plot_uuid", member.Get("plot_uuid"))
		occurrence, err := jweOccurrenceFor(candidateInput, plots[i])
		if err != nil {
			return none, err
		}
		candidate, id, found, err := j.jweDuplicate(candidateInput, plots[i], occurrence, jsvalue.Nil())
		if err != nil {
			return none, err
		}
		if found {
			candidates = append(candidates, candidate)
			candidateIDs[id] = true
			if !acknowledged[id] {
				unacknowledged = append(unacknowledged, candidate)
			}
		}
	}
	for id := range acknowledged {
		if !candidateIDs[id] {
			return none, jwError(422, "invalid_duplicate_ack", "A batch duplicate acknowledgement does not match a current candidate")
		}
	}
	if len(unacknowledged) != 0 {
		return none, jwError(409, "duplicate_candidates", "Similar final journal entries already exist",
			jsvalue.Obj(jsvalue.Property("duplicateCandidates", jsvalue.Arr(unacknowledged...))))
	}
	batch := input.Get("batch_uuid")
	if !batch.Truthy() {
		batch = jsvalue.Str(uuid.NewString())
	}
	contexts := map[string]jsvalue.Value{}
	var entries []jsvalue.Value
	for i, member := range members {
		entry := jweClone(input)
		jweSet(&entry, "entry_uuid", member.Get("entry_uuid"))
		jweSet(&entry, "plot_uuid", member.Get("plot_uuid"))
		jweSet(&entry, "batch_uuid", batch)
		jweSet(&entry, "base_sync_version", jsvalue.Num(0))
		if values := member.Get("values"); values.Kind == jsvalue.Array {
			jweSet(&entry, "values", values)
		}
		// One pass makes one crop-cycle decision: only its first member carries it.
		if passBatch && i > 0 {
			jweDelete(&entry, "cycle_action", "cycle_uuid", "ends_crop_cycle")
		}
		event, err := jweMemberEventUUID(input, member)
		if err != nil {
			return none, err
		}
		result, err := j.jweCreateFinal(catalog, entry, jweOptions{
			acknowledgements: acknowledged, eventUUID: event, contexts: contexts,
		})
		if err != nil {
			return none, err
		}
		entries = append(entries, jweMemberResult(member.Get("plot_uuid"), result))
	}
	return jweBatchResult(batch, entries), nil
}

// ---- void ----

func (j journalWrite) jweVoid(entryUUID string, base float64, reason string, ack bool) (jsvalue.Value, error) {
	none := jsvalue.Value{}
	if err := j.jweValidatePrincipal(); err != nil {
		return none, err
	}
	entry, found, err := j.jweLiveEntry(entryUUID)
	if err != nil {
		return none, err
	}
	if !found {
		return none, jwError(404, "not_found", "Journal entry was not found")
	}
	if err := j.jweAssertOwned(entry); err != nil {
		return none, err
	}
	if math.IsNaN(base) || jweNumber(entry.Get("sync_version")) != base {
		return none, jweStale("Journal entry version is stale")
	}
	if jweText(entry.Get("status")) != "final" {
		return none, jwError(409, "invalid_state", "Only a final journal entry can be voided")
	}
	if len([]rune(reason)) > 4000 {
		return none, jweInternal()
	}
	// Either cycle guard aborts before the status changes.
	affected, err := j.jweVoidCascade(entry, ack)
	if err != nil {
		return none, err
	}
	current, err := j.jweSyncVersion(entryUUID)
	if err != nil {
		return none, err
	}
	now := jweNow()
	next := current + 1
	err = j.exec("UPDATE journal_entries SET "+
		"status=?,voided_at=?,voided_by_principal_uuid=?,void_reason=?,sync_version=?,updated_at=? "+
		"WHERE entry_uuid=? AND sync_version=?",
		"voided", now, j.p.actor, reason, int64(next), now, entryUUID, int64(current))
	if err != nil {
		return none, err
	}
	emission, err := j.emitEntry(entryUUID, "JOURNAL_ENTRY_VOIDED", "")
	if err != nil {
		return none, err
	}
	if err := j.jweEmitCycles(affected); err != nil {
		return none, err
	}
	return jweResult(entryUUID, next, emission), nil
}
