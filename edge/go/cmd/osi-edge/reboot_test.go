package main

// The reboot executor's guards. Every run below is a counter: no test here
// or anywhere else can reach runRebootBinary, because deviceReboot is nil in
// a Go test binary and the static test keeps every other path to the
// binary out of the tests.

import (
	"errors"
	"fmt"
	"go/scanner"
	"go/token"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
)

func TestRebootExecutorDisabledInTests(t *testing.T) {
	for _, hooks := range []bool{false, true} {
		for _, root := range []string{"", t.TempDir()} {
			t.Setenv("OSI_EDGE_DATA_ROOT", root)
			if deviceReboot(hooks) != nil {
				t.Fatal("executor built in a Go test binary", hooks, root)
			}
		}
	}
}

// openWrt is a guard that allows a reboot; each case removes one condition.
func openWrt(env map[string]string, release bool) rebootGuard {
	return rebootGuard{
		inTest: func() bool { return false },
		getenv: func(k string) string { return env[k] },
		stat: func(string) (os.FileInfo, error) {
			if release {
				return nil, nil
			}
			return nil, fs.ErrNotExist
		},
	}
}

func TestRebootExecutorGuards(t *testing.T) {
	runs := 0
	run := func() error { runs++; return nil }
	inTest := openWrt(nil, true)
	inTest.inTest = func() bool { return true }
	hooks := openWrt(nil, true)
	hooks.testHooks = true
	for name, g := range map[string]rebootGuard{
		"go test":     inTest,
		"test hooks":  hooks,
		"data root":   openWrt(map[string]string{"OSI_EDGE_DATA_ROOT": "/tmp/image"}, true),
		"off OpenWrt": openWrt(nil, false),
	} {
		if guardedReboot(g, run) != nil {
			t.Fatal("executor built under", name)
		}
	}
	if runs != 0 {
		t.Fatal(runs)
	}

	// Built where allowed, the action checks again when it fires.
	env := map[string]string{}
	release := true
	g := openWrt(env, true)
	g.stat = func(string) (os.FileInfo, error) {
		if release {
			return nil, nil
		}
		return nil, fs.ErrNotExist
	}
	action := guardedReboot(g, run)
	if action == nil {
		t.Fatal("no executor where allowed")
	}
	env["OSI_EDGE_DATA_ROOT"] = "/tmp/image"
	action()
	delete(env, "OSI_EDGE_DATA_ROOT")
	release = false
	action()
	if runs != 0 {
		t.Fatal("ran after its guard closed", runs)
	}
	release = true
	action()
	if runs != 1 {
		t.Fatal(runs)
	}
	failing := guardedReboot(openWrt(nil, true), func() error { return errors.New("synthetic") })
	failing() // logged, no panic
}

