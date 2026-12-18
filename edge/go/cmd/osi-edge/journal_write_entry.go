package main

// Journal entry write family: create/update (including draft discard) and void.
// Port of saveEntry, discardEntry and voidEntry in osi-journal/api.js. The
// caller runs each route inside one immediate transaction, so every error
// returned here rolls the whole write back.

import (
	"math"
	"regexp"
	"slices"

	"github.com/google/uuid"

	"osi-edge/internal/jsvalue"
)

var (
	jweCanonicalUUID = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	jweEUI64         = regexp.MustCompile(`^[0-9a-fA-F]{16}$`)
)

const jweBodyLimit = 256 * 1024

// jweInternal is a lifecycle failure the Node route reports without detail.
func jweInternal() error { return jwError(500, "internal_error", "Journal request failed") }

func jweBad(code, message string) error { return jwError(400, code, message) }

func jweSemantic(code, message string) error { return jwError(422, code, message) }

func jweStale(message string) error { return jwError(409, "stale_version", message) }

func jweTooLarge(message string) error { return jwError(413, "limit_exceeded", message) }

// ---- value helpers ----

func jweNil(v jsvalue.Value) bool { return v.Kind == jsvalue.Undefined || v.Kind == jsvalue.Null }

// jweNullable is `value == null ? null : value`.
func jweNullable(v jsvalue.Value) jsvalue.Value {
	if jweNil(v) {
		return jsvalue.Nil()
	}
	return v
}

func jweCoalesce(v, fallback jsvalue.Value) jsvalue.Value {
	if jweNil(v) {
		return fallback
	}
	return v
}

func jweText(v jsvalue.Value) string {
	text, err := v.CoerceString()
	if err != nil {
		return ""
	}
	return text
}

func jweString(v jsvalue.Value) (string, bool) {
	if v.Kind != jsvalue.String {
		return "", false
	}
	return v.MustString(), true
}

// jweNumber is Number(value).
func jweNumber(v jsvalue.Value) float64 {
	n, err := v.CoerceNumber()
	if err != nil {
		return math.NaN()
	}
	return n
}

func jweInteger(v jsvalue.Value) bool {
	return v.Kind == jsvalue.Number && !math.IsInf(v.Num, 0) && v.Num == math.Trunc(v.Num)
}

func jweFinite(v jsvalue.Value) bool {
	return v.Kind == jsvalue.Number && !math.IsInf(v.Num, 0) && !math.IsNaN(v.Num)
}

func jweHas(v jsvalue.Value, key string) bool {
	units := jsvalue.Str(key).Text
	return slices.ContainsFunc(v.Fields, func(f jsvalue.Field) bool { return slices.Equal(f.Key, units) })
}

func jweSet(v *jsvalue.Value, key string, value jsvalue.Value) {
	v.Set(jsvalue.Property(key, value))
}

// jweClone is Object.assign({}, value).
func jweClone(v jsvalue.Value) jsvalue.Value {
	return jsvalue.Obj(slices.Clone(v.Fields)...)
}

func jweDelete(v *jsvalue.Value, keys ...string) {
	for _, key := range keys {
		units := jsvalue.Str(key).Text
		v.Fields = slices.DeleteFunc(slices.Clone(v.Fields), func(f jsvalue.Field) bool { return slices.Equal(f.Key, units) })
	}
}

// jweSame is Object.is for the values JSON and SQLite can produce.
func jweSame(a, b jsvalue.Value) bool {
	if a.Kind != b.Kind {
		return false
	}
	switch a.Kind {
	case jsvalue.Undefined, jsvalue.Null:
		return true
	case jsvalue.Boolean:
		return a.Bool == b.Bool
	case jsvalue.Number:
		if math.IsNaN(a.Num) {
			return math.IsNaN(b.Num)
		}
		return math.Float64bits(a.Num) == math.Float64bits(b.Num)
	case jsvalue.String:
		return slices.Equal(a.Text, b.Text)
	default:
		return false
	}
}

// jweEqual is strict equality (===) for the same values.
func jweEqual(a, b jsvalue.Value) bool {
	if a.Kind == jsvalue.Number && b.Kind == jsvalue.Number {
		return a.Num == b.Num
	}
	return jweSame(a, b)
}

func jweIncludes(list []jsvalue.Value, v jsvalue.Value) bool {
	return slices.ContainsFunc(list, func(item jsvalue.Value) bool {
		return jweEqual(item, v) || (v.Kind == jsvalue.Number && math.IsNaN(v.Num) && jweSame(item, v))
	})
}

