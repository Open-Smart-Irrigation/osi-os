package main

// Quantity conversion (units.js, unit-family.js) and layout option
// dependencies (cascade.js).

import (
	"math"
	"slices"
	"strconv"

	"osi-edge/internal/jsnum"
	"osi-edge/internal/jsvalue"
)

type jweUnitFacts struct {
	quantity, basis, dimension, canonical string
	scale, offset                         float64
}

func jweFilled(v jsvalue.Value) (string, bool) {
	text, ok := jweString(v)
	return text, ok && text != ""
}

func (c *jweCatalog) unitFacts(code jsvalue.Value) (jweUnitFacts, bool) {
	var facts jweUnitFacts
	if c.kind(code) != "unit" {
		return facts, false
	}
	row := c.term(code)
	constraints := row.Get("constraints")
	conversion := constraints.Get("to_canonical")
	var ok [4]bool
	facts.quantity, ok[0] = jweFilled(row.Get("quantity_kind"))
	facts.basis, ok[1] = jweFilled(row.Get("basis"))
	facts.dimension, ok[2] = jweFilled(constraints.Get("dimension"))
	facts.canonical, ok[3] = jweFilled(conversion.Get("unit_code"))
	scale, offset := conversion.Get("scale"), conversion.Get("offset")
	if !ok[0] || !ok[1] || !ok[2] || !ok[3] || row.Get("constraints_invalid").Truthy() ||
		conversion.Kind != jsvalue.Object || !jweFinite(scale) || scale.Num <= 0 || !jweFinite(offset) {
		return facts, false
	}
	facts.scale, facts.offset = scale.Num, offset.Num
	return facts, true
}

// canonicalUnit is canonicalRowError: the target unit's code or a failure.
func (c *jweCatalog) canonicalUnit(facts jweUnitFacts, allowInactive bool) (string, jweUnitFacts, string) {
	target := jsvalue.Str(facts.canonical)
	got, ok := c.unitFacts(target)
	code := jweText(c.term(target).Get("code"))
	if !ok || got.quantity != facts.quantity || got.basis != facts.basis || got.dimension != facts.dimension ||
		got.canonical != code || got.scale != 1 || got.offset != 0 {
		return "", got, "invalid_catalog"
	}
	if !allowInactive && !jweActive(c.term(target)) {
		return "", got, "inactive_unit"
	}
	return code, got, ""
}

func jweConstraintsValid(attribute jsvalue.Value) bool {
	constraints := attribute.Get("constraints")
	if constraints.Kind != jsvalue.Object || attribute.Get("constraints_invalid").Truthy() {
		return false
	}
	for _, key := range []string{"min", "max", "step"} {
		if jweHas(constraints, key) && !jweFinite(constraints.Get(key)) {
			return false
		}
	}
	if jweHas(constraints, "min") && jweHas(constraints, "max") && constraints.Get("min").Num > constraints.Get("max").Num {
		return false
	}
	if jweHas(constraints, "step") && constraints.Get("step").Num <= 0 {
		return false
	}
	for _, key := range []string{"requires_explicit_unit", "allow_default_unit"} {
		if jweHas(constraints, key) && constraints.Get(key).Kind != jsvalue.Boolean {
			return false
		}
	}
	discriminator := jweEqual(constraints.Get("semantic_discriminator"), jsvalue.Str("unit_code"))
	if jweHas(constraints, "semantic_discriminator") && !discriminator {
		return false
	}
	if jweNil(attribute.Get("default_unit_code")) {
		return jweSame(constraints.Get("requires_explicit_unit"), jsvalue.Bool(true)) &&
			jweSame(constraints.Get("allow_default_unit"), jsvalue.Bool(false)) && discriminator
	}
	_, ok := jweFilled(attribute.Get("default_unit_code"))
	return ok
}

type jweNumericInfo struct {
	attribute     jsvalue.Value
	dimension     string
	allowInactive bool
}

