package main

// The Journal V2 local mutation queue: the mutation builders of
// osi-journal/lifecycle.js, and the validation, hash and enqueueMutation of
// osi-journal-replication for the operations those builders produce
// (no plot-group snapshot or cutover receipt is emitted here).

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"math"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf16"

	"osi-edge/internal/jsdate"
	"osi-edge/internal/jsvalue"
)

type jwoPending struct {
	envelope   jsvalue.Value // without payload_sha256
	resourceID string        // the resource key that carries the identity
	baseKey    string        // the resource key that carries the version
	baseOffset float64
}

// jwoMutation is v2MutationFor.
func jwoMutation(src jwoSource, entry jsvalue.Value, op, mutationUUID string, workspace jsvalue.Value) (jwoPending, error) {
	switch {
	case entry.Kind == jsvalue.Object:
		operation := "ENTRY_VOID"
		if op != "JOURNAL_ENTRY_VOIDED" {
			version, err := entry.Get("sync_version").CoerceNumber()
			if err != nil {
				return jwoPending{}, err
			}
			operation = "ENTRY_CORRECT"
			if version == 1 {
				operation = "ENTRY_CREATE"
			}
		}
		return jwoEntryMutation(src.aggregate, operation, mutationUUID, workspace)
	case src.kind == "JOURNAL_PLOT":
		return jwoPlotMutation(src, mutationUUID, workspace)
	case src.kind == "JOURNAL_VOCAB" || src.kind == "JOURNAL_PRODUCT":
		return jwoReferenceMutation(src, mutationUUID, workspace)
	}
	return jwoPending{}, errors.New("journal_v2_unsupported_resource: Journal V2 cannot queue this resource type")
}

func jwoEnvelope(mutationUUID string, workspace jsvalue.Value, operation string, resource, candidate, origin, recordedAt jsvalue.Value) jsvalue.Value {
	return jsvalue.Obj(
		jsvalue.Property("mutation_uuid", jsvalue.Str(mutationUUID)),
		jsvalue.Property("workspace_uuid", workspace),
		jsvalue.Property("operation", jsvalue.Str(operation)),
		jsvalue.Property("resource", resource),
		jsvalue.Property("candidate", candidate),
		jsvalue.Property("origin", origin),
		jsvalue.Property("recorded_at", recordedAt),
	)
}

// jwoContract2 is Object.assign({}, aggregate, {contract_version: 2}).
func jwoContract2(aggregate jsvalue.Value) jsvalue.Value {
	copied := jsvalue.Value{Kind: jsvalue.Object, Fields: slices.Clone(aggregate.Fields)}
	copied.Set(jsvalue.Property("contract_version", jsvalue.Num(2)))
	return copied
}

// jwoBaseVersion is Math.max(0, version - 1).
func jwoBaseVersion(version jsvalue.Value) (jsvalue.Value, error) {
	n, err := version.CoerceNumber()
	if err != nil {
		return jsvalue.Value{}, err
	}
	return jsvalue.Num(math.Max(0, n-1)), nil
}

func jwoEntryMutation(aggregate jsvalue.Value, operation, mutationUUID string, workspace jsvalue.Value) (jwoPending, error) {
	entry := jwoContract2(aggregate)
	if !jwoIs(entry.Get("origin"), "cloud-ui", "edge-ui") {
		return jwoPending{}, errors.New("invalid_journal_origin: Journal V2 entry origin is invalid")
	}
	candidate := jsvalue.Obj(jsvalue.Property("entry", entry))
	recordedAt := entry.Get("recorded_at")
	if operation == "ENTRY_VOID" {
		candidate = jsvalue.Obj(
			jsvalue.Property("status", jsvalue.Str("voided")),
			jsvalue.Property("voided_at", entry.Get("voided_at")),
			jsvalue.Property("voided_by_principal_uuid", entry.Get("voided_by_principal_uuid")),
			jsvalue.Property("void_reason", entry.Get("void_reason")),
		)
		recordedAt = entry.Get("voided_at")
	}
	base, err := jwoBaseVersion(entry.Get("sync_version"))
	if err != nil {
		return jwoPending{}, err
	}
	resource := jsvalue.Obj(jsvalue.Property("entry_uuid", entry.Get("entry_uuid")), jsvalue.Property("base_version", base))
	return jwoPending{
		envelope:   jwoEnvelope(mutationUUID, workspace, operation, resource, candidate, entry.Get("origin"), recordedAt),
		resourceID: "entry_uuid", baseKey: "base_version",
	}, nil
}

