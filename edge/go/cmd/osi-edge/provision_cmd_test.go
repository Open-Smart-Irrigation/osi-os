package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"osi-edge/internal/provision"
)

// dispatchCalls counts which handler dispatch started. Every handler is a
// fake: no test starts the runtime, reads the environment file or opens a DB.
type dispatchCalls struct {
	runtime, tls, provision int
}

func (c *dispatchCalls) handlers(runtimeCode, tlsCode, provisionCode int) dispatchHandlers {
	return dispatchHandlers{
		runtime:   func() int { c.runtime++; return runtimeCode },
		tls:       func() int { c.tls++; return tlsCode },
		provision: func() int { c.provision++; return provisionCode },
	}
}

func TestDispatchTopLevelAndTLSCheck(t *testing.T) {
	t.Run("no arguments starts the runtime", func(t *testing.T) {
		var calls dispatchCalls
		var errOut bytes.Buffer
		if code := dispatch(nil, &errOut, calls.handlers(7, 8, 9)); code != 7 {
			t.Fatalf("exit = %d, want the runtime's 7", code)
		}
		if calls != (dispatchCalls{runtime: 1}) {
			t.Fatalf("calls = %+v, want only the runtime", calls)
		}
	})
	t.Run("exact tls-check runs the TLS check", func(t *testing.T) {
		var calls dispatchCalls
		var errOut bytes.Buffer
		if code := dispatch([]string{"tls-check"}, &errOut, calls.handlers(7, 8, 9)); code != 8 {
			t.Fatalf("exit = %d, want the TLS check's 8", code)
		}
		if calls != (dispatchCalls{tls: 1}) {
			t.Fatalf("calls = %+v, want only the TLS check", calls)
		}
	})
	for _, args := range [][]string{
		{"tls-check", "extra-ARGV-CANARY"},
		{"serve-ARGV-CANARY"},
		{"--help"},
		{"TLS-CHECK"},
		{""},
	} {
		t.Run("usage for "+fmt.Sprint(len(args))+" args "+strings.Join(args, ","), func(t *testing.T) {
			var calls dispatchCalls
			var errOut bytes.Buffer
			if code := dispatch(args, &errOut, calls.handlers(7, 8, 9)); code != 2 {
				t.Fatalf("exit = %d, want 2", code)
			}
			if calls != (dispatchCalls{}) {
				t.Fatalf("calls = %+v, want none", calls)
			}
			if !strings.Contains(errOut.String(), "usage:") || strings.Contains(errOut.String(), "ARGV-CANARY") {
				t.Fatalf("stderr = %q, want usage without the arguments", errOut.String())
			}
		})
	}
}

func TestDispatchProvisionArgsFailBeforeRuntime(t *testing.T) {
	usage := [][]string{
		{"provision"},
		{"provision", "bogus-ARGV-CANARY"},
		{"provision", ""},
		{"provision", "import-key-only", "extra-ARGV-CANARY"},
		{"provision", "fresh", "extra-ARGV-CANARY"},
		{"provision", "import-key-only", "fresh"},
		{"provision", "check-copy"},
		{"provision", "check-copy", ""},
		{"provision", "check-copy", "/ARGV-CANARY", "extra"},
		{"Provision", "import-key-only"},
	}
	for _, args := range usage {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			var calls dispatchCalls
			var errOut bytes.Buffer
			if code := dispatch(args, &errOut, calls.handlers(7, 8, 9)); code != 2 {
				t.Fatalf("exit = %d, want 2", code)
			}
			if calls != (dispatchCalls{}) {
				t.Fatalf("calls = %+v, want none", calls)
			}
			if strings.Contains(errOut.String(), "ARGV-CANARY") {
				t.Fatalf("stderr echoes an argument: %q", errOut.String())
			}
		})
	}
	t.Run("provision fresh is unsupported", func(t *testing.T) {
		var calls dispatchCalls
		var errOut bytes.Buffer
		if code := dispatch([]string{"provision", "fresh"}, &errOut, calls.handlers(7, 8, 9)); code != 1 {
			t.Fatalf("exit = %d, want 1", code)
		}
		if calls != (dispatchCalls{}) {
			t.Fatalf("calls = %+v, want none", calls)
		}
		if !strings.Contains(errOut.String(), "not supported") {
			t.Fatalf("stderr = %q, want an unsupported message", errOut.String())
		}
	})
}

