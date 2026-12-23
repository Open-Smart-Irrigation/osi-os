package main

// The production-wiring rule. A backend field, a provider var or a nested
// seam that is nil in the stock binary turns a capability off without any
// test noticing, because tests set the same symbol themselves. Every such
// symbol is therefore classified in wiringAllowlist, and wiringProblems
// checks each class against the stock source. Nothing here is compiled or
// run: the source is parsed, and its names are resolved with go/types so that
// the many fields called "now" or "publish" stay apart. Only packages of this
// module are resolved; every other import is left opaque.
//
// The rule sees whether a symbol is assigned, not under which run-time
// condition, and it does not follow values through interfaces or environment
// variables.

import (
	"fmt"
	"go/ast"
	"go/build/constraint"
	"go/constant"
	"go/parser"
	"go/token"
	"go/types"
	"maps"
	"os"
	"path"
	"slices"
	"strings"
	"testing"
)

// wiringLists names symbols as "var", "Type.field" or, outside package main,
// "package.var" and "package.Type.field". A symbol belongs to one list.
type wiringLists struct {
	// productionRoots may assign backend fields. Each must be reachable from
	// main.
	productionRoots []string
	// mustAssign: assigned a value other than nil or false. A backend field
	// is assigned in a production root, any other field in a function
	// reachable from main.
	mustAssign []string
	// nilIsProduction: only tests set it. Stock code never assigns it and
	// selects the production path by a nil (or bool) check.
	nilIsProduction map[string]string
	// heldOff: off on purpose. Stock code never assigns it.
	heldOff map[string]string
	// knownGap: unwired today although 0.9 differs. Closing a gap makes its
	// entry stale: move the symbol to mustAssign or defaultInitialized, drop a
	// gated route, and drop the mutation below that closes the same gap. With
	// OSI_WIRING_GAPS_CLOSED=1 every entry fails.
	knownGap map[string]string
	// defaultInitialized: package vars with a production value at the
	// declaration that stock code never replaces.
	defaultInitialized []string
	// initAssigned: package vars declared nil and set by an init function.
	initAssigned []string
	// stateFields: data and run-time state, not switches.
	stateFields []string
	// inlineHolds: "callee@file" of a literal false passed for a parameter
	// named *Surface, *Enabled or *Gate.
	inlineHolds map[string]string
	// heldRoutePrefixes: every route under the prefix must reach the string.
	heldRoutePrefixes map[string]string
}

var wiringAllowlist = wiringLists{
	productionRoots: []string{"runActive", "backend.wireCloud", "wireStockRoutes"},
	mustAssign: []string{
		"backend.supportReads", "backend.rawCSVNow", "backend.todayLitersNow", "backend.watermarkWrites",
		"backend.chameleonRefresh", "backend.accountChanges", "backend.cloudJobs", "backend.forceSync",
		"backend.recoveryNow", "backend.guiDir", "backend.db", "backend.testHooks", "backend.ingest",
		"backend.cloud", "backend.projections", "backend.fan", "backend.systemReboot", "backend.healthSampling",
		"backend.exportDir", "backend.forecastHTTP",
		"backend.weatherHTTP", "backend.weatherGuard",
		"loRainIngest.configQuery",
	},
	nilIsProduction: map[string]string{
		"backend.recordValve":               "nil sends through the ChirpStack queue",
		"backend.recordPolicy":              "nil runs pauseCancellation",
		"backend.calendarClock":             "nil selects systemLoopClock",
		"calendarLoopStrict":                "false fences, logs and exits",
		"calendarFaultHook":                 "fault injection",
		"cloudJobs.publish":                 "nil publishes through backend.cloud",
		"forceAdapter.record":               "nil hands commands to the dispatcher",
		"fanControl.write":                  "nil selects os.WriteFile",
		"sdi12Ingest.now":                   "nil selects time.Now",
		"sdi12Ingest.freeBytes":             "nil selects the file system probe",
		"uc512Ingest.now":                   "nil selects time.Now",
		"watermarkIngest.now":               "nil selects time.Now",
		"watermarkIngest.publish":           "nil publishes through backend.cloud",
		"procfence.ReentryCheck":            "nil skips the test-only check",
		"history.localZone":                 "nil selects jsdate.ProcessZone",
		"provision.credentialConfig.policy": "nil selects productionFSPolicy",
		"provision.credentialConfig.ops":    "nil selects newFSOps",
		"provision.FreshRequest.policy":     "forwarded to credentialConfig.policy",
		"provision.FreshRequest.ops":        "forwarded to credentialConfig.ops",
		"provision.ImportRequest.policy":    "forwarded to credentialConfig.policy",
		"provision.ImportRequest.ops":       "forwarded to credentialConfig.ops",
	},
	heldOff: map[string]string{
		"backend.fieldTestCSV":        "the Field testing tab is disabled in 0.9",
		"backend.policyQualification": "0.9 parity: #515 hardware qualification is open",
		"policyPublisher.qualify":     "0.9 parity: #515",
		"policyDueRecorder.qualify":   "0.9 parity: #515",
		"conditionalDueTraceTick":     "eventtrace build only",
	},
	knownGap: map[string]string{
		"productionImportTenant": "KG-2: the key-only import always refuses (item 14b)",
	},
	defaultInitialized: []string{
		"calendarExit", "calendarFence", "policyDueClockSample", "productionCrashLoop", "productionFarmBoot",
		"productionFreshProvider", "productionImportProvider", "runStartupCheck", "sdi12RetentionFreeBytes",
		"valveClockFiles", "valveClockUnlink",
		"cloudmqtt.brokerRoots", "farmboot.closeDescriptor", "farmboot.execBootSQL",
		"httpbody.bodyLimits", "httpbody.queryLimits",
	},
	initAssigned: []string{"valveUplink.fn"},
	stateFields: []string{
		"backend.errorCounts", "backend.outboxDelivery", "backend.fences", "backend.commandDispatch",
		"backend.writes", "backend.valves", "backend.rebootsScheduled", "backend.healthError", "backend.radio",
		"backend.cloudDendro", "backend.exportDaily", "backend.cloudSequences", "backend.secrets", "backend.scopes",
		"backend.valveClockLastTick", "backend.dedup", "backend.weatherState",
		// Written back by forceCycle.saveState on a backend without cloudJobs.
		"forceAdapter.state",
	},
	inlineHolds: map[string]string{
		"serveJournalWrite@journal_write.go":                      "rul.0003: the nine journal write routes",
		"serveJournalADAPT@journal_adapt_read.go":                 "rul.0003: journal ADAPT export route",
		"serveJournalCSV@journal_csv_read.go":                     "rul.0003: journal CSV export route",
		"serveJournalCatalog@journal_catalog_read.go":             "rul.0003: journal catalog read route",
		"serveJournalEntries@journal_entries_read.go":             "rul.0003: journal entries read route",
		"serveJournalPlotGroups@journal_plot_groups_read.go":      "rul.0003: journal plot groups read route",
		"serveJournalPlots@journal_plots_read.go":                 "rul.0003: journal plots read route",
		"serveJournalResearchJSON@journal_research_json.go":       "rul.0003: journal research JSON export route",
		"serveJournalResearchPackage@journal_research_package.go": "rul.0003: journal research package export route",
	},
	heldRoutePrefixes: map[string]string{
		"/api/journal/": "journal_module_disabled",
	},
}