func jwoPlotMutation(src jwoSource, mutationUUID string, workspace jsvalue.Value) (jwoPending, error) {
	aggregate := src.aggregate
	settings := aggregate.Get("settings")
	if settings.Kind != jsvalue.Object {
		return jwoPending{}, errors.New("TypeError: Journal plot settings are missing")
	}
	fields := []jsvalue.Field{jsvalue.Property("contract_version", jsvalue.Num(2))}
	fields = append(fields, jwoPick(aggregate, "plot_uuid", "plot_code", "name", "zone_uuid", "station_code",
		"crop_hint", "area_m2", "active", "sync_version", "owner_user_uuid", "gateway_device_eui",
		"created_at", "updated_at", "deleted_at")...)
	fields = append(fields, jsvalue.Property("settings", jsvalue.Obj(jwoPick(settings,
		"layout_code", "updated_at", "updated_by_principal_uuid", "sync_version", "context_json")...)))
	plot := jsvalue.Obj(fields...)
	resource := jsvalue.Obj(
		jsvalue.Property("gateway_device_eui", plot.Get("gateway_device_eui")),
		jsvalue.Property("plot_uuid", plot.Get("plot_uuid")),
		jsvalue.Property("projection_version", plot.Get("sync_version")),
	)
	return jwoPending{
		envelope: jwoEnvelope(mutationUUID, workspace, "PLOT_SNAPSHOT", resource,
			jsvalue.Obj(jsvalue.Property("plot", plot)), jsvalue.Str("edge-worker"), src.at),
		resourceID: "plot_uuid", baseKey: "projection_version", baseOffset: -1,
	}, nil
}

func jwoReferenceMutation(src jwoSource, mutationUUID string, workspace jsvalue.Value) (jwoPending, error) {
	custom := src.kind == "JOURNAL_VOCAB"
	value := jwoContract2(src.aggregate)
	operation, member, identity := "PRODUCT_UPSERT", "product", "product_uuid"
	if custom {
		operation, member, identity = "CUSTOM_VOCAB_UPSERT", "custom_vocab", "custom_field_uuid"
		mappings := value.Get("mappings")
		if mappings.Kind != jsvalue.Array {
			return jwoPending{}, errors.New("TypeError: Journal custom vocabulary mappings are missing")
		}
		termed := make([]jsvalue.Value, len(mappings.List))
		for i, mapping := range mappings.List {
			termed[i] = jsvalue.Obj(jsvalue.Property("term_code", value.Get("code")))
			for _, field := range mapping.Fields {
				termed[i].Set(field)
			}
		}
		value.Set(jsvalue.Property("mappings", jsvalue.Arr(termed...)))
	}
	base, err := jwoBaseVersion(value.Get("sync_version"))
	if err != nil {
		return jwoPending{}, err
	}
	resource := jsvalue.Obj(jsvalue.Property(identity, value.Get(identity)), jsvalue.Property("base_version", base))
	return jwoPending{
		envelope: jwoEnvelope(mutationUUID, workspace, operation, resource,
			jsvalue.Obj(jsvalue.Property(member, value)), jsvalue.Str("edge-ui"), src.at),
		resourceID: identity, baseKey: "base_version",
	}, nil
}