// numericAttribute is numericAttributePreflight.
func (c *jweCatalog) numericAttribute(code jsvalue.Value, allowInactive bool) (jweNumericInfo, string) {
	attribute := c.term(code)
	info := jweNumericInfo{attribute: attribute, allowInactive: allowInactive}
	_, quantityOK := jweFilled(attribute.Get("quantity_kind"))
	_, basisOK := jweFilled(attribute.Get("basis"))
	if c.kind(code) != "attribute" || jweText(attribute.Get("value_type")) != "number" || !quantityOK || !basisOK ||
		!jweConstraintsValid(attribute) {
		return info, "invalid_catalog"
	}
	if !allowInactive && !jweActive(attribute) {
		return info, "inactive_attribute"
	}
	unit := attribute.Get("default_unit_code")
	if jweNil(unit) {
		return info, ""
	}
	facts, ok := c.unitFacts(unit)
	if !ok || facts.quantity != jweText(attribute.Get("quantity_kind")) || facts.basis != jweText(attribute.Get("basis")) {
		return info, "invalid_catalog"
	}
	target, _, failure := c.canonicalUnit(facts, allowInactive)
	if failure != "" {
		return info, failure
	}
	if target != jweText(unit) {
		return info, "invalid_catalog"
	}
	if !allowInactive && !jweActive(c.term(unit)) {
		return info, "inactive_unit"
	}
	info.dimension = facts.dimension
	return info, ""
}

// conversion is resolveConversion: the unit's facts and canonical code.
func (c *jweCatalog) conversion(info jweNumericInfo, code jsvalue.Value) (jweUnitFacts, string, string) {
	var facts jweUnitFacts
	if c.kind(code) != "unit" {
		return facts, "", "unknown_unit"
	}
	facts, ok := c.unitFacts(code)
	if !ok {
		return facts, "", "invalid_catalog"
	}
	if !info.allowInactive && !jweActive(c.term(code)) {
		return facts, "", "inactive_unit"
	}
	quantity, basis := jweText(info.attribute.Get("quantity_kind")), jweText(info.attribute.Get("basis"))
	if facts.basis != basis {
		return facts, "", "cross_basis_forbidden"
	}
	if facts.quantity != quantity || (info.dimension != "" && facts.dimension != info.dimension) {
		return facts, "", "unit_incompatible"
	}
	target, targetFacts, failure := c.canonicalUnit(facts, info.allowInactive)
	if failure != "" {
		return facts, "", failure
	}
	if targetFacts.quantity != quantity || targetFacts.basis != basis {
		return facts, "", "invalid_catalog"
	}
	if unit := info.attribute.Get("default_unit_code"); !jweNil(unit) && target != jweText(unit) {
		return facts, "", "invalid_catalog"
	}
	return facts, target, ""
}

// normalizeNumber converts an observed number to the canonical unit, keeping
// what was entered.
func (c *jweCatalog) normalizeNumber(attribute, row, semantic jsvalue.Value) (value float64, unit string,
	enteredValue, enteredUnit jsvalue.Value, failure string) {
	hasValue, hasUnit := !jweNil(row.Get("entered_value_num")), !jweNil(row.Get("entered_unit_code"))
	if hasValue != hasUnit {
		failure = "invalid_value_shape"
		return
	}
	enteredValue, enteredUnit = semantic, row.Get("unit_code")
	constraints := attribute.Get("constraints")
	if hasValue {
		_, enteredOK := jweFilled(row.Get("entered_unit_code"))
		_, canonicalOK := jweFilled(row.Get("unit_code"))
		if !jweFinite(row.Get("entered_value_num")) || !enteredOK || !jweFinite(row.Get("value_num")) || !canonicalOK {
			failure = "invalid_value_shape"
			return
		}
		enteredValue, enteredUnit = row.Get("entered_value_num"), row.Get("entered_unit_code")
	} else if jweNil(enteredUnit) {
		_, ok := jweFilled(attribute.Get("default_unit_code"))
		if jweSame(constraints.Get("requires_explicit_unit"), jsvalue.Bool(true)) ||
			jweSame(constraints.Get("allow_default_unit"), jsvalue.Bool(false)) || !ok {
			failure = "unit_required"
			return
		}
		enteredUnit = attribute.Get("default_unit_code")
	}
	if !jweFinite(enteredValue) {
		failure = "invalid_number"
		return
	}
	info, code := c.numericAttribute(attribute.Get("code"), false)
	if code != "" {
		failure = code
		return
	}
	if _, ok := jweFilled(enteredUnit); !ok {
		failure = "unknown_unit"
		return
	}
	facts, target, code := c.conversion(info, enteredUnit)
	if code != "" {
		failure = code
		return
	}
	value = float64(enteredValue.Num*facts.scale) + facts.offset
	if math.IsInf(value, 0) || math.IsNaN(value) {
		failure = "invalid_number"
		return
	}
	if value == 0 {
		value = 0
	}
	unit = target
	if hasValue && (!jweSame(jsvalue.Num(value), semantic) || !jweEqual(jsvalue.Str(unit), row.Get("unit_code"))) {
		failure = "invalid_value_shape"
	}
	return
}