// wiringGateDepth is how many references may lie between a held route's
// handler and the function or value that names the gate string.
const wiringGateDepth = 3

const wiringMain = "cmd/osi-edge"

type wiringPackage struct {
	files []*ast.File
	types *types.Package
}

// wiringNode is one package-level declaration: what it refers to and the
// string constants it contains.
type wiringNode struct {
	refs    map[types.Object]bool
	strings []string
}

type wiringWrite struct {
	node    types.Object // the enclosing declaration
	fn      string       // its name
	pos     token.Pos
	value   ast.Expr // nil when only the address is taken
	closure bool     // inside a function literal
}

type wiringScan struct {
	fset     *token.FileSet
	packages map[string]*wiringPackage
	info     *types.Info
	problems []string

	symbols    map[string]types.Object
	exprs      map[types.Object]ast.Expr // declared type
	inits      map[types.Object]ast.Expr // package var initializer
	nodes      map[types.Object]*wiringNode
	funcs      map[string]types.Object
	entries    []types.Object
	writes     map[types.Object][]wiringWrite
	guards     map[types.Object]bool
	locals     map[types.Object]ast.Expr   // local variable, its first value
	ranges     map[types.Object][]ast.Expr // variable of a loop over a literal
	calls      []*ast.CallExpr
	unresolved map[string]token.Pos // written selectors of unknown type
}

// wiringStock reports whether the gateway build (linux/arm64, no custom tag)
// contains the file.
func wiringStock(f *ast.File) bool {
	for _, group := range f.Comments {
		for _, c := range group.List {
			if c.Pos() < f.Package && constraint.IsGoBuild(c.Text) {
				expr, err := constraint.Parse(c.Text)
				return err != nil || expr.Eval(func(tag string) bool {
					return tag == "linux" || tag == "unix" || tag == "arm64" || strings.HasPrefix(tag, "go1.")
				})
			}
		}
	}
	return true
}

// Import resolves this module's packages from the scanned source. For any
// other path the error makes go/types use an empty stand-in.
func (s *wiringScan) Import(name string) (*types.Package, error) {
	p := s.packages[strings.TrimPrefix(name, "osi-edge/")]
	if p == nil {
		return nil, fmt.Errorf("%s: not scanned", name)
	}
	if p.types == nil {
		conf := types.Config{Importer: s, Error: func(error) {}, DisableUnusedImportCheck: true}
		p.types, _ = conf.Check(name, s.fset, p.files, s.info)
	}
	return p.types, nil
}

func (s *wiringScan) problem(pos token.Pos, format string, args ...any) {
	text := fmt.Sprintf(format, args...)
	if pos.IsValid() {
		at := s.fset.Position(pos)
		text = fmt.Sprintf("%s (%s:%d)", text, at.Filename, at.Line)
	}
	s.problems = append(s.problems, text)
}

// object is the variable, field, function or constant an expression names.
func (s *wiringScan) object(e ast.Expr) types.Object {
	switch e := ast.Unparen(e).(type) {
	case *ast.Ident:
		if o := s.info.Defs[e]; o != nil {
			return o
		}
		return wiringOrigin(s.info.Uses[e])
	case *ast.SelectorExpr:
		return wiringOrigin(s.info.Uses[e.Sel])
	}
	return nil
}

