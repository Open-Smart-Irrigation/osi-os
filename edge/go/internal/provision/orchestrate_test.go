//go:build linux

package provision

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"testing"

	"github.com/chirpstack/chirpstack/api/go/v4/api"
	"golang.org/x/sys/unix"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

// End-to-end runs of the two entries over the credential fixture (real temp
// files, fault seam) and the fresh fixture (four-service fake, UCI fake). The
// CLI, the client binder and the evidence callbacks are fakes that record
// when they ran and how many RPCs had happened by then.

const orchStale = "STALE-OLD-KEY-5d1e"

type orchFixture struct {
	t  *testing.T
	cf *credFixture
	ff *freshFixture

	events        []string
	binds         []string
	bindEndpoints []string
	bindErr       error
	closes        int
	closeErr      error
	pre, post     int
	preErr        error
	postErr       error
}

func callCount(w *freshWorld) int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return len(w.calls)
}

func newOrchFixture(t *testing.T) *orchFixture {
	t.Helper()
	o := &orchFixture{t: t, cf: newCredFixture(t, ModeFresh), ff: newFreshFixture(t)}
	o.cf.cli.hook = func(_ context.Context, _ []string, stdout, stderr io.Writer) (int, error) {
		o.events = append(o.events, fmt.Sprintf("cli:%d", callCount(o.ff.world)))
		_, _ = io.WriteString(stdout, o.cf.cli.stdout)
		_, _ = io.WriteString(stderr, o.cf.cli.stderr)
		return o.cf.cli.exit, o.cf.cli.err
	}
	return o
}

func (o *orchFixture) closer() func() error {
	return func() error {
		o.closes++
		return o.closeErr
	}
}

func (o *orchFixture) bindFresh(_ context.Context, endpoint, token string) (FreshClients, error) {
	o.binds, o.bindEndpoints = append(o.binds, token), append(o.bindEndpoints, endpoint)
	o.events = append(o.events, "bind")
	if o.bindErr != nil {
		return FreshClients{}, o.bindErr
	}
	r := o.ff.req
	return FreshClients{Tenants: r.Tenants, Applications: r.Applications, Profiles: r.Profiles, Gateways: r.Gateways, Close: o.closer()}, nil
}

func (o *orchFixture) bindImport(_ context.Context, endpoint, token string) (ImportClients, error) {
	o.binds, o.bindEndpoints = append(o.binds, token), append(o.bindEndpoints, endpoint)
	o.events = append(o.events, "bind")
	if o.bindErr != nil {
		return ImportClients{}, o.bindErr
	}
	return ImportClients{Apps: o.ff.req.Applications, Profiles: o.ff.req.Profiles, Close: o.closer()}, nil
}

func (o *orchFixture) freshReq() FreshRequest {
	pol := o.cf.pol
	return FreshRequest{
		Mode: ModeFresh, SelectedGeneration: "gen-7", HeldGeneration: "gen-7", HoldActive: true,
		LocalEndpoint: credEndpoint, TargetPath: o.cf.target, WorkDir: o.cf.workDir,
		GatewayEUI: freshEUI, DurableEUI: freshEUI, EUIAuthoritative: true,
		Codecs: o.ff.assets, UCI: o.ff.uci.uciCallbacks(), RunCLI: o.cf.cli.run, Bind: o.bindFresh,
		policy: &pol, ops: o.cf.ops,
	}
}

func (o *orchFixture) importReq(exp ExpectedImportIdentity) ImportRequest {
	pol := o.cf.pol
	return ImportRequest{
		Preflight: ImportPreflightRequest{
			Mode: ModeImportKeyOnly, SelectedGeneration: "gen-7", HeldGeneration: "gen-7", HoldActive: true, Expected: exp,
		},
		LocalEndpoint: credEndpoint, TargetPath: o.cf.target, WorkDir: o.cf.workDir,
		RunCLI: o.cf.cli.run, Bind: o.bindImport,
		PreEvidence: func(context.Context) error {
			o.pre++
			o.events = append(o.events, fmt.Sprintf("pre:%d", callCount(o.ff.world)))
			return o.preErr
		},
		PostEvidence: func(context.Context) error {
			o.post++
			o.events = append(o.events, fmt.Sprintf("post:%d", callCount(o.ff.world)))
			return o.postErr
		},
		policy: &pol, ops: o.cf.ops,
	}
}

// expectedFromWorld reads the ids of the OSI resources out of the fake.
func expectedFromWorld(f *freshFixture) ExpectedImportIdentity {
	f.t.Helper()
	w, tid := f.world, f.tenantID()
	app := func(name string) string {
		for _, a := range w.apps {
			if a.TenantId == tid && a.Name == name {
				return a.Id
			}
		}
		f.t.Fatalf("no application %q in the world", name)
		return ""
	}
	prof := func(i int) string {
		p := w.profileByName(tid, freshProfiles[i].name)
		if p == nil {
			f.t.Fatalf("no profile %d in the world", i)
			return ""
		}
		return p.Id
	}
	return ExpectedImportIdentity{
		TenantID: tid,
		Applications: ExpectedApplicationSlots{
			Sensors: app(freshApps[0].name), Actuators: app(freshApps[1].name), FieldTester: app(freshApps[2].name),
		},
		Profiles: ExpectedProfileSlots{
			KIWI: prof(0), STREGA: prof(1), STREGAGen2: prof(2), LSN50: prof(3), CLOVER: prof(4),
			RAK10701: prof(5), S2120: prof(6), LORAIN: prof(7), UC512: prof(8), SDI12: prof(9),
		},
	}
}