// jwoEnqueue hashes and validates the mutation, then is enqueueMutation.
func (j journalWrite) jwoEnqueue(pending jwoPending) error {
	body := pending.envelope
	mutation := jsvalue.Value{Kind: jsvalue.Object, Fields: slices.Clone(body.Fields)}
	mutation.Set(jsvalue.Property("payload_sha256", jsvalue.Str(strings.Repeat("0", 64))))
	if err := jwoValidate(mutation); err != nil {
		return err
	}
	canonical, err := jsvalue.Canonical(body)
	if err != nil {
		return err
	}
	sum := sha256.Sum256(canonical)
	hash := hex.EncodeToString(sum[:])
	mutation.Set(jsvalue.Property("payload_sha256", jsvalue.Str(hash)))

	mutationUUID, err := jwoArg(mutation.Get("mutation_uuid"))
	if err != nil {
		return err
	}
	existing, found, err := j.row("SELECT payload_sha256,status,outcome_json FROM journal_edge_mutations WHERE mutation_uuid=?", mutationUUID)
	if err != nil {
		return err
	}
	if found {
		if !jwoIs(existing.Get("payload_sha256"), hash) {
			return errors.New("idempotency_conflict: Mutation UUID replay has a different payload")
		}
		return nil // a replay keeps the queued row
	}
	resource := mutation.Get("resource")
	version, err := resource.Get(pending.baseKey).CoerceNumber()
	if err != nil {
		return err
	}
	args := []any{mutationUUID}
	for _, value := range []jsvalue.Value{mutation.Get("workspace_uuid"), mutation.Get("operation"),
		resource.Get(pending.resourceID), jsvalue.Num(version + pending.baseOffset)} {
		arg, err := jwoArg(value)
		if err != nil {
			return err
		}
		args = append(args, arg)
	}
	payload, err := jsvalue.Stringify(mutation)
	if err != nil {
		return err
	}
	recordedAt, err := jwoArg(mutation.Get("recorded_at"))
	if err != nil {
		return err
	}
	now := jsdate.ISOString(time.Now())
	args = append(args, string(payload), hash, recordedAt, now, now)
	return j.exec("INSERT INTO journal_edge_mutations("+
		"mutation_uuid,workspace_uuid,operation,resource_uuid,base_version,payload_json,payload_sha256,"+
		"status,recorded_at,created_at,updated_at"+
		") VALUES(?,?,?,?,?,?,?,'pending',?,?,?)", args...)
}

var (
	jwoCanonicalUUID = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	jwoCanonicalTime = regexp.MustCompile(`^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}\.[0-9]{3}Z$`)
	jwoCanonicalEUI  = regexp.MustCompile(`^[0-9A-F]{16}$`)
	jwoForbidden     = []string{
		"blob", "blob_bytes", "blob_uuid", "object_key", "object_store_path", "object_store_url",
		"remote_object_key", "local_path", "local_relpath", "credential", "credentials",
		"access_key", "secret_key", "signed_url", "download_url", "upload_url", "url",
	}
	jwoEntryKeys = []string{
		"contract_version", "entry_uuid", "owner_user_uuid", "author_principal_uuid", "author_label",
		"plot_uuid", "zone_uuid", "device_eui", "season_uuid", "season_crop", "season_variety",
		"campaign_uuid", "protocol_code", "protocol_version", "observation_unit_code", "pass_uuid",
		"batch_uuid", "activity_code", "template_code", "template_version", "layout_code",
		"layout_version", "catalog_version", "occurred_start", "occurred_end", "occurred_timezone",
		"occurred_utc_offset_minutes", "recorded_at", "origin", "status", "voided_at",
		"voided_by_principal_uuid", "void_reason", "note", "context_json", "sync_version",
		"gateway_device_eui", "created_at", "updated_at", "deleted_at", "values",
	}
)

const jwoMaxSafe = 9007199254740991

// jwoCheck keeps the first failure, which is the one JavaScript throws.
type jwoCheck struct{ err error }

func (c *jwoCheck) fail(message string) {
	if c.err == nil {
		c.err = errors.New("TypeError: journal V2 semantic validation: " + message)
	}
}

func (c *jwoCheck) require(ok bool, message string) {
	if !ok {
		c.fail(message)
	}
}

func (c *jwoCheck) object(v jsvalue.Value, field string) {
	c.require(v.Kind == jsvalue.Object, field+" must be an object")
}

func (c *jwoCheck) exact(v jsvalue.Value, field string, keys ...string) {
	c.object(v, field)
	ok := len(v.Fields) == len(keys)
	for _, f := range v.Fields {
		ok = ok && slices.Contains(keys, string(utf16.Decode(f.Key)))
	}
	c.require(ok, field+" has an unexpected shape")
}