func wiringOrigin(o types.Object) types.Object {
	switch o := o.(type) {
	case *types.Var:
		return o.Origin()
	case *types.Func:
		return o.Origin()
	}
	return o
}

// off reports a literal nil or false, also behind a conversion.
func (s *wiringScan) off(e ast.Expr) bool {
	e = ast.Unparen(e)
	if id, ok := e.(*ast.Ident); ok && (id.Name == "nil" || id.Name == "false") {
		return true
	}
	if call, ok := e.(*ast.CallExpr); ok && len(call.Args) == 1 {
		if id, ok := ast.Unparen(call.Args[0]).(*ast.Ident); ok && id.Name == "nil" {
			return true
		}
	}
	v := s.info.Types[e].Value
	return v != nil && v.Kind() == constant.Bool && !constant.BoolVal(v)
}

// opaque reports a declared type from outside the module. Locks, atomics and
// times are data; anything else counts as a switch.
func (s *wiringScan) opaque(e ast.Expr) bool {
	if index, ok := e.(*ast.IndexExpr); ok {
		e = index.X
	}
	sel, ok := e.(*ast.SelectorExpr)
	if !ok {
		return false
	}
	id, _ := sel.X.(*ast.Ident)
	pkg, _ := s.info.Uses[id].(*types.PkgName)
	return pkg != nil && !slices.Contains([]string{"sync", "sync/atomic", "time"}, pkg.Imported().Path())
}

// isSwitch reports a type whose zero value can turn something off: function,
// interface, pointer or bool.
func (s *wiringScan) isSwitch(o types.Object) bool {
	if types.Identical(o.Type(), types.Universe.Lookup("error").Type()) {
		return false
	}
	switch u := o.Type().Underlying().(type) {
	case *types.Signature, *types.Interface, *types.Pointer:
		return true
	case *types.Basic:
		return u.Kind() == types.Bool || u.Kind() == types.Invalid && s.opaque(s.exprs[o])
	}
	return false
}

// isSwitchVar is isSwitch for a package var. An initialized pointer to this
// module's own data is not a switch. An initializer from another package has
// no known type: a plain name (syscall.Unlink) or &pkg.T{} counts, the result
// of a call (regexp.MustCompile, sync.OnceValue) does not.
func (s *wiringScan) isSwitchVar(o types.Object) bool {
	init := s.inits[o]
	if init == nil || s.off(init) {
		return s.isSwitch(o)
	}
	if p, ok := o.Type().Underlying().(*types.Pointer); ok {
		return p.Elem().Underlying() == types.Typ[types.Invalid]
	}
	if s.exprs[o] == nil && o.Type() == types.Typ[types.Invalid] {
		switch e := ast.Unparen(init).(type) {
		case *ast.SelectorExpr:
			return true
		case *ast.UnaryExpr:
			return e.Op == token.AND
		}
		return false
	}
	return s.isSwitch(o)
}

func (s *wiringScan) load(files map[string][]byte) {
	for _, name := range slices.Sorted(maps.Keys(files)) {
		dir := path.Dir(name)
		if dir != wiringMain && !strings.HasPrefix(dir, "internal/") {
			continue
		}
		f, err := parser.ParseFile(s.fset, name, files[name], parser.ParseComments|parser.SkipObjectResolution)
		if err != nil {
			s.problem(token.NoPos, "parse: %v", err)
			continue
		}
		if !wiringStock(f) {
			continue
		}
		if s.packages[dir] == nil {
			s.packages[dir] = &wiringPackage{}
		}
		s.packages[dir].files = append(s.packages[dir].files, f)
	}
	for _, dir := range slices.Sorted(maps.Keys(s.packages)) {
		s.Import("osi-edge/" + dir)
	}
	for _, dir := range slices.Sorted(maps.Keys(s.packages)) {
		p := s.packages[dir]
		prefix := p.types.Name() + "."
		if dir == wiringMain {
			prefix = ""
		}
		scope := p.types.Scope()
		for _, name := range scope.Names() {
			o := scope.Lookup(name)
			var fields *types.Struct
			switch o := o.(type) {
			case *types.Var:
				s.symbols[prefix+name] = o
				fields, _ = o.Type().(*types.Struct)
			case *types.TypeName:
				fields, _ = o.Type().Underlying().(*types.Struct)
			}
			for i := 0; fields != nil && i < fields.NumFields(); i++ {
				s.symbols[prefix+name+"."+fields.Field(i).Name()] = fields.Field(i)
			}
		}
		for _, f := range p.files {
			for _, d := range f.Decls {
				switch d := d.(type) {
				case *ast.FuncDecl:
					o := s.info.Defs[d.Name]
					name := prefix + wiringFuncName(d)
					if d.Name.Name == "init" && d.Recv == nil || name == "main" {
						s.entries = append(s.entries, o)
					} else {
						s.funcs[name] = o
					}
					s.walk(d, o, name)
				case *ast.GenDecl:
					for _, spec := range d.Specs {
						v, ok := spec.(*ast.ValueSpec)
						if !ok {
							s.walk(spec, nil, "")
							continue
						}
						for i, id := range v.Names {
							o := s.info.Defs[id]
							s.exprs[o] = v.Type
							if d.Tok == token.VAR && len(v.Values) > 0 {
								s.inits[o] = v.Values[min(i, len(v.Values)-1)]
							}
							s.walk(v, o, prefix+id.Name)
						}
					}
				}
			}
		}
	}
}

