package main

// The catalog-backed entry validator: validateEntry in osi-journal/index.js
// with the definition checks of definition.js.

import (
	"regexp"
	"slices"
	"strconv"
	"strings"

	"osi-edge/internal/jsvalue"
)

type jweCatalog struct {
	version                         float64
	hash                            jsvalue.Value
	vocab, products                 map[string]jsvalue.Value
	templates, layouts, customCodes map[string]bool
}

// term is vocabByCode.get(code); an unknown code is the zero value.
func (c *jweCatalog) term(code jsvalue.Value) jsvalue.Value {
	text, ok := jweString(code)
	if !ok {
		return jsvalue.Value{}
	}
	return c.vocab[text]
}

func (c *jweCatalog) kind(code jsvalue.Value) string {
	kind, _ := jweString(c.term(code).Get("kind"))
	return kind
}

func jweParse(raw jsvalue.Value) (jsvalue.Value, error) {
	return jsvalue.Parse([]byte(jweText(raw)))
}

func (j journalWrite) jweLoadCatalog() (*jweCatalog, error) {
	state, rows, err := readJournalCatalogRows(j.ctx, j.tx, j.p)
	if err != nil {
		return nil, err
	}
	catalog := &jweCatalog{version: state.version.number(), hash: zoneSQLValue(state.hash.raw),
		vocab: map[string]jsvalue.Value{}, products: map[string]jsvalue.Value{}, templates: map[string]bool{},
		layouts: map[string]bool{}, customCodes: map[string]bool{}}
	for _, row := range rows.vocab {
		constraints, invalid := jsvalue.Obj(), false
		if raw := row.Get("constraints_json"); !jweNil(raw) {
			parsed, err := jweParse(raw)
			if err == nil && parsed.Kind == jsvalue.Object {
				constraints = parsed
			} else {
				invalid = true
			}
		}
		term := jweClone(row)
		jweSet(&term, "constraints", constraints)
		jweSet(&term, "constraints_invalid", jsvalue.Bool(invalid))
		catalog.vocab[jweText(row.Get("code"))] = term
	}
	for _, row := range rows.products {
		catalog.products[jweText(row.Get("product_uuid"))] = row
	}
	for _, row := range rows.templates {
		catalog.templates[jweText(row.Get("code"))] = true
	}
	for _, row := range rows.layouts {
		catalog.layouts[jweText(row.Get("code"))] = true
	}
	custom, err := j.rows("SELECT code FROM journal_vocab WHERE scope='custom' AND owner_user_uuid=? AND gateway_device_eui=?",
		j.p.owner.jsString(), j.p.gateway)
	if err != nil {
		return nil, err
	}
	for _, row := range custom {
		catalog.customCodes[jweText(row.Get("code"))] = true
	}
	return catalog, nil
}

// jweDefinition reads one pinned template or layout version.
func (j journalWrite) jweDefinition(table string, code, version jsvalue.Value) (jsvalue.Value, error) {
	row, found, err := j.row("SELECT code,version,definition_json,active FROM "+table+" WHERE code=? AND version=?",
		jweArg(code), jweArg(version))
	if err != nil || !found {
		return jsvalue.Value{}, err
	}
	definition, err := jweParse(row.Get("definition_json"))
	if err != nil {
		return jsvalue.Value{}, jweInternal()
	}
	out := jweClone(row)
	jweSet(&out, "definition", definition)
	jweDelete(&out, "definition_json")
	return out, nil
}

type jweIssue struct {
	field, code, message, dependency string
	selection                        bool
}

func (i jweIssue) value() jsvalue.Value {
	field := jsvalue.Property("field", jsvalue.Str(i.field))
	code := jsvalue.Property("code", jsvalue.Str(i.code))
	message := jsvalue.Property("message", jsvalue.Str(i.message))
	if i.selection {
		return jsvalue.Obj(message, field, code)
	}
	out := jsvalue.Obj(field, code, message)
	if i.dependency != "" {
		jweSet(&out, "dependency_code", jsvalue.Str(i.dependency))
	}
	return out
}

func jweOne(field, code, message string) []jweIssue {
	return []jweIssue{{field: field, code: code, message: message}}
}