// orchEnvText writes the fifteen owned keys with an independent key list.
func orchEnvText(exp ExpectedImportIdentity, apiKey, nl string) string {
	a, p := exp.Applications, exp.Profiles
	pairs := [][2]string{
		{"CHIRPSTACK_API_URL", credEndpoint}, {"CHIRPSTACK_API_KEY", apiKey},
		{"CHIRPSTACK_APP_SENSORS", a.Sensors}, {"CHIRPSTACK_APP_ACTUATORS", a.Actuators}, {"CHIRPSTACK_APP_FIELD_TESTER", a.FieldTester},
		{"CHIRPSTACK_PROFILE_KIWI", p.KIWI}, {"CHIRPSTACK_PROFILE_STREGA", p.STREGA}, {"CHIRPSTACK_PROFILE_STREGA_GEN2", p.STREGAGen2},
		{"CHIRPSTACK_PROFILE_LSN50", p.LSN50}, {"CHIRPSTACK_PROFILE_CLOVER", p.CLOVER}, {"CHIRPSTACK_PROFILE_RAK10701", p.RAK10701},
		{"CHIRPSTACK_PROFILE_S2120", p.S2120}, {"CHIRPSTACK_PROFILE_LORAIN", p.LORAIN}, {"CHIRPSTACK_PROFILE_UC512", p.UC512},
		{"CHIRPSTACK_PROFILE_SDI12", p.SDI12},
	}
	var b strings.Builder
	for _, kv := range pairs {
		b.WriteString(kv[0] + "=" + kv[1] + nl)
	}
	return b.String()
}

func orchCopied(exp ExpectedImportIdentity, apiKey string) string {
	return "# copied env é\r\nDEVICE_EUI=0016C001F1000001\n" + orchEnvText(exp, apiKey, "\r\n") + "TRAILER=no-newline-at-eof"
}

// setupImport populates the fake with the resources of a copied card, renames
// the applications, gives KIWI a custom codec, and writes the copied target
// (with the given old key) and a backup.
func (o *orchFixture) setupImport(oldKey string) (ExpectedImportIdentity, string) {
	o.t.Helper()
	o.ff.mustRun()
	exp := expectedFromWorld(o.ff)
	for _, a := range o.ff.world.apps {
		a.Name += " (renamed)"
	}
	o.ff.world.profileByName(exp.TenantID, freshProfiles[0].name).PayloadCodecScript = "// custom kiwi codec\n"
	copied := orchCopied(exp, oldKey)
	writeFile(o.t, o.cf.target, []byte(copied), 0o600)
	writeFile(o.t, o.cf.target+".pre-gen2", []byte("BACKUP-BYTES"), 0o600)
	o.ff.world.resetCalls()
	return exp, copied
}

func importWantBytes(copied, oldKey string) []byte {
	return []byte(strings.Replace(copied, "CHIRPSTACK_API_KEY="+oldKey, "CHIRPSTACK_API_KEY="+credToken, 1))
}

// requireOnlyGets fails unless the fake saw exactly the thirteen Gets of the
// accepted verifier and no other RPC of any kind.
func requireOnlyGets(t *testing.T, w *freshWorld, rounds int) {
	t.Helper()
	w.mu.Lock()
	defer w.mu.Unlock()
	apps, profiles := 0, 0
	for _, c := range w.calls {
		switch c {
		case rpcA + "Get":
			apps++
		case rpcP + "Get":
			profiles++
		default:
			t.Fatalf("a method outside the Get-only allowlist ran: %s", c)
		}
	}
	if apps != 3*rounds || profiles != 10*rounds {
		t.Fatalf("Gets: %d application and %d profile, want %d and %d", apps, profiles, 3*rounds, 10*rounds)
	}
}

func wantOrch(t *testing.T, err error, phase, reason string) *OrchestrationError {
	t.Helper()
	var oe *OrchestrationError
	if !errors.As(err, &oe) {
		t.Fatalf("error = %v, want *OrchestrationError", err)
	}
	if !oe.HoldKept {
		t.Fatal("an error did not keep the hold")
	}
	if (phase != "" && oe.Phase != phase) || (reason != "" && oe.Reason != reason) {
		t.Fatalf("phase %q reason %q (os %q), want %q %q", oe.Phase, oe.Reason, oe.OSCode, phase, reason)
	}
	return oe
}

func sameDir(fd int, path string) bool {
	var a, b unix.Stat_t
	return unix.Fstat(fd, &a) == nil && unix.Stat(path, &b) == nil && a.Ino == b.Ino && a.Dev == b.Dev
}