// missingUnits is normalizeMissingUnits; an Undefined result is left alone.
func (c *jweCatalog) missingUnits(code, unit, entered jsvalue.Value) (jsvalue.Value, jsvalue.Value, string) {
	none := jsvalue.Value{}
	info, failure := c.numericAttribute(code, false)
	if failure != "" {
		return none, none, failure
	}
	hasUnit, hasEntered := !jweNil(unit), !jweNil(entered)
	if !hasUnit && !hasEntered {
		if jweRowRequiresUnit(info.attribute) {
			return none, none, "unit_required"
		}
		return none, none, ""
	}
	var canonical, enteredTarget string
	if hasUnit {
		if _, canonical, failure = c.conversion(info, unit); failure != "" {
			return none, none, failure
		}
		if canonical != jweText(unit) {
			return none, none, "invalid_value_shape"
		}
	}
	if hasEntered {
		if _, enteredTarget, failure = c.conversion(info, entered); failure != "" {
			return none, none, failure
		}
	}
	if hasUnit && hasEntered && enteredTarget != canonical {
		return none, none, "invalid_value_shape"
	}
	if !hasUnit {
		canonical = enteredTarget
	}
	if !hasEntered {
		entered = none
	}
	return jsvalue.Str(canonical), entered, ""
}

func jweRowRequiresUnit(attribute jsvalue.Value) bool {
	constraints := attribute.Get("constraints")
	return jweNil(attribute.Get("default_unit_code")) ||
		jweSame(constraints.Get("requires_explicit_unit"), jsvalue.Bool(true)) ||
		jweSame(constraints.Get("allow_default_unit"), jsvalue.Bool(false)) ||
		jweEqual(constraints.Get("semantic_discriminator"), jsvalue.Str("unit_code"))
}

// frozenUnits validates a preserved row whose terms have since been retired.
func (c *jweCatalog) frozenUnits(code, row jsvalue.Value) string {
	info, failure := c.numericAttribute(code, true)
	if failure != "" {
		return failure
	}
	unit, entered := row.Get("unit_code"), row.Get("entered_unit_code")
	if jweNil(unit) && jweNil(entered) {
		if jweRowRequiresUnit(info.attribute) {
			return "unit_required"
		}
		return ""
	}
	var canonical, enteredTarget string
	if !jweNil(unit) {
		if _, canonical, failure = c.conversion(info, unit); failure != "" {
			return failure
		}
	}
	if !jweNil(entered) {
		if _, enteredTarget, failure = c.conversion(info, entered); failure != "" {
			return failure
		}
	}
	if !jweNil(unit) && canonical != jweText(unit) {
		return "invalid_value_shape"
	}
	if !jweNil(unit) && !jweNil(entered) && enteredTarget != jweText(unit) {
		return "invalid_value_shape"
	}
	return ""
}

