package main

// The static half of the held-state proof (item 14b): what the code behind a
// GET or HEAD route can reach. It reads the stock source with the scanner of
// wiring_test.go, so nothing here is run.

import (
	"go/ast"
	"go/constant"
	"go/token"
	"go/types"
	"maps"
	"net/http"
	"regexp"
	"slices"
	"strings"
)

// heldReach follows every reference from a function, not only its calls, so a
// function that is stored, passed on or deferred is followed too. A reference
// to a field or variable leads to every value stock code gives it, and one to
// an interface method, or to a name whose type is not known, to every method
// of that name. The only paths it leaves out are branches that the request
// method (or a condition in heldGetFalse) rules out.
type heldReach struct {
	*wiringScan
	method  string
	decls   map[types.Object]*ast.FuncDecl
	names   map[types.Object]string
	methods map[string][]types.Object // every method of the module, by name
	memo    map[types.Object]*heldNode
}

type heldNode struct {
	refs    map[types.Object]bool
	effects map[string]bool
}

// heldGetFalse names conditions a GET cannot meet although they do not name
// the method. TestImportHeldGetRoutesNoSideEffects checks each of them.
var heldGetFalse = map[string][]string{
	// The route table has these paths for POST only.
	"backend.valveSchedules":  {`path[2] == "plan/resend"`},
	"backend.policyOperation": {`match[1] == "pause"`, `match[1] == "retry-valve"`},
}

// heldEffectSelectors are functions and types of other packages that start a
// process, a job or a connection, or write a file.
var heldEffectSelectors = map[string]string{
	"exec.Command": "process", "exec.CommandContext": "process", "syscall.Exec": "process", "syscall.ForkExec": "process", "os.StartProcess": "process",
	"time.AfterFunc": "job", "time.NewTicker": "job", "time.Tick": "job",
	"net.Dial": "network", "net.DialTimeout": "network", "net.Dialer": "network", "net.Listen": "network", "net.ListenPacket": "network", "tls.Dial": "network", "tls.Dialer": "network",
	"http.Get": "network", "http.Post": "network", "http.PostForm": "network", "http.Head": "network", "http.Client": "network",
	"http.DefaultClient": "network", "http.DefaultTransport": "network", "http.Transport": "network",
	"grpc.Dial": "network", "grpc.NewClient": "network", "grpc.DialContext": "network",
	"os.WriteFile": "file", "os.Create": "file", "os.CreateTemp": "file", "os.OpenFile": "file", "os.Rename": "file", "os.Remove": "file", "os.RemoveAll": "file",
	"os.Mkdir": "file", "os.MkdirAll": "file", "os.MkdirTemp": "file", "os.Symlink": "file", "os.Link": "file", "os.Truncate": "file",
}

var (
	heldRadioWrite = regexp.MustCompile(`^(Enqueue|Flush|Create|Update|Delete|Activate|Deactivate|Add|Remove|Import)\w*Request$`)
	heldSQLWrite   = regexp.MustCompile(`(?i)\b(INSERT\s+(OR\s+\w+\s+)?INTO|REPLACE\s+INTO|UPDATE\s+(OR\s+\w+\s+)?\w+\s+SET|DELETE\s+FROM)\s*(\w*)`)
)

func newHeldReach(s *wiringScan, method string) *heldReach {
	h := &heldReach{wiringScan: s, method: method, decls: map[types.Object]*ast.FuncDecl{}, names: map[types.Object]string{},
		methods: map[string][]types.Object{}, memo: map[types.Object]*heldNode{}}
	for dir, p := range s.packages {
		for _, f := range p.files {
			for _, d := range f.Decls {
				if d, ok := d.(*ast.FuncDecl); ok {
					o := s.info.Defs[d.Name]
					h.decls[o] = d
					h.names[o] = wiringFuncName(d)
					if dir != wiringMain {
						h.names[o] = p.types.Name() + "." + h.names[o]
					}
					if d.Recv != nil {
						h.methods[d.Name.Name] = append(h.methods[d.Name.Name], o)
					}
				}
			}
		}
	}
	return h
}

// effects maps each effect that start can reach to a call chain.
func (h *heldReach) effects(start ast.Expr) map[string]string {
	first := &heldNode{refs: map[types.Object]bool{}, effects: map[string]bool{}}
	(&heldWalk{h: h, node: first}).all(start)
	out, seen := map[string]string{}, map[types.Object]bool{}
	type step struct {
		o     types.Object
		chain string
	}
	var queue []step
	add := func(n *heldNode, chain string) {
		for _, effect := range slices.Sorted(maps.Keys(n.effects)) {
			if out[effect] == "" {
				out[effect] = chain
			}
		}
		for _, o := range slices.SortedFunc(maps.Keys(n.refs), func(a, b types.Object) int { return int(a.Pos() - b.Pos()) }) {
			if !seen[o] {
				seen[o] = true
				queue = append(queue, step{o, chain})
			}
		}
	}
	add(first, "route")
	for len(queue) > 0 {
		next := queue[0]
		queue = queue[1:]
		name := h.names[next.o]
		if name == "" {
			name = next.o.Name()
		}
		add(h.visit(next.o), next.chain+" > "+name)
	}
	return out
}