func TestOrchestrateFreshHappyAndRepeat(t *testing.T) {
	ctx := context.Background()
	o := newOrchFixture(t)
	res, err := RunFresh(ctx, o.freshReq())
	if err != nil {
		t.Fatalf("RunFresh: %v", err)
	}
	if want := (Result{Mode: ModeFresh, Issuance: issuanceReady, Published: true, Publication: "link", HoldKept: true}); res != want {
		t.Fatalf("result = %+v, want %+v", res, want)
	}
	w := o.ff.world
	for method, want := range map[string]int{
		rpcT + "Create": 1, rpcA + "Create": 3, rpcP + "Create": 10, rpcG + "Create": 1, rpcP + "Update": 0,
	} {
		if got := w.count(method); got != want {
			t.Fatalf("%s ran %d times, want %d", method, got, want)
		}
	}
	exp := expectedFromWorld(o.ff)
	requireBytes(t, o.cf.target, []byte(orchEnvText(exp, credToken, "\n")))
	requirePrivate(t, o.cf.target)
	wantEntries(t, o.cf.targetDir, ".chirpstack.env")
	wantEntries(t, o.cf.workDir, "mint.candidate", "mint.claim")
	if o.cf.cli.calls != 1 || len(o.binds) != 1 || o.binds[0] != credToken || o.bindEndpoints[0] != credEndpoint || o.closes != 1 {
		t.Fatalf("CLI %d binds %d closes %d, want 1, one bind with the candidate and the endpoint, 1", o.cf.cli.calls, len(o.binds), o.closes)
	}
	if o.ff.uci.applies != 1 || len(o.ff.uci.store) != 13 {
		t.Fatalf("UCI applies %d keys %d, want one batch of 13", o.ff.uci.applies, len(o.ff.uci.store))
	}

	w.resetCalls()
	res, err = RunFresh(ctx, o.freshReq())
	if err != nil {
		t.Fatalf("repeat RunFresh: %v", err)
	}
	if want := (Result{Mode: ModeFresh, Issuance: issuanceReady, Published: true, Publication: "resume", HoldKept: true}); res != want {
		t.Fatalf("repeat result = %+v, want %+v", res, want)
	}
	w.requireNoMutation(t)
	if o.cf.cli.calls != 1 || len(o.binds) != 2 || o.closes != 2 || o.ff.uci.applies != 1 {
		t.Fatalf("repeat: CLI %d binds %d closes %d UCI applies %d, want 1, 2, 2, 1", o.cf.cli.calls, len(o.binds), o.closes, o.ff.uci.applies)
	}
	requireBytes(t, o.cf.target, []byte(orchEnvText(exp, credToken, "\n")))
}

func TestOrchestrateFreshLostReplyAndRestart(t *testing.T) {
	ctx := context.Background()
	t.Run("a lost create reply is recovered inside the run", func(t *testing.T) {
		o := newOrchFixture(t)
		o.ff.world.failures[rpcP+"Create"] = &freshFailure{err: status.Error(codes.Unavailable, "x"), commit: true, match: freshProfiles[1].name}
		if _, err := RunFresh(ctx, o.freshReq()); err != nil {
			t.Fatalf("RunFresh: %v", err)
		}
		if got := o.ff.world.count(rpcP + "Create"); got != 10 || o.cf.cli.calls != 1 {
			t.Fatalf("profile creates %d CLI calls %d, want 10 and 1", got, o.cf.cli.calls)
		}
	})
	t.Run("a failed UCI step is resumed without a second key or second resources", func(t *testing.T) {
		o := newOrchFixture(t)
		o.ff.uci.applyErr = errors.New("UCI-CANARY")
		res, err := RunFresh(ctx, o.freshReq())
		oe := wantOrch(t, err, orchPhaseReconcile, orchReasonHeld)
		if oe.Published || oe.Issuance != issuanceReady || res.Published || res.Issuance != issuanceReady {
			t.Fatalf("state after the failure: %+v", oe)
		}
		wantEntries(t, o.cf.targetDir)
		creates := o.ff.world.count(rpcA + "Create")
		o.ff.uci.applyErr = nil
		res, err = RunFresh(ctx, o.freshReq())
		if err != nil || res.Publication != "link" {
			t.Fatalf("restart = %+v, %v, want a link publication", res, err)
		}
		if o.cf.cli.calls != 1 || o.ff.world.count(rpcA+"Create") != creates || o.ff.world.count(rpcT+"Create") != 1 || o.ff.uci.applies != 2 {
			t.Fatalf("CLI %d, creates changed, UCI applies %d, want 1, no new creates, 2", o.cf.cli.calls, o.ff.uci.applies)
		}
	})
	t.Run("a claim without a candidate is held, not minted again", func(t *testing.T) {
		o := newOrchFixture(t)
		o.cf.cli.err = errors.New("CLI-CANARY")
		_, err := RunFresh(ctx, o.freshReq())
		oe := wantOrch(t, err, "", "cli_failed")
		if oe.Issuance != issuanceUncertain {
			t.Fatalf("issuance = %q, want uncertain", oe.Issuance)
		}
		o.cf.cli.err = nil
		_, err = RunFresh(ctx, o.freshReq())
		wantOrch(t, err, "", reasonIssuanceUncertain)
		if o.cf.cli.calls != 1 || callCount(o.ff.world) != 0 || len(o.binds) != 0 {
			t.Fatalf("CLI %d, RPCs %d, binds %d, want 1, 0, 0", o.cf.cli.calls, callCount(o.ff.world), len(o.binds))
		}
	})
	t.Run("a second run while the work directory is locked is refused", func(t *testing.T) {
		o := newOrchFixture(t)
		cfg := o.cf.config()
		held, err := openCredentialSession(cfg)
		if err != nil {
			t.Fatalf("open session: %v", err)
		}
		_, err = RunFresh(ctx, o.freshReq())
		wantOrch(t, err, "lock", reasonBusy)
		if o.cf.cli.calls != 0 || callCount(o.ff.world) != 0 {
			t.Fatal("work started while the lock was held")
		}
		if err := held.Close(); err != nil {
			t.Fatal(err)
		}
		if _, err := RunFresh(ctx, o.freshReq()); err != nil {
			t.Fatalf("RunFresh after the lock was released: %v", err)
		}
	})
}