func jweStepMatches(value, base, step float64) bool {
	quotient := (value - base) / step
	if math.IsInf(quotient, 0) || math.IsNaN(quotient) {
		return false
	}
	nearest := jsnum.Round(quotient)
	exponent := -1074.0
	if magnitude := math.Abs(quotient); magnitude != 0 {
		exponent = math.Floor(math.Log2(magnitude))
	}
	ulp := math.SmallestNonzeroFloat64
	if exponent >= -1022 {
		ulp = math.Ldexp(1, int(exponent)-52)
	}
	return math.Abs(quotient-nearest) <= 4*ulp
}

func jweUnitIssue(at, code string) []jweIssue {
	field := at + ".unit_code"
	switch code {
	case "invalid_value_shape":
		field = at
	case "invalid_number":
		field = at + ".value"
	case "invalid_catalog", "inactive_attribute":
		field = at + ".attribute_code"
	}
	message := "Numeric unit validation failed"
	switch code {
	case "unit_required":
		message = "An explicit unit is required for this numeric value"
	case "invalid_value_shape":
		message = "Canonical and entered numeric representations are contradictory"
	}
	return jweOne(field, code, message)
}

// ---- option dependencies ----

type jweDependency struct {
	index                        int
	source, equals, target, kind string
	values                       []string
}

type jweDependencies struct {
	rules      []jweDependency
	targets    map[string]string
	order      []string
	singletons map[string]bool
}

func jweNonBlank(v jsvalue.Value) (string, bool) {
	text, ok := jweString(v)
	return text, ok && jsvalue.Trim(text) != ""
}

func jweKeys(v jsvalue.Value) []string {
	keys := make([]string, len(v.Fields))
	for i, field := range v.Fields {
		keys[i] = jweText(jsvalue.Value{Kind: jsvalue.String, Text: field.Key})
	}
	return keys
}

func jweDependencyShape(definition jsvalue.Value, base string) (jweDependencies, []jweIssue) {
	out := jweDependencies{targets: map[string]string{}, singletons: map[string]bool{}}
	var issues []jweIssue
	fail := func(path, message string) {
		issues = append(issues, jweIssue{field: path, code: "invalid_catalog", message: message})
	}
	if inner := definition.Get("definition"); inner.Kind == jsvalue.Object && !jweHas(definition, "option_dependencies") {
		definition = inner
	}
	if definition.Kind != jsvalue.Object {
		fail(base, "Layout definition must be an object")
		return out, issues
	}
	if !jweHas(definition, "option_dependencies") {
		return out, nil
	}
	list := definition.Get("option_dependencies")
	if list.Kind != jsvalue.Array {
		fail(base, "option_dependencies must be an array")
		return out, issues
	}
	duplicates := map[string]jweDependency{}
	only := func(v jsvalue.Value, allowed ...string) (string, bool) {
		for _, key := range jweKeys(v) {
			if !slices.Contains(allowed, key) {
				return key, false
			}
		}
		return "", true
	}
	for index, rule := range list.List {
		path := base + "[" + strconv.Itoa(index) + "]"
		if rule.Kind != jsvalue.Object {
			fail(path, "Dependency rule must be an object")
			continue
		}
		if key, ok := only(rule, "when", "restrict", "source_category"); !ok {
			fail(path+"."+key, "Dependency rule contains an unsupported top-level key")
			continue
		}
		if _, ok := jweNonBlank(rule.Get("source_category")); jweHas(rule, "source_category") && !ok {
			fail(path+".source_category", "source_category must be a nonempty string")
			continue
		}
		when, restrict := rule.Get("when"), rule.Get("restrict")
		source, sourceOK := jweNonBlank(when.Get("attribute_code"))
		equals, equalsOK := jweNonBlank(when.Get("equals"))
		if _, ok := only(when, "attribute_code", "equals"); when.Kind != jsvalue.Object || !sourceOK || !equalsOK || !ok {
			fail(path+".when", "when must contain only nonempty attribute_code and equals strings")
			continue
		}
		target, targetOK := jweNonBlank(restrict.Get("attribute_code"))
		if restrict.Kind != jsvalue.Object || !targetOK {
			fail(path+".restrict", "restrict must contain a nonempty attribute_code")
			continue
		}
		if _, ok := only(restrict, "attribute_code", "choices", "units"); !ok {
			fail(path+".restrict", "restrict contains an unsupported behavior key")
			continue
		}
		if jweHas(restrict, "choices") == jweHas(restrict, "units") {
			fail(path+".restrict", "restrict must contain exactly one of choices or units")
			continue
		}
		kind := "units"
		if jweHas(restrict, "choices") {
			kind = "choices"
		}
		restricted := restrict.Get(kind)
		var values []string
		valid := restricted.Kind == jsvalue.Array && len(restricted.List) != 0
		for _, item := range restricted.List {
			text, ok := jweNonBlank(item)
			valid = valid && ok && !slices.Contains(values, text)
			values = append(values, text)
		}
		if !valid {
			fail(path+".restrict."+kind, kind+" must be a nonempty array of unique nonempty strings")
			continue
		}
		previousKind, seen := out.targets[target]
		if seen && previousKind != kind {
			fail(path+".restrict.attribute_code", "One dependency target cannot mix choice and unit restrictions")
			continue
		}
		if !seen {
			out.order = append(out.order, target)
		}
		out.targets[target] = kind
		entry := jweDependency{index, source, equals, target, kind, values}
		key := source + "\x00" + equals + "\x00" + target
		previous, duplicated := duplicates[key]
		if duplicated && (previous.kind != kind || len(previous.values) != len(values) ||
			slices.ContainsFunc(previous.values, func(v string) bool { return !slices.Contains(values, v) })) {
			fail(path, "Conflicting duplicate dependency rules are not allowed")
			continue
		}
		if !duplicated {
			duplicates[key] = entry
		}
		out.rules = append(out.rules, entry)
	}
	if len(issues) == 0 {
		edges := map[string][]string{}
		for _, rule := range out.rules {
			if rule.kind == "choices" {
				edges[rule.source] = append(edges[rule.source], rule.target)
			}
		}
		state := map[string]int{}
		var cyclic func(string) bool
		cyclic = func(code string) bool {
			if state[code] != 0 {
				return state[code] == 1
			}
			state[code] = 1
			if slices.ContainsFunc(edges[code], cyclic) {
				return true
			}
			state[code] = 2
			return false
		}
		for source := range edges {
			if cyclic(source) {
				fail(base, "Choice dependency graph must not contain self-edges or cycles")
				break
			}
		}
	}
	for _, rule := range out.rules {
		if out.targets[rule.source] == "choices" {
			out.singletons[rule.source] = true
		}
	}
	return out, issues
}