var jweCustomCode = regexp.MustCompile(`^custom\.[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

func (c *jweCatalog) missingDependency(field string, code jsvalue.Value) []jweIssue {
	text, ok := jweString(code)
	if !ok || !jweCustomCode.MatchString(text) || c.customCodes[text] {
		return nil
	}
	if _, known := c.vocab[text]; known {
		return nil
	}
	return []jweIssue{{field: field, code: "missing_custom_dependency",
		message: "Custom vocabulary dependency is not installed", dependency: text}}
}

func jweActive(row jsvalue.Value) bool {
	active := row.Get("active")
	return active.Kind == jsvalue.Number && active.Num == 1 && !row.Get("deleted_at").Truthy()
}

// ---- value shapes ----

// jweShape reconciles the generic and typed representations of one value. An
// Undefined result means none was given.
func jweShape(attribute, row jsvalue.Value, status string) (jsvalue.Value, bool) {
	has := func(key string) bool { return !jweNil(row.Get(key)) }
	generic, number, text := has("value"), has("value_num"), has("value_text")
	entered, unit, enteredUnit := has("entered_value_num"), has("unit_code"), has("entered_unit_code")
	kind, _ := jweString(attribute.Get("value_type"))
	if status != "observed" {
		if kind != "number" && (unit || enteredUnit) {
			return jsvalue.Value{}, false
		}
		return jsvalue.Nil(), !(generic || number || text || entered)
	}
	if kind != "number" && (unit || enteredUnit || entered) {
		return jsvalue.Value{}, false
	}
	numberBacked := kind == "number" || kind == "boolean"
	if (numberBacked && text) || (!numberBacked && number) {
		return jsvalue.Value{}, false
	}
	var typed jsvalue.Value
	switch {
	case kind == "number" && number:
		if !jweFinite(row.Get("value_num")) {
			return jsvalue.Value{}, false
		}
		typed = row.Get("value_num")
	case kind == "boolean" && number:
		n := row.Get("value_num")
		if n.Kind != jsvalue.Number || (n.Num != 0 && n.Num != 1) {
			return jsvalue.Value{}, false
		}
		typed = jsvalue.Bool(n.Num == 1)
	case (kind == "text" || kind == "choice" || kind == "date") && text:
		if row.Get("value_text").Kind != jsvalue.String {
			return jsvalue.Value{}, false
		}
		typed = row.Get("value_text")
	}
	if generic && typed.Kind != jsvalue.Undefined && !jweSame(row.Get("value"), typed) {
		return jsvalue.Value{}, false
	}
	if generic {
		return row.Get("value"), true
	}
	return typed, true
}

type jweLogical struct {
	valid                                                 bool
	group, value, status, unit, enteredValue, enteredUnit jsvalue.Value
}

func jweLogicalRow(row, attribute jsvalue.Value) jweLogical {
	status := jweCoalesce(row.Get("value_status"), jsvalue.Str("observed"))
	value, ok := jweShape(attribute, row, jweText(status))
	return jweLogical{ok, jweCoalesce(row.Get("group_index"), jsvalue.Num(0)), value, status,
		jweNullable(row.Get("unit_code")), jweNullable(row.Get("entered_value_num")),
		jweNullable(row.Get("entered_unit_code"))}
}

func (c *jweCatalog) sameValue(left, right jsvalue.Value) bool {
	code := left.Get("attribute_code")
	if !jweEqual(right.Get("attribute_code"), code) || c.kind(code) != "attribute" {
		return false
	}
	attribute := c.term(code)
	a, b := jweLogicalRow(left, attribute), jweLogicalRow(right, attribute)
	return a.valid && b.valid && jweEqual(a.group, b.group) && jweSame(a.value, b.value) &&
		jweEqual(a.status, b.status) && jweEqual(a.unit, b.unit) && jweSame(a.enteredValue, b.enteredValue) &&
		jweEqual(a.enteredUnit, b.enteredUnit)
}

// ---- references ----

func jweReferenceKey(constraints jsvalue.Value) (string, bool) {
	reference := constraints.Get("reference")
	table, tableOK := jweString(reference.Get("table"))
	column, columnOK := jweString(reference.Get("column"))
	if reference.Kind != jsvalue.Object || !tableOK || !columnOK || table == "" || column == "" {
		return "", false
	}
	return table + "." + column, true
}

func (c *jweCatalog) referenceIssue(constraints, value jsvalue.Value, refs map[string][]jsvalue.Value,
	preserved bool) (string, string) {
	if jweNil(constraints.Get("reference")) {
		return "", ""
	}
	key, ok := jweReferenceKey(constraints)
	if !ok {
		return "invalid_catalog", "Attribute reference constraint is invalid"
	}
	if key == "journal_products.product_uuid" {
		text, _ := jweString(value)
		product, found := c.products[text]
		if found && (jweActive(product) || preserved) {
			return "", ""
		}
		return "invalid_reference", "Product reference is unknown or inactive"
	}
	allowed, resolved := refs[key]
	if !resolved {
		if preserved {
			return "", ""
		}
		return "reference_unresolved", "No resolver was supplied for this reference"
	}
	if jweIncludes(allowed, value) || preserved {
		return "", ""
	}
	return "invalid_reference", "Reference value does not exist"
}

// retired reports whether an original value row names something retired; ok is
// false for missing or corrupt vocabulary.
func (c *jweCatalog) retired(original jsvalue.Value, refs map[string][]jsvalue.Value) (retired, ok bool) {
	attribute := c.term(original.Get("attribute_code"))
	kind, _ := jweString(attribute.Get("value_type"))
	if c.kind(original.Get("attribute_code")) != "attribute" ||
		!slices.Contains([]string{"number", "text", "choice", "date", "boolean"}, kind) {
		return false, false
	}
	retired = !jweActive(attribute)
	logical := jweLogicalRow(original, attribute)
	if !logical.valid {
		return false, false
	}
	observed := jweText(logical.status) == "observed"
	if observed && kind == "choice" {
		choice := c.term(logical.value)
		if c.kind(logical.value) != "choice" || !jweEqual(choice.Get("parent_code"), attribute.Get("code")) {
			return false, false
		}
		retired = retired || !jweActive(choice)
	}
	for _, unit := range []jsvalue.Value{logical.unit, logical.enteredUnit} {
		if jweNil(unit) {
			continue
		}
		if c.kind(unit) != "unit" {
			return false, false
		}
		retired = retired || !jweActive(c.term(unit))
	}
	constraints := attribute.Get("constraints")
	if !observed || jweNil(constraints.Get("reference")) {
		return retired, true
	}
	key, valid := jweReferenceKey(constraints)
	if !valid {
		return false, false
	}
	if key == "journal_products.product_uuid" {
		text, _ := jweString(logical.value)
		product, found := c.products[text]
		if !found {
			return false, false
		}
		return retired || !jweActive(product), true
	}
	allowed, resolved := refs[key]
	return retired || !resolved || !jweIncludes(allowed, logical.value), true
}

// ---- requirements ----

func jweSemanticallyPresent(value jsvalue.Value) bool {
	status, _ := jweString(value.Get("value_status"))
	v := value.Get("value")
	if status != "observed" || jweNil(v) {
		return false
	}
	text, isText := jweString(v)
	return !isText || jsvalue.Trim(text) != ""
}

func jweNames(list jsvalue.Value) []string {
	names := make([]string, len(list.List))
	for i, item := range list.List {
		if !jweNil(item) {
			names[i] = jweText(item)
		}
	}
	return names
}

// jweNotObserved: a "missing" family is satisfied by exactly one of its fields
// recorded as not_observed.
func jweNotObserved(requirement jsvalue.Value, alternatives []string, values []jsvalue.Value) bool {
	allowed := slices.ContainsFunc(requirement.Get("missing").List, func(family jsvalue.Value) bool {
		names := jweNames(family)
		return family.Kind == jsvalue.Array && len(names) == len(alternatives) &&
			!slices.ContainsFunc(names, func(name string) bool { return !slices.Contains(alternatives, name) })
	})
	if !allowed {
		return false
	}
	count := 0
	for _, value := range values {
		code, ok := jweString(value.Get("attribute_code"))
		if ok && slices.Contains(alternatives, code) && jweText(value.Get("value_status")) == "not_observed" {
			count++
		}
	}
	return count == 1
}

func jweRequired(requirement jsvalue.Value, present map[string]bool, values []jsvalue.Value) []jweIssue {
	var issues []jweIssue
	for _, field := range jweNames(requirement.Get("required")) {
		if !present[field] {
			issues = append(issues, jweIssue{field: field, code: "required", message: "Required field is missing"})
		}
	}
	for _, family := range requirement.Get("required_any").List {
		alternatives := jweNames(family)
		if !slices.ContainsFunc(alternatives, func(f string) bool { return present[f] }) &&
			!jweNotObserved(requirement, alternatives, values) {
			issues = append(issues, jweIssue{field: strings.Join(alternatives, "|"), code: "required",
				message: "At least one of these fields is required"})
		}
	}
	return issues
}

func jweRequiredGroups(requirement jsvalue.Value, values []jsvalue.Value) []jweIssue {
	families := requirement.Get("required_any").List
	if len(families) < 2 {
		return nil
	}
	var codes []string
	for _, family := range families {
		codes = append(codes, jweNames(family)...)
	}
	var order []float64
	groups := map[float64][]jsvalue.Value{}
	for _, value := range values {
		if !slices.Contains(codes, jweText(value.Get("attribute_code"))) {
			continue
		}
		index := jweNumber(value.Get("group_index"))
		if _, ok := groups[index]; !ok {
			order = append(order, index)
		}
		groups[index] = append(groups[index], value)
	}
	var issues []jweIssue
	for _, index := range order {
		group := groups[index]
		for _, family := range families {
			alternatives := jweNames(family)
			satisfied := slices.ContainsFunc(group, func(v jsvalue.Value) bool {
				return slices.Contains(alternatives, jweText(v.Get("attribute_code"))) && jweSemanticallyPresent(v)
			})
			if !satisfied && !jweNotObserved(requirement, alternatives, group) {
				issues = append(issues, jweIssue{
					field:   "values[group=" + jweText(jsvalue.Num(index)) + "]." + strings.Join(alternatives, "|"),
					code:    "required_in_group",
					message: "Each repeat group must include every required field family",
				})
			}
		}
	}
	return issues
}

// ---- definitions ----

var jweEntryFields = strings.Fields("entry_uuid owner_user_uuid user_id author_principal_uuid author_label " +
	"plot_uuid zone_id zone_uuid device_eui season_uuid season_crop season_variety campaign_uuid protocol_code " +
	"protocol_version observation_unit_code pass_uuid batch_uuid activity_code template_code template_version " +
	"layout_code layout_version catalog_version occurred_start occurred_start_local occurred_end " +
	"occurred_end_local occurred_timezone occurred_utc_offset_minutes recorded_at origin status note context " +
	"context_json voided_at voided_by_principal_uuid void_reason sync_version base_sync_version " +
	"gateway_device_eui created_at updated_at deleted_at values")

var jweDate = regexp.MustCompile(`^([0-9]{4})-([0-9]{2})-([0-9]{2})$`)

func jweCalendarDate(value jsvalue.Value) bool {
	text, ok := jweString(value)
	var match []string
	if ok {
		match = jweDate.FindStringSubmatch(text)
	}
	if match == nil {
		return false
	}
	year, _ := strconv.Atoi(match[1])
	month, _ := strconv.Atoi(match[2])
	day, _ := strconv.Atoi(match[3])
	if year < 1 || month < 1 || month > 12 || day < 1 {
		return false
	}
	days := []int{31, 28, 31, 30, 31, 30, 31, 31, 30, 31, 30, 31}
	if (year%4 == 0 && year%100 != 0) || year%400 == 0 {
		days[1] = 29
	}
	return day <= days[month-1]
}

type jweDefinitionCheck struct {
	catalog *jweCatalog
	issues  []jweIssue
}

func (d *jweDefinitionCheck) fail(path, message string) {
	d.issues = append(d.issues, jweIssue{field: path, code: "invalid_catalog", message: message})
}

func (d *jweDefinitionCheck) reference(code jsvalue.Value, path string) bool {
	text, ok := jweString(code)
	if ok && (slices.Contains(jweEntryFields, text) || d.catalog.kind(code) == "attribute") {
		return true
	}
	d.fail(path, "Definition references an unknown field")
	return false
}

func (d *jweDefinitionCheck) domain(field, value jsvalue.Value, path string) {
	name := jweText(field)
	switch name {
	case "activity_code":
		if d.catalog.kind(value) != "activity" {
			d.fail(path, "Predicate value is not a known activity")
		}
		return
	case "template_code", "layout_code":
		codes := d.catalog.layouts
		if name == "template_code" {
			codes = d.catalog.templates
		}
		if text, ok := jweString(value); !ok || !codes[text] {
			d.fail(path, "Predicate value is not a known definition code")
		}
		return
	}
	if d.catalog.kind(field) != "attribute" {
		return
	}
	attribute := d.catalog.term(field)
	kind := jweText(attribute.Get("value_type"))
	if kind == "choice" {
		if d.catalog.kind(value) != "choice" ||
			!jweEqual(d.catalog.term(value).Get("parent_code"), attribute.Get("code")) {
			d.fail(path, "Predicate value is not a choice for this attribute")
		}
		return
	}
	valid := (kind == "boolean" && value.Kind == jsvalue.Boolean) || (kind == "number" && jweFinite(value)) ||
		(kind == "date" && jweCalendarDate(value)) || (kind == "text" && value.Kind == jsvalue.String)
	if !valid {
		d.fail(path, "Predicate value does not match the attribute type")
	}
}

func jwePredicateShape(predicate jsvalue.Value) bool {
	op, _ := jweString(predicate.Get("op"))
	return predicate.Kind == jsvalue.Object && predicate.Get("field").Kind == jsvalue.String && (op == "eq" || op == "in")
}

func (d *jweDefinitionCheck) predicate(predicate jsvalue.Value, path string) {
	if !jwePredicateShape(predicate) || !jweHas(predicate, "value") {
		d.fail(path, "Predicate must contain field, eq/in op, and value")
		return
	}
	field, value := predicate.Get("field"), predicate.Get("value")
	known := d.reference(field, path+".field")
	in := jweText(predicate.Get("op")) == "in"
	if in && value.Kind != jsvalue.Array {
		d.fail(path+".value", "An in predicate value must be an array")
		return
	}
	if !known {
		return
	}
	if !in {
		d.domain(field, value, path+".value")
		return
	}
	for i, item := range value.List {
		d.domain(field, item, path+".value["+strconv.Itoa(i)+"]")
	}
}

func (d *jweDefinitionCheck) fields(fields jsvalue.Value, path string) {
	if fields.Kind != jsvalue.Array {
		d.fail(path, "Definition fields must be an array")
		return
	}
	for i, field := range fields.List {
		at := path + "[" + strconv.Itoa(i) + "]"
		if field.Kind == jsvalue.String {
			d.reference(field, at)
			continue
		}
		if field.Kind != jsvalue.Object {
			d.fail(at, "A field must be a code or field-rule object")
			continue
		}
		d.reference(jweFieldCode(field), at+".code")
		if required := field.Get("required"); !jweNil(required) && required.Kind != jsvalue.Boolean {
			d.fail(at+".required", "required must be boolean")
		}
		for _, key := range []string{"required_if", "visible_if"} {
			if predicate := field.Get(key); !jweNil(predicate) {
				d.predicate(predicate, at+"."+key)
			}
		}
	}
}

func jweFieldCode(field jsvalue.Value) jsvalue.Value {
	code := field.Get("code")
	for _, key := range []string{"attribute_code", "field"} {
		if !code.Truthy() {
			code = field.Get(key)
		}
	}
	return code
}

func (d *jweDefinitionCheck) fieldList(value jsvalue.Value, path string) {
	if value.Kind != jsvalue.Array {
		d.fail(path, "Field list must be an array")
		return
	}
	for i, code := range value.List {
		d.reference(code, path+"["+strconv.Itoa(i)+"]")
	}
}

func (d *jweDefinitionCheck) requirement(requirement jsvalue.Value, path string) {
	if requirement.Kind != jsvalue.Object {
		d.fail(path, "Requirement must be an object")
		return
	}
	for _, key := range []string{"required", "optional"} {
		if list := requirement.Get(key); !jweNil(list) {
			d.fieldList(list, path+"."+key)
		}
	}
	families := requirement.Get("required_any")
	if jweNil(families) {
		return
	}
	if families.Kind != jsvalue.Array {
		d.fail(path+".required_any", "required_any must be an array of field arrays")
		return
	}
	for i, family := range families.List {
		at := path + ".required_any[" + strconv.Itoa(i) + "]"
		if family.Kind != jsvalue.Array || len(family.List) == 0 {
			d.fail(at, "Each required_any family must be a nonempty array")
		} else {
			d.fieldList(family, at)
		}
	}
}

func (d *jweDefinitionCheck) activities(value jsvalue.Value, path string) {
	if value.Kind != jsvalue.Array {
		d.fail(path, "Activity codes must be an array")
		return
	}
	for i, code := range value.List {
		if d.catalog.kind(code) != "activity" {
			d.fail(path+"["+strconv.Itoa(i)+"]", "Definition references an unknown activity")
		}
	}
}

func (c *jweCatalog) definitionIssues(definition jsvalue.Value, path string) []jweIssue {
	d := &jweDefinitionCheck{catalog: c}
	if definition.Kind != jsvalue.Object {
		d.fail(path, "Definition and vocabulary catalog must be objects")
		return d.issues
	}
	get := func(key string) (jsvalue.Value, bool) {
		v := definition.Get(key)
		return v, !jweNil(v)
	}
	if v, ok := get("fields"); ok {
		d.fields(v, path+".fields")
	}
	if v, ok := get("sections"); ok {
		if v.Kind != jsvalue.Array {
			d.fail(path+".sections", "Sections must be an array")
		} else {
			for i, section := range v.List {
				at := path + ".sections[" + strconv.Itoa(i) + "]"
				if section.Kind != jsvalue.Object {
					d.fail(at, "Section must be an object")
				} else if fields := section.Get("fields"); !jweNil(fields) {
					d.fields(fields, at+".fields")
				}
			}
		}
	}
	for _, key := range []string{"minimum_fields", "carry_forward"} {
		if v, ok := get(key); ok {
			d.fieldList(v, path+"."+key)
		}
	}
	if v, ok := get("conditional_fields"); ok {
		if v.Kind != jsvalue.Object {
			d.fail(path+".conditional_fields", "conditional_fields must be an object")
		} else {
			for _, field := range v.Fields {
				d.fieldList(field.Value, path+".conditional_fields."+jweText(jsvalue.Value{Kind: jsvalue.String, Text: field.Key}))
			}
		}
	}
	if v, ok := get("activity_codes"); ok {
		d.activities(v, path+".activity_codes")
	}
	if v, ok := get("supported_templates"); ok {
		if v.Kind != jsvalue.Array {
			d.fail(path+".supported_templates", "supported_templates must be an array")
		} else {
			for i, code := range v.List {
				if text, ok := jweString(code); !ok || !c.templates[text] {
					d.fail(path+".supported_templates["+strconv.Itoa(i)+"]", "Definition references an unknown template")
				}
			}
		}
	}
	if v, ok := get("activity_requirements"); ok {
		if v.Kind != jsvalue.Object {
			d.fail(path+".activity_requirements", "activity_requirements must be an object")
		} else {
			for _, field := range v.Fields {
				code := jsvalue.Value{Kind: jsvalue.String, Text: field.Key}
				d.activities(jsvalue.Arr(code), path+".activity_requirements")
				d.requirement(field.Value, path+".activity_requirements."+jweText(code))
			}
		}
	}
	if v, ok := get("requirements"); ok {
		d.requirement(v, path+".requirements")
	}
	_, required := get("required")
	_, requiredAny := get("required_any")
	if required || requiredAny {
		d.requirement(definition, path)
	}
	if v, ok := get("conditional_groups"); ok {
		if v.Kind != jsvalue.Array {
			d.fail(path+".conditional_groups", "conditional_groups must be an array")
		} else {
			for i, group := range v.List {
				at := path + ".conditional_groups[" + strconv.Itoa(i) + "]"
				if group.Kind != jsvalue.Object {
					d.fail(at, "Conditional group must be an object")
					continue
				}
				d.activities(group.Get("activity_codes"), at+".activity_codes")
				d.requirement(group, at)
			}
		}
	}
	return d.issues
}

func jweFieldRules(definition jsvalue.Value) []jsvalue.Value {
	lists := []jsvalue.Value{definition.Get("fields")}
	for _, section := range definition.Get("sections").List {
		lists = append(lists, section.Get("fields"))
	}
	var rules []jsvalue.Value
	for _, list := range lists {
		for _, field := range list.List {
			if field.Kind != jsvalue.Object {
				continue
			}
			if code := jweFieldCode(field); code.Kind == jsvalue.String {
				rule := jweClone(field)
				jweSet(&rule, "code", code)
				rules = append(rules, rule)
			}
		}
	}
	return rules
}

func jwePredicate(predicate jsvalue.Value, selections map[string][]jsvalue.Value) (matches, valid bool) {
	if !jwePredicateShape(predicate) {
		return false, false
	}
	actual := selections[jweText(predicate.Get("field"))]
	want := predicate.Get("value")
	if jweText(predicate.Get("op")) == "eq" {
		return slices.ContainsFunc(actual, func(v jsvalue.Value) bool { return jweSame(v, want) }), true
	}
	if want.Kind != jsvalue.Array {
		return false, false
	}
	return slices.ContainsFunc(actual, func(v jsvalue.Value) bool { return jweIncludes(want.List, v) }), true
}

// ---- validateEntry ----

// jweValidateEntry returns the normalized entry or the issues. original is the
// stored entry with its values when the entry is a correction.
func jweValidateEntry(c *jweCatalog, layout, template, input jsvalue.Value, original *jsvalue.Value,
	refs map[string][]jsvalue.Value) (jsvalue.Value, []jweIssue) {
	none := jsvalue.Value{}
	tooLarge := func(v jsvalue.Value) bool {
		encoded, err := jsvalue.Stringify(v)
		return err != nil || len(encoded) > jweBodyLimit
	}
	if tooLarge(input) {
		return none, jweOne("entry", "limit_exceeded", "Entry exceeds the 256 KiB request limit")
	}
	correction := original != nil
	layoutDefinition, templateDefinition := layout.Get("definition"), template.Get("definition")
	activityCode := input.Get("activity_code")
	if correction {
		submitted := func(key string, def jsvalue.Value) jsvalue.Value {
			return jweCoalesce(input.Get(key), def.Get("version"))
		}
		if !jweEqual(original.Get("activity_code"), activityCode) ||
			!jweEqual(original.Get("template_code"), input.Get("template_code")) ||
			!jweEqual(original.Get("template_version"), submitted("template_version", template)) ||
			!jweEqual(original.Get("layout_code"), input.Get("layout_code")) ||
			!jweEqual(original.Get("layout_version"), submitted("layout_version", layout)) {
			return none, jweOne("validationContext.originalEntry", "correction_pin_mismatch",
				"Correction must preserve the original activity, template, and layout pins")
		}
	}
	for _, field := range []struct {
		key, label string
		limit      int
	}{{"author_label", "Author label", 120}, {"note", "Note", 4000}} {
		value := input.Get(field.key)
		if jweNil(value) {
			continue
		}
		text, ok := jweString(value)
		if !ok {
			return none, jweOne(field.key, "invalid_type", field.label+" must be text")
		}
		if len([]rune(text)) > field.limit {
			message := "Author label exceeds 120 characters"
			if field.key == "note" {
				message = "Note exceeds the 4000 character limit"
			}
			return none, jweOne(field.key, "limit_exceeded", message)
		}
	}
	if c.kind(activityCode) != "activity" {
		if missing := c.missingDependency("activity_code", activityCode); missing != nil {
			return none, missing
		}
		return none, jweOne("activity_code", "unknown_code", "Unknown activity code")
	}
	if !jweActive(c.term(activityCode)) && !correction {
		return none, jweOne("activity_code", "inactive_term", "Activity code is inactive")
	}
	var semantic []jweIssue
	if layoutDefinition.Truthy() {
		semantic = append(semantic, c.definitionIssues(layoutDefinition, "layout_definition")...)
		semantic = append(semantic, c.dependencyIssues(layoutDefinition, correction)...)
	}
	if templateDefinition.Truthy() {
		semantic = append(semantic, c.definitionIssues(templateDefinition, "template_definition")...)
	}
	if len(semantic) != 0 {
		return none, semantic
	}
	var compatibility []jweIssue
	add := func(field, code, message string) {
		compatibility = append(compatibility, jweIssue{field: field, code: code, message: message})
	}
	active := func(def jsvalue.Value) bool { return jweNumber(def.Get("active")) == 1 }
	object := func(v jsvalue.Value) bool { return v.Kind == jsvalue.Object || v.Kind == jsvalue.Array }
	if !object(layoutDefinition) {
		add("layout_code", "invalid_catalog", "Layout definition is invalid")
	} else {
		if !active(layout) && !correction {
			add("layout_code", "inactive_definition", "Layout definition is inactive")
		}
		if code := layout.Get("code"); code.Truthy() && !jweEqual(code, input.Get("layout_code")) {
			add("layout_code", "definition_mismatch", "Layout does not match its definition")
		}
		if v := input.Get("layout_version"); !jweNil(v) && !jweEqual(layout.Get("version"), v) {
			add("layout_version", "definition_mismatch", "Layout version does not match")
		}
		if list := layoutDefinition.Get("activity_codes"); list.Kind == jsvalue.Array && !jweIncludes(list.List, activityCode) {
			add("activity_code", "not_supported", "Activity is not supported by this layout")
		}
		if list := layoutDefinition.Get("supported_templates"); list.Kind == jsvalue.Array &&
			!jweIncludes(list.List, input.Get("template_code")) {
			add("template_code", "not_supported", "Template is not supported by this layout")
		}
	}
	if !object(templateDefinition) {
		add("template_code", "invalid_catalog", "Template definition is invalid")
	} else {
		if !active(template) && !correction {
			add("template_code", "inactive_definition", "Template definition is inactive")
		}
		if code := template.Get("code"); code.Truthy() && !jweEqual(code, input.Get("template_code")) {
			add("template_code", "definition_mismatch", "Template does not match its definition")
		}
	}
	if v := input.Get("template_version"); templateDefinition.Truthy() && !jweNil(v) &&
		!jweEqual(template.Get("version"), v) {
		add("template_version", "definition_mismatch", "Template version does not match")
	}
	if len(compatibility) != 0 {
		return none, compatibility
	}
	if jweText(layout.Get("code")) == "farm_wide" {
		// A farm-wide record must not carry a hidden plot or zone linkage.
		for _, field := range []string{"plot_uuid", "zone_uuid", "season_uuid", "season_crop", "season_variety",
			"cycle_uuid", "campaign_uuid", "protocol_code", "protocol_version", "observation_unit_code", "pass_uuid",
			"batch_uuid", "device_eui", "context", "context_json"} {
			if !jweNil(input.Get(field)) {
				code := "farm_wide_requires_no_context"
				if field == "plot_uuid" {
					code = "farm_wide_requires_no_plot"
				}
				return none, jweOne(field, code, "Farm-wide entries cannot carry "+field)
			}
		}
	}
	values := input.Get("values")
	if values.Kind != jsvalue.Array {
		return none, jweOne("values", "invalid_type", "Values must be an array")
	}
	if len(values.List) > 128 {
		return none, jweOne("values", "limit_exceeded", "Entry exceeds the 128 value limit")
	}
	normalized := make([]jsvalue.Value, 0, len(values.List))
	groups, keys := map[float64]bool{}, map[string]bool{}
	for index, value := range values.List {
		out, issues := c.validateValue(index, value, original, refs, groups, keys)
		if issues != nil {
			return none, issues
		}
		normalized = append(normalized, out)
	}
	selected := append(slices.Clone(normalized), jsvalue.Obj(
		jsvalue.Property("attribute_code", jsvalue.Str("activity_code")),
		jsvalue.Property("value", activityCode)))
	if issues := c.selectionIssues(layoutDefinition, selected); len(issues) != 0 {
		return none, issues
	}
	if correction {
		var issues []jweIssue
		for _, originalValue := range original.Get("values").List {
			retired, ok := c.retired(originalValue, refs)
			switch {
			case !ok:
				issues = append(issues, jweIssue{field: "validationContext.originalEntry.values", code: "invalid_catalog",
					message: "Original value references missing or corrupt vocabulary"})
			case retired && !slices.ContainsFunc(normalized, func(v jsvalue.Value) bool { return c.sameValue(originalValue, v) }):
				issues = append(issues, jweIssue{field: "values." + jweText(originalValue.Get("attribute_code")),
					code: "inactive_value_omitted", message: "Correction must preserve every original inactive value row exactly"})
			}
		}
		if len(issues) != 0 {
			return none, issues
		}
	}
	present := map[string]bool{}
	for _, value := range normalized {
		if jweSemanticallyPresent(value) {
			present[jweText(value.Get("attribute_code"))] = true
		}
	}
	selections := map[string][]jsvalue.Value{}
	for _, field := range input.Fields {
		name := jweText(jsvalue.Value{Kind: jsvalue.String, Text: field.Key})
		selections[name] = []jsvalue.Value{field.Value}
		text, isText := jweString(field.Value)
		if !jweNil(field.Value) && !(isText && jsvalue.Trim(text) == "") {
			present[name] = true
		}
	}
	for _, value := range normalized {
		if jweSemanticallyPresent(value) {
			code := jweText(value.Get("attribute_code"))
			selections[code] = append(selections[code], value.Get("value"))
		}
	}
	definition := templateDefinition
	var operation jsvalue.Value
	if i := slices.IndexFunc(normalized, func(v jsvalue.Value) bool {
		return jweText(v.Get("attribute_code")) == "attr.agroscope.operation" && jweSemanticallyPresent(v)
	}); i >= 0 {
		operation = normalized[i].Get("value")
	}
	lookup := func(table jsvalue.Value, key jsvalue.Value) jsvalue.Value {
		if jweNil(key) {
			return jsvalue.Value{}
		}
		return table.Get(jweText(key))
	}
	var requirements jsvalue.Value
	if matrix := definition.Get("final_requirement_matrix"); matrix.Truthy() {
		if requirements = lookup(matrix.Get("leaves"), operation); !requirements.Truthy() {
			requirements = lookup(matrix.Get("activities"), activityCode)
		}
	} else {
		if requirements = lookup(definition.Get("operation_requirements"), operation); !requirements.Truthy() {
			requirements = lookup(definition.Get("activity_requirements"), activityCode)
		}
	}
	issues := jweRequired(requirements, present, normalized)
	issues = append(issues, jweRequiredGroups(requirements, normalized)...)
	for _, group := range definition.Get("conditional_groups").List {
		if list := group.Get("activity_codes"); list.Kind == jsvalue.Array && jweIncludes(list.List, activityCode) {
			issues = append(issues, jweRequired(group, present, nil)...)
			issues = append(issues, jweRequiredGroups(group, normalized)...)
		}
	}
	for _, rule := range append(jweFieldRules(definition), jweFieldRules(layoutDefinition)...) {
		code := jweText(rule.Get("code"))
		fail := func(kind, message string) {
			issues = append(issues, jweIssue{field: code, code: kind, message: message})
		}
		visible := true
		if predicate := rule.Get("visible_if"); !jweNil(predicate) {
			matches, valid := jwePredicate(predicate, selections)
			if !valid {
				fail("invalid_catalog", "visible_if predicate is invalid")
				continue
			}
			if visible = matches; !visible && present[code] {
				fail("not_visible", "Field is not visible for these selections")
			}
		}
		flag := rule.Get("required")
		required := flag.Kind == jsvalue.Boolean && flag.Bool
		if predicate := rule.Get("required_if"); !jweNil(predicate) {
			matches, valid := jwePredicate(predicate, selections)
			if !valid {
				fail("invalid_catalog", "required_if predicate is invalid")
				continue
			}
			required = required || matches
		}
		if visible && required && !present[code] {
			fail("required", "Required field is missing")
		}
	}
	if len(issues) != 0 {
		return none, issues
	}
	out := jweClone(input)
	jweSet(&out, "values", jsvalue.Arr(normalized...))
	if tooLarge(out) {
		return none, jweOne("entry", "limit_exceeded", "Normalized entry exceeds the 256 KiB aggregate limit")
	}
	return out, nil
}

func (c *jweCatalog) validateValue(index int, value jsvalue.Value, original *jsvalue.Value,
	refs map[string][]jsvalue.Value, groups map[float64]bool, keys map[string]bool) (jsvalue.Value, []jweIssue) {
	none := jsvalue.Value{}
	at := "values[" + strconv.Itoa(index) + "]"
	one := func(suffix, code, message string) (jsvalue.Value, []jweIssue) {
		return none, jweOne(at+suffix, code, message)
	}
	correction := original != nil
	if value.Kind != jsvalue.Object {
		return one("", "invalid_type", "Value must be an object")
	}
	group := jweCoalesce(value.Get("group_index"), jsvalue.Num(0))
	if !jweInteger(group) || group.Num < 0 {
		return one(".group_index", "invalid_group", "Group index must be a nonnegative integer")
	}
	groups[group.Num] = true
	if len(groups) > 32 {
		return none, jweOne("values", "limit_exceeded", "Entry exceeds the 32 group limit")
	}
	attributeCode := value.Get("attribute_code")
	name := ""
	if attributeCode.Truthy() {
		name = jweText(attributeCode)
	}
	key := jweText(group) + "\x00" + name
	if keys[key] {
		return one(".attribute_code", "duplicate_value", "Attribute is duplicated in this group")
	}
	keys[key] = true
	statusValue := jweCoalesce(value.Get("value_status"), jsvalue.Str("observed"))
	status, isText := jweString(statusValue)
	if !isText || !slices.Contains([]string{"observed", "not_observed", "not_applicable", "below_detection"}, status) {
		return one(".value_status", "invalid_status", "Value status is not supported")
	}
	if c.kind(attributeCode) != "attribute" {
		if missing := c.missingDependency(at+".attribute_code", attributeCode); missing != nil {
			return none, missing
		}
		return one(".attribute_code", "unknown_code", "Unknown attribute code")
	}
	attribute := c.term(attributeCode)
	kind := jweText(attribute.Get("value_type"))
	semantic, ok := jweShape(attribute, value, status)
	if !ok {
		return one("", "invalid_value_shape", "Generic and typed value representations are contradictory")
	}
	out := jweClone(value)
	jweSet(&out, "group_index", group)
	jweSet(&out, "value_status", statusValue)
	observed := status == "observed"
	if observed && jweNil(out.Get("value")) && semantic.Kind != jsvalue.Undefined {
		jweSet(&out, "value", semantic)
	}
	preserved := correction && slices.ContainsFunc(original.Get("values").List,
		func(v jsvalue.Value) bool { return c.sameValue(v, out) })
	changed := func() (jsvalue.Value, []jweIssue) {
		return one("", "inactive_value_changed", "An inactive value row may only be preserved exactly during correction")
	}
	if !jweActive(attribute) {
		if !correction {
			return one(".attribute_code", "inactive_term", "Attribute code is inactive")
		}
		if !preserved {
			return changed()
		}
	}
	constraints := attribute.Get("constraints")
	if attribute.Get("constraints_invalid").Truthy() || constraints.Kind != jsvalue.Object {
		return one(".attribute_code", "invalid_catalog", "Attribute constraints are invalid")
	}
	if kind == "number" {
		if _, code := c.numericAttribute(attributeCode, preserved); code != "" {
			return none, jweUnitIssue(at, code)
		}
	}
	if observed {
		valid := (kind == "number" && jweFinite(semantic)) ||
			((kind == "text" || kind == "choice" || kind == "date") && semantic.Kind == jsvalue.String) ||
			(kind == "boolean" && semantic.Kind == jsvalue.Boolean)
		if !valid {
			return one(".value", "invalid_type", "Value does not match the attribute type")
		}
		if kind == "date" && !jweCalendarDate(semantic) {
			return one(".value", "invalid_date", "Date value must be a real YYYY-MM-DD calendar date")
		}
		if code, message := c.referenceIssue(constraints, semantic, refs, preserved); code != "" {
			return one(".value", code, message)
		}
		if text, _ := jweString(semantic); kind == "text" && len(text) > 4096 {
			return one(".value", "limit_exceeded", "Text value exceeds the 4096 byte limit")
		}
		if kind == "choice" {
			choice := c.term(semantic)
			if c.kind(semantic) != "choice" || !jweEqual(choice.Get("parent_code"), attribute.Get("code")) {
				if missing := c.missingDependency(at+".value", semantic); missing != nil {
					return none, missing
				}
				return one(".value", "invalid_choice", "Choice is not valid for this attribute")
			}
			if !jweActive(choice) {
				if !correction {
					return one(".value", "inactive_term", "Choice is inactive")
				}
				if !preserved {
					return changed()
				}
			}
		}
	}
	for _, unit := range []struct{ key, noun, unknown, inactive string }{
		{"unit_code", "Unit code", "Unknown unit code", "Unit is inactive"},
		{"entered_unit_code", "Entered unit code", "Unknown entered unit code", "Entered unit is inactive"},
	} {
		code := value.Get(unit.key)
		if jweNil(code) {
			continue
		}
		if code.Kind != jsvalue.String {
			return one("."+unit.key, "invalid_type", unit.noun+" must be text")
		}
		if c.kind(code) != "unit" {
			if missing := c.missingDependency(at+"."+unit.key, code); missing != nil {
				return none, missing
			}
			return one("."+unit.key, "unknown_code", unit.unknown)
		}
		if !jweActive(c.term(code)) {
			if !correction {
				return one("."+unit.key, "inactive_term", unit.inactive)
			}
			if !preserved {
				return changed()
			}
		}
	}
	frozen := false
	if kind == "number" && preserved {
		frozen = !jweActive(attribute)
		for _, field := range []string{"unit_code", "entered_unit_code"} {
			if code := value.Get(field); !jweNil(code) && c.kind(code) == "unit" && !jweActive(c.term(code)) {
				frozen = true
			}
		}
	}
	if frozen {
		if code := c.frozenUnits(attributeCode, value); code != "" {
			return none, jweUnitIssue(at, code)
		}
	}
	if kind == "number" && !frozen {
		if observed {
			converted, unit, enteredValue, enteredUnit, code := c.normalizeNumber(attribute, value, semantic)
			if code != "" {
				return none, jweUnitIssue(at, code)
			}
			semantic = jsvalue.Num(converted)
			jweSet(&out, "value", semantic)
			jweSet(&out, "value_num", semantic)
			jweSet(&out, "unit_code", jsvalue.Str(unit))
			jweSet(&out, "entered_value_num", enteredValue)
			jweSet(&out, "entered_unit_code", enteredUnit)
			jweDelete(&out, "value_text")
			min, max, step := constraints.Get("min"), constraints.Get("max"), constraints.Get("step")
			if min.Kind == jsvalue.Number && converted < min.Num {
				return one(".value", "below_minimum", "Value is below the minimum")
			}
			if max.Kind == jsvalue.Number && converted > max.Num {
				return one(".value", "above_maximum", "Value is above the maximum")
			}
			if step.Kind == jsvalue.Number && step.Num > 0 {
				base := 0.0
				if min.Kind == jsvalue.Number {
					base = min.Num
				}
				if !jweStepMatches(converted, base, step.Num) {
					return one(".value", "step_mismatch", "Value does not match the step")
				}
			}
		} else {
			unit, entered, code := c.missingUnits(attributeCode, value.Get("unit_code"), value.Get("entered_unit_code"))
			if code != "" {
				return none, jweUnitIssue(at, code)
			}
			if unit.Kind != jsvalue.Undefined {
				jweSet(&out, "unit_code", unit)
			}
			if entered.Kind != jsvalue.Undefined {
				jweSet(&out, "entered_unit_code", entered)
			}
		}
	}
	if max := constraints.Get("maxlength"); observed && max.Kind == jsvalue.Number {
		if text, ok := jweString(semantic); ok && float64(len([]rune(text))) > max.Num {
			return one(".value", "limit_exceeded", "Value exceeds the catalog length limit")
		}
	}
	return out, nil
}