// jweArg binds a JavaScript value the way node-sqlite3 does.
func jweArg(v jsvalue.Value) any {
	switch v.Kind {
	case jsvalue.Undefined, jsvalue.Null:
		return nil
	case jsvalue.Boolean:
		if v.Bool {
			return int64(1)
		}
		return int64(0)
	case jsvalue.Number:
		if v.Num == math.Trunc(v.Num) && v.Num >= math.MinInt32 && v.Num <= math.MaxInt32 {
			return int64(v.Num)
		}
		return v.Num
	default:
		return jweText(v)
	}
}

func jweArgs(values ...jsvalue.Value) []any {
	args := make([]any, len(values))
	for i, v := range values {
		args[i] = jweArg(v)
	}
	return args
}

func jweStrings(values []string) []any {
	args := make([]any, len(values))
	for i, v := range values {
		args[i] = v
	}
	return args
}

// jweBytes is Buffer.byteLength(JSON.stringify(value)).
func jweBytes(v jsvalue.Value) (int, error) {
	encoded, err := jsvalue.Stringify(v)
	if err != nil {
		return 0, jweInternal()
	}
	return len(encoded), nil
}

// jweUUIDValue is the lifecycle's normalizeUuid: a non-UUID is internal there.
func jweUUIDValue(v jsvalue.Value) (string, error) {
	text, ok := jweString(v)
	if !ok {
		return "", jweInternal()
	}
	id, ok := canonicalJournalUUID(text)
	if !ok {
		return "", jweInternal()
	}
	return id, nil
}

func jweNormalizeIdentities(input jsvalue.Value) (jsvalue.Value, error) {
	out := jweClone(input)
	for _, field := range []string{"entry_uuid", "plot_uuid", "campaign_uuid", "pass_uuid", "batch_uuid", "cycle_uuid"} {
		value := out.Get(field)
		if jweNil(value) {
			continue
		}
		id, err := jweUUIDValue(value)
		if err != nil {
			return jsvalue.Value{}, err
		}
		jweSet(&out, field, jsvalue.Str(id))
	}
	return out, nil
}

// ---- routes ----