func wiringFuncName(d *ast.FuncDecl) string {
	if d.Recv == nil || len(d.Recv.List) == 0 {
		return d.Name.Name
	}
	recv := d.Recv.List[0].Type
	if star, ok := recv.(*ast.StarExpr); ok {
		recv = star.X
	}
	if index, ok := recv.(*ast.IndexExpr); ok {
		recv = index.X
	}
	if id, ok := recv.(*ast.Ident); ok {
		return id.Name + "." + d.Name.Name
	}
	return d.Name.Name
}

// walk records the references, writes, nil checks and calls of one top-level
// declaration.
func (s *wiringScan) walk(root ast.Node, node types.Object, fn string) {
	n := &wiringNode{refs: map[types.Object]bool{}}
	if node != nil {
		s.nodes[node] = n
	}
	var stack []ast.Node
	record := func(o types.Object, pos token.Pos, value ast.Expr) {
		if o == nil {
			return
		}
		closure := slices.ContainsFunc(stack, func(n ast.Node) bool { _, ok := n.(*ast.FuncLit); return ok })
		s.writes[o] = append(s.writes[o], wiringWrite{node: node, fn: fn, pos: pos, value: value, closure: closure})
	}
	// assign records a write to target and to each struct value holding it:
	// b.fan.sysfs = x also writes b.fan, but b.forceSync.life = x does not
	// write the pointer b.forceSync.
	assign := func(target, value ast.Expr) {
		if sel, ok := ast.Unparen(target).(*ast.SelectorExpr); ok && s.object(sel) == nil {
			s.unresolved[sel.Sel.Name] = sel.Pos()
		}
		record(s.object(target), target.Pos(), value)
		for {
			sel, ok := ast.Unparen(target).(*ast.SelectorExpr)
			if !ok {
				return
			}
			target = sel.X
			o := s.object(target)
			if o == nil {
				return
			}
			if _, ok := o.Type().Underlying().(*types.Struct); !ok {
				return
			}
			record(o, target.Pos(), value)
		}
	}
	ast.Inspect(root, func(x ast.Node) bool {
		if x == nil {
			stack = stack[:len(stack)-1]
			return true
		}
		stack = append(stack, x)
		if e, ok := x.(ast.Expr); ok {
			if v := s.info.Types[e].Value; v != nil && v.Kind() == constant.String {
				n.strings = append(n.strings, constant.StringVal(v))
			}
		}
		switch x := x.(type) {
		case *ast.Ident:
			if o := wiringOrigin(s.info.Uses[x]); o != nil {
				n.refs[o] = true
			}
		case *ast.StructType:
			for _, f := range x.Fields.List {
				for _, id := range f.Names {
					s.exprs[s.info.Defs[id]] = f.Type
				}
			}
		case *ast.AssignStmt:
			for i, target := range x.Lhs {
				value := x.Rhs[min(i, len(x.Rhs)-1)]
				if o := s.object(target); x.Tok == token.DEFINE && o != nil {
					if len(x.Lhs) == len(x.Rhs) && s.locals[o] == nil {
						s.locals[o] = value
					}
					continue
				}
				assign(target, value)
			}
		case *ast.RangeStmt:
			if x.Tok == token.ASSIGN {
				for _, target := range []ast.Expr{x.Key, x.Value} {
					if target != nil {
						assign(target, x.X)
					}
				}
			}
			if lit, ok := x.X.(*ast.CompositeLit); ok && x.Value != nil && x.Tok == token.DEFINE {
				s.ranges[s.object(x.Value)] = lit.Elts
			}
		case *ast.UnaryExpr:
			if x.Op == token.AND {
				record(s.object(x.X), x.Pos(), nil)
			}
		case *ast.CompositeLit:
			t := s.info.Types[x].Type
			if t == nil {
				break
			}
			if p, ok := t.Underlying().(*types.Pointer); ok {
				t = p.Elem() // an elided &T in a slice or map literal
			}
			fields, ok := t.Underlying().(*types.Struct)
			for i, e := range x.Elts {
				if kv, isKey := e.(*ast.KeyValueExpr); ok && isKey {
					record(s.object(kv.Key), kv.Pos(), kv.Value)
				} else if ok && i < fields.NumFields() {
					record(wiringOrigin(fields.Field(i)), e.Pos(), e)
				}
			}
		case *ast.BinaryExpr:
			if x.Op == token.EQL || x.Op == token.NEQ {
				for _, pair := range [][2]ast.Expr{{x.X, x.Y}, {x.Y, x.X}} {
					if id, ok := pair[1].(*ast.Ident); ok && id.Name == "nil" {
						s.guard(pair[0])
					}
				}
			}
		case *ast.IfStmt:
			ast.Inspect(x.Cond, func(c ast.Node) bool {
				if e, ok := c.(ast.Expr); ok {
					if o := s.object(e); o != nil && types.Identical(o.Type(), types.Typ[types.Bool]) {
						s.guard(e)
					}
				}
				return true
			})
		case *ast.CallExpr:
			s.calls = append(s.calls, x)
		}
		return true
	})
}