// rebootSiteProblems is the static single-site rule over production Go
// source (paths relative to edge/go, test files excluded), read as tokens so
// comments never count. The executor field is declared once (http.go), bound
// once (runActive: b.systemReboot = deviceReboot(b.testHooks)), armed once
// (scheduleReboot: time.AfterFunc(rebootDelay, b.systemReboot), with
// rebootDelay 3 s) and otherwise only compared with nil. The binary, its
// runner and the guard stay in reboot.go; no package names a reboot
// command or the reboot system call. The one exception is the route path
// "/api/system/reboot", which the command pattern also matches: allowed once,
// in system_reboot_download.go, as the path of its route registration.
func rebootSiteProblems(files map[string][]byte) []string {
	const (
		reboot    = "cmd/osi-edge/reboot.go"
		main      = "cmd/osi-edge/main.go"
		field     = "cmd/osi-edge/http.go"
		routeFile = "cmd/osi-edge/system_reboot_download.go"
	)
	bind := "b . systemReboot = deviceReboot ( b . testHooks )"
	arm := "time . AfterFunc ( rebootDelay , b . systemReboot )"
	// Each allowed form: file ("" for any file of package main), exact count
	// (-1 for any). Every occurrence of a watched name must sit in one.
	type form struct {
		file, text string
		count      int
	}
	watched := map[string][]form{
		"systemReboot":    {{field, "systemReboot func ( )", 1}, {main, bind, 1}, {reboot, arm, 1}, {"", "b . systemReboot == nil", -1}, {"", "b . systemReboot != nil", -1}},
		"deviceReboot":    {{reboot, "func deviceReboot (", 1}, {main, bind, 1}},
		"rebootDelay":     {{reboot, "const rebootDelay = 3 * time . Second", 1}, {reboot, arm, 1}},
		"guardedReboot":   {{reboot, "guardedReboot", -1}},
		"runRebootBinary": {{reboot, "runRebootBinary", -1}},
		"rebootBinary":    {{reboot, `const rebootBinary = "/sbin/reboot"`, 1}, {reboot, "exec . Command ( rebootBinary )", 1}},
		"rebootGuard":     {{reboot, "rebootGuard", -1}},
	}
	command := regexp.MustCompile(`^\s*(\S*/)?reboot(\s+-\S+)*\s*$|/sbin/reboot|\breboot\s*(-f\b|;|&|\|)`)
	var problems []string
	binary := 0    // the one "/sbin/reboot", in rebootBinary's declaration
	routePath := 0 // the one "/api/system/reboot", in its route registration
	registration := []string{"register", "(", `"POST"`, ","}
	texts := map[string]string{}
	occurrences := map[string]int{}
	names := slices.Sorted(maps.Keys(files))
	for _, name := range names {
		src := files[name]
		var sc scanner.Scanner
		fset := token.NewFileSet()
		sc.Init(fset.AddFile(name, -1, len(src)), src, nil, 0)
		var parts []string
		prev := ""
		for {
			pos, tok, lit := sc.Scan()
			if tok == token.EOF {
				break
			}
			text := lit
			if text == "" || tok == token.SEMICOLON {
				text = tok.String()
			}
			line := fset.Position(pos).Line
			switch {
			case tok == token.IDENT && watched[lit] != nil:
				occurrences[name+"\x00"+lit]++
			case tok == token.IDENT && (lit == "Reboot" && (prev == "syscall ." || prev == "unix .") || strings.HasPrefix(lit, "LINUX_REBOOT")):
				problems = append(problems, fmt.Sprintf("%s:%d: reboot system call %s", name, line, lit))
			case tok == token.STRING:
				if v, err := strconv.Unquote(lit); err == nil && command.MatchString(v) {
					if name == reboot && lit == `"/sbin/reboot"` && binary == 0 {
						binary++
						break
					}
					if name == routeFile && lit == `"/api/system/reboot"` && routePath == 0 && len(parts) >= len(registration) &&
						slices.Equal(parts[len(parts)-len(registration):], registration) {
						routePath++
						break
					}
					problems = append(problems, fmt.Sprintf("%s:%d: reboot command literal %s", name, line, lit))
				}
			}
			if len(parts) > 0 {
				prev = parts[len(parts)-1] + " " + text
			}
			parts = append(parts, text)
		}
		texts[name] = " " + strings.Join(parts, " ") + " "
	}
	for _, ident := range slices.Sorted(maps.Keys(watched)) {
		for _, name := range names {
			n := occurrences[name+"\x00"+ident]
			if n == 0 {
				continue
			}
			covered := 0
			for _, f := range watched[ident] {
				if f.file != "" && f.file != name || f.file == "" && !strings.HasPrefix(name, "cmd/osi-edge/") {
					continue
				}
				c := strings.Count(texts[name], " "+f.text+" ")
				if f.count >= 0 && c != f.count {
					problems = append(problems, fmt.Sprintf("%s: %q occurs %d times, want %d", name, f.text, c, f.count))
				}
				covered += c * strings.Count(" "+f.text+" ", " "+ident+" ")
			}
			if covered != n {
				problems = append(problems, fmt.Sprintf("%s: %d use(s) of %s outside its allowed forms", name, n-covered, ident))
			}
		}
		for _, f := range watched[ident] {
			if f.file != "" && f.count > 0 && occurrences[f.file+"\x00"+ident] == 0 {
				problems = append(problems, fmt.Sprintf("%s: %q missing", f.file, f.text))
			}
		}
	}
	return problems
}

// productionGo reads every non-test Go file under edge/go, internal packages
// included, keyed by its path relative to edge/go.
func productionGo(t *testing.T) map[string][]byte {
	t.Helper()
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	files := map[string][]byte{}
	err = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() && (d.Name() == "testdata" || d.Name() == "vendor") {
			return filepath.SkipDir
		}
		if d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		files[filepath.ToSlash(rel)], err = os.ReadFile(path)
		return err
	})
	if err != nil || files["cmd/osi-edge/reboot.go"] == nil || !slices.ContainsFunc(slices.Collect(maps.Keys(files)), func(k string) bool { return strings.HasPrefix(k, "internal/") }) {
		t.Fatal("production Go not found", err)
	}
	return files
}

