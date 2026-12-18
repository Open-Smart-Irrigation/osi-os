package main

import (
	"math"
	"regexp"
	"slices"

	"osi-edge/internal/jsvalue"
)

// The vocabulary contract of upsertCustomVocab with the unit rules of
// unit-family.js.

var jwrCustomCode = regexp.MustCompile(`^custom\.[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// jwrTerm is one vocabulary row with its parsed constraints (Null when the
// stored text is not an object).
type jwrTerm struct{ row, constraints jsvalue.Value }

// jwrConstraints is parsedConstraintObject.
func jwrConstraints(raw jsvalue.Value) jsvalue.Value {
	if jwrAbsent(raw) {
		return jsvalue.Obj()
	}
	parsed, err := jsvalue.Parse([]byte(storedOfJS(raw).jsString()))
	if err != nil || parsed.Kind != jsvalue.Object {
		return jsvalue.Nil()
	}
	return parsed
}

func jwrTermRow(row jsvalue.Value) jwrTerm {
	return jwrTerm{row: row, constraints: jwrConstraints(row.Get("constraints_json"))}
}

func jwrNonEmpty(value jsvalue.Value) bool {
	return value.Kind == jsvalue.String && len(value.Text) > 0
}

func jwrFinite(value jsvalue.Value) bool {
	return value.Kind == jsvalue.Number && !math.IsInf(value.Num, 0) && !math.IsNaN(value.Num)
}

type jwrFacts struct {
	quantity, basis, dimension, canonical jsvalue.Value
	scale, offset                         float64
}

// jwrUnitFacts is unitFacts.
func jwrUnitFacts(term jwrTerm) (jwrFacts, bool) {
	conversion := term.constraints.Get("to_canonical")
	facts := jwrFacts{
		quantity: term.row.Get("quantity_kind"), basis: term.row.Get("basis"),
		dimension: term.constraints.Get("dimension"), canonical: conversion.Get("unit_code"),
	}
	scale, offset := conversion.Get("scale"), conversion.Get("offset")
	if !jwrIs(term.row.Get("kind"), "unit") || !jwrNonEmpty(facts.quantity) || !jwrNonEmpty(facts.basis) ||
		term.constraints.Kind != jsvalue.Object || !jwrNonEmpty(facts.dimension) || conversion.Kind != jsvalue.Object ||
		!jwrNonEmpty(facts.canonical) || !jwrFinite(scale) || scale.Num <= 0 || !jwrFinite(offset) {
		return jwrFacts{}, false
	}
	facts.scale, facts.offset = scale.Num, offset.Num
	return facts, true
}

func jwrActive(row jsvalue.Value) bool {
	active := row.Get("active")
	return active.Kind == jsvalue.Number && active.Num == 1 && !row.Get("deleted_at").Truthy()
}

// jwrUsablePath is usableUnitPath without inactive units: the canonical
// target's code when code converts to an identity canonical unit.
func jwrUsablePath(terms map[string]jwrTerm, code string) (string, bool) {
	term, ok := terms[code]
	if !ok {
		return "", false
	}
	facts, ok := jwrUnitFacts(term)
	if !ok || !jwrActive(term.row) {
		return "", false
	}
	target, ok := terms[jwrKey(facts.canonical)]
	if !ok {
		return "", false
	}
	goal, ok := jwrUnitFacts(target)
	if !ok || !jwrSame(goal.quantity, facts.quantity) || !jwrSame(goal.basis, facts.basis) ||
		!jwrSame(goal.dimension, facts.dimension) || !jwrSame(goal.canonical, target.row.Get("code")) ||
		goal.scale != 1 || goal.offset != 0 || !jwrActive(target.row) {
		return "", false
	}
	return storedOfJS(target.row.Get("code")).jsString(), true
}

// jwrNumericConstraints is numericConstraintsValid.
func jwrNumericConstraints(constraints, defaultUnit jsvalue.Value) bool {
	lower, upper, step := constraints.Get("min"), constraints.Get("max"), constraints.Get("step")
	for _, bound := range []jsvalue.Value{lower, upper} {
		if bound.Kind != jsvalue.Undefined && !jwrFinite(bound) {
			return false
		}
	}
	if lower.Kind != jsvalue.Undefined && upper.Kind != jsvalue.Undefined && lower.Num > upper.Num {
		return false
	}
	if step.Kind != jsvalue.Undefined && (!jwrFinite(step) || step.Num <= 0) {
		return false
	}
	explicit, allow := constraints.Get("requires_explicit_unit"), constraints.Get("allow_default_unit")
	for _, flag := range []jsvalue.Value{explicit, allow} {
		if flag.Kind != jsvalue.Undefined && flag.Kind != jsvalue.Boolean {
			return false
		}
	}
	discriminator := constraints.Get("semantic_discriminator")
	if discriminator.Kind != jsvalue.Undefined && !jwrIs(discriminator, "unit_code") {
		return false
	}
	if jwrAbsent(defaultUnit) {
		return explicit.Kind == jsvalue.Boolean && explicit.Bool && allow.Kind == jsvalue.Boolean && !allow.Bool &&
			jwrIs(discriminator, "unit_code")
	}
	return jwrNonEmpty(defaultUnit)
}

func jwrDependencyError(code, field string) error {
	return jwError(422, "missing_custom_dependency", "A custom vocabulary dependency is not installed",
		jsvalue.Arr(jsvalue.Obj(
			jsvalue.Property("dependency_code", jsvalue.Str(code)),
			jsvalue.Property("field", jsvalue.Str(field)),
		)))
}

// jwrScopedUnit is scopedUnit: a core unit or one of the owner's own.
func (j journalWrite) jwrScopedUnit(code, field string) (jwrTerm, error) {
	row, found, err := j.row("SELECT * FROM journal_vocab WHERE code=?", code)
	if err != nil {
		return jwrTerm{}, err
	}
	if !found {
		if jwrCustomCode.MatchString(code) {
			return jwrTerm{}, jwrDependencyError(code, field)
		}
		return jwrTerm{}, jwError(422, "invalid_numeric_contract", "Referenced unit was not found", jwrField(field))
	}
	if jwrIs(row.Get("scope"), "custom") && !j.jwrOwnTerm(row) {
		return jwrTerm{}, jwError(404, "not_found", "Referenced unit was not found")
	}
	return jwrTermRow(row), nil
}

// jwrCustomParent is validateCustomParent.
func (j journalWrite) jwrCustomParent(parent jsvalue.Value) error {
	if !parent.Truthy() {
		return nil
	}
	code := jwrKey(parent)
	row, found, err := j.row("SELECT * FROM journal_vocab WHERE code=?", code)
	if err != nil {
		return err
	}
	if !found {
		if jwrCustomCode.MatchString(code) {
			return jwrDependencyError(code, "parent_code")
		}
		return jwError(422, "invalid_parent", "Choice parent was not found")
	}
	if jwrIs(row.Get("scope"), "custom") && !j.jwrOwnTerm(row) {
		return jwError(404, "not_found", "Parent vocabulary term was not found")
	}
	if storedOfJS(row.Get("active")).number() != 1 || row.Get("deleted_at").Truthy() ||
		!jwrIs(row.Get("kind"), "attribute") || !jwrIs(row.Get("value_type"), "choice") {
		return jwError(422, "invalid_parent", "Choice parent must be an active choice attribute")
	}
	return nil
}

// jwrIrrelevant refuses the first of the fields that has a value.
func jwrIrrelevant(semantic jsvalue.Value, fields ...string) error {
	for _, field := range fields {
		if !jwrAbsent(semantic.Get(field)) {
			return jwError(422, "invalid_irrelevant_field", "Vocabulary field is not valid for this kind", jwrField(field))
		}
	}
	return nil
}

// jwrConstraintKeys is assertConstraintKeys.
func jwrConstraintKeys(constraints jsvalue.Value, prefix string, allowed ...string) error {
	for _, field := range constraints.Fields {
		key := jwrKey(jsvalue.Value{Kind: jsvalue.String, Text: field.Key})
		if !slices.Contains(allowed, key) {
			return jwError(422, "invalid_constraints", "Vocabulary constraints contain an unsupported field",
				jwrField(prefix+"."+key))
		}
	}
	return nil
}

// jwrProposedTerm is the submitted term as the unit rules read a row.
func jwrProposedTerm(code string, semantic, constraints jsvalue.Value) jwrTerm {
	fields := []jsvalue.Field{
		jsvalue.Property("code", jsvalue.Str(code)),
		jsvalue.Property("active", jsvalue.Num(1)),
		jsvalue.Property("deleted_at", jsvalue.Nil()),
	}
	return jwrTerm{row: jsvalue.Obj(append(fields, semantic.Fields...)...), constraints: constraints}
}

// jwrVocabContract is validateVocabularyContract.
func (j journalWrite) jwrVocabContract(code string, semantic, constraintsJSON jsvalue.Value) error {
	constraints := jwrConstraints(constraintsJSON)
	if constraints.Kind != jsvalue.Object {
		return jwError(422, "invalid_constraints", "constraints_json must contain an object")
	}
	switch kind := semantic.Get("kind"); {
	case jwrIs(kind, "activity"):
		if err := jwrIrrelevant(semantic, "parent_code", "value_type", "quantity_kind", "basis", "default_unit_code"); err != nil {
			return err
		}
		return jwrConstraintKeys(constraints, "constraints")
	case jwrIs(kind, "choice"):
		if err := jwrIrrelevant(semantic, "value_type", "quantity_kind", "basis", "default_unit_code"); err != nil {
			return err
		}
		return jwrConstraintKeys(constraints, "constraints")
	case jwrIs(kind, "unit"):
		return j.jwrUnitContract(code, semantic, constraints)
	}
	if valueType := semantic.Get("value_type"); !jwrIs(valueType, "number") {
		if err := jwrIrrelevant(semantic, "parent_code", "quantity_kind", "basis", "default_unit_code"); err != nil {
			return err
		}
		if !jwrIs(valueType, "text") {
			return jwrConstraintKeys(constraints, "constraints")
		}
		if err := jwrConstraintKeys(constraints, "constraints", "maxlength"); err != nil {
			return err
		}
		length := constraints.Get("maxlength")
		if length.Kind != jsvalue.Undefined && !(length.Kind == jsvalue.Number && jwrInteger(length.Num) &&
			length.Num >= 0 && length.Num <= 4096) {
			return jwError(422, "invalid_constraints", "Text maxlength must be an integer from 0 to 4096",
				jwrField("constraints.maxlength"))
		}
		return nil
	}
	return j.jwrNumberContract(semantic, constraints)
}

func (j journalWrite) jwrUnitContract(code string, semantic, constraints jsvalue.Value) error {
	if err := jwrIrrelevant(semantic, "parent_code", "value_type", "default_unit_code"); err != nil {
		return err
	}
	if err := jwrConstraintKeys(constraints, "constraints", "dimension", "to_canonical"); err != nil {
		return err
	}
	conversion := constraints.Get("to_canonical")
	if conversion.Kind != jsvalue.Object {
		return jwError(422, "invalid_constraints", "Unit conversion constraints must be an object",
			jwrField("constraints.to_canonical"))
	}
	if err := jwrConstraintKeys(conversion, "constraints.to_canonical", "unit_code", "scale", "offset"); err != nil {
		return err
	}
	proposed := jwrProposedTerm(code, semantic, constraints)
	facts, ok := jwrUnitFacts(proposed)
	if !ok {
		return jwError(422, "invalid_unit_contract", "Unit conversion metadata is invalid")
	}
	terms := map[string]jwrTerm{code: proposed}
	if canonical := jwrKey(facts.canonical); canonical != code {
		target, err := j.jwrScopedUnit(canonical, "constraints.to_canonical.unit_code")
		if err != nil {
			return err
		}
		terms[storedOfJS(target.row.Get("code")).jsString()] = target
	}
	if _, ok := jwrUsablePath(terms, code); !ok {
		return jwError(422, "invalid_unit_contract", "Canonical unit target is incompatible")
	}
	return nil
}

func (j journalWrite) jwrNumberContract(semantic, constraints jsvalue.Value) error {
	if err := jwrIrrelevant(semantic, "parent_code"); err != nil {
		return err
	}
	if err := jwrConstraintKeys(constraints, "constraints", "min", "max", "step", "requires_explicit_unit",
		"allow_default_unit", "semantic_discriminator"); err != nil {
		return err
	}
	defaultUnit := semantic.Get("default_unit_code")
	if !jwrNumericConstraints(constraints, defaultUnit) {
		return jwError(422, "invalid_numeric_contract", "Numeric attribute unit metadata is invalid")
	}
	quantity, basis := semantic.Get("quantity_kind"), semantic.Get("basis")
	if defaultUnit.Truthy() {
		unit, err := j.jwrScopedUnit(jwrKey(defaultUnit), "default_unit_code")
		if err != nil {
			return err
		}
		facts, ok := jwrUnitFacts(unit)
		if !ok {
			return jwError(422, "invalid_numeric_contract", "Default unit metadata is invalid")
		}
		code := storedOfJS(unit.row.Get("code")).jsString()
		terms := map[string]jwrTerm{code: unit}
		if canonical := jwrKey(facts.canonical); canonical != code {
			target, err := j.jwrScopedUnit(canonical, "default_unit_code")
			if err != nil {
				return err
			}
			terms[storedOfJS(target.row.Get("code")).jsString()] = target
		}
		target, ok := jwrUsablePath(terms, code)
		if !ok || !jwrSame(facts.quantity, quantity) || !jwrSame(facts.basis, basis) || target != code {
			return jwError(422, "invalid_numeric_contract", "Default unit is not canonical for this attribute")
		}
		return nil
	}
	rows, err := j.rows("SELECT * FROM journal_vocab WHERE kind=? AND "+
		"(scope=? OR (scope=? AND owner_user_uuid=? AND gateway_device_eui=?))",
		"unit", "core", "custom", j.p.owner.arg(), j.p.gateway)
	if err != nil {
		return err
	}
	terms := make(map[string]jwrTerm, len(rows))
	for _, row := range rows {
		terms[storedOfJS(row.Get("code")).jsString()] = jwrTermRow(row)
	}
	for _, row := range rows {
		if storedOfJS(row.Get("active")).number() == 1 && !row.Get("deleted_at").Truthy() &&
			jwrSame(row.Get("quantity_kind"), quantity) && jwrSame(row.Get("basis"), basis) {
			if _, ok := jwrUsablePath(terms, storedOfJS(row.Get("code")).jsString()); ok {
				return nil
			}
		}
	}
	return jwError(422, "invalid_numeric_contract", "No usable unit matches the attribute quantity and basis")
}

// jwrFrozen refuses a semantic change to a term that entries already use.
func jwrFrozen(existing, semantic, constraintsJSON jsvalue.Value) error {
	frozen := func(field string) error {
		return jwError(409, "semantic_fields_frozen", "Used vocabulary semantics cannot be changed", jwrField(field))
	}
	for _, field := range semantic.Fields {
		name := jwrKey(jsvalue.Value{Kind: jsvalue.String, Text: field.Key})
		if !jwrSame(existing.Get(name), field.Value) {
			return frozen(name)
		}
	}
	if !jwrIs(semantic.Get("kind"), "unit") {
		return nil
	}
	previous, ok := jwrUnitFacts(jwrTermRow(existing))
	next, nextOK := jwrUnitFacts(jwrTerm{row: semantic, constraints: jwrConstraints(constraintsJSON)})
	if !ok || !nextOK || !jwrSame(previous.dimension, next.dimension) || !jwrSame(previous.canonical, next.canonical) ||
		previous.scale != next.scale || previous.offset != next.offset {
		return frozen("conversion")
	}
	return nil
}