func (s *wiringScan) guard(e ast.Expr) {
	if o := s.object(e); o != nil {
		s.guards[o] = true
		if from := s.locals[o]; from != nil && s.object(from) != nil {
			s.guards[s.object(from)] = true
		}
	}
}

// reach returns every declaration within limit references of the start; a
// negative limit has no bound.
func (s *wiringScan) reach(limit int, start ...types.Object) map[types.Object]bool {
	seen := map[types.Object]bool{}
	for depth := 0; len(start) > 0 && (limit < 0 || depth <= limit); depth++ {
		var next []types.Object
		for _, o := range start {
			if n := s.nodes[o]; n != nil && !seen[o] {
				seen[o] = true
				next = slices.AppendSeq(next, maps.Keys(n.refs))
			}
		}
		start = next
	}
	return seen
}

// texts is every value a route argument can take: a constant, a sum, a local
// variable, or the variable of a loop over a literal. Where a value is only
// known up to some point, exact is false and the text is its known prefix.
func (s *wiringScan) texts(e ast.Expr) (out []string, exact bool) {
	e = ast.Unparen(e)
	if v := s.info.Types[e].Value; v != nil && v.Kind() == constant.String {
		return []string{constant.StringVal(v)}, true
	}
	switch e := e.(type) {
	case *ast.BinaryExpr:
		left, exact := s.texts(e.X)
		if !exact || e.Op != token.ADD {
			return left, false
		}
		right, exact := s.texts(e.Y)
		for _, l := range left {
			for _, r := range right {
				out = append(out, l+r)
			}
		}
		return out, exact
	case *ast.Ident:
		o := s.object(e)
		if from := s.locals[o]; from != nil {
			return s.texts(from)
		}
		exact = len(s.ranges[o]) > 0
		for _, element := range s.ranges[o] {
			values, ok := s.texts(element)
			out, exact = append(out, values...), exact && ok
		}
		if exact {
			return out, true
		}
	}
	return []string{""}, false
}