func (c *jwoCheck) integer(v jsvalue.Value, minimum, maximum float64, field string) {
	c.require(v.Kind == jsvalue.Number && v.Num == math.Trunc(v.Num) && math.Abs(v.Num) <= jwoMaxSafe &&
		v.Num >= minimum && v.Num <= maximum, field+" must be a safe integer in range")
}

func (c *jwoCheck) match(v jsvalue.Value, pattern *regexp.Regexp) bool {
	if v.Kind != jsvalue.String {
		return false
	}
	text, err := v.CoerceString()
	return err == nil && pattern.MatchString(text)
}

func (c *jwoCheck) uuid(v jsvalue.Value, field string) {
	c.require(c.match(v, jwoCanonicalUUID), field+" must be a canonical UUID")
}

func (c *jwoCheck) eui(v jsvalue.Value, field string) {
	c.require(c.match(v, jwoCanonicalEUI), field+" must be an uppercase EUI64")
}

func (c *jwoCheck) timestamp(v jsvalue.Value, field string) {
	ok := c.match(v, jwoCanonicalTime)
	if ok {
		text, err := v.CoerceString()
		if err == nil {
			_, ok = jsdate.Parse(text, time.UTC)
		}
	}
	c.require(ok, field+" must be a canonical UTC timestamp")
}

// nullable is `value !== null && check(value)`: an absent field is checked.
func (c *jwoCheck) nullable(check func(jsvalue.Value, string), v jsvalue.Value, field string) {
	if v.Kind != jsvalue.Null {
		check(v, field)
	}
}

// sortedUnique compares keys as JavaScript strings, by UTF-16 code units.
func (c *jwoCheck) sortedUnique(items []jsvalue.Value, key func(jsvalue.Value) string, field string) {
	var previous []uint16
	for i, item := range items {
		current := utf16.Encode([]rune(key(item)))
		if i != 0 && slices.Compare(previous, current) >= 0 {
			c.fail(field + " must be sorted and unique")
		}
		previous = current
	}
}

func (c *jwoCheck) text(v jsvalue.Value) string {
	text, err := v.CoerceString()
	if err != nil {
		c.fail("value cannot be converted to a string")
	}
	return text
}

func (c *jwoCheck) transportFields(v jsvalue.Value) {
	for _, item := range v.List {
		c.transportFields(item)
	}
	for _, f := range v.Fields {
		key := string(utf16.Decode(f.Key))
		c.require(!slices.Contains(jwoForbidden, key), key+" is forbidden transport data")
		c.transportFields(f.Value)
	}
}

// jwoSame is `a === b` between two primitives.
func jwoSame(a, b jsvalue.Value) bool {
	if a.Kind != b.Kind {
		return false
	}
	switch a.Kind {
	case jsvalue.Undefined, jsvalue.Null:
		return true
	case jsvalue.Boolean:
		return a.Bool == b.Bool
	case jsvalue.Number:
		return a.Num == b.Num
	case jsvalue.String:
		return slices.Equal(a.Text, b.Text)
	}
	return false
}

// jwoNext is `version === base + 1`.
func jwoNext(version, base jsvalue.Value) bool {
	return version.Kind == jsvalue.Number && base.Kind == jsvalue.Number && version.Num == base.Num+1
}