// The single reboot site, on this tree and against each bypass. The bypasses
// are source text only: none is compiled or run.
func TestRebootExecutorSingleSite(t *testing.T) {
	files := productionGo(t)
	if problems := rebootSiteProblems(files); len(problems) != 0 {
		t.Fatal(strings.Join(problems, "\n"))
	}
	// Tests in this package never build the production executor or reach
	// the binary; only this file names them, for the fixtures below.
	tests, err := filepath.Glob("*_test.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range tests {
		body, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		text := string(body)
		if name != "reboot_test.go" && (strings.Contains(text, "/sbin/reboot") || strings.Contains(text, "rebootBinary") || strings.Contains(text, "runRebootBinary") || strings.Contains(text, "deviceReboot")) {
			t.Fatal(name, "reaches the reboot executor or binary")
		}
	}
	extra := func(path, body string) map[string][]byte {
		out := maps.Clone(files)
		out[path] = []byte(body)
		return out
	}
	edit := func(path, old, new string) map[string][]byte {
		out := maps.Clone(files)
		if !strings.Contains(string(out[path]), old) {
			t.Fatal("fixture anchor missing", path, old)
		}
		out[path] = []byte(strings.Replace(string(out[path]), old, new, 1))
		return out
	}
	const pkg = "package main\n\nfunc (b *backend) bypass() {\n"
	for _, c := range []struct {
		name  string
		files map[string][]byte
		want  string
	}{
		{"direct_call", extra("cmd/osi-edge/bypass.go", pkg+"\tb.systemReboot()\n}\n"), "systemReboot outside its allowed forms"},
		{"goroutine", extra("cmd/osi-edge/bypass.go", pkg+"\tgo b.systemReboot()\n}\n"), "systemReboot outside its allowed forms"},
		{"alias", extra("cmd/osi-edge/bypass.go", pkg+"\tf := b.systemReboot\n\ttime.AfterFunc(time.Second, f)\n}\n"), "systemReboot outside its allowed forms"},
		{"other_receiver", extra("cmd/osi-edge/bypass.go", "package main\n\nfunc (s *backend) bypass() {\n\ttime.AfterFunc(rebootDelay, s.systemReboot)\n}\n"), "systemReboot outside its allowed forms"},
		{"changed_delay", edit("cmd/osi-edge/reboot.go", "time.AfterFunc(rebootDelay, b.systemReboot)", "time.AfterFunc(0, b.systemReboot)"), "systemReboot outside its allowed forms"},
		{"changed_constant", edit("cmd/osi-edge/reboot.go", "const rebootDelay = 3 * time.Second", "const rebootDelay = 0 * time.Second"), "rebootDelay outside its allowed forms"},
		{"second_arm", edit("cmd/osi-edge/reboot.go", "\treturn true\n}", "\ttime.AfterFunc(rebootDelay, b.systemReboot)\n\treturn true\n}"), "occurs 2 times, want 1"},
		{"extra_binding", extra("cmd/osi-edge/bypass.go", pkg+"\tb.systemReboot = func() {}\n}\n"), "systemReboot outside its allowed forms"},
		{"struct_binding", extra("cmd/osi-edge/bypass.go", pkg+"\t_ = &backend{systemReboot: deviceReboot(false)}\n}\n"), "outside its allowed forms"},
		{"bare_executor", extra("cmd/osi-edge/bypass.go", pkg+"\tmk := deviceReboot\n\tmk(false)()\n}\n"), "deviceReboot outside its allowed forms"},
		{"guard_reuse", extra("cmd/osi-edge/bypass.go", pkg+"\tguardedReboot(rebootGuard{}, runRebootBinary)()\n}\n"), "guardedReboot outside its allowed forms"},
		{"binding_moved", edit("cmd/osi-edge/main.go", "b.systemReboot = deviceReboot(b.testHooks)", "b.systemReboot = nil"), "missing"},
		{"bare_command", extra("internal/bypass/bypass.go", "package bypass\n\nimport \"os/exec\"\n\nfunc Run() error { return exec.Command(\"reboot\").Run() }\n"), "reboot command literal"},
		{"absolute_binary", extra("internal/bypass/bypass.go", "package bypass\n\nimport \"os/exec\"\n\nfunc Run() error { return exec.Command(\"/sbin/reboot\", \"-f\").Run() }\n"), "reboot command literal"},
		{"second_literal", edit("cmd/osi-edge/reboot.go", "return exec.Command(rebootBinary).Run()", "return exec.Command(\"/sbin/reboot\").Run()"), "reboot command literal"},
		{"route_path_elsewhere", extra("cmd/osi-edge/bypass.go", "package main\n\nfunc init() {\n\tregister(\"POST\", \"/api/system/reboot\", (*backend).postSystemReboot)\n}\n"), `cmd/osi-edge/bypass.go:4: reboot command literal "/api/system/reboot"`},
		{"shell", extra("cmd/osi-edge/bypass.go", pkg+"\t_ = exec.Command(\"sh\", \"-c\", \"sync; reboot -f\")\n}\n"), "reboot command literal"},
		{"system_call", extra("internal/bypass/bypass.go", "package bypass\n\nimport \"syscall\"\n\nfunc Run() error { return syscall.Reboot(syscall.LINUX_REBOOT_CMD_RESTART) }\n"), "reboot system call"},
	} {
		t.Run("rejects/"+c.name, func(t *testing.T) {
			problems := strings.Join(rebootSiteProblems(c.files), "\n")
			if !strings.Contains(problems, c.want) {
				t.Fatalf("want a problem containing %q, got:\n%s", c.want, problems)
			}
		})
	}
}
