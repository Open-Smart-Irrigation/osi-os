package main

import (
	"errors"
	"slices"
	"time"

	"osi-edge/internal/jscollate"
	"osi-edge/internal/jsdate"
	"osi-edge/internal/jsvalue"
)

var (
	jwrVocabKinds      = []string{"activity", "attribute", "unit", "choice"}
	jwrValueTypes      = []string{"number", "text", "choice", "date", "boolean"}
	jwrMappingRoles    = []string{"concept", "variable", "coded_value", "operation_type", "data_type_definition", "unit_of_measure"}
	jwrMappingRelation = []string{"exact", "close", "broad", "narrow", "related"}
)

func jwrOneOf(value jsvalue.Value, allowed []string) bool {
	return value.Kind == jsvalue.String && slices.Contains(allowed, value.MustString())
}

// jwrJSONObject is jsonObjectText: the object's serialized text, or Null.
func jwrJSONObject(value jsvalue.Value, field string, required bool) (jsvalue.Value, error) {
	if jwrAbsent(value) {
		if required {
			return jsvalue.Value{}, jwError(422, "required", field+" is required")
		}
		return jsvalue.Nil(), nil
	}
	parsed := value
	invalid := jwError(422, "invalid_json", field+" must contain a JSON object")
	if value.Kind == jsvalue.String {
		var err error
		if parsed, err = jsvalue.Parse(value.UTF8(false)); err != nil {
			return jsvalue.Value{}, invalid
		}
	}
	if parsed.Kind != jsvalue.Object {
		return jsvalue.Value{}, invalid
	}
	text, err := jsvalue.Stringify(parsed)
	if err != nil {
		return jsvalue.Value{}, err
	}
	if len(text) > 64*1024 {
		return jsvalue.Value{}, jwError(413, "text_too_large", field+" exceeds 64 KiB")
	}
	return jsvalue.Str(string(text)), nil
}

type jwrMapping struct {
	scheme, version, role, externalID, parentID, relation, source jsvalue.Value
	active                                                        float64
}

// jwrMappings is normalizedMappings.
func jwrMappings(input jsvalue.Value) ([]jwrMapping, error) {
	if jwrAbsent(input) {
		return nil, nil
	}
	if input.Kind != jsvalue.Array {
		return nil, jwError(422, "invalid_mappings", "mappings must be an array")
	}
	if len(input.List) > 128 {
		return nil, jwError(413, "too_many_mappings", "At most 128 mappings are allowed")
	}
	seen := make(map[string]bool, len(input.List))
	rows := make([]jwrMapping, len(input.List))
	for index, mapping := range input.List {
		at := jsvalue.Obj(jsvalue.Property("index", jsvalue.Num(float64(index))))
		if mapping.Kind != jsvalue.Object {
			return nil, jwError(422, "invalid_mapping", "Each mapping must be an object", at)
		}
		role, err := jwrText(mapping.Get("mapping_role"), "mapping_role", true, 120)
		if err != nil {
			return nil, err
		}
		relation := jsvalue.Str("exact")
		if raw := mapping.Get("mapping_relation"); !jwrAbsent(raw) {
			if relation, err = jwrText(raw, "mapping_relation", true, 120); err != nil {
				return nil, err
			}
		}
		if !jwrOneOf(role, jwrMappingRoles) {
			return nil, jwError(422, "invalid_mapping", "Mapping role is invalid", at)
		}
		if !jwrOneOf(relation, jwrMappingRelation) {
			return nil, jwError(422, "invalid_mapping", "Mapping relation is invalid", at)
		}
		row := jwrMapping{role: role, relation: relation}
		for _, field := range []struct {
			name     string
			required bool
			max      int
			out      *jsvalue.Value
		}{
			{"scheme_uri", true, 4096, &row.scheme},
			{"scheme_version", true, 240, &row.version},
			{"external_id", true, 4096, &row.externalID},
			{"external_parent_id", false, 4096, &row.parentID},
			{"source_uri", false, 4096, &row.source},
		} {
			if *field.out, err = jwrText(mapping.Get(field.name), field.name, field.required, field.max); err != nil {
				return nil, err
			}
		}
		active, valid, err := jwrFlag(mapping.Get("active"))
		if err != nil {
			return nil, err
		}
		if !valid {
			return nil, jwError(422, "invalid_mapping", "Mapping active must be 0 or 1", at)
		}
		row.active = active
		key := jwrKey(row.scheme) + "\x00" + jwrKey(row.role) + "\x00" + jwrKey(row.externalID)
		if seen[key] {
			return nil, jwError(422, "duplicate_mapping", "Mappings must be unique", at)
		}
		seen[key] = true
		rows[index] = row
	}
	slices.SortStableFunc(rows, func(a, b jwrMapping) int {
		if order := jscollate.CompareUTF16(a.scheme.Text, b.scheme.Text); order != 0 {
			return order
		}
		if order := jscollate.CompareUTF16(a.role.Text, b.role.Text); order != 0 {
			return order
		}
		return jscollate.CompareUTF16(a.externalID.Text, b.externalID.Text)
	})
	return rows, nil
}