// jwoValidate is validateMutationStructure.
func jwoValidate(envelope jsvalue.Value) error {
	c := &jwoCheck{}
	c.exact(envelope, "mutation envelope", "mutation_uuid", "workspace_uuid", "operation", "resource",
		"candidate", "payload_sha256", "origin", "recorded_at")
	c.transportFields(envelope)
	c.uuid(envelope.Get("mutation_uuid"), "mutation_uuid")
	c.uuid(envelope.Get("workspace_uuid"), "workspace_uuid")
	c.timestamp(envelope.Get("recorded_at"), "recorded_at")
	resource, candidate := envelope.Get("resource"), envelope.Get("candidate")
	c.object(resource, "resource")
	c.object(candidate, "candidate")
	userOrigin := jwoIs(envelope.Get("origin"), "cloud-ui", "edge-ui")
	base := resource.Get("base_version")

	switch operation := envelope.Get("operation"); {
	case jwoIs(operation, "ENTRY_CREATE", "ENTRY_CORRECT"):
		create := jwoIs(operation, "ENTRY_CREATE")
		c.exact(resource, "entry resource", "entry_uuid", "base_version")
		c.exact(candidate, "entry candidate", "entry")
		c.uuid(resource.Get("entry_uuid"), "resource.entry_uuid")
		if create {
			c.require(jwoSame(base, jsvalue.Num(0)), "ENTRY_CREATE base_version must be zero")
		} else {
			c.integer(base, 1, jwoMaxSafe, "ENTRY_CORRECT base_version")
		}
		c.require(userOrigin, "entry mutation origin must be cloud-ui or edge-ui")
		entry := candidate.Get("entry")
		c.entry(entry)
		c.require(jwoSame(entry.Get("entry_uuid"), resource.Get("entry_uuid")), "entry resource identity mismatch")
		c.require(jwoSame(entry.Get("origin"), envelope.Get("origin")), "entry origin must match the envelope")
		c.require(jwoSame(entry.Get("recorded_at"), envelope.Get("recorded_at")), "entry recorded_at must match the envelope")
		c.require(jwoIs(entry.Get("status"), "final"), "create and correction candidates must be final")
		if create {
			c.require(jwoSame(entry.Get("sync_version"), jsvalue.Num(1)), "entry sync_version must be the next version")
		} else {
			c.require(jwoNext(entry.Get("sync_version"), base), "entry sync_version must be the next version")
		}
	case jwoIs(operation, "ENTRY_VOID"):
		c.exact(resource, "entry void resource", "entry_uuid", "base_version")
		c.exact(candidate, "entry void candidate", "status", "voided_at", "voided_by_principal_uuid", "void_reason")
		c.uuid(resource.Get("entry_uuid"), "resource.entry_uuid")
		c.integer(base, 1, jwoMaxSafe, "ENTRY_VOID base_version")
		c.require(userOrigin, "entry mutation origin must be cloud-ui or edge-ui")
		c.require(jwoIs(candidate.Get("status"), "voided"), "entry void candidate status must be voided")
		c.timestamp(candidate.Get("voided_at"), "entry void candidate voided_at")
		c.uuid(candidate.Get("voided_by_principal_uuid"), "entry void candidate principal UUID")
	case jwoIs(operation, "PRODUCT_UPSERT"):
		c.uuid(resource.Get("product_uuid"), "resource.product_uuid")
		c.exact(resource, "product resource", "product_uuid", "base_version")
		c.exact(candidate, "product candidate", "product")
		c.integer(base, 0, jwoMaxSafe, "product base_version")
		c.require(userOrigin, "reference mutation origin must be cloud-ui or edge-ui")
		c.product(candidate.Get("product"), resource)
	case jwoIs(operation, "CUSTOM_VOCAB_UPSERT"):
		c.exact(resource, "custom vocabulary resource", "custom_field_uuid", "base_version")
		c.exact(candidate, "custom vocabulary candidate", "custom_vocab")
		c.uuid(resource.Get("custom_field_uuid"), "resource.custom_field_uuid")
		c.integer(base, 0, jwoMaxSafe, "custom vocabulary base_version")
		c.require(userOrigin, "reference mutation origin must be cloud-ui or edge-ui")
		c.vocabulary(candidate.Get("custom_vocab"), resource)
	case jwoIs(operation, "PLOT_SNAPSHOT"):
		c.exact(resource, "plot resource", "gateway_device_eui", "plot_uuid", "projection_version")
		c.exact(candidate, "plot candidate", "plot")
		c.eui(resource.Get("gateway_device_eui"), "resource.gateway_device_eui")
		c.uuid(resource.Get("plot_uuid"), "resource.plot_uuid")
		c.integer(resource.Get("projection_version"), 1, jwoMaxSafe, "plot projection_version")
		c.require(jwoIs(envelope.Get("origin"), "edge-worker"), "plot snapshot origin must be edge-worker")
		c.plot(candidate.Get("plot"), resource)
	default:
		c.fail("unknown mutation operation")
	}
	return c.err
}