func (h *heldReach) visit(o types.Object) *heldNode {
	if n := h.memo[o]; n != nil {
		return n
	}
	n := &heldNode{refs: map[types.Object]bool{}, effects: map[string]bool{}}
	h.memo[o] = n
	if d := h.decls[o]; d != nil {
		if d.Body != nil {
			w := &heldWalk{h: h, node: n, name: h.names[o], known: map[types.Object]bool{}}
			for _, param := range d.Type.Params.List {
				if text := types.ExprString(param.Type); text == "*http.Request" {
					for _, id := range param.Names {
						w.request = h.info.Defs[id]
					}
				}
			}
			w.block(d.Body.List)
		}
		return n
	}
	switch o := o.(type) {
	case *types.Var:
		w := &heldWalk{h: h, node: n}
		if init := h.inits[o]; init != nil {
			w.all(init)
		}
		// A struct value or a collection is read as a whole; what matters is a
		// value that can be called.
		if h.isSwitch(o) {
			for _, write := range h.writes[o] {
				if write.value != nil {
					w.all(write.value)
				}
			}
		}
	case *types.Func: // an interface method
		for _, m := range h.methods[o.Name()] {
			n.refs[m] = true
		}
	}
	return n
}

// heldWalk collects what one function refers to, leaving out the branches
// that h.method rules out.
type heldWalk struct {
	h       *heldReach
	node    *heldNode
	name    string
	request types.Object          // the *http.Request parameter
	known   map[types.Object]bool // local variables that depend on the method only
	key     *ast.Ident            // of the "key: value" pair entered last
}

// block reports whether it always returns.
func (w *heldWalk) block(list []ast.Stmt) bool {
	for _, s := range list {
		if w.stmt(s) {
			return true
		}
	}
	return false
}

func (w *heldWalk) stmt(s ast.Stmt) bool {
	switch s := s.(type) {
	case *ast.ReturnStmt:
		w.all(s)
		return true
	case *ast.BlockStmt:
		return w.block(s.List)
	case *ast.AssignStmt:
		w.all(s)
		if s.Tok == token.DEFINE && len(s.Lhs) == len(s.Rhs) {
			for i, target := range s.Lhs {
				o := w.h.object(target)
				value, known := w.eval(s.Rhs[i])
				if known && o != nil && len(w.h.writes[o]) == 0 { // never assigned again
					w.known[o] = value
				}
			}
		}
	case *ast.IfStmt:
		if s.Init != nil {
			w.stmt(s.Init)
		}
		w.all(s.Cond)
		value, known := w.eval(s.Cond)
		if known && value {
			return w.block(s.Body.List)
		}
		taken := !known && w.block(s.Body.List)
		if s.Else == nil {
			return false
		}
		otherwise := w.stmt(s.Else)
		return otherwise && (known || taken)
	case *ast.SwitchStmt:
		if s.Init != nil {
			w.stmt(s.Init)
		}
		if s.Tag != nil {
			w.all(s.Tag)
		}
		if s.Tag == nil || !w.isMethod(s.Tag) {
			for _, c := range s.Body.List {
				c := c.(*ast.CaseClause)
				ruledOut := len(c.List) > 0
				for _, e := range c.List {
					w.all(e)
					ruledOut = ruledOut && s.Tag != nil && w.ruledOut(types.ExprString(s.Tag)+" == "+types.ExprString(e))
				}
				if !ruledOut {
					w.block(c.Body)
				}
			}
			return false
		}
		var fallback *ast.CaseClause
		for _, c := range s.Body.List {
			c := c.(*ast.CaseClause)
			if c.List == nil {
				fallback = c
			}
			for _, e := range c.List {
				if text, ok := w.text(e); !ok || text == w.h.method {
					w.all(c)
					if ok {
						return false
					}
				}
			}
		}
		if fallback != nil {
			w.all(fallback)
		}
	default:
		// A nested block of a switch without a tag, a loop or a select.
		w.nested(s)
	}
	return false
}

// nested walks the statements inside s one by one, so that their own branches
// on the method count, and everything else whole.
func (w *heldWalk) nested(s ast.Node) {
	ast.Inspect(s, func(n ast.Node) bool {
		if n == s {
			w.note(n)
			return true
		}
		if inner, ok := n.(ast.Stmt); ok {
			w.stmt(inner)
			return false
		}
		w.note(n)
		return true
	})
}

func (w *heldWalk) ruledOut(condition string) bool {
	return w.h.method != http.MethodPost && slices.Contains(heldGetFalse[w.name], condition)
}