// selectionIssues is validateSelections over the layout definition.
func (c *jweCatalog) selectionIssues(definition jsvalue.Value, rows []jsvalue.Value) []jweIssue {
	compiled, issues := jweDependencyShape(definition, "option_dependencies")
	if len(issues) != 0 {
		return issues
	}
	// Only strings can equal a rule's source value, choice or unit.
	selected := map[string][]string{}
	present := map[string]bool{}
	for _, row := range rows {
		code, ok := jweNonBlank(row.Get("attribute_code"))
		value := jweCoalesce(row.Get("value"), row.Get("value_text"))
		if !ok || jweNil(value) {
			continue
		}
		present[code] = true
		if text, ok := jweString(value); ok {
			selected[code] = append(selected[code], text)
		}
	}
	resolved := map[string]map[string]bool{}
	for target := range compiled.targets {
		resolved[target] = map[string]bool{}
	}
	valid := map[string]map[string]bool{}
	for code, values := range selected {
		if _, target := compiled.targets[code]; target {
			continue
		}
		valid[code] = map[string]bool{}
		for _, value := range values {
			valid[code][value] = true
		}
	}
	changed := true
	for attempts := 0; changed && attempts <= len(compiled.rules)+1; attempts++ {
		changed = false
		for _, rule := range compiled.rules {
			if !valid[rule.source][rule.equals] {
				continue
			}
			for _, value := range rule.values {
				if !resolved[rule.target][value] {
					resolved[rule.target][value], changed = true, true
				}
			}
		}
		for _, target := range compiled.order {
			if compiled.targets[target] != "choices" || !present[target] {
				continue
			}
			if valid[target] == nil {
				valid[target] = map[string]bool{}
			}
			for _, value := range selected[target] {
				if resolved[target][value] && !valid[target][value] {
					valid[target][value], changed = true, true
				}
			}
		}
	}
	seen := map[string]bool{}
	invalid := func(field string) {
		issues = append(issues, jweIssue{field: field, code: "invalid_under_dependency",
			message: "Value is invalid under the selected dependency path", selection: true})
	}
	for index, row := range rows {
		code, _ := jweString(row.Get("attribute_code"))
		at := "values[" + strconv.Itoa(index) + "]."
		switch compiled.targets[code] {
		case "choices":
			value := jweCoalesce(row.Get("value"), row.Get("value_text"))
			if jweNil(value) {
				continue
			}
			if compiled.singletons[code] {
				if seen[code] {
					invalid(at + "value")
					continue
				}
				seen[code] = true
			}
			if text, ok := jweString(value); !ok || !resolved[code][text] {
				invalid(at + "value")
			}
		case "units":
			field, unit := "entered_unit_code", row.Get("entered_unit_code")
			if jweNil(unit) {
				field, unit = "unit_code", row.Get("unit_code")
			}
			if jweNil(unit) {
				continue
			}
			if text, ok := jweString(unit); !ok || !resolved[code][text] {
				invalid(at + field)
			}
		}
	}
	return issues
}