func (c *jwoCheck) entry(entry jsvalue.Value) {
	c.exact(entry, "entry", jwoEntryKeys...)
	for _, field := range []string{"entry_uuid", "owner_user_uuid", "author_principal_uuid"} {
		c.uuid(entry.Get(field), "entry."+field)
	}
	for _, field := range []string{"plot_uuid", "zone_uuid", "season_uuid", "campaign_uuid", "pass_uuid", "batch_uuid", "voided_by_principal_uuid"} {
		c.nullable(c.uuid, entry.Get(field), "entry."+field)
	}
	c.nullable(c.eui, entry.Get("device_eui"), "entry.device_eui")
	if gateway := entry.Get("gateway_device_eui"); gateway.Kind != jsvalue.Null {
		c.eui(gateway, "entry.gateway_device_eui")
	} else {
		c.require(entry.Get("plot_uuid").Kind == jsvalue.Null, "a zero-gateway entry must not invent a plot")
	}
	for _, field := range []string{"template_version", "layout_version", "catalog_version"} {
		c.integer(entry.Get(field), 1, jwoMaxSafe, "entry "+field)
	}
	c.integer(entry.Get("occurred_utc_offset_minutes"), -840, 840, "entry occurred_utc_offset_minutes")
	c.integer(entry.Get("sync_version"), 0, jwoMaxSafe, "entry sync_version")
	for _, field := range []string{"occurred_start", "recorded_at", "created_at", "updated_at"} {
		c.timestamp(entry.Get(field), "entry."+field)
	}
	for _, field := range []string{"occurred_end", "voided_at", "deleted_at"} {
		c.nullable(c.timestamp, entry.Get(field), "entry."+field)
	}

	values := entry.Get("values")
	c.require(values.Kind == jsvalue.Array, "entry.values must be an array")
	c.sortedUnique(values.List, func(v jsvalue.Value) string {
		group := c.text(v.Get("group_index"))
		return strings.Repeat("0", max(0, 20-len(group))) + group + "\x00" + c.text(v.Get("attribute_code"))
	}, "entry.values")
	for _, v := range values.List {
		c.exact(v, "entry value", "attribute_code", "group_index", "value_status", "value_num", "value_text",
			"unit_code", "entered_value_num", "entered_unit_code")
		c.integer(v.Get("group_index"), 0, jwoMaxSafe, "entry value group_index")
		number, text := v.Get("value_num"), v.Get("value_text")
		if jwoIs(v.Get("value_status"), "observed") {
			hasNumber := number.Kind == jsvalue.Number && !math.IsNaN(number.Num) && !math.IsInf(number.Num, 0)
			c.require(hasNumber != (text.Kind == jsvalue.String), "observed entry value must contain exactly one numeric or text value")
		} else {
			c.require(number.Kind == jsvalue.Null && text.Kind == jsvalue.Null, "non-observed entry value must contain null values")
		}
	}
}

func (c *jwoCheck) product(product, resource jsvalue.Value) {
	c.exact(product, "product", "contract_version", "product_uuid", "scope", "owner_user_uuid", "gateway_device_eui",
		"name", "kind", "composition_json", "active", "sync_version", "created_at", "deleted_at")
	c.uuid(product.Get("product_uuid"), "product.product_uuid")
	c.uuid(product.Get("owner_user_uuid"), "product.owner_user_uuid")
	c.eui(product.Get("gateway_device_eui"), "product.gateway_device_eui")
	c.timestamp(product.Get("created_at"), "product.created_at")
	c.nullable(c.timestamp, product.Get("deleted_at"), "product.deleted_at")
	c.integer(product.Get("active"), 0, 1, "product active")
	c.integer(product.Get("sync_version"), 1, jwoMaxSafe, "product sync_version")
	c.require(jwoSame(product.Get("product_uuid"), resource.Get("product_uuid")), "product resource identity mismatch")
	c.require(jwoNext(product.Get("sync_version"), resource.Get("base_version")), "product sync_version must equal base_version + 1")
}