// jwrTermUsed is customTermIsUsed: a final or voided entry names the term.
func (j journalWrite) jwrTermUsed(code string) (bool, error) {
	_, found, err := j.row("SELECT 1 AS used FROM journal_entries AS e WHERE "+
		"e.owner_user_uuid=? AND e.user_id=? AND e.gateway_device_eui=? "+
		"AND e.status IN ('final','voided') AND ("+
		"e.activity_code=? OR EXISTS ("+
		"SELECT 1 FROM journal_entry_values AS v WHERE v.entry_uuid=e.entry_uuid AND ("+
		"v.attribute_code=? OR v.unit_code=? OR v.entered_unit_code=? OR ("+
		"v.value_text=? AND EXISTS ("+
		"SELECT 1 FROM journal_vocab AS attribute "+
		"WHERE attribute.code=v.attribute_code AND attribute.kind='attribute' "+
		"AND attribute.value_type='choice'))))) LIMIT 1",
		j.p.owner.arg(), j.p.userID, j.p.gateway, code, code, code, code, code)
	return found, err
}

// saveVocab is upsertCustomVocab. pathUUID is "" for a create.
func (j journalWrite) saveVocab(input jsvalue.Value, pathUUID string) (jsvalue.Value, error) {
	fieldUUID, err := jwrResourceIDs(input, "custom_field_uuid", pathUUID, "custom vocabulary")
	if err != nil {
		return jsvalue.Value{}, err
	}
	code := "custom." + fieldUUID
	if raw := input.Get("code"); !jwrAbsent(raw) && !jwrIs(raw, code) {
		return jsvalue.Value{}, jwError(422, "invalid_code", "Custom vocabulary code must be derived from its UUID")
	}

	existing, found, err := j.row("SELECT * FROM journal_vocab WHERE code=?", code)
	if err != nil {
		return jsvalue.Value{}, err
	}
	if found && !(jwrIs(existing.Get("scope"), "custom") && j.jwrOwnTerm(existing)) {
		return jsvalue.Value{}, jwError(404, "not_found", "Custom vocabulary term was not found")
	}
	creating := !found
	base := input.Get("base_sync_version")
	if err := jwrBaseVersion(base, creating); err != nil {
		return jsvalue.Value{}, err
	}
	if !creating && jwrVersion(existing) != base.Num {
		return jsvalue.Value{}, jwError(409, "stale_version", "Custom vocabulary version is stale")
	}

	kind, err := jwrText(input.Get("kind"), "kind", true, 120)
	if err != nil {
		return jsvalue.Value{}, err
	}
	if !jwrOneOf(kind, jwrVocabKinds) {
		return jsvalue.Value{}, jwError(422, "invalid_kind", "Vocabulary kind is invalid")
	}
	parent, err := jwrText(input.Get("parent_code"), "parent_code", false, 4096)
	if err != nil {
		return jsvalue.Value{}, err
	}
	valueType, err := jwrText(input.Get("value_type"), "value_type", false, 120)
	if err != nil {
		return jsvalue.Value{}, err
	}
	switch {
	case valueType.Truthy() && !jwrOneOf(valueType, jwrValueTypes):
		return jsvalue.Value{}, jwError(422, "invalid_value_type", "value_type is invalid")
	case jwrIs(kind, "attribute") && !valueType.Truthy():
		return jsvalue.Value{}, jwError(422, "invalid_value_type", "Attributes require value_type")
	case !jwrIs(kind, "attribute") && valueType.Truthy():
		return jsvalue.Value{}, jwError(422, "invalid_value_type", "Only attributes may define value_type")
	case jwrIs(kind, "choice") && !parent.Truthy():
		return jsvalue.Value{}, jwError(422, "parent_required", "Choices require parent_code")
	case !jwrIs(kind, "choice") && parent.Truthy():
		return jsvalue.Value{}, jwError(422, "invalid_parent", "Only choices may define parent_code")
	}
	if err := j.jwrCustomParent(parent); err != nil {
		return jsvalue.Value{}, err
	}

	labels := input.Get("labels_json")
	if jwrAbsent(labels) {
		labels = input.Get("labels")
	}
	labelsJSON, err := jwrJSONObject(labels, "labels_json", true)
	if err != nil {
		return jsvalue.Value{}, err
	}
	constraints := input.Get("constraints_json")
	if jwrAbsent(constraints) {
		constraints = input.Get("constraints")
	}
	constraintsJSON, err := jwrJSONObject(constraints, "constraints_json", false)
	if err != nil {
		return jsvalue.Value{}, err
	}
	mappings, err := jwrMappings(input.Get("mappings"))
	if err != nil {
		return jsvalue.Value{}, err
	}
	active, valid, err := jwrFlag(input.Get("active"))
	if err != nil {
		return jsvalue.Value{}, err
	}
	if !valid {
		return jsvalue.Value{}, jwError(422, "invalid_active", "active must be 0 or 1")
	}

	quantity, err := jwrText(input.Get("quantity_kind"), "quantity_kind", false, 240)
	if err != nil {
		return jsvalue.Value{}, err
	}
	basis, err := jwrText(input.Get("basis"), "basis", false, 240)
	if err != nil {
		return jsvalue.Value{}, err
	}
	defaultUnit, err := jwrText(input.Get("default_unit_code"), "default_unit_code", false, 4096)
	if err != nil {
		return jsvalue.Value{}, err
	}
	semantic := jsvalue.Obj(
		jsvalue.Property("kind", kind),
		jsvalue.Property("parent_code", parent),
		jsvalue.Property("value_type", valueType),
		jsvalue.Property("quantity_kind", quantity),
		jsvalue.Property("basis", basis),
		jsvalue.Property("default_unit_code", defaultUnit),
	)
	if err := j.jwrVocabContract(code, semantic, constraintsJSON); err != nil {
		return jsvalue.Value{}, err
	}
	if !creating {
		used, err := j.jwrTermUsed(code)
		if err != nil {
			return jsvalue.Value{}, err
		}
		if used {
			if err := jwrFrozen(existing, semantic, constraintsJSON); err != nil {
				return jsvalue.Value{}, err
			}
		}
	}

	var icon, agrovoc, icasa, adapt jsvalue.Value
	for _, field := range []struct {
		name string
		max  int
		out  *jsvalue.Value
	}{
		{"icon_key", 240, &icon},
		{"agrovoc_uri", 4096, &agrovoc},
		{"icasa_code", 4096, &icasa},
		{"adapt_code", 4096, &adapt},
	} {
		if *field.out, err = jwrText(input.Get(field.name), field.name, false, field.max); err != nil {
			return jsvalue.Value{}, err
		}
	}
	sortOrder := float64(0)
	if raw := input.Get("sort_order"); raw.Kind == jsvalue.Number && jwrInteger(raw.Num) {
		sortOrder = raw.Num
	}

	now := jsdate.ISOString(time.Now())
	nextVersion := int64(1)
	if creating {
		err = j.exec("INSERT INTO journal_vocab ("+
			"code,kind,parent_code,value_type,quantity_kind,basis,default_unit_code,labels_json,icon_key,"+
			"constraints_json,agrovoc_uri,icasa_code,adapt_code,scope,owner_user_uuid,gateway_device_eui,"+
			"custom_field_uuid,active,sort_order,sync_version,created_at,deleted_at"+
			") VALUES ("+journalPlaceholders(22)+")",
			code, jwrArg(kind), jwrArg(parent), jwrArg(valueType), jwrArg(quantity), jwrArg(basis), jwrArg(defaultUnit),
			jwrArg(labelsJSON), jwrArg(icon), jwrArg(constraintsJSON), jwrArg(agrovoc), jwrArg(icasa), jwrArg(adapt),
			"custom", j.p.owner.arg(), j.p.gateway, fieldUUID, int64(active), sortOrder, nextVersion, now, nil)
	} else {
		nextVersion = int64(jwrVersion(existing)) + 1
		err = j.exec("UPDATE journal_vocab SET kind=?,parent_code=?,value_type=?,quantity_kind=?,basis=?,"+
			"default_unit_code=?,labels_json=?,icon_key=?,constraints_json=?,agrovoc_uri=?,icasa_code=?,"+
			"adapt_code=?,active=?,sort_order=?,sync_version=?,deleted_at=? WHERE code=? AND sync_version=?",
			jwrArg(kind), jwrArg(parent), jwrArg(valueType), jwrArg(quantity), jwrArg(basis), jwrArg(defaultUnit),
			jwrArg(labelsJSON), jwrArg(icon), jwrArg(constraintsJSON), jwrArg(agrovoc), jwrArg(icasa), jwrArg(adapt),
			int64(active), sortOrder, nextVersion, nil, code, jwrArg(existing.Get("sync_version")))
		if err == nil {
			err = j.exec("DELETE FROM journal_vocab_mappings WHERE term_code=?", code)
		}
	}
	if err != nil {
		return jsvalue.Value{}, err
	}
	for _, m := range mappings {
		if err := j.exec("INSERT INTO journal_vocab_mappings (term_code,scheme_uri,scheme_version,mapping_role,"+
			"external_id,external_parent_id,mapping_relation,source_uri,active) VALUES (?,?,?,?,?,?,?,?,?)",
			code, jwrArg(m.scheme), jwrArg(m.version), jwrArg(m.role), jwrArg(m.externalID), jwrArg(m.parentID),
			jwrArg(m.relation), jwrArg(m.source), int64(m.active)); err != nil {
			return jsvalue.Value{}, err
		}
	}

	aggregate, err := j.jwrVocabAggregate(code)
	if err != nil {
		return jsvalue.Value{}, err
	}
	emission, err := j.emitResource(aggregate, "JOURNAL_VOCAB", fieldUUID, nextVersion, now, "JOURNAL_VOCAB_UPSERTED")
	if err != nil {
		return jsvalue.Value{}, err
	}
	return jwrResponse("custom_vocab", aggregate, creating, emission), nil
}