// wiringProblems checks production Go source (paths relative to edge/go, test
// files excluded) against wiringAllowlist.
func wiringProblems(files map[string][]byte, gapsClosed bool) []string {
	lists := wiringAllowlist
	s := &wiringScan{
		fset:     token.NewFileSet(),
		packages: map[string]*wiringPackage{},
		info: &types.Info{
			Types: map[ast.Expr]types.TypeAndValue{}, Defs: map[*ast.Ident]types.Object{}, Uses: map[*ast.Ident]types.Object{},
		},
		symbols: map[string]types.Object{}, exprs: map[types.Object]ast.Expr{}, inits: map[types.Object]ast.Expr{},
		nodes: map[types.Object]*wiringNode{}, funcs: map[string]types.Object{}, writes: map[types.Object][]wiringWrite{},
		guards: map[types.Object]bool{}, locals: map[types.Object]ast.Expr{}, ranges: map[types.Object][]ast.Expr{},
		unresolved: map[string]token.Pos{},
	}
	s.load(files)
	if s.symbols["backend.db"] == nil || len(s.entries) == 0 {
		return append(s.problems, "type backend or func main not found")
	}

	// One list per symbol, and no entry for a symbol that is gone.
	class := map[string]string{}
	for _, l := range []struct {
		name    string
		symbols []string
	}{
		{"mustAssign", lists.mustAssign},
		{"nilIsProduction", slices.Collect(maps.Keys(lists.nilIsProduction))},
		{"heldOff", slices.Collect(maps.Keys(lists.heldOff))},
		{"knownGap", slices.Collect(maps.Keys(lists.knownGap))},
		{"defaultInitialized", lists.defaultInitialized},
		{"initAssigned", lists.initAssigned},
		{"stateFields", lists.stateFields},
	} {
		for _, name := range l.symbols {
			if class[name] != "" {
				s.problem(token.NoPos, "%s: listed in both %s and %s", name, class[name], l.name)
			}
			class[name] = l.name
			if s.symbols[name] == nil && !strings.Contains(name, " /") {
				s.problem(token.NoPos, "%s: stale %s entry, no such symbol", name, l.name)
			}
		}
	}

	// Everything that can be a switch is on a list.
	for _, name := range slices.Sorted(maps.Keys(s.symbols)) {
		o := s.symbols[name].(*types.Var)
		if o.Name() == "_" || class[name] != "" {
			continue
		}
		parent, _, nested := strings.Cut(name, ".")
		if o.IsField() {
			_, isVar := s.symbols[strings.TrimSuffix(name, "."+o.Name())]
			if nested && parent == "backend" || isVar && s.isSwitch(o) {
				s.problem(o.Pos(), "%s: not classified", name)
			}
		} else if s.isSwitchVar(o) {
			s.problem(o.Pos(), "%s: not classified", name)
		}
	}

	live := s.reach(-1, s.entries...)
	roots := map[types.Object]bool{}
	for _, name := range lists.productionRoots {
		o := s.funcs[name]
		if o == nil {
			s.problem(token.NoPos, "%s: stale productionRoots entry, no such function", name)
		} else if !live[o] {
			s.problem(o.Pos(), "%s: production root is not reachable from main", name)
		}
		roots[o] = true
	}
	// assigned reports a write that gives the symbol a production value.
	assigned := func(o types.Object, where map[types.Object]bool) bool {
		return slices.ContainsFunc(s.writes[o], func(w wiringWrite) bool {
			return w.value != nil && !w.closure && !s.off(w.value) && where[w.node]
		})
	}
	// Forwarding a seam that is itself nil in production keeps it nil.
	seams := map[types.Object]bool{}
	for name := range lists.nilIsProduction {
		if o := s.symbols[name]; o != nil {
			seams[o] = true
		}
	}
	forwarded := map[types.Object]bool{}
	for _, writes := range s.writes {
		for _, w := range writes {
			if from := s.object(w.value); w.value != nil && seams[from] {
				forwarded[from] = true
			}
		}
	}
	for _, name := range slices.Sorted(maps.Keys(class)) {
		o := s.symbols[name]
		if o == nil {
			continue
		}
		init := s.inits[o]
		on := init != nil && !s.off(init)
		switch kind := class[name]; kind {
		case "mustAssign":
			if strings.HasPrefix(name, "backend.") {
				if !assigned(o, roots) {
					s.problem(o.Pos(), "%s: not assigned in a production root", name)
				}
			} else if !assigned(o, live) {
				s.problem(o.Pos(), "%s: not assigned in production", name)
			}
		case "nilIsProduction", "heldOff", "knownGap":
			if on {
				s.problem(o.Pos(), "%s: stale %s entry, initialized at its declaration", name, kind)
			}
			for _, w := range s.writes[o] {
				if kind == "nilIsProduction" && w.value != nil && seams[s.object(w.value)] {
					continue
				}
				s.problem(w.pos, "%s: stale %s entry, assigned in %s", name, kind, w.fn)
			}
			if pos, ok := s.unresolved[o.Name()]; ok && o.(*types.Var).IsField() {
				s.problem(pos, "%s: a field of this name is assigned on a value of unknown type", name)
			}
			if kind == "nilIsProduction" && !s.guards[o] && !forwarded[o] {
				s.problem(o.Pos(), "%s: no nil check selects the production path", name)
			}
		case "defaultInitialized":
			if !on {
				s.problem(o.Pos(), "%s: no production value at its declaration", name)
			}
			for _, w := range s.writes[o] {
				s.problem(w.pos, "%s: production default replaced in %s", name, w.fn)
			}
		case "initAssigned":
			if !assigned(o, live) {
				s.problem(o.Pos(), "%s: not assigned by an init function", name)
			}
		case "stateFields":
			if s.isSwitch(o) {
				s.problem(o.Pos(), "%s: a switch, not state", name)
			}
		}
	}

	s.checkInlineHolds(lists)
	s.checkHeldRoutes(lists)

	if gapsClosed {
		for _, name := range slices.Sorted(maps.Keys(lists.knownGap)) {
			s.problem(token.NoPos, "%s: known gap still open: %s", name, lists.knownGap[name])
		}
	}
	slices.Sort(s.problems)
	return slices.Compact(s.problems)
}

func (s *wiringScan) checkInlineHolds(lists wiringLists) {
	found := map[string]bool{}
	for _, call := range s.calls {
		callee, _ := s.object(call.Fun).(*types.Func)
		if callee == nil {
			continue
		}
		params := callee.Type().(*types.Signature).Params()
		for i, arg := range call.Args {
			if i >= params.Len() || !s.off(arg) {
				continue
			}
			name := params.At(i).Name()
			if !strings.HasSuffix(name, "Surface") && !strings.HasSuffix(name, "Enabled") && !strings.HasSuffix(name, "Gate") {
				continue
			}
			key := callee.Name() + "@" + path.Base(s.fset.Position(call.Pos()).Filename)
			found[key] = true
			if lists.inlineHolds[key] == "" {
				s.problem(call.Pos(), "%s: literal false for %s is not in inlineHolds", key, name)
			}
		}
	}
	for _, key := range slices.Sorted(maps.Keys(lists.inlineHolds)) {
		if !found[key] {
			s.problem(token.NoPos, "%s: stale inlineHolds entry, the held argument is gone", key)
		}
	}
}