// eval decides a condition from the request method alone.
func (w *heldWalk) eval(e ast.Expr) (value, known bool) {
	e = ast.Unparen(e)
	if w.ruledOut(types.ExprString(e)) {
		return false, true
	}
	switch e := e.(type) {
	case *ast.Ident:
		value, known = w.known[w.h.object(e)]
	case *ast.UnaryExpr:
		if e.Op == token.NOT {
			value, known = w.eval(e.X)
			value = !value
		}
	case *ast.BinaryExpr:
		switch e.Op {
		case token.LAND, token.LOR:
			stop := e.Op == token.LOR
			x, knownX := w.eval(e.X)
			y, knownY := w.eval(e.Y)
			if knownX && x == stop || knownY && y == stop {
				return stop, true
			}
			return !stop, knownX && knownY
		case token.EQL, token.NEQ:
			for _, pair := range [][2]ast.Expr{{e.X, e.Y}, {e.Y, e.X}} {
				if text, ok := w.text(pair[1]); ok && w.isMethod(pair[0]) {
					return (text == w.h.method) == (e.Op == token.EQL), true
				}
			}
		}
	}
	return value, known
}

func (w *heldWalk) isMethod(e ast.Expr) bool {
	sel, ok := ast.Unparen(e).(*ast.SelectorExpr)
	return ok && sel.Sel.Name == "Method" && w.request != nil && w.h.object(sel.X) == w.request
}

func (w *heldWalk) text(e ast.Expr) (string, bool) {
	if v := w.h.info.Types[e].Value; v != nil && v.Kind() == constant.String {
		return constant.StringVal(v), true
	}
	text, ok := map[string]string{"http.MethodGet": http.MethodGet, "http.MethodHead": http.MethodHead, "http.MethodPost": http.MethodPost,
		"http.MethodPut": http.MethodPut, "http.MethodDelete": http.MethodDelete, "http.MethodPatch": http.MethodPatch,
		"http.MethodOptions": http.MethodOptions}[types.ExprString(e)]
	return text, ok
}

func (w *heldWalk) all(root ast.Node) {
	ast.Inspect(root, func(n ast.Node) bool {
		if n != nil {
			w.note(n)
		}
		return true
	})
}

func (w *heldWalk) note(n ast.Node) {
	effect := func(kind, what string) { w.node.effects[kind+": "+what] = true }
	switch n := n.(type) {
	case *ast.GoStmt:
		effect("job", "go statement in "+w.name)
	case *ast.BasicLit:
		if v := w.h.info.Types[n].Value; v != nil && v.Kind() == constant.String {
			for _, m := range heldSQLWrite.FindAllStringSubmatch(constant.StringVal(v), -1) {
				effect("sql", strings.Join(strings.Fields(m[0]), " "))
			}
		}
	case *ast.KeyValueExpr:
		w.key, _ = n.Key.(*ast.Ident)
	case *ast.Ident:
		o := wiringOrigin(w.h.info.Uses[n])
		if v, ok := o.(*types.Var); ok && v.IsField() && w.key == n {
			return // "field: value" writes the field; the value is walked
		}
		if o != nil {
			w.node.refs[o] = true
		}
	case *ast.SelectorExpr:
		if id, ok := n.X.(*ast.Ident); ok {
			if _, ok := w.h.info.Uses[id].(*types.PkgName); ok {
				text := id.Name + "." + n.Sel.Name
				if kind := heldEffectSelectors[text]; kind != "" {
					effect(kind, text)
				}
				if id.Name == "api" && heldRadioWrite.MatchString(n.Sel.Name) {
					effect("chirpstack", n.Sel.Name)
				}
				return
			}
		}
		switch n.Sel.Name {
		case "Publish", "PublishAwait":
			effect("mqtt", n.Sel.Name)
		case "RoundTrip":
			effect("network", "RoundTrip in "+w.name)
		case "systemReboot":
			effect("process", "reboot")
		}
		if w.h.info.Uses[n.Sel] == nil {
			for _, m := range w.h.methods[n.Sel.Name] {
				w.node.refs[m] = true
			}
		}
	}
}

// heldRoute is one registration in the source: a register call, or a table of
// routes that is opened with a backend field.
type heldRoute struct {
	methods, patterns []string // of a register call
	table             string   // name of the table variable
	handler           ast.Expr // for a table its whole value
}

func (h *heldReach) registrations() (out []heldRoute) {
	for _, c := range h.calls {
		o := h.object(c.Fun)
		if o == nil || o != h.funcs["register"] && o != h.funcs["registerWithCatch"] || len(c.Args) < 3 {
			continue
		}
		methods, exact := h.texts(c.Args[0])
		patterns, exactPattern := h.texts(c.Args[1])
		if !exact || !exactPattern { // the call inside register itself
			methods, patterns = nil, nil
		}
		out = append(out, heldRoute{methods: methods, patterns: patterns, handler: c.Args[2]})
	}
	for o, init := range h.inits {
		if o.Parent() == h.packages[wiringMain].types.Scope() && strings.HasSuffix(o.Name(), "Routes") {
			out = append(out, heldRoute{table: o.Name(), handler: init})
		}
	}
	return out
}