func (c *jwoCheck) vocabulary(vocab, resource jsvalue.Value) {
	c.exact(vocab, "custom_vocab", "contract_version", "code", "kind", "parent_code", "value_type", "quantity_kind",
		"basis", "default_unit_code", "labels_json", "icon_key", "constraints_json", "agrovoc_uri", "icasa_code",
		"adapt_code", "scope", "owner_user_uuid", "gateway_device_eui", "custom_field_uuid", "active",
		"sort_order", "sync_version", "created_at", "deleted_at", "mappings")
	c.uuid(vocab.Get("custom_field_uuid"), "custom_vocab.custom_field_uuid")
	c.uuid(vocab.Get("owner_user_uuid"), "custom_vocab.owner_user_uuid")
	c.eui(vocab.Get("gateway_device_eui"), "custom_vocab.gateway_device_eui")
	c.timestamp(vocab.Get("created_at"), "custom_vocab.created_at")
	c.nullable(c.timestamp, vocab.Get("deleted_at"), "custom_vocab.deleted_at")
	c.integer(vocab.Get("active"), 0, 1, "custom vocabulary active")
	c.integer(vocab.Get("sort_order"), -jwoMaxSafe, jwoMaxSafe, "custom vocabulary sort_order")
	c.integer(vocab.Get("sync_version"), 1, jwoMaxSafe, "custom vocabulary sync_version")
	c.require(jwoSame(vocab.Get("custom_field_uuid"), resource.Get("custom_field_uuid")), "custom vocabulary resource identity mismatch")
	code := vocab.Get("code")
	c.require(jwoIs(code, "custom."+c.text(vocab.Get("custom_field_uuid"))), "custom vocabulary code must derive from custom_field_uuid")
	c.require(jwoNext(vocab.Get("sync_version"), resource.Get("base_version")), "custom vocabulary sync_version must equal base_version + 1")
	mappings := vocab.Get("mappings")
	c.require(mappings.Kind == jsvalue.Array, "custom vocabulary mappings must be an array")
	c.sortedUnique(mappings.List, func(m jsvalue.Value) string {
		return c.text(m.Get("scheme_uri")) + "\x00" + c.text(m.Get("mapping_role")) + "\x00" + c.text(m.Get("external_id"))
	}, "custom vocabulary mappings")
	for _, m := range mappings.List {
		c.exact(m, "custom vocabulary mapping", "term_code", "scheme_uri", "scheme_version", "mapping_role",
			"external_id", "external_parent_id", "mapping_relation", "source_uri", "active")
		c.integer(m.Get("active"), 0, 1, "custom vocabulary mapping active")
		c.require(jwoSame(m.Get("term_code"), code), "custom vocabulary mapping term_code mismatch")
	}
}

func (c *jwoCheck) plot(plot, resource jsvalue.Value) {
	c.exact(plot, "plot", "contract_version", "plot_uuid", "plot_code", "name", "zone_uuid", "station_code",
		"crop_hint", "area_m2", "active", "sync_version", "owner_user_uuid", "gateway_device_eui", "created_at",
		"updated_at", "deleted_at", "settings")
	c.uuid(plot.Get("plot_uuid"), "plot.plot_uuid")
	c.eui(plot.Get("gateway_device_eui"), "plot.gateway_device_eui")
	c.uuid(plot.Get("owner_user_uuid"), "plot.owner_user_uuid")
	c.nullable(c.uuid, plot.Get("zone_uuid"), "plot.zone_uuid")
	c.timestamp(plot.Get("created_at"), "plot.created_at")
	c.timestamp(plot.Get("updated_at"), "plot.updated_at")
	c.nullable(c.timestamp, plot.Get("deleted_at"), "plot.deleted_at")
	c.integer(plot.Get("active"), 0, 1, "plot active")
	c.integer(plot.Get("sync_version"), 0, jwoMaxSafe, "plot sync_version")
	settings := plot.Get("settings")
	c.exact(settings, "plot settings", "layout_code", "updated_at", "updated_by_principal_uuid", "sync_version", "context_json")
	c.timestamp(settings.Get("updated_at"), "plot settings updated_at")
	c.uuid(settings.Get("updated_by_principal_uuid"), "plot settings updated_by_principal_uuid")
	c.integer(settings.Get("sync_version"), 0, jwoMaxSafe, "plot settings sync_version")
	c.require(jwoSame(plot.Get("plot_uuid"), resource.Get("plot_uuid")), "plot resource identity mismatch")
	c.require(jwoSame(plot.Get("gateway_device_eui"), resource.Get("gateway_device_eui")), "plot gateway identity mismatch")
	c.require(jwoSame(plot.Get("sync_version"), resource.Get("projection_version")), "plot projection_version mismatch")
}