func TestOrchestrateImportHappyRenamedAndRepeat(t *testing.T) {
	ctx := context.Background()
	for _, oldKey := range []string{"VALID-OLD-KEY-31f0", orchStale} {
		t.Run("old key "+oldKey[:5], func(t *testing.T) {
			o := newOrchFixture(t)
			exp, copied := o.setupImport(oldKey)
			uciReads, uciApplies := o.ff.uci.reads, o.ff.uci.applies
			res, err := RunImportKeyOnly(ctx, o.importReq(exp))
			if err != nil {
				t.Fatalf("RunImportKeyOnly: %v", err)
			}
			if want := (Result{Mode: ModeImportKeyOnly, Issuance: issuanceReady, Published: true, Publication: "rename", HoldKept: true}); res != want {
				t.Fatalf("result = %+v, want %+v", res, want)
			}
			requireBytes(t, o.cf.target, importWantBytes(copied, oldKey))
			requireBytes(t, o.cf.target+".pre-gen2", []byte("BACKUP-BYTES"))
			wantEntries(t, o.cf.targetDir, ".chirpstack.env", ".chirpstack.env.pre-gen2")
			wantEntries(t, o.cf.workDir, "mint.candidate", "mint.claim")
			// Pre-evidence and issuance happen before any RPC; the Gets come after the bind.
			if got := strings.Join(o.events, ","); got != "pre:0,cli:0,bind,post:13" {
				t.Fatalf("events = %s, want pre:0,cli:0,bind,post:13", got)
			}
			requireOnlyGets(t, o.ff.world, 1)
			if len(o.binds) != 1 || o.binds[0] != credToken || o.closes != 1 {
				t.Fatal("the old key was authenticated, or the bind or close count is wrong")
			}
			if o.ff.uci.reads != uciReads || o.ff.uci.applies != uciApplies {
				t.Fatal("an import touched UCI")
			}

			o.ff.world.resetCalls()
			res, err = RunImportKeyOnly(ctx, o.importReq(exp))
			if err != nil || res.Publication != "resume" {
				t.Fatalf("repeat = %+v, %v, want resume", res, err)
			}
			requireOnlyGets(t, o.ff.world, 1)
			requireBytes(t, o.cf.target, importWantBytes(copied, oldKey))
			requireBytes(t, o.cf.target+".pre-gen2", []byte("BACKUP-BYTES"))
			if o.cf.cli.calls != 1 || o.pre != 2 || o.post != 2 {
				t.Fatalf("CLI %d pre %d post %d, want 1, 2, 2", o.cf.cli.calls, o.pre, o.post)
			}
		})
	}
}