// dependencyIssues is dependencyCatalogErrors.
func (c *jweCatalog) dependencyIssues(definition jsvalue.Value, allowInactive bool) []jweIssue {
	const base = "layout_definition.option_dependencies"
	compiled, issues := jweDependencyShape(definition, base)
	if len(issues) != 0 {
		return issues
	}
	fail := func(path, message string) {
		issues = append(issues, jweIssue{field: path, code: "invalid_catalog", message: message})
	}
	choiceOf := func(value, parent string) bool {
		code := jsvalue.Str(value)
		return c.kind(code) == "choice" && jweEqual(c.term(code).Get("parent_code"), jsvalue.Str(parent))
	}
	for _, rule := range compiled.rules {
		path := base + "[" + strconv.Itoa(rule.index) + "]"
		if rule.source == "activity_code" {
			if c.kind(jsvalue.Str(rule.equals)) != "activity" {
				fail(path+".when.equals", "Dependency references an unknown activity")
			}
		} else {
			source := jsvalue.Str(rule.source)
			if c.kind(source) != "attribute" || jweText(c.term(source).Get("value_type")) != "choice" {
				fail(path+".when.attribute_code", "Dependency source must be a known choice attribute")
			} else if !choiceOf(rule.equals, rule.source) {
				fail(path+".when.equals", "Dependency source value is not a choice for its attribute")
			}
		}
		target := jsvalue.Str(rule.target)
		if c.kind(target) != "attribute" {
			fail(path+".restrict.attribute_code", "Dependency target must be a known attribute")
			continue
		}
		kind := jweText(c.term(target).Get("value_type"))
		if rule.kind == "choices" {
			if kind != "choice" {
				fail(path+".restrict.choices", "Choice restrictions require a choice attribute target")
				continue
			}
			for i, value := range rule.values {
				if !choiceOf(value, rule.target) {
					fail(path+".restrict.choices["+strconv.Itoa(i)+"]", "Restricted choice is not a choice for the target attribute")
				}
			}
			continue
		}
		if kind != "number" {
			fail(path+".restrict.units", "Unit restrictions require a numeric attribute target")
			continue
		}
		info, failure := c.numericAttribute(target, allowInactive)
		if failure != "" {
			fail(path+".restrict.attribute_code", "Dependency unit target has invalid or inactive numeric metadata")
			continue
		}
		for i, value := range rule.values {
			if _, _, failure := c.conversion(info, jsvalue.Str(value)); failure != "" {
				fail(path+".restrict.units["+strconv.Itoa(i)+"]",
					"Restricted unit is not in the target active quantity family: "+failure)
			}
		}
	}
	return issues
}