func TestProvisionCheckCopyDispatch(t *testing.T) {
	var calls dispatchCalls
	var errOut bytes.Buffer
	h := calls.handlers(7, 8, 9)
	got := ""
	h.checkCopy = func(root string) int { got = root; return 1 }
	if code := dispatch([]string{"provision", "check-copy", "/mnt/card"}, &errOut, h); code != 1 || got != "/mnt/card" {
		t.Fatalf("exit %d, root %q", code, got)
	}
	if calls != (dispatchCalls{}) || errOut.Len() != 0 {
		t.Fatalf("calls %+v, stderr %q", calls, errOut.String())
	}
	if !strings.Contains(usageText, "provision check-copy <root>") {
		t.Fatal("the usage text does not name check-copy")
	}
	// The production owner is root, and an empty folder is in no state.
	var out bytes.Buffer
	if code := runProvisionCheckCopy(context.Background(), &out, t.TempDir()); code != 1 || out.String() != "OSI_IMPORT REFUSED hold_state_invalid\n" {
		t.Fatalf("exit %d, output %q", code, out.String())
	}
}

// importStartedRoot is an image root in state started whose 13 saved IDs agree.
func importStartedRoot(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	t.Setenv("OSI_EDGE_DATA_ROOT", root)
	for _, path := range []string{importHoldPath, importRecoveryHoldPath, importManifestStarted} {
		writeFixture(t, filepath.Join(root, path), nil)
	}
	uci, env := "config cloud 'cloud'\n", "# comment\r\nCHIRPSTACK_API_URL='http://localhost:8080'\nCHIRPSTACK_API_KEY=KEY-CANARY\n"
	for i, key := range importSavedIDKeys {
		id := fmt.Sprintf("00000000-0000-4000-8000-%012d", i)
		uci += "\toption " + strings.ToLower(key) + " '" + id + "'\n"
		env += key + "=" + id + "\n"
	}
	writeFixture(t, filepath.Join(root, importUCIServer), []byte(uci))
	writeFixture(t, filepath.Join(root, provisionTargetPath), []byte(env))
	return root
}