// checkHeldRoutes requires the gate string within wiringGateDepth references
// of each handler, or of ServeHTTP for a gate in front of the route table.
func (s *wiringScan) checkHeldRoutes(lists wiringLists) {
	gated := func(gate string, start ...types.Object) bool {
		for o := range s.reach(wiringGateDepth, start...) {
			if slices.ContainsFunc(s.nodes[o].strings, func(text string) bool { return strings.Contains(text, gate) }) {
				return true
			}
		}
		return false
	}
	routes := map[string]int{}
	open := map[string]bool{}
	for _, call := range s.calls {
		callee := s.object(call.Fun)
		if callee == nil {
			continue
		}
		var pattern ast.Expr
		switch callee {
		case s.funcs["register"], s.funcs["registerWithCatch"]:
			pattern = call.Args[1]
		case s.funcs["split"]:
			pattern = call.Args[0] // the segments of a route table literal
		default:
			continue
		}
		if o := s.object(pattern); o != nil && o.Name() == "pattern" {
			continue // register and registerWithCatch pass theirs on
		}
		patterns, exact := s.texts(pattern)
		for prefix, gate := range lists.heldRoutePrefixes {
			for _, text := range patterns {
				text = strings.ToLower(text)
				held := strings.HasPrefix(text, prefix)
				switch {
				case callee == s.funcs["split"]:
					if held {
						s.problem(call.Pos(), "%s: held route outside register", text)
					}
					continue
				case !exact && (held || strings.HasPrefix(prefix, text)):
					s.problem(call.Pos(), "route under %q or not: this test cannot read the path", prefix)
					continue
				case !held:
					continue
				}
				routes[prefix]++
				var handler []types.Object
				ast.Inspect(call.Args[2], func(n ast.Node) bool {
					if e, ok := n.(ast.Expr); ok {
						handler = append(handler, s.object(e))
					}
					return true
				})
				if gated(gate, handler...) || gated(gate, s.funcs["backend.ServeHTTP"]) {
					continue
				}
				methods, _ := s.texts(call.Args[0])
				for _, method := range methods {
					key := method + " " + text
					open[key] = true
					if lists.knownGap[key] == "" {
						s.problem(call.Pos(), "%s: held route does not reach %q", key, gate)
					}
				}
			}
		}
	}
	for _, prefix := range slices.Sorted(maps.Keys(lists.heldRoutePrefixes)) {
		if routes[prefix] == 0 {
			s.problem(token.NoPos, "%s: stale heldRoutePrefixes entry, no such route", prefix)
		}
	}
	for _, key := range slices.Sorted(maps.Keys(lists.knownGap)) {
		if strings.Contains(key, " /") && !open[key] {
			s.problem(token.NoPos, "%s: stale knownGap entry, the route is gated or gone", key)
		}
	}
}

func TestProductionWiringAllowlist(t *testing.T) {
	if problems := wiringProblems(productionGo(t), os.Getenv("OSI_WIRING_GAPS_CLOSED") == "1"); len(problems) != 0 {
		t.Fatal(strings.Join(problems, "\n"))
	}
}