func TestOrchestrateRefusalBeforeMint(t *testing.T) {
	type refusal struct {
		name   string
		reason string
		is     error
		edit   func(o *orchFixture, req *FreshRequest)
	}
	freshCases := []refusal{
		{"NUL tenant name", orchReasonInvalid, nil, func(o *orchFixture, r *FreshRequest) { r.TenantName = "invalid\x00name" }},
		{"unsupported mode", reasonUnsupportedMode, ErrUnsupportedMode, func(o *orchFixture, r *FreshRequest) { r.Mode = ModeImportKeyOnly }},
		{"hold inactive", reasonHoldInvalid, ErrInvalidHold, func(o *orchFixture, r *FreshRequest) { r.HoldActive = false }},
		{"remote endpoint", reasonEndpointInvalid, nil, func(o *orchFixture, r *FreshRequest) { r.LocalEndpoint = "http://example.com:8080" }},
		{"nil binder", orchReasonNilSeam, nil, func(o *orchFixture, r *FreshRequest) { r.Bind = nil }},
		{"nil CLI", orchReasonNilSeam, nil, func(o *orchFixture, r *FreshRequest) { r.RunCLI = nil }},
		{"nil UCI", orchReasonNilSeam, nil, func(o *orchFixture, r *FreshRequest) { r.UCI.ApplyBatch = nil }},
		{"sentinel EUI", orchReasonIdentity, nil, func(o *orchFixture, r *FreshRequest) { r.GatewayEUI, r.DurableEUI = freshSentinelEUI, freshSentinelEUI }},
		{"restart pending", orchReasonIdentity, nil, func(o *orchFixture, r *FreshRequest) { r.RestartPending = true }},
		{"unknown region", orchReasonInvalid, nil, func(o *orchFixture, r *FreshRequest) { r.Region = "eu868" }},
		{"missing codec", orchReasonCodec, nil, func(o *orchFixture, r *FreshRequest) { r.Codecs.LSN50 = nil }},
		{"inherited environment", reasonInheritedConflict, nil, func(o *orchFixture, r *FreshRequest) {
			r.InheritedEnv = map[string]string{"CHIRPSTACK_API_KEY": "from-environment"}
		}},
		{"work directory not private", reasonUnsafePath, nil, func(o *orchFixture, r *FreshRequest) {
			if err := os.Chmod(o.cf.workDir, 0o755); err != nil {
				o.t.Fatal(err)
			}
		}},
		{"an unrelated file at the target", reasonUnexpectedExisting, nil, func(o *orchFixture, r *FreshRequest) {
			writeFile(o.t, o.cf.target, []byte("SOMETHING-ELSE"), 0o600)
		}},
	}
	for _, tc := range freshCases {
		t.Run("fresh: "+tc.name, func(t *testing.T) {
			o := newOrchFixture(t)
			req := o.freshReq()
			tc.edit(o, &req)
			_, err := RunFresh(context.Background(), req)
			oe := wantOrch(t, err, "", tc.reason)
			if tc.is != nil && !errors.Is(err, tc.is) {
				t.Fatalf("error does not match %v", tc.is)
			}
			if o.cf.cli.calls != 0 || callCount(o.ff.world) != 0 || len(o.binds) != 0 || o.ff.uci.reads != 0 || oe.Issuance != issuanceNone {
				t.Fatalf("something ran before the refusal: CLI %d RPCs %d binds %d", o.cf.cli.calls, callCount(o.ff.world), len(o.binds))
			}
			if tc.reason != reasonUnexpectedExisting {
				wantEntries(t, o.cf.targetDir)
			}
		})
	}
	importCases := []struct {
		name   string
		reason string
		is     error
		edit   func(o *orchFixture, req *ImportRequest, copied string)
	}{
		{"unsupported mode", reasonUnsupportedMode, ErrUnsupportedMode, func(o *orchFixture, r *ImportRequest, _ string) { r.Preflight.Mode = ModeFresh }},
		{"hold inactive", reasonHoldInvalid, ErrInvalidHold, func(o *orchFixture, r *ImportRequest, _ string) { r.Preflight.HoldActive = false }},
		{"remote endpoint", reasonEndpointInvalid, nil, func(o *orchFixture, r *ImportRequest, _ string) { r.LocalEndpoint = "http://example.com:8080" }},
		{"declared absence", orchReasonVariant, errUnsupportedImportVariant, func(o *orchFixture, r *ImportRequest, _ string) { r.Preflight.Expected.Absent = []string{"RAK10701"} }},
		{"no tenant", orchReasonIdentity, nil, func(o *orchFixture, r *ImportRequest, _ string) { r.Preflight.Expected.TenantID = "" }},
		{"an empty slot", orchReasonIdentity, nil, func(o *orchFixture, r *ImportRequest, _ string) { r.Preflight.Expected.Profiles.UC512 = "" }},
		{"no pre-evidence", orchReasonNilSeam, nil, func(o *orchFixture, r *ImportRequest, _ string) { r.PreEvidence = nil }},
		{"no post-evidence", orchReasonNilSeam, nil, func(o *orchFixture, r *ImportRequest, _ string) { r.PostEvidence = nil }},
		{"no binder", orchReasonNilSeam, nil, func(o *orchFixture, r *ImportRequest, _ string) { r.Bind = nil }},
		{"inherited environment", reasonInheritedConflict, nil, func(o *orchFixture, r *ImportRequest, _ string) {
			r.InheritedEnv = map[string]string{"CHIRPSTACK_PROFILE_KIWI": "from-environment"}
		}},
		{"the copied target is missing", reasonRequiredFileMissing, nil, func(o *orchFixture, r *ImportRequest, _ string) {
			if err := os.Remove(o.cf.target); err != nil {
				o.t.Fatal(err)
			}
		}},
		{"the copied endpoint differs", orchReasonCorrelation, nil, func(o *orchFixture, r *ImportRequest, copied string) {
			writeFile(o.t, o.cf.target, []byte(strings.Replace(copied, credEndpoint, "http://localhost:9090", 1)), 0o600)
		}},
		{"a copied slot differs", orchReasonCorrelation, nil, func(o *orchFixture, r *ImportRequest, _ string) {
			r.Preflight.Expected.Applications.Actuators = "5e1f0000-0000-4000-8000-0000000000aa"
		}},
		{"a repeated owned key", reasonDuplicateOwnedKey, nil, func(o *orchFixture, r *ImportRequest, copied string) {
			writeFile(o.t, o.cf.target, []byte(copied+"\nCHIRPSTACK_API_KEY=again\n"), 0o600)
		}},
		{"an unsafe backup", reasonBackupUnsafe, nil, func(o *orchFixture, r *ImportRequest, _ string) {
			_ = os.Remove(o.cf.target + ".pre-gen2")
			if err := os.Symlink(o.cf.target, o.cf.target+".pre-gen2"); err != nil {
				o.t.Fatal(err)
			}
		}},
		{"the pre-evidence refuses", orchReasonEvidence, nil, func(o *orchFixture, r *ImportRequest, _ string) { o.preErr = errors.New("PRE-CANARY") }},
	}
	for _, tc := range importCases {
		t.Run("import: "+tc.name, func(t *testing.T) {
			o := newOrchFixture(t)
			exp, copied := o.setupImport(orchStale)
			req := o.importReq(exp)
			tc.edit(o, &req, copied)
			_, err := RunImportKeyOnly(context.Background(), req)
			oe := wantOrch(t, err, "", tc.reason)
			if tc.is != nil && !errors.Is(err, tc.is) {
				t.Fatalf("error does not match %v", tc.is)
			}
			if o.cf.cli.calls != 0 || callCount(o.ff.world) != 0 || len(o.binds) != 0 || o.post != 0 || oe.Issuance != issuanceNone {
				t.Fatalf("something ran before the refusal: CLI %d RPCs %d binds %d post %d", o.cf.cli.calls, callCount(o.ff.world), len(o.binds), o.post)
			}
			wantEntries(t, o.cf.workDir)
		})
	}
}