// Row 11 of the proof matrix: every cause of DESIGN.md 10.3 gives its code, on
// one line of standard output, and an earlier cause decides.
func TestImportKeyOnlyRefusalLine(t *testing.T) {
	ctx := context.Background()
	quiet := func(context.Context) error { return nil }
	request := func(context.Context) (provision.ImportRequest, error) {
		return provision.ImportRequest{PreEvidence: quiet, PostEvidence: quiet}, nil
	}
	refuse := func(err error) importProvider {
		return func(context.Context) (provision.ImportRequest, error) { return provision.ImportRequest{}, err }
	}
	failure := func(phase, reason string) error { return &provision.OrchestrationError{Phase: phase, Reason: reason} }
	// fail stops before the first evidence, change after it, and late after
	// the last evidence.
	fail := func(err error) importRun {
		return func(context.Context, provision.ImportRequest) (provision.Result, error) {
			return provision.Result{}, err
		}
	}
	change := func(err error) importRun {
		return func(ctx context.Context, req provision.ImportRequest) (provision.Result, error) {
			return provision.Result{}, errors.Join(req.PreEvidence(ctx), err)
		}
	}
	late := func(err error) importRun {
		return func(ctx context.Context, req provision.ImportRequest) (provision.Result, error) {
			return provision.Result{}, errors.Join(req.PreEvidence(ctx), req.PostEvidence(ctx), err)
		}
	}
	edit := func(path, old, new string) func(*testing.T, string) {
		return func(t *testing.T, root string) {
			name := filepath.Join(root, path)
			writeFixture(t, name, bytes.Replace(readFixture(t, name), []byte(old), []byte(new), 1))
		}
	}
	add := func(path string) func(*testing.T, string) {
		return func(t *testing.T, root string) { writeFixture(t, filepath.Join(root, path), nil) }
	}
	remove := func(path string) func(*testing.T, string) {
		return func(t *testing.T, root string) {
			if err := os.Remove(filepath.Join(root, path)); err != nil {
				t.Fatal(err)
			}
		}
	}
	link := func(path string) func(*testing.T, string) {
		return func(t *testing.T, root string) {
			name := filepath.Join(root, path)
			if err := errors.Join(os.Rename(name, name+".real"), os.Symlink(name+".real", name)); err != nil {
				t.Fatal(err)
			}
		}
	}
	const lastID = "00000000-0000-4000-8000-000000000012"
	canary := errors.New("CANARY")
	cases := []struct {
		name string
		root func(*testing.T, string)
		load importProvider
		run  importRun
		want string
	}{
		{name: "success prints nothing", load: request, run: late(nil)},
		{name: "ready", root: add(importManifestReady), load: refuse(refuseTenantMismatch), want: "hold_state_invalid"},
		{name: "checked", root: add(importManifestChecked), load: request, run: late(nil), want: "hold_state_invalid"},
		{name: "confirmed", root: add(importConfirmedPath), load: request, run: late(nil), want: "hold_state_invalid"},
		{name: "wrong state before a missing ID", root: func(t *testing.T, root string) {
			add(importConfirmedPath)(t, root)
			edit(importUCIServer, lastID, "")(t, root)
		}, load: refuse(canary), want: "hold_state_invalid"},
		{name: "empty ID in UCI, before the tenant", root: edit(importUCIServer, lastID, ""), load: refuse(refuseTenantMismatch), want: "ids_missing"},
		{name: "another ID in the env file", root: edit(provisionTargetPath, lastID, "00000000-0000-4000-8000-000000000099"), load: refuse(refuseTenantMismatch), want: "ids_missing"},
		{name: "another endpoint", root: edit(provisionTargetPath, ":8080", ":8081"), load: request, run: late(nil), want: "ids_missing"},
		{name: "no env file", root: remove(provisionTargetPath), load: request, run: late(nil), want: "ids_missing"},
		{name: "no cloud section", root: edit(importUCIServer, "'cloud'", "'other'"), load: request, run: late(nil), want: "ids_missing"},
		{name: "an ID only under another word", root: edit(provisionTargetPath, "CHIRPSTACK_APP_SENSORS", "set CHIRPSTACK_APP_SENSORS"), load: request, run: late(nil), want: "ids_missing"},
		{name: "a linked env file", root: link(provisionTargetPath), load: request, run: late(nil), want: "internal_error"},
		{name: "a linked env folder", root: link("/srv/node-red"), load: request, run: late(nil), want: "internal_error"},
		{name: "an unreadable env file", root: func(t *testing.T, root string) {
			remove(provisionTargetPath)(t, root)
			writeFixture(t, filepath.Join(root, provisionTargetPath, "x"), nil)
		}, load: request, run: late(nil), want: "internal_error"},
		{name: "an env file over 1 MiB", root: edit(provisionTargetPath, "# comment", "#"+strings.Repeat("x", importJSONMax)), load: request, run: late(nil), want: "internal_error"},
		{name: "an ID twice in the env file", root: edit(provisionTargetPath, "# comment\r\n", "CHIRPSTACK_PROFILE_SDI12="+lastID+"\n"), load: request, run: late(nil), want: "internal_error"},
		{name: "the key twice in the env file", root: edit(provisionTargetPath, "# comment\r\n", "CHIRPSTACK_API_KEY=x\n"), load: request, run: late(nil), want: "internal_error"},
		{name: "an exported ID", root: edit(provisionTargetPath, "CHIRPSTACK_PROFILE_SDI12", "export CHIRPSTACK_PROFILE_SDI12"), load: request, run: late(nil), want: "internal_error"},
		{name: "an exported key of no interest", root: edit(provisionTargetPath, "# comment", "export OTHER=1\nexport OTHER=2"), load: request, run: late(nil)},
		{name: "NUL in the env file", root: edit(provisionTargetPath, "# comment", "# \x00"), load: request, run: late(nil), want: "internal_error"},
		{name: "no osi-server file", root: remove(importUCIServer), load: request, run: late(nil), want: "internal_error"},
		{name: "an unreadable osi-server file", root: edit(importUCIServer, lastID+"'", lastID), load: request, run: late(nil), want: "internal_error"},
		{name: "two cloud sections", root: edit(importUCIServer, "config cloud 'cloud'\n", "config cloud 'cloud'\nconfig cloud 'cloud'\n"), load: request, run: late(nil), want: "internal_error"},
		{name: "correlation mismatch", load: request, run: fail(failure("correlate", "correlation_mismatch")), want: "ids_missing"},
		{name: "incomplete identity", load: request, run: fail(failure("validate", "identity_invalid")), want: "ids_missing"},
		{name: "tenant", load: refuse(refuseTenantMismatch), want: "tenant_mismatch"},
		{name: "wrapped tenant", load: refuse(fmt.Errorf("CANARY %w", refuseTenantMismatch)), want: "tenant_mismatch"},
		{name: "LoraCloud", load: refuse(refuseLoraCloud), want: "loracloud_unacknowledged"},
		{name: "migration", load: refuse(refuseMigrationFailed), want: "migration_failed"},
		{name: "candidate", load: request, run: change(failure("candidate", "bind_failed")), want: "key_change_failed"},
		{name: "a session phase inside the change", load: request, run: change(failure("issue", "cli_failed")), want: "key_change_failed"},
		{name: "publish", load: request, run: change(failure("publish", "os_error")), want: "key_change_failed"},
		{name: "post check", load: request, run: change(failure("post_check", "post_check_failed")), want: "key_change_failed"},
		{name: "canceled inside the change", load: request, run: change(failure("publish", "canceled")), want: "key_change_failed"},
		{name: "canceled between post check and the last evidence", load: request, run: change(failure("evidence", "canceled")), want: "internal_error"},
		{name: "a refusal of another package", load: refuse(errors.Join(canary, importForeignRefusal("tenant_mismatch"))), want: "tenant_mismatch"},
		{name: "a run refusal of another package", load: request, run: fail(importForeignRefusal("migration_failed")), want: "migration_failed"},
		{name: "session before the change", load: request, run: fail(failure("lock", "os_error")), want: "internal_error"},
		{name: "evidence after the change", load: request, run: late(failure("evidence", "evidence_failed")), want: "internal_error"},
		{name: "a code of another place", load: refuse(refuseWaterPending), want: "internal_error"},
		{name: "any other provider error", load: refuse(canary), want: "internal_error"},
		{name: "the real entry", load: request, run: provision.RunImportKeyOnly, want: "internal_error"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := importStartedRoot(t)
			if tc.root != nil {
				tc.root(t, root)
			}
			var out, errOut bytes.Buffer
			code := importKeyOnly(ctx, &out, &errOut, importWhenStarted(tc.load), tc.run)
			if tc.want == "" {
				if code != 0 || out.Len() != 0 || !strings.Contains(errOut.String(), "completed") {
					t.Fatalf("exit %d, stdout %q, stderr %q", code, out.String(), errOut.String())
				}
				return
			}
			if code != 1 || out.String() != "OSI_IMPORT REFUSED "+tc.want+"\n" || !isBootRefusalCode(tc.want) {
				t.Fatalf("exit %d, stdout %q, want %s", code, out.String(), tc.want)
			}
			if !strings.Contains(errOut.String(), "import-key-only: refused") || strings.Contains(errOut.String(), "CANARY") {
				t.Fatalf("stderr = %q", errOut.String())
			}
		})
	}
	t.Run("no provider", func(t *testing.T) {
		var out, errOut bytes.Buffer
		if code := importKeyOnly(ctx, &out, &errOut, nil, nil); code != 1 || out.String() != "OSI_IMPORT REFUSED internal_error\n" {
			t.Fatalf("exit %d, stdout %q", code, out.String())
		}
	})
	t.Run("the production provider checks the state first", func(t *testing.T) {
		t.Setenv("OSI_EDGE_DATA_ROOT", t.TempDir())
		if _, err := productionImportProvider(ctx); err != refuseHoldStateInvalid {
			t.Fatalf("error = %v, want hold_state_invalid", err)
		}
	})
}