// Each mutation is source text only: none is compiled or run.
func TestProductionWiringRejectsMutations(t *testing.T) {
	files := productionGo(t)
	const (
		mainGo  = "cmd/osi-edge/main.go"
		stockGo = "cmd/osi-edge/stock_routes.go"
		httpGo  = "cmd/osi-edge/http.go"
		extraGo = "cmd/osi-edge/wiring_mutation.go"
	)
	edit := func(name, old, new string) map[string][]byte {
		if strings.Count(string(files[name]), old) != 1 {
			t.Fatalf("fixture anchor not found once in %s: %s", name, old)
		}
		out := maps.Clone(files)
		out[name] = []byte(strings.Replace(string(files[name]), old, new, 1))
		return out
	}
	extra := func(body string) map[string][]byte {
		out := maps.Clone(files)
		out[extraGo] = []byte("package main\n\n" + body)
		return out
	}
	const (
		sysfs   = "\tb.fan.sysfs = runtimeFanRoot(b.testHooks)\n"
		force   = "\tb.forceSync = &forceAdapter{transport: transport}\n"
		handler = "(b *backend, w http.ResponseWriter, r *http.Request, _ params, _ httpbody.Body) {}\n"
	)
	// Read from main.go: reboot_test.go forbids naming the executor here.
	_, reboot, _ := strings.Cut(string(files[mainGo]), "\tb.systemReboot = ")
	reboot, _, _ = strings.Cut(reboot, "\n")
	reboot = "\tb.systemReboot = " + reboot + "\n"
	for _, c := range []struct {
		name  string
		files map[string][]byte
		want  []string
	}{
		{"binding_removed", edit(mainGo, reboot, ""), []string{"backend.systemReboot: not assigned in a production root"}},
		{"binding_nil", edit(mainGo, reboot, "\tb.systemReboot = nil\n"), []string{"backend.systemReboot: not assigned in a production root"}},
		{"binding_in_unused_closure", edit(mainGo, reboot, "\t_ = func() {\n"+reboot+"\t}\n"), []string{"backend.systemReboot: not assigned in a production root"}},
		{"struct_value_binding_removed", edit(mainGo, sysfs, ""), []string{"backend.fan: not assigned in a production root"}},
		// b.forceSync.life = ctx in runActive does not replace the adapter.
		{"pointer_binding_removed", edit("cmd/osi-edge/account_production.go", force, ""), []string{"backend.forceSync: not assigned in a production root"}},
		{"gate_removed", edit(stockGo, "\tb.watermarkWrites = true\n", ""), []string{"backend.watermarkWrites: not assigned in a production root"}},
		{"gate_false", edit(stockGo, "\tb.watermarkWrites = true\n", "\tb.watermarkWrites = false\n"), []string{"backend.watermarkWrites: not assigned in a production root"}},
		{"root_not_called", edit(mainGo, "\twireStockRoutes(b)\n", ""), []string{"wireStockRoutes: production root is not reachable from main"}},
		{"new_unclassified_field", edit(httpGo, "type backend struct {\n", "type backend struct {\n\tfoo http.RoundTripper\n"), []string{"backend.foo: not classified"}},
		{"listed_field_removed", edit(httpGo, "\tfieldTestCSV     bool\n", ""), []string{"backend.fieldTestCSV: stale heldOff entry, no such symbol"}},
		{"seam_assigned_in_route", extra("func (b *backend) bypass() {\n\tb.recordValve = func(string, string, []planPush) error { return nil }\n}\n"), []string{"backend.recordValve: stale nilIsProduction entry, assigned in backend.bypass (" + extraGo + ":4)"}},
		{"seam_in_literal", extra("func bypass() *sdi12Ingest {\n\treturn &sdi12Ingest{now: time.Now}\n}\n"), []string{"sdi12Ingest.now: stale nilIsProduction entry, assigned in bypass"}},
		{"seam_by_address", extra("func (b *backend) bypass() {\n\tp := &b.calendarClock\n\t*p = systemLoopClock{}\n}\n"), []string{"backend.calendarClock: stale nilIsProduction entry, assigned in backend.bypass"}},
		{"seam_guard_removed", edit("cmd/osi-edge/fan.go", "f.write != nil", "true"), []string{"fanControl.write: no nil check selects the production path"}},
		{"strict_mode_on", edit("cmd/osi-edge/calendar_loop.go", "var calendarLoopStrict = false", "var calendarLoopStrict = true"), []string{"calendarLoopStrict: stale nilIsProduction entry, initialized at its declaration"}},
		{"hold_lifted", edit(mainGo, reboot, reboot+"\tb.fieldTestCSV = true\n"), []string{"backend.fieldTestCSV: stale heldOff entry, assigned in runActive"}},
		{"var_gap_closed", edit("cmd/osi-edge/provision_production.go", "var productionImportTenant provision.ImportTenantLookup", "var productionImportTenant provision.ImportTenantLookup = savedTenant"), []string{"productionImportTenant: stale knownGap entry, initialized at its declaration"}},
		{"new_nil_package_var", extra("var orphanHook func()\n"), []string{"orphanHook: not classified"}},
		{"new_nil_transport_var", extra("import \"net/http\"\n\nvar orphanTransport http.RoundTripper\n"), []string{"orphanTransport: not classified"}},
		{"new_default_package_var", extra("import \"os\"\n\nvar orphanExit = os.Exit\n"), []string{"orphanExit: not classified"}},
		{"default_removed", edit("cmd/osi-edge/farm_boot.go", "var productionFarmBoot farmBootProvider = productionFarmBootInput", "var productionFarmBoot farmBootProvider"), []string{"productionFarmBoot: no production value at its declaration"}},
		{"init_binding_removed", edit("cmd/osi-edge/main.go", "\tvalveUplink.name, valveUplink.fn = name, fn\n", ""), []string{"valveUplink.fn: not assigned by an init function"}},
		{"journal_writes_opened", edit("cmd/osi-edge/journal_write.go", "b.serveJournalWrite(w, r, p, body, false)", "b.serveJournalWrite(w, r, p, body, true)"), []string{"serveJournalWrite@journal_write.go: stale inlineHolds entry"}},
		{"new_inline_hold", extra("func bypass() { mode(false) }\n\nfunc mode(newSurface bool) {}\n"), []string{"mode@wiring_mutation.go: literal false for newSurface is not in inlineHolds"}},
		{"new_ungated_journal_route", extra("func init() {\n\tfor _, name := range []string{\"notes\"} {\n\t\tregister(\"GET\", \"/api/journal/\"+name, bypass)\n\t}\n}\n\nfunc bypass" + handler), []string{`GET /api/journal/notes: held route does not reach "journal_module_disabled"`}},
		{"unreadable_journal_route", extra("func init() { register(\"GET\", \"/api/\"+bypassName(), bypass) }\n\nfunc bypass" + handler), []string{`route under "/api/journal/" or not: this test cannot read the path`}},
		{"journal_route_table", extra("var bypassRoutes = []route{{method: \"GET\", segments: split(\"/api/journal/notes\")}}\n"), []string{"/api/journal/notes: held route outside register"}},
	} {
		t.Run("rejects/"+c.name, func(t *testing.T) {
			t.Parallel()
			problems := strings.Join(wiringProblems(c.files, false), "\n")
			for _, want := range c.want {
				if !strings.Contains(problems, want) {
					t.Errorf("want a problem containing %q, got:\n%s", want, problems)
				}
			}
			if strings.Contains(problems, "parse: ") {
				t.Errorf("the mutation does not parse:\n%s", problems)
			}
		})
	}
	t.Run("rejects/gaps_closed_mode_fails_when_nonempty", func(t *testing.T) {
		t.Parallel()
		problems := wiringProblems(files, true)
		if len(problems) != len(wiringAllowlist.knownGap) {
			t.Fatalf("%d problems, want one per known gap (%d):\n%s", len(problems), len(wiringAllowlist.knownGap), strings.Join(problems, "\n"))
		}
		for name := range wiringAllowlist.knownGap {
			if !slices.ContainsFunc(problems, func(p string) bool { return strings.HasPrefix(p, name+": known gap still open") }) {
				t.Errorf("%s: not reported", name)
			}
		}
	})
}