// saveEntry is POST /api/journal/entries (pathUUID "") and PUT .../{uuid},
// where a body of {discard:true} discards a draft.
func (j journalWrite) saveEntry(input jsvalue.Value, pathUUID string) (jsvalue.Value, error) {
	none := jsvalue.Value{}
	if input.Kind != jsvalue.Object {
		return none, jweBad("invalid_body", "Request body must be a JSON object")
	}
	update := pathUUID != ""
	if flag := input.Get("discard"); update && flag.Kind == jsvalue.Boolean && flag.Bool {
		return j.jweDiscard(input, pathUUID)
	}
	body := jweClone(input)
	if jweHas(body, "plot_uuids") {
		return none, jweBad("invalid_batch", "Batches require members with plot_uuid and entry_uuid")
	}
	batch := jweHas(body, "members")
	if batch && (jweHas(body, "plot_uuid") || jweHas(body, "zone_uuid")) {
		return none, jweBad("invalid_batch", "Batch members carry plot UUIDs; top-level plot or zone UUIDs are forbidden")
	}
	pass, isText := jweString(body.Get("pass_uuid"))
	passBatch := isText && pass != ""
	var members []jsvalue.Value
	if batch {
		var err error
		if members, err = jweRequestMembers(body.Get("members"), passBatch); err != nil {
			return none, err
		}
	}
	if jweHas(body, "duplicate_guard_ack_entry_uuids") {
		if !batch {
			return none, jweBad("invalid_batch_control", "duplicate_guard_ack_entry_uuids is valid only for batches")
		}
		if err := jweRequestAcknowledgements(body.Get("duplicate_guard_ack_entry_uuids")); err != nil {
			return none, err
		}
	}
	if batch && jweHas(body, "duplicate_guard_ack_entry_uuid") {
		return none, jweBad("invalid_batch_control", "Batches use duplicate_guard_ack_entry_uuids")
	}
	status, _ := jweString(body.Get("status"))
	if status != "draft" && status != "final" {
		return none, jweSemantic("status_required", "status must be explicitly draft or final")
	}
	base := body.Get("base_sync_version")
	if update {
		id, err := jwePathIdentity(body, pathUUID)
		if err != nil {
			return none, err
		}
		jweSet(&body, "entry_uuid", jsvalue.Str(id))
		if !jweInteger(base) || base.Num < 0 {
			return none, jweStale("PUT requires base_sync_version")
		}
		if batch {
			return none, jweBad("invalid_batch", "PUT cannot create a multi-plot batch")
		}
	} else {
		if status == "final" && !(base.Kind == jsvalue.Number && base.Num == 0) {
			return none, jweStale("POST final requires base_sync_version 0")
		}
		if !body.Get("entry_uuid").Truthy() && !batch {
			jweSet(&body, "entry_uuid", jsvalue.Str(uuid.NewString()))
		}
	}
	zoneUUID, err := jwUUID(body.Get("zone_uuid"), "zone_uuid", false)
	if err != nil {
		return none, err
	}
	plotUUID, err := jwUUID(body.Get("plot_uuid"), "plot_uuid", false)
	if err != nil {
		return none, err
	}
	switch {
	case batch:
		ids := make([]string, len(members))
		for i, member := range members {
			ids[i] = jweText(member.Get("plot_uuid"))
		}
		j, err = j.plotSetAccess(ids)
	case update:
		// The entry's own plot is the authority on an update; a re-parent also
		// needs write access to the destination.
		if j, err = j.entryAccess(jweText(body.Get("entry_uuid"))); err == nil && plotUUID != "" {
			j, err = j.plotAccess(plotUUID)
		}
	case plotUUID != "":
		j, err = j.plotAccess(plotUUID)
	case zoneUUID != "":
		j, err = j.zoneAccess(zoneUUID)
	}
	if err != nil {
		return none, err
	}
	if plotUUID == "" && zoneUUID != "" {
		if plotUUID, err = j.ensureZonePlot(zoneUUID, body); err != nil {
			return none, err
		}
	}
	if plotUUID != "" {
		if err := j.jweAssertPlotZone(plotUUID, zoneUUID); err != nil {
			return none, err
		}
	}
	if !batch && plotUUID == "" && status == "final" && j.scoped {
		if err := j.jweAssertFarmWide(update, body.Get("entry_uuid")); err != nil {
			return none, err
		}
	}
	if plotUUID == "" {
		jweSet(&body, "plot_uuid", jsvalue.Nil())
	} else {
		jweSet(&body, "plot_uuid", jsvalue.Str(plotUUID))
	}
	jweDelete(&body, "zone_uuid")
	catalog, err := j.jweLoadCatalog()
	if err != nil {
		return none, err
	}
	if status == "draft" {
		if batch {
			return none, jweBad("invalid_batch", "Drafts cannot be multi-plot batches")
		}
		return j.jweSaveDraft(catalog, body)
	}
	if batch {
		jweDelete(&body, "members")
		return j.jweFinalizeBatch(catalog, body, members)
	}
	return j.jweFinalize(catalog, body, !update)
}

// voidEntry is POST /api/journal/entries/{uuid}/void.
func (j journalWrite) voidEntry(input jsvalue.Value, pathUUID string) (jsvalue.Value, error) {
	none := jsvalue.Value{}
	if input.Kind != jsvalue.Object {
		return none, jweBad("invalid_body", "Request body must be a JSON object")
	}
	id, err := jwePathIdentity(input, pathUUID)
	if err != nil {
		return none, err
	}
	if j, err = j.entryAccess(id); err != nil {
		return none, err
	}
	base := input.Get("base_sync_version")
	if !jweInteger(base) || base.Num < 1 {
		return none, jweStale("Void requires the current base_sync_version")
	}
	reason := input.Get("reason")
	if !reason.Truthy() {
		reason = input.Get("void_reason")
	}
	text, err := jweVoidReason(reason)
	if err != nil {
		return none, err
	}
	ack := input.Get("cascade_ack")
	return j.jweVoid(id, base.Num, text, ack.Kind == jsvalue.Boolean && ack.Bool)
}

func jweVoidReason(value jsvalue.Value) (string, error) {
	field := jsvalue.Obj(jsvalue.Property("field", jsvalue.Str("reason")))
	required := jwError(422, "required", "reason is required", field)
	if jweNil(value) {
		return "", required
	}
	text, ok := jweString(value)
	if !ok {
		return "", jwError(422, "invalid_type", "reason must be text", field)
	}
	text = jsvalue.Trim(text)
	if text == "" {
		return "", required
	}
	if len(text) > 4000 {
		return "", jwError(413, "text_too_large", "reason exceeds its byte limit", jsvalue.Obj(
			jsvalue.Property("field", jsvalue.Str("reason")), jsvalue.Property("max_bytes", jsvalue.Num(4000))))
	}
	return text, nil
}