func TestOrchestrateImportFaultPreservesState(t *testing.T) {
	ctx := context.Background()
	t.Run("a failed object check leaves the file alone and a retry needs no new key", func(t *testing.T) {
		o := newOrchFixture(t)
		exp, copied := o.setupImport(orchStale)
		o.ff.world.getTweak = func(method string, resp proto.Message) {
			if r, ok := resp.(*api.GetApplicationResponse); ok {
				r.Application.TenantId = "11111111-1111-4111-8111-111111111111"
			}
		}
		_, err := RunImportKeyOnly(ctx, o.importReq(exp))
		oe := wantOrch(t, err, orchPhasePreflight, orchReasonMismatch)
		if oe.Published || oe.Issuance != issuanceReady || o.post != 0 {
			t.Fatalf("state = %+v, post-evidence %d", oe, o.post)
		}
		requireBytes(t, o.cf.target, []byte(copied))
		o.ff.world.getTweak = nil
		res, err := RunImportKeyOnly(ctx, o.importReq(exp))
		if err != nil || res.Publication != "rename" || o.cf.cli.calls != 1 || o.pre != 2 {
			t.Fatalf("retry = %+v, %v, CLI %d pre %d, want a rename with one key and two pre-evidence runs", res, err, o.cf.cli.calls, o.pre)
		}
	})
	t.Run("a directory flush fault after the rename keeps published state", func(t *testing.T) {
		o := newOrchFixture(t)
		exp, copied := o.setupImport(orchStale)
		orig := o.cf.ops.Fsync
		o.cf.ops.Fsync = func(fd int) error {
			if sameDir(fd, o.cf.targetDir) {
				return unix.EIO
			}
			return orig(fd)
		}
		_, err := RunImportKeyOnly(ctx, o.importReq(exp))
		oe := wantOrch(t, err, "flush", reasonOSError)
		if !oe.Published || oe.Publication != "rename" || oe.OSCode != "EIO" || o.post != 0 {
			t.Fatalf("state = %+v, post-evidence %d", oe, o.post)
		}
		requireBytes(t, o.cf.target, importWantBytes(copied, orchStale))
		o.cf.ops.Fsync = orig
		res, err := RunImportKeyOnly(ctx, o.importReq(exp))
		if err != nil || res.Publication != "resume" || o.post != 1 || o.cf.cli.calls != 1 {
			t.Fatalf("retry = %+v, %v, post %d CLI %d, want resume, 1, 1", res, err, o.post, o.cf.cli.calls)
		}
	})
	t.Run("a stage cleanup fault reports the cleanup and keeps the state", func(t *testing.T) {
		o := newOrchFixture(t)
		exp, copied := o.setupImport(orchStale)
		orig := o.cf.ops.Unlinkat
		o.cf.ops.Unlinkat = func(dirfd int, p string, flags int) error {
			if flags&unix.AT_REMOVEDIR != 0 {
				return unix.EBUSY
			}
			return orig(dirfd, p, flags)
		}
		_, err := RunImportKeyOnly(ctx, o.importReq(exp))
		oe := wantOrch(t, err, "cleanup", reasonCleanupFailed)
		if !oe.Published || oe.CleanupCount != 1 || o.post != 0 {
			t.Fatalf("state = %+v, post-evidence %d", oe, o.post)
		}
		requireBytes(t, o.cf.target, importWantBytes(copied, orchStale))
		o.cf.ops.Unlinkat = orig
		if res, err := RunImportKeyOnly(ctx, o.importReq(exp)); err != nil || res.Publication != "resume" || o.post != 1 {
			t.Fatalf("retry = %+v, %v, post %d", res, err, o.post)
		}
	})
	t.Run("a failing post-evidence keeps the published file and resumes", func(t *testing.T) {
		o := newOrchFixture(t)
		exp, copied := o.setupImport(orchStale)
		o.postErr = errors.New("POST-CANARY")
		_, err := RunImportKeyOnly(ctx, o.importReq(exp))
		oe := wantOrch(t, err, orchPhaseEvidence, orchReasonEvidence)
		if !oe.Published || oe.Publication != "rename" {
			t.Fatalf("state = %+v", oe)
		}
		requireBytes(t, o.cf.target, importWantBytes(copied, orchStale))
		o.postErr = nil
		if res, err := RunImportKeyOnly(ctx, o.importReq(exp)); err != nil || res.Publication != "resume" || o.post != 2 || o.cf.cli.calls != 1 {
			t.Fatalf("retry = %+v, %v, post %d CLI %d", res, err, o.post, o.cf.cli.calls)
		}
	})
	t.Run("a failing client close is reported without losing published state", func(t *testing.T) {
		o := newOrchFixture(t)
		exp, copied := o.setupImport(orchStale)
		o.closeErr = errors.New("CLOSE-CANARY")
		res, err := RunImportKeyOnly(ctx, o.importReq(exp))
		oe := wantOrch(t, err, orchPhaseClose, orchReasonCloseFailed)
		if !oe.Published || oe.Publication != "rename" || oe.CleanupCount != 1 || !res.Published || o.post != 1 {
			t.Fatalf("state = %+v result %+v", oe, res)
		}
		requireBytes(t, o.cf.target, importWantBytes(copied, orchStale))
	})
}