// jwrOwnTerm reports whether a custom term belongs to the effective owner on
// this gateway.
func (j journalWrite) jwrOwnTerm(row jsvalue.Value) bool {
	return jwrIs(row.Get("owner_user_uuid"), j.p.owner.jsString()) && jwrIs(row.Get("gateway_device_eui"), j.p.gateway)
}

// jwrVocabAggregate reads the stored term back as vocabAggregate.
func (j journalWrite) jwrVocabAggregate(code string) (jsvalue.Value, error) {
	row, found, err := j.row("SELECT * FROM journal_vocab WHERE code=?", code)
	if err != nil {
		return jsvalue.Value{}, err
	}
	if !found {
		return jsvalue.Value{}, errors.New("journal vocabulary term was not stored")
	}
	stored, err := j.rows("SELECT * FROM journal_vocab_mappings WHERE term_code=? "+
		"ORDER BY scheme_uri,mapping_role,external_id", code)
	if err != nil {
		return jsvalue.Value{}, err
	}
	mappings := make([]jsvalue.Value, len(stored))
	for i, m := range stored {
		mappings[i] = jsvalue.Obj(
			jsvalue.Property("scheme_uri", m.Get("scheme_uri")),
			jsvalue.Property("scheme_version", m.Get("scheme_version")),
			jsvalue.Property("mapping_role", m.Get("mapping_role")),
			jsvalue.Property("external_id", m.Get("external_id")),
			jsvalue.Property("external_parent_id", m.Get("external_parent_id")),
			jsvalue.Property("mapping_relation", m.Get("mapping_relation")),
			jsvalue.Property("source_uri", m.Get("source_uri")),
			jsvalue.Property("active", jsvalue.Num(storedOfJS(m.Get("active")).number())),
		)
	}
	number := func(name string) jsvalue.Value { return jsvalue.Num(storedOfJS(row.Get(name)).number()) }
	return jsvalue.Obj(
		jsvalue.Property("contract_version", jsvalue.Num(1)),
		jsvalue.Property("code", row.Get("code")),
		jsvalue.Property("kind", row.Get("kind")),
		jsvalue.Property("parent_code", row.Get("parent_code")),
		jsvalue.Property("value_type", row.Get("value_type")),
		jsvalue.Property("quantity_kind", row.Get("quantity_kind")),
		jsvalue.Property("basis", row.Get("basis")),
		jsvalue.Property("default_unit_code", row.Get("default_unit_code")),
		jsvalue.Property("labels_json", row.Get("labels_json")),
		jsvalue.Property("icon_key", row.Get("icon_key")),
		jsvalue.Property("constraints_json", row.Get("constraints_json")),
		jsvalue.Property("agrovoc_uri", row.Get("agrovoc_uri")),
		jsvalue.Property("icasa_code", row.Get("icasa_code")),
		jsvalue.Property("adapt_code", row.Get("adapt_code")),
		jsvalue.Property("scope", jsvalue.Str("custom")),
		jsvalue.Property("owner_user_uuid", row.Get("owner_user_uuid")),
		jsvalue.Property("gateway_device_eui", row.Get("gateway_device_eui")),
		jsvalue.Property("custom_field_uuid", row.Get("custom_field_uuid")),
		jsvalue.Property("active", number("active")),
		jsvalue.Property("sort_order", number("sort_order")),
		jsvalue.Property("sync_version", number("sync_version")),
		jsvalue.Property("created_at", row.Get("created_at")),
		jsvalue.Property("deleted_at", row.Get("deleted_at")),
		jsvalue.Property("mappings", jsvalue.Arr(mappings...)),
	), nil
}