func jwePathIdentity(body jsvalue.Value, pathUUID string) (string, error) {
	// The JavaScript order differs between PUT and void only in which of two
	// invalid identifiers is named first; both validate the path here.
	id, err := jwUUID(jsvalue.Str(pathUUID), "entry_uuid", true)
	if err != nil {
		return "", err
	}
	bodyID, err := jwUUID(body.Get("entry_uuid"), "entry_uuid", false)
	if err != nil {
		return "", err
	}
	if bodyID != "" && bodyID != id {
		return "", jweBad("path_body_mismatch", "Path and body entry UUID differ")
	}
	return id, nil
}

func (j journalWrite) jweDiscard(input jsvalue.Value, pathUUID string) (jsvalue.Value, error) {
	none := jsvalue.Value{}
	id, err := jwePathIdentity(input, pathUUID)
	if err != nil {
		return none, err
	}
	if j, err = j.entryAccess(id); err != nil {
		return none, err
	}
	if err := j.jweValidatePrincipal(); err != nil {
		return none, err
	}
	entry, found, err := j.row("SELECT * FROM journal_entries WHERE entry_uuid=? AND deleted_at IS NULL", id)
	if err != nil {
		return none, err
	}
	result := jsvalue.Obj(
		jsvalue.Property("entry_uuid", jsvalue.Str(id)),
		jsvalue.Property("discarded", jsvalue.Bool(true)))
	if !found {
		// Already discarded and never existed are the same harmless success.
		return result, nil
	}
	if err := j.jweAssertOwned(entry); err != nil {
		return none, err
	}
	if jweText(entry.Get("status")) != "draft" || jweNumber(entry.Get("sync_version")) != 0 {
		return none, jwError(409, "invalid_state", "Only a version-zero draft can be discarded")
	}
	if err := j.exec("DELETE FROM journal_entry_values WHERE entry_uuid=?", id); err != nil {
		return none, err
	}
	if err := j.exec("DELETE FROM journal_entries WHERE entry_uuid=? AND sync_version=?", id, int64(0)); err != nil {
		return none, err
	}
	return result, nil
}

// jweRequestMembers is api.js canonicalBatchMembers.
func jweRequestMembers(raw jsvalue.Value, passBatch bool) ([]jsvalue.Value, error) {
	if raw.Kind != jsvalue.Array || len(raw.List) == 0 {
		return nil, jweBad("invalid_batch", "members must be a nonempty array")
	}
	if len(raw.List) > 100 {
		return nil, jwError(413, "batch_too_large", "A journal batch may contain at most 100 members")
	}
	members := make([]jsvalue.Value, len(raw.List))
	entries, plots := map[string]bool{}, map[string]bool{}
	for i, member := range raw.List {
		at := "members[" + jweText(jsvalue.Num(float64(i))) + "]"
		if member.Kind != jsvalue.Object {
			return nil, jweBad("invalid_batch", at+" must be an object")
		}
		plot, plotOK := jweString(member.Get("plot_uuid"))
		if !plotOK || !jweCanonicalUUID.MatchString(plot) {
			return nil, jweBad("invalid_uuid", at+".plot_uuid must be a canonical UUID")
		}
		entry, entryOK := jweString(member.Get("entry_uuid"))
		if !entryOK || !jweCanonicalUUID.MatchString(entry) {
			return nil, jweBad("invalid_uuid", at+".entry_uuid must be a canonical UUID")
		}
		canonical := jsvalue.Obj(
			jsvalue.Property("plot_uuid", jsvalue.Str(plot)),
			jsvalue.Property("entry_uuid", jsvalue.Str(entry)))
		if jweHas(member, "values") {
			if member.Get("values").Kind != jsvalue.Array {
				return nil, jweBad("invalid_batch", at+".values must be an array")
			}
			jweSet(&canonical, "values", member.Get("values"))
		}
		members[i] = canonical
		entries[entry], plots[plot] = true, true
	}
	if len(entries) != len(members) {
		return nil, jweBad("duplicate_member", "Batch member entry UUIDs must be unique")
	}
	if passBatch {
		if len(plots) != 1 {
			return nil, jweBad("invalid_batch", "A pass batch requires every member to share one plot")
		}
	} else if len(plots) != len(members) {
		return nil, jweBad("duplicate_member", "Batch member plot UUIDs must be unique")
	}
	return members, nil
}