func TestOrchestrateCandidateCorrelationAndSanitization(t *testing.T) {
	ctx := context.Background()
	var errs []error
	t.Run("a candidate is reused only for the recorded generation, endpoint and mode", func(t *testing.T) {
		o := newOrchFixture(t)
		o.ff.uci.applyErr = errors.New("UCI-CANARY")
		if _, err := RunFresh(ctx, o.freshReq()); err == nil {
			t.Fatal("the first run did not stop at UCI")
		}
		rpcs := callCount(o.ff.world)
		other := o.freshReq()
		other.SelectedGeneration, other.HeldGeneration = "gen-8", "gen-8"
		_, err := RunFresh(ctx, other)
		errs = append(errs, err)
		wantOrch(t, err, "", reasonClaimMismatch)
		other = o.freshReq()
		other.LocalEndpoint = "http://localhost:9090"
		_, err = RunFresh(ctx, other)
		errs = append(errs, err)
		wantOrch(t, err, "", reasonClaimMismatch)

		exp := expectedFromWorld(o.ff)
		writeFile(t, o.cf.target, []byte(orchCopied(exp, orchStale)), 0o600)
		_, err = RunImportKeyOnly(ctx, o.importReq(exp))
		errs = append(errs, err)
		wantOrch(t, err, "", reasonClaimMismatch)
		if o.cf.cli.calls != 1 || callCount(o.ff.world) != rpcs || len(o.binds) != 1 {
			t.Fatalf("CLI %d, new RPCs %d, binds %d, want 1, 0, 1", o.cf.cli.calls, callCount(o.ff.world)-rpcs, len(o.binds))
		}
	})
	t.Run("a published file with another key is not continued", func(t *testing.T) {
		o := newOrchFixture(t)
		if _, err := RunFresh(ctx, o.freshReq()); err != nil {
			t.Fatalf("RunFresh: %v", err)
		}
		data, err := os.ReadFile(o.cf.target)
		if err != nil {
			t.Fatal(err)
		}
		tampered := []byte(strings.Replace(string(data), "CHIRPSTACK_API_KEY="+credToken, "CHIRPSTACK_API_KEY=TAMPERED-KEY", 1))
		writeFile(t, o.cf.target, tampered, 0o600)
		o.ff.world.resetCalls()
		applies := o.ff.uci.applies
		_, err = RunFresh(ctx, o.freshReq())
		errs = append(errs, err)
		wantOrch(t, err, orchPhaseCorrelate, orchReasonUnrelated)
		o.ff.world.requireNoMutation(t)
		if o.ff.uci.applies != applies || callCount(o.ff.world) != 0 {
			t.Fatal("work continued over a file this generation did not write")
		}
		requireBytes(t, o.cf.target, tampered)
	})
	t.Run("a failing binder leaves a retained candidate and no RPC", func(t *testing.T) {
		o := newOrchFixture(t)
		o.bindErr = errors.New("BINDERR-CANARY " + credToken)
		_, err := RunFresh(ctx, o.freshReq())
		errs = append(errs, err)
		oe := wantOrch(t, err, "auth", reasonAuthFailed)
		if oe.Issuance != issuanceCandidate || callCount(o.ff.world) != 0 || o.cf.cli.calls != 1 {
			t.Fatalf("issuance %q RPCs %d CLI %d, want candidate, 0, 1", oe.Issuance, callCount(o.ff.world), o.cf.cli.calls)
		}
		wantEntries(t, o.cf.workDir, "mint.candidate", "mint.claim")
	})
	for _, mode := range []Mode{ModeFresh, ModeImportKeyOnly} {
		t.Run("failed binder resources are closed for "+string(mode), func(t *testing.T) {
			o := newOrchFixture(t)
			closed := 0
			close := func() error { closed++; return errors.New("CLOSE-CANARY") }
			bindErr := errors.New("BIND-CANARY")
			var err error
			if mode == ModeFresh {
				req := o.freshReq()
				req.Bind = func(context.Context, string, string) (FreshClients, error) {
					return FreshClients{Close: close}, bindErr
				}
				_, err = RunFresh(ctx, req)
			} else {
				exp, _ := o.setupImport(orchStale)
				req := o.importReq(exp)
				req.Bind = func(context.Context, string, string) (ImportClients, error) {
					return ImportClients{Close: close}, bindErr
				}
				_, err = RunImportKeyOnly(ctx, req)
			}
			oe := wantOrch(t, err, phaseAuth, reasonAuthFailed)
			if closed != 1 || oe.CleanupCount != 1 || !oe.HoldKept || strings.Contains(err.Error(), "CANARY") {
				t.Fatal("failed binder resources were not closed once with sanitized cleanup state")
			}
		})
	}
	t.Run("callback outcome errors cannot supply diagnostic fields", func(t *testing.T) {
		o := newOrchFixture(t)
		req := o.freshReq()
		forged := &OrchestrationError{Phase: "PHASE-CANARY", Reason: credToken, OSCode: "OS-CANARY", Issuance: "ISSUE-CANARY", HoldKept: false}
		req.UCI.Read = func(context.Context, []string) (map[string]string, error) {
			return nil, fmt.Errorf("CALLBACK-CANARY: %w", forged)
		}
		_, err := RunFresh(ctx, req)
		oe := wantOrch(t, err, orchPhaseReconcile, orchReasonHeld)
		if oe == forged || !oe.HoldKept || strings.Contains(err.Error(), "CANARY") || strings.Contains(err.Error(), credToken) {
			t.Fatal("callback-supplied outcome bypassed sanitization or hold state")
		}
		if forged.HoldKept || forged.Issuance != "ISSUE-CANARY" {
			t.Fatal("callback-owned error was mutated")
		}
	})
	t.Run("errors carry only fixed words", func(t *testing.T) {
		o := newOrchFixture(t)
		o.cf.cli.err = errors.New("CLI-CANARY " + credToken)
		o.cf.cli.stdout, o.cf.cli.stderr = "STDOUT-CANARY", "STDERR-CANARY"
		_, err := RunFresh(ctx, o.freshReq())
		errs = append(errs, err)

		o = newOrchFixture(t)
		o.ff.world.failures[rpcT+"Create"] = &freshFailure{err: status.Error(codes.PermissionDenied, "RPC-CANARY")}
		_, err = RunFresh(ctx, o.freshReq())
		errs = append(errs, err)
		wantOrch(t, err, orchPhaseReconcile, orchReasonRPC)

		o = newOrchFixture(t)
		exp, _ := o.setupImport(orchStale)
		o.preErr = errors.New("PRE-CANARY")
		_, err = RunImportKeyOnly(ctx, o.importReq(exp))
		errs = append(errs, err)

		o = newOrchFixture(t)
		req := o.freshReq()
		req.Mode = ModeImportKeyOnly
		_, err = RunFresh(ctx, req)
		errs = append(errs, err)
		if !errors.Is(err, ErrUnsupportedMode) || errors.Is(err, ErrInvalidHold) {
			t.Fatal("the unsupported-mode error does not match exactly its sentinel")
		}
		req = o.freshReq()
		req.HoldActive = false
		_, err = RunFresh(ctx, req)
		errs = append(errs, err)
		if !errors.Is(err, ErrInvalidHold) || errors.Is(err, ErrUnsupportedMode) {
			t.Fatal("the invalid-hold error does not match exactly its sentinel")
		}

		canaries := []string{credToken, credOldKey, orchStale, "TAMPERED-KEY", "BINDERR-CANARY", "CLI-CANARY", "STDOUT-CANARY", "STDERR-CANARY",
			"RPC-CANARY", "PRE-CANARY", "UCI-CANARY", "PATHCANARY", "gen-7", "localhost", "0016C001F1000001"}
		for i, e := range errs {
			if e == nil {
				continue
			}
			if errors.Unwrap(e) != nil {
				t.Fatalf("error %d has a cause", i)
			}
			var oe *OrchestrationError
			if !errors.As(e, &oe) {
				t.Fatalf("error %d is not an OrchestrationError", i)
			}
			text := e.Error() + fmt.Sprintf("|%v|%+v|%#v", e, oe, oe)
			for j, c := range canaries {
				if strings.Contains(text, c) {
					t.Fatalf("error %d leaks canary %d", i, j)
				}
			}
		}
	})
}