func jweRequestAcknowledgements(raw jsvalue.Value) error {
	if raw.Kind != jsvalue.Array {
		return jweBad("invalid_duplicate_ack", "duplicate_guard_ack_entry_uuids must be an array")
	}
	if len(raw.List) > 100 {
		return jwError(413, "too_many_duplicate_acks", "At most 100 duplicate acknowledgements are allowed")
	}
	seen := map[string]bool{}
	for _, value := range raw.List {
		text, ok := jweString(value)
		if !ok || !jweCanonicalUUID.MatchString(text) {
			return jweBad("invalid_duplicate_ack", "Duplicate acknowledgements must be canonical UUIDs")
		}
		if seen[text] {
			return jweBad("duplicate_duplicate_ack", "Duplicate acknowledgement UUIDs must be unique")
		}
		seen[text] = true
	}
	return nil
}

func (j journalWrite) jweAssertPlotZone(plotUUID, zoneUUID string) error {
	plot, found, err := j.row("SELECT plot_uuid,zone_uuid FROM journal_plots WHERE plot_uuid=? AND owner_user_uuid=? "+
		"AND gateway_device_eui=? AND active=1 AND deleted_at IS NULL",
		plotUUID, j.p.owner.jsString(), j.p.gateway)
	if err != nil {
		return err
	}
	if !found {
		return jwError(404, "not_found", "Plot was not found")
	}
	if zoneUUID != "" && !jweEqual(plot.Get("zone_uuid"), jsvalue.Str(zoneUUID)) {
		return jweSemantic("plot_zone_mismatch", "Plot and zone do not refer to the same land unit")
	}
	return nil
}

func (j journalWrite) jweAssertFarmWide(update bool, entryUUID jsvalue.Value) error {
	if update {
		existing, found, err := j.row("SELECT status,plot_uuid FROM journal_entries WHERE entry_uuid=? LIMIT 1", jweArg(entryUUID))
		if err != nil {
			return err
		}
		if found && jweText(existing.Get("status")) == "final" && jweNil(existing.Get("plot_uuid")) {
			return nil
		}
	}
	writable, err := j.farmWideWritable()
	if err != nil {
		return err
	}
	if !writable {
		return jwError(403, "forbidden", "Only the farm owner or an admin may record farm-wide journal entries")
	}
	return nil
}

// jweLabel is the first 120 UTF-16 units of the author's username.
func (j journalWrite) jweLabel() (jsvalue.Value, error) {
	user, found, err := j.row("SELECT username FROM users WHERE user_uuid=?", j.p.actor)
	if err != nil || !found {
		return jsvalue.Nil(), err
	}
	name := user.Get("username")
	if jweNil(name) {
		return jsvalue.Nil(), nil
	}
	text := name
	if text.Kind != jsvalue.String {
		text = jsvalue.Str(jweText(name))
	}
	if len(text.Text) > 120 {
		text.Text = slices.Clone(text.Text[:120])
	}
	return text, nil
}

func (j journalWrite) jweValidatePrincipal() error {
	id := j.p.userID
	owner := j.p.owner.jsString()
	if id != math.Trunc(id) || id <= 0 || jsvalue.Trim(owner) == "" || jsvalue.Trim(j.p.actor) == "" ||
		!jweEUI64.MatchString(j.p.gateway) {
		return jweInternal()
	}
	user, found, err := j.row("SELECT id,user_uuid FROM users WHERE id=?", jweArg(jsvalue.Num(id)))
	if err != nil {
		return err
	}
	if !found || !jweEqual(user.Get("user_uuid"), jsvalue.Str(owner)) {
		return jweInternal()
	}
	return nil
}

func (j journalWrite) jweAssertOwned(entry jsvalue.Value) error {
	if !jweEqual(entry.Get("gateway_device_eui"), jsvalue.Str(j.p.gateway)) ||
		!jweEqual(entry.Get("owner_user_uuid"), jsvalue.Str(j.p.owner.jsString())) ||
		jweNumber(entry.Get("user_id")) != j.p.userID {
		return jwError(404, "ownership", "Journal entry is not owned by this principal and gateway")
	}
	return nil
}
