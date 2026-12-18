//go:build linux

package provision

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// Every test here uses real syscalls on a private temp directory, a fake CLI
// and a fake authentication callback. Nothing touches the live credential
// path, the network or a real subprocess. Failure messages never print file
// contents, tokens or CLI output.

const (
	credEndpoint = "http://localhost:8080"
	credToken    = "TOKEN-CANARY-3b7e91c4d2a8"
	credOldKey   = "OLD-KEY-CANARY-77aa"
)

var credFixedArgv = []string{"chirpstack", "-c", "/var/etc/chirpstack", "create-api-key", "--name", "osi-nodered"}

type fakeCredentialCLI struct {
	calls  int
	argvs  [][]string
	stdout string
	stderr string
	exit   int
	err    error
	hook   func(ctx context.Context, argv []string, stdout, stderr io.Writer) (int, error)
}

func newFakeCLI() *fakeCredentialCLI {
	return &fakeCredentialCLI{stdout: "token: " + credToken + "\n"}
}

func (c *fakeCredentialCLI) run(ctx context.Context, argv []string, stdout, stderr io.Writer) (int, error) {
	c.calls++
	c.argvs = append(c.argvs, append([]string(nil), argv...))
	if c.hook != nil {
		return c.hook(ctx, argv, stdout, stderr)
	}
	_, _ = io.WriteString(stdout, c.stdout)
	_, _ = io.WriteString(stderr, c.stderr)
	return c.exit, c.err
}

type fakeCredentialAuth struct {
	calls     int
	endpoints []string
	tokens    []string
	err       error
}

func (a *fakeCredentialAuth) check(_ context.Context, endpoint, token string) error {
	a.calls++
	a.endpoints = append(a.endpoints, endpoint)
	a.tokens = append(a.tokens, token)
	return a.err
}

type credFixture struct {
	t         *testing.T
	mode      Mode
	root      string
	targetDir string
	workDir   string
	target    string
	pol       fsPolicy
	ops       *fsOps
	cli       *fakeCredentialCLI
	auth      *fakeCredentialAuth
	inherited map[string]string
	mutate    func(*credentialConfig)
}

func mkdirMode(t *testing.T, p string, mode os.FileMode) {
	t.Helper()
	if err := os.Mkdir(p, mode); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.Chmod(p, mode); err != nil {
		t.Fatalf("chmod: %v", err)
	}
}

func writeFile(t *testing.T, p string, data []byte, mode os.FileMode) {
	t.Helper()
	if err := os.WriteFile(p, data, mode); err != nil {
		t.Fatalf("write file: %v", err)
	}
	if err := os.Chmod(p, mode); err != nil {
		t.Fatalf("chmod file: %v", err)
	}
}

// ancestorOwners lists the owners of every directory above dir, so a temp
// root under a differently owned parent still works in the test policy.
func ancestorOwners(t *testing.T, dir string) []uint32 {
	t.Helper()
	var owners []uint32
	for p := filepath.Dir(dir); ; p = filepath.Dir(p) {
		fi, err := os.Stat(p)
		if err != nil {
			t.Fatalf("stat ancestor: %v", err)
		}
		owners = append(owners, fi.Sys().(*syscall.Stat_t).Uid)
		if p == "/" {
			return owners
		}
	}
}

func newCredFixture(t *testing.T, mode Mode) *credFixture {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("resolve temp dir: %v", err)
	}
	f := &credFixture{t: t, mode: mode, root: root, ops: newFSOps(), cli: newFakeCLI(), auth: &fakeCredentialAuth{}}
	f.targetDir = filepath.Join(root, "node-red-PATHCANARY")
	f.workDir = filepath.Join(root, "work-PATHCANARY")
	mkdirMode(t, f.targetDir, 0o755)
	mkdirMode(t, f.workDir, 0o700)
	f.target = filepath.Join(f.targetDir, ".chirpstack.env")
	f.pol = fsPolicy{UID: uint32(os.Getuid()), GID: uint32(os.Getgid()), AncestorUIDs: ancestorOwners(t, root)}
	return f
}

func (f *credFixture) config() credentialConfig {
	pol := f.pol
	cfg := credentialConfig{
		Mode: f.mode, SelectedGeneration: "gen-7", HeldGeneration: "gen-7", HoldActive: true,
		LocalEndpoint: credEndpoint, TargetPath: f.target, WorkDir: f.workDir,
		RunCLI: f.cli.run, AuthCheck: f.auth.check, InheritedEnv: f.inherited,
		policy: &pol, ops: f.ops,
	}
	if f.mutate != nil {
		f.mutate(&cfg)
	}
	return cfg
}

func (f *credFixture) open() (*credentialSession, error) { return openCredentialSession(f.config()) }

func (f *credFixture) mustOpen() *credentialSession {
	f.t.Helper()
	s, err := f.open()
	if err != nil {
		f.t.Fatalf("open session: %v", err)
	}
	f.t.Cleanup(func() { _ = s.Close() })
	return s
}

func (f *credFixture) mustPrepare(s *credentialSession) {
	f.t.Helper()
	if err := s.prepareCandidate(context.Background()); err != nil {
		f.t.Fatalf("prepareCandidate: %v", err)
	}
}

func entries(t *testing.T, dir string) []string {
	t.Helper()
	list, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read dir: %v", err)
	}
	var names []string
	for _, e := range list {
		names = append(names, e.Name())
	}
	sort.Strings(names)
	return names
}

func wantEntries(t *testing.T, dir string, want ...string) {
	t.Helper()
	got := entries(t, dir)
	if !slices.Equal(got, want) {
		t.Fatalf("directory entries = %v, want %v", got, want)
	}
}

// requireBytes compares file contents without ever printing them.
func requireBytes(t *testing.T, p string, want []byte) {
	t.Helper()
	got, err := os.ReadFile(p)
	if err != nil {
		t.Fatalf("read file: %v", err)
	}
	if string(got) != string(want) {
		t.Fatalf("file bytes differ (%d bytes, want %d)", len(got), len(want))
	}
}

func requirePrivate(t *testing.T, p string) {
	t.Helper()
	fi, err := os.Stat(p)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	st := fi.Sys().(*syscall.Stat_t)
	if fi.Mode().Perm() != 0o600 || st.Nlink != 1 || st.Uid != uint32(os.Getuid()) {
		t.Fatalf("file is not a private single-link 0600 file owned by the caller")
	}
}

func wantCredentialError(t *testing.T, err error, reason string) *credentialError {
	t.Helper()
	var ce *credentialError
	if !errors.As(err, &ce) {
		t.Fatalf("error = %v, want *credentialError", err)
	}
	if reason != "" && ce.Reason != reason {
		t.Fatalf("reason = %q (phase %q, os %q), want %q", ce.Reason, ce.Phase, ce.OSCode, reason)
	}
	return ce
}

func fdIsDir(fd int) bool {
	var st unix.Stat_t
	return unix.Fstat(fd, &st) == nil && st.Mode&unix.S_IFMT == unix.S_IFDIR
}

// ownedLines renders the fifteen owned keys with an independent literal list.
func ownedLines(apiKey, nl string) string {
	id := completeIdentity()
	pairs := [][2]string{
		{"CHIRPSTACK_API_URL", credEndpoint}, {"CHIRPSTACK_API_KEY", apiKey},
		{"CHIRPSTACK_APP_SENSORS", id.Applications.Sensors},
		{"CHIRPSTACK_APP_ACTUATORS", id.Applications.Actuators},
		{"CHIRPSTACK_APP_FIELD_TESTER", id.Applications.FieldTester},
		{"CHIRPSTACK_PROFILE_KIWI", id.Profiles.KIWI},
		{"CHIRPSTACK_PROFILE_STREGA", id.Profiles.STREGA},
		{"CHIRPSTACK_PROFILE_STREGA_GEN2", id.Profiles.STREGAGen2},
		{"CHIRPSTACK_PROFILE_LSN50", id.Profiles.LSN50},
		{"CHIRPSTACK_PROFILE_CLOVER", id.Profiles.CLOVER},
		{"CHIRPSTACK_PROFILE_RAK10701", id.Profiles.RAK10701},
		{"CHIRPSTACK_PROFILE_S2120", id.Profiles.S2120},
		{"CHIRPSTACK_PROFILE_LORAIN", id.Profiles.LORAIN},
		{"CHIRPSTACK_PROFILE_UC512", id.Profiles.UC512},
		{"CHIRPSTACK_PROFILE_SDI12", id.Profiles.SDI12},
	}
	var b strings.Builder
	for _, p := range pairs {
		b.WriteString(p[0] + "=" + p[1] + nl)
	}
	return b.String()
}

// importOriginal has CRLF and LF lines, a non-ASCII comment, an unrelated
// repeated key, a protected identity key and no newline at the end.
func importOriginal(apiKey string) string {
	return "# env é中\r\nDEVICE_EUI=0016C001F1000001\nOTHER=a\nOTHER=b\n" + ownedLines(apiKey, "\r\n") + "TRAILER=no-newline-at-eof"
}

func importWant() string {
	return strings.Replace(importOriginal(credOldKey), "CHIRPSTACK_API_KEY="+credOldKey, "CHIRPSTACK_API_KEY="+credToken, 1)
}

func freshInput() credentialPublishInput {
	id := completeIdentity()
	return credentialPublishInput{Applications: id.Applications, Profiles: id.Profiles}
}

func TestCredentialsFreshAndImportHappyPath(t *testing.T) {
	ctx := context.Background()
	t.Run("import replaces only the API key and repeats without the CLI", func(t *testing.T) {
		f := newCredFixture(t, ModeImportKeyOnly)
		writeFile(t, f.target, []byte(importOriginal(credOldKey)), 0o600)
		backup := f.target + ".pre-gen2"
		writeFile(t, backup, []byte("BACKUP-BYTES"), 0o600)
		s := f.mustOpen()
		f.mustPrepare(s)
		if f.cli.calls != 1 || !slices.Equal(f.cli.argvs[0], credFixedArgv) {
			t.Fatalf("CLI calls = %d, argv = %v, want one call with the fixed argv", f.cli.calls, f.cli.argvs)
		}
		if f.auth.calls != 1 || f.auth.endpoints[0] != credEndpoint || f.auth.tokens[0] != credToken {
			t.Fatalf("authentication was not called once with the endpoint and token")
		}
		kind, err := s.publish(ctx, credentialPublishInput{})
		if err != nil || kind != "rename" {
			t.Fatalf("publish = %q, %v, want rename", kind, err)
		}
		requireBytes(t, f.target, []byte(importWant()))
		requirePrivate(t, f.target)
		requireBytes(t, backup, []byte("BACKUP-BYTES"))
		wantEntries(t, f.targetDir, ".chirpstack.env", ".chirpstack.env.pre-gen2")
		wantEntries(t, f.workDir, "mint.candidate", "mint.claim")

		kind, err = s.publish(ctx, credentialPublishInput{})
		if err != nil || kind != "resume" || f.cli.calls != 1 {
			t.Fatalf("repeat publish = %q, %v, CLI calls %d, want resume and one CLI call", kind, err, f.cli.calls)
		}
		if err := s.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		s2 := f.mustOpen()
		f.mustPrepare(s2)
		kind, err = s2.publish(ctx, credentialPublishInput{})
		if err != nil || kind != "resume" || f.cli.calls != 1 || f.auth.calls != 2 {
			t.Fatalf("fresh-process publish = %q, %v, CLI %d, auth %d, want resume, 1, 2", kind, err, f.cli.calls, f.auth.calls)
		}
		requireBytes(t, f.target, []byte(importWant()))
	})
	t.Run("fresh creates the file exclusively with every mapping", func(t *testing.T) {
		f := newCredFixture(t, ModeFresh)
		s := f.mustOpen()
		f.mustPrepare(s)
		kind, err := s.publish(ctx, freshInput())
		if err != nil || kind != "link" {
			t.Fatalf("publish = %q, %v, want link", kind, err)
		}
		requireBytes(t, f.target, []byte(ownedLines(credToken, "\n")))
		requirePrivate(t, f.target)
		wantEntries(t, f.targetDir, ".chirpstack.env")
		wantEntries(t, f.workDir, "mint.candidate", "mint.claim")
		kind, err = s.publish(ctx, freshInput())
		if err != nil || kind != "resume" || f.cli.calls != 1 {
			t.Fatalf("repeat publish = %q, %v, CLI calls %d, want resume and one CLI call", kind, err, f.cli.calls)
		}
		if err := s.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		s2 := f.mustOpen()
		f.mustPrepare(s2)
		if kind, err = s2.publish(ctx, freshInput()); err != nil || kind != "resume" || f.cli.calls != 1 {
			t.Fatalf("fresh-process publish = %q, %v, CLI %d, want resume and 1", kind, err, f.cli.calls)
		}
	})
	t.Run("fresh restart refuses inherited credential override before publication", func(t *testing.T) {
		ctx := context.Background()
		f := newCredFixture(t, ModeFresh)
		s := f.mustOpen()
		f.mustPrepare(s)
		if _, err := s.publish(ctx, freshInput()); err != nil {
			t.Fatalf("initial publish: %v", err)
		}
		if err := s.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		f.inherited = map[string]string{credentialKeyAPIKey: credOldKey}
		s2 := f.mustOpen()
		f.mustPrepare(s2)
		_, err := s2.publish(ctx, freshInput())
		wantCredentialError(t, err, reasonInheritedConflict)
		if f.cli.calls != 1 {
			t.Fatalf("CLI calls = %d, want no second mint", f.cli.calls)
		}
		requireBytes(t, f.target, []byte(ownedLines(credToken, "\n")))
		wantEntries(t, f.targetDir, ".chirpstack.env")
	})
	t.Run("fresh refuses a different slot mapping over its own output", func(t *testing.T) {
		f := newCredFixture(t, ModeFresh)
		s := f.mustOpen()
		f.mustPrepare(s)
		if _, err := s.publish(ctx, freshInput()); err != nil {
			t.Fatalf("publish: %v", err)
		}
		other := freshInput()
		other.Profiles.KIWI = "5e1f0000-0000-4000-8000-0000000000ff"
		_, err := s.publish(ctx, other)
		wantCredentialError(t, err, reasonUnexpectedExisting)
		requireBytes(t, f.target, []byte(ownedLines(credToken, "\n")))
	})
}

func TestCredentialsPreflightRefusals(t *testing.T) {
	noClaim := func(t *testing.T, f *credFixture, ce *credentialError) {
		t.Helper()
		if f.cli.calls != 0 {
			t.Fatalf("CLI ran %d times, want 0", f.cli.calls)
		}
		wantEntries(t, f.workDir)
		if ce.Issuance != issuanceNone {
			t.Fatalf("issuance = %q, want none", ce.Issuance)
		}
	}
	good := func(f *credFixture) { writeFile(f.t, f.target, []byte(importOriginal(credOldKey)), 0o600) }
	cases := []struct {
		name   string
		mode   Mode
		setup  func(f *credFixture)
		opens  bool // the session opens and prepareCandidate refuses
		reason string
	}{
		{"unsupported mode", ModeImportKeyOnly, func(f *credFixture) { f.mutate = func(c *credentialConfig) { c.Mode = "bogus" } }, false, reasonUnsupportedMode},
		{"hold inactive", ModeImportKeyOnly, func(f *credFixture) { f.mutate = func(c *credentialConfig) { c.HoldActive = false } }, false, reasonHoldInvalid},
		{"held generation differs", ModeImportKeyOnly, func(f *credFixture) { f.mutate = func(c *credentialConfig) { c.HeldGeneration = "gen-6" } }, false, reasonHoldInvalid},
		{"no generation", ModeImportKeyOnly, func(f *credFixture) {
			f.mutate = func(c *credentialConfig) { c.SelectedGeneration, c.HeldGeneration = "", "" }
		}, false, reasonHoldInvalid},
		{"remote endpoint", ModeImportKeyOnly, func(f *credFixture) {
			f.mutate = func(c *credentialConfig) { c.LocalEndpoint = "http://example.com:8080" }
		}, false, reasonEndpointInvalid},
		{"endpoint without port", ModeImportKeyOnly, func(f *credFixture) { f.mutate = func(c *credentialConfig) { c.LocalEndpoint = "http://localhost" } }, false, reasonEndpointInvalid},
		{"endpoint with userinfo", ModeImportKeyOnly, func(f *credFixture) {
			f.mutate = func(c *credentialConfig) { c.LocalEndpoint = "http://u:p@localhost:8080" }
		}, false, reasonEndpointInvalid},
		{"nil CLI", ModeImportKeyOnly, func(f *credFixture) { f.mutate = func(c *credentialConfig) { c.RunCLI = nil } }, false, reasonNilSeam},
		{"nil authentication", ModeImportKeyOnly, func(f *credFixture) { f.mutate = func(c *credentialConfig) { c.AuthCheck = nil } }, false, reasonNilSeam},
		{"relative target", ModeImportKeyOnly, func(f *credFixture) {
			f.mutate = func(c *credentialConfig) { c.TargetPath = "node-red/.chirpstack.env" }
		}, false, reasonPathInvalid},
		{"work directory is the target directory", ModeImportKeyOnly, func(f *credFixture) { f.mutate = func(c *credentialConfig) { c.WorkDir = f.targetDir } }, false, reasonPathInvalid},
		{"work directory missing", ModeImportKeyOnly, func(f *credFixture) { f.mutate = func(c *credentialConfig) { c.WorkDir = f.workDir + "-absent" } }, false, reasonPathMissing},
		{"work directory not private", ModeImportKeyOnly, func(f *credFixture) {
			if err := os.Chmod(f.workDir, 0o755); err != nil {
				f.t.Fatal(err)
			}
		}, false, reasonUnsafePath},
		{"target directory group writable", ModeImportKeyOnly, func(f *credFixture) {
			if err := os.Chmod(f.targetDir, 0o775); err != nil {
				f.t.Fatal(err)
			}
		}, false, reasonUnsafePath},
		{"import without a target is not fresh", ModeImportKeyOnly, func(f *credFixture) {}, true, reasonRequiredFileMissing},
		{"fresh over an existing file", ModeFresh, func(f *credFixture) { good(f) }, true, reasonUnexpectedExisting},
		{"invalid UTF-8", ModeImportKeyOnly, func(f *credFixture) {
			writeFile(f.t, f.target, []byte("CHIRPSTACK_API_KEY=a\xffb\n"), 0o600)
		}, true, reasonNonLosslessUTF8},
		{"NUL byte", ModeImportKeyOnly, func(f *credFixture) {
			writeFile(f.t, f.target, []byte("CHIRPSTACK_API_KEY=a\x00b\n"), 0o600)
		}, true, reasonNULByte},
		{"duplicate owned key", ModeImportKeyOnly, func(f *credFixture) {
			writeFile(f.t, f.target, []byte("CHIRPSTACK_API_KEY=a\nCHIRPSTACK_API_KEY=a\n"), 0o600)
		}, true, reasonDuplicateOwnedKey},
		{"export ambiguity", ModeImportKeyOnly, func(f *credFixture) {
			writeFile(f.t, f.target, []byte("export CHIRPSTACK_API_KEY=a\nCHIRPSTACK_API_KEY=b\n"), 0o600)
		}, true, reasonExportAmbiguity},
		{"owned key missing", ModeImportKeyOnly, func(f *credFixture) {
			writeFile(f.t, f.target, []byte("CHIRPSTACK_API_URL="+credEndpoint+"\n"), 0o600)
		}, true, reasonOwnedKeyMissing},
		{"inherited environment conflict", ModeImportKeyOnly, func(f *credFixture) {
			good(f)
			f.inherited = map[string]string{"CHIRPSTACK_APP_SENSORS": "from-environment"}
		}, true, reasonInheritedConflict},
		{"inherited environment conflict on fresh", ModeFresh, func(f *credFixture) {
			f.inherited = map[string]string{"CHIRPSTACK_API_URL": "from-environment"}
		}, true, reasonInheritedConflict},
		{"backup is a symlink", ModeImportKeyOnly, func(f *credFixture) {
			good(f)
			if err := os.Symlink(f.target, f.target+".pre-gen2"); err != nil {
				f.t.Fatal(err)
			}
		}, true, reasonBackupUnsafe},
		{"backup is group readable", ModeImportKeyOnly, func(f *credFixture) {
			good(f)
			writeFile(f.t, f.target+".pre-gen2", []byte("x"), 0o640)
		}, true, reasonBackupUnsafe},
	}
	if os.Geteuid() != 0 {
		cases = append(cases, struct {
			name   string
			mode   Mode
			setup  func(f *credFixture)
			opens  bool
			reason string
		}{"production policy needs root", ModeImportKeyOnly, func(f *credFixture) {
			f.mutate = func(c *credentialConfig) { c.policy = nil }
		}, false, reasonRootRequired})
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newCredFixture(t, tc.mode)
			tc.setup(f)
			s, err := f.open()
			if !tc.opens {
				ce := wantCredentialError(t, err, tc.reason)
				if s != nil {
					t.Fatal("a session was returned with an error")
				}
				noClaim(t, f, ce)
				return
			}
			if err != nil {
				t.Fatalf("open session: %v", err)
			}
			t.Cleanup(func() { _ = s.Close() })
			ce := wantCredentialError(t, s.prepareCandidate(context.Background()), tc.reason)
			noClaim(t, f, ce)
		})
	}
	t.Run("a refused import leaves the file as it was", func(t *testing.T) {
		f := newCredFixture(t, ModeImportKeyOnly)
		writeFile(t, f.target, []byte("CHIRPSTACK_API_KEY=a\nCHIRPSTACK_API_KEY=a\n"), 0o640)
		s := f.mustOpen()
		wantCredentialError(t, s.prepareCandidate(context.Background()), reasonUnsafeMetadata)
		fi, err := os.Stat(f.target)
		if err != nil || fi.Mode().Perm() != 0o640 {
			t.Fatalf("the refused file's mode was changed or lost: %v", err)
		}
	})
}

func TestCredentialsCLIAndTokenValidation(t *testing.T) {
	ctx := context.Background()
	failures := []struct {
		name   string
		stdout string
		exit   int
		err    error
		hook   func(ctx context.Context, argv []string, stdout, stderr io.Writer) (int, error)
		reason string
		code   int
	}{
		{name: "nonzero exit", stdout: "token: " + credToken + "\n", exit: 3, reason: reasonCLIFailed, code: 3},
		{name: "process error", err: errors.New("RAWERR-CANARY"), reason: reasonCLIFailed},
		{name: "no token line", stdout: "created\n", reason: reasonTokenMissing},
		{name: "empty token", stdout: "token:   \n", reason: reasonTokenMissing},
		{name: "two token lines", stdout: "token: a1\ntoken: a1\n", reason: reasonTokenConflict},
		{name: "two different token lines", stdout: "token: a1\ntoken: b2\n", reason: reasonTokenConflict},
		{name: "space inside", stdout: "token: a b\n", reason: reasonTokenInvalid},
		{name: "non-ASCII", stdout: "token: café\n", reason: reasonTokenInvalid},
		{name: "single-quoted", stdout: "token: 'abc'\n", reason: reasonTokenQuoted},
		{name: "double-quoted", stdout: "token: \"abc\"\n", reason: reasonTokenQuoted},
		{name: "trailing quote", stdout: "token: abc'\n", reason: reasonTokenQuoted},
		{name: "output over the limit", stdout: "token: " + credToken + "\n" + strings.Repeat("x", credentialCLIOutputMax), reason: reasonCLIOutputLimit},
		{name: "timeout", hook: func(ctx context.Context, _ []string, _, _ io.Writer) (int, error) {
			<-ctx.Done()
			return 0, ctx.Err()
		}, reason: reasonCLIFailed},
	}
	for _, tc := range failures {
		t.Run(tc.name, func(t *testing.T) {
			f := newCredFixture(t, ModeFresh)
			f.cli.stdout, f.cli.exit, f.cli.err, f.cli.hook = tc.stdout, tc.exit, tc.err, tc.hook
			s := f.mustOpen()
			runCtx := ctx
			if tc.name == "timeout" {
				var cancel context.CancelFunc
				runCtx, cancel = context.WithTimeout(ctx, 50*time.Millisecond)
				defer cancel()
			}
			ce := wantCredentialError(t, s.prepareCandidate(runCtx), tc.reason)
			if ce.Issuance != issuanceUncertain || ce.ExitCode != tc.code {
				t.Fatalf("issuance %q exit %d, want uncertain and %d", ce.Issuance, ce.ExitCode, tc.code)
			}
			if f.cli.calls != 1 || f.auth.calls != 0 {
				t.Fatalf("CLI calls %d, auth calls %d, want 1 and 0", f.cli.calls, f.auth.calls)
			}
			wantEntries(t, f.workDir, "mint.claim")
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			s2 := f.mustOpen()
			wantCredentialError(t, s2.prepareCandidate(ctx), reasonIssuanceUncertain)
			if f.cli.calls != 1 {
				t.Fatalf("a restart ran the CLI again (%d calls)", f.cli.calls)
			}
		})
	}
	t.Run("a CRLF token line and noisy stderr are accepted", func(t *testing.T) {
		f := newCredFixture(t, ModeFresh)
		f.cli.stdout, f.cli.stderr = "log line\r\ntoken: "+credToken+"\r\n", "STDERR-CANARY noise"
		s := f.mustOpen()
		f.mustPrepare(s)
		if f.auth.tokens[0] != credToken {
			t.Fatal("the token was not read from the CRLF line")
		}
	})
	t.Run("authentication failure keeps the candidate and never mints again", func(t *testing.T) {
		f := newCredFixture(t, ModeFresh)
		f.auth.err = errors.New("AUTHERR-CANARY")
		s := f.mustOpen()
		ce := wantCredentialError(t, s.prepareCandidate(ctx), reasonAuthFailed)
		if ce.Issuance != issuanceCandidate {
			t.Fatalf("issuance = %q, want candidate", ce.Issuance)
		}
		wantEntries(t, f.workDir, "mint.candidate", "mint.claim")
		if _, err := s.publish(ctx, freshInput()); err == nil {
			t.Fatal("publish succeeded without an authenticated candidate")
		}
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		f.auth.err = nil
		s2 := f.mustOpen()
		f.mustPrepare(s2)
		if f.cli.calls != 1 || f.auth.calls != 2 {
			t.Fatalf("CLI calls %d, auth calls %d, want 1 and 2", f.cli.calls, f.auth.calls)
		}
	})
}

func TestCredentialsEnvParserAndTokenTable(t *testing.T) {
	loader := []struct {
		name, data, reason string
		apiKey             string
	}{
		{"CRLF and spacing", "  CHIRPSTACK_API_KEY =  abc \r\n", "", "abc"},
		{"double quotes stripped", "CHIRPSTACK_API_KEY=\"abc\"\n", "", "abc"},
		{"one-sided quote stripped", "CHIRPSTACK_API_KEY='abc\n", "", "abc"},
		{"comment and no equals ignored", "# CHIRPSTACK_API_KEY=x\nCHIRPSTACK_API_KEY\n=CHIRPSTACK_API_KEY\nCHIRPSTACK_API_KEY=ok\n", "", "ok"},
		{"empty value", "CHIRPSTACK_API_KEY=\n", "", ""},
		{"unrelated duplicate is fine", "A=1\nA=2\nCHIRPSTACK_API_KEY=x\n", "", "x"},
		{"protected identity key ignored", "DEVICE_EUI=1\nDEVICE_EUI=2\nCHIRPSTACK_API_KEY=x\n", "", "x"},
		{"owned duplicate", "CHIRPSTACK_API_KEY=x\nCHIRPSTACK_API_KEY=x\n", reasonDuplicateOwnedKey, ""},
		{"owned duplicate with an empty first value", "CHIRPSTACK_API_KEY=\nCHIRPSTACK_API_KEY=x\n", reasonDuplicateOwnedKey, ""},
		{"NUL", "CHIRPSTACK_API_KEY=x\x00\n", reasonNULByte, ""},
		{"bad UTF-8", "CHIRPSTACK_API_KEY=\xc3\x28\n", reasonNonLosslessUTF8, ""},
		{"export of an owned key", "export CHIRPSTACK_API_KEY=x\n", reasonExportAmbiguity, ""},
		{"export of an unrelated key", "export OTHER=x\nCHIRPSTACK_API_KEY=x\n", "", "x"},
	}
	for _, tc := range loader {
		t.Run(tc.name, func(t *testing.T) {
			env, reason := parseCredentialEnv([]byte(tc.data), nil)
			if reason != tc.reason {
				t.Fatalf("reason = %q, want %q", reason, tc.reason)
			}
			if reason == "" && env.owned[credentialKeyAPIKey].Value != tc.apiKey {
				t.Fatalf("API key value differs from the loader's")
			}
		})
	}
	t.Run("replacing a value keeps every other byte", func(t *testing.T) {
		data := []byte("A=1\r\nCHIRPSTACK_API_KEY = \"old\" \r\nB=2")
		env, reason := parseCredentialEnv(data, nil)
		if reason != "" {
			t.Fatal(reason)
		}
		v := env.owned[credentialKeyAPIKey]
		got := string(credentialReplaceValue(data, v, "NEW"))
		if got != "A=1\r\nCHIRPSTACK_API_KEY = NEW \r\nB=2" {
			t.Fatal("replacement changed bytes outside the value")
		}
		other := credentialReplaceValue(data, v, "OTHER-VALUE")
		env2, _ := parseCredentialEnv(other, nil)
		if credentialMaskedSum(data, v) != credentialMaskedSum(other, env2.owned[credentialKeyAPIKey]) {
			t.Fatal("masked sums differ for the same layout")
		}
		if credentialSum(data) == credentialSum(other) {
			t.Fatal("full sums are equal for different bytes")
		}
	})
	t.Run("inherited owned variables conflict", func(t *testing.T) {
		if _, reason := parseCredentialEnv([]byte("A=1\n"), map[string]string{"CHIRPSTACK_PROFILE_UC512": "x"}); reason != reasonInheritedConflict {
			t.Fatalf("reason = %q", reason)
		}
		if _, reason := parseCredentialEnv([]byte("A=1\n"), map[string]string{"UNRELATED": "x", "CHIRPSTACK_API_KEY": ""}); reason != "" {
			t.Fatalf("reason = %q", reason)
		}
	})
	t.Run("endpoints", func(t *testing.T) {
		good := []string{"http://localhost:8080", "https://127.0.0.1:8443", "http://[::1]:8080", "http://localhost:8080/"}
		bad := []string{"", "localhost:8080", "ftp://localhost:21", "http://localhost", "http://localhost:0", "http://localhost:65536",
			"http://localhost:08080", "http://example.com:8080", "http://10.0.0.1:8080", "http://u@localhost:8080",
			"http://localhost:8080/x", "http://localhost:8080?x=1", "http://localhost:8080#f", "http://localhost:8080 ", "http://LOCALHOST.example:8080"}
		for _, e := range good {
			if !validateLoopbackEndpoint(e) {
				t.Errorf("endpoint %q was refused", e)
			}
		}
		for _, e := range bad {
			if validateLoopbackEndpoint(e) {
				t.Errorf("endpoint %q was accepted", e)
			}
		}
	})
}

func TestCredentialsClaimLockAndRecovery(t *testing.T) {
	ctx := context.Background()
	t.Run("the work directory lock admits one session", func(t *testing.T) {
		f := newCredFixture(t, ModeFresh)
		first := f.mustOpen()
		var wg sync.WaitGroup
		failures := make(chan string, 4)
		for i := 0; i < 4; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				s, err := f.open()
				if err == nil {
					_ = s.Close()
					failures <- "a second session opened while the first held the lock"
					return
				}
				var ce *credentialError
				if !errors.As(err, &ce) || ce.Reason != reasonBusy {
					failures <- "a second open failed for another reason"
				}
			}()
		}
		wg.Wait()
		close(failures)
		for msg := range failures {
			t.Fatal(msg)
		}
		if f.cli.calls != 0 {
			t.Fatal("the CLI ran for a refused session")
		}
		if err := first.Close(); err != nil {
			t.Fatal(err)
		}
		f.mustOpen()
	})
	t.Run("a claim without a candidate is uncertain even in a new process", func(t *testing.T) {
		f := newCredFixture(t, ModeFresh)
		f.cli.err = errors.New("RAWERR-CANARY")
		s := f.mustOpen()
		wantCredentialError(t, s.prepareCandidate(ctx), reasonCLIFailed)
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		f.cli.err = nil
		s2 := f.mustOpen()
		ce := wantCredentialError(t, s2.prepareCandidate(ctx), reasonIssuanceUncertain)
		if ce.Issuance != issuanceUncertain || f.cli.calls != 1 || f.auth.calls != 0 {
			t.Fatalf("issuance %q, CLI %d, auth %d, want uncertain, 1, 0", ce.Issuance, f.cli.calls, f.auth.calls)
		}
	})
	t.Run("an orphan candidate is refused", func(t *testing.T) {
		f := newCredFixture(t, ModeFresh)
		writeFile(t, filepath.Join(f.workDir, "mint.candidate"), []byte("whatever"), 0o600)
		s := f.mustOpen()
		wantCredentialError(t, s.prepareCandidate(ctx), reasonOrphanCandidate)
		if f.cli.calls != 0 {
			t.Fatal("the CLI ran with an orphan candidate present")
		}
	})
	t.Run("a durable candidate is reused only for the same recorded binding", func(t *testing.T) {
		f := newCredFixture(t, ModeFresh)
		s := f.mustOpen()
		f.mustPrepare(s)
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		mismatches := []struct {
			name string
			mod  func(c *credentialConfig)
		}{
			{"other generation", func(c *credentialConfig) { c.SelectedGeneration, c.HeldGeneration = "gen-8", "gen-8" }},
			{"other mode", func(c *credentialConfig) { c.Mode = ModeImportKeyOnly }},
			{"other endpoint", func(c *credentialConfig) { c.LocalEndpoint = "http://localhost:9090" }},
			{"other target name", func(c *credentialConfig) { c.TargetPath = filepath.Join(filepath.Dir(c.TargetPath), "other.env") }},
		}
		for _, m := range mismatches {
			f.mutate = m.mod
			if m.name == "other mode" {
				writeFile(t, f.target, []byte(importOriginal(credOldKey)), 0o600)
			}
			s2 := f.mustOpen()
			wantCredentialError(t, s2.prepareCandidate(ctx), reasonClaimMismatch)
			if err := s2.Close(); err != nil {
				t.Fatal(err)
			}
		}
		f.mutate = nil
		_ = os.Remove(f.target)
		s3 := f.mustOpen()
		f.mustPrepare(s3)
		if f.cli.calls != 1 || f.auth.calls != 2 {
			t.Fatalf("CLI calls %d, auth calls %d, want 1 and 2", f.cli.calls, f.auth.calls)
		}
	})
	t.Run("a different target directory is a different binding", func(t *testing.T) {
		f := newCredFixture(t, ModeFresh)
		s := f.mustOpen()
		f.mustPrepare(s)
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		other := filepath.Join(f.root, "elsewhere")
		mkdirMode(t, other, 0o755)
		f.mutate = func(c *credentialConfig) { c.TargetPath = filepath.Join(other, ".chirpstack.env") }
		s2 := f.mustOpen()
		wantCredentialError(t, s2.prepareCandidate(ctx), reasonClaimMismatch)
	})
	t.Run("damaged recovery state is refused", func(t *testing.T) {
		f := newCredFixture(t, ModeFresh)
		s := f.mustOpen()
		f.mustPrepare(s)
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		claimPath := filepath.Join(f.workDir, "mint.claim")
		candPath := filepath.Join(f.workDir, "mint.candidate")
		candidate, err := os.ReadFile(candPath)
		if err != nil {
			t.Fatal(err)
		}
		writeFile(t, candPath, []byte(strings.Replace(string(candidate), "generation=gen-7", "generation=gen-9", 1)), 0o600)
		s2 := f.mustOpen()
		wantCredentialError(t, s2.prepareCandidate(ctx), reasonCandidateInvalid)
		if err := s2.Close(); err != nil {
			t.Fatal(err)
		}
		writeFile(t, claimPath, []byte("truncated"), 0o600)
		s3 := f.mustOpen()
		wantCredentialError(t, s3.prepareCandidate(ctx), reasonClaimInvalid)
		if f.cli.calls != 1 {
			t.Fatalf("CLI calls = %d, want 1", f.cli.calls)
		}
	})
	t.Run("claim and candidate round trip exactly", func(t *testing.T) {
		claim := credentialClaim{Generation: "gen-7", Mode: "fresh", Endpoint: credEndpoint, TargetDirDev: 7, TargetDirIno: 9, TargetName: ".chirpstack.env", Snapshot: "absent", Masked: "-"}
		got, ok := decodeCredentialClaim(claim.encode())
		if !ok || got != claim {
			t.Fatal("claim did not round trip")
		}
		cand := append(claim.encode(), []byte("token="+credToken+"\n")...)
		gotClaim, token, ok := decodeCredentialCandidate(cand)
		if !ok || gotClaim != claim || token != credToken {
			t.Fatal("candidate did not round trip")
		}
		for _, bad := range []string{"", "x", strings.Replace(string(claim.encode()), "mode=", "mode =", 1), string(claim.encode()) + "extra=1\n"} {
			if _, ok := decodeCredentialClaim([]byte(bad)); ok {
				t.Fatal("a malformed claim was accepted")
			}
		}
	})
}

func TestCredentialsHostileFilesystem(t *testing.T) {
	ctx := context.Background()
	t.Run("leaf kinds that are not one private regular file", func(t *testing.T) {
		kinds := []struct {
			name   string
			make   func(f *credFixture)
			reason string
			links  int
			left   bool
		}{
			{"symlink to a file", func(f *credFixture) {
				writeFile(f.t, filepath.Join(f.root, "real"), []byte("CHIRPSTACK_API_KEY=x\n"), 0o600)
				if err := os.Symlink(filepath.Join(f.root, "real"), f.target); err != nil {
					f.t.Fatal(err)
				}
			}, reasonUnsafeEntry, 0, false},
			{"dangling symlink", func(f *credFixture) {
				if err := os.Symlink(filepath.Join(f.root, "nowhere"), f.target); err != nil {
					f.t.Fatal(err)
				}
			}, reasonUnsafeEntry, 0, false},
			{"hard link", func(f *credFixture) {
				writeFile(f.t, f.target, []byte("CHIRPSTACK_API_KEY=x\n"), 0o600)
				if err := os.Link(f.target, filepath.Join(f.root, "second-name")); err != nil {
					f.t.Fatal(err)
				}
			}, reasonUnsafeEntry, 2, false},
			{"hard link with a staging leftover", func(f *credFixture) {
				writeFile(f.t, f.target, []byte("CHIRPSTACK_API_KEY=x\n"), 0o600)
				if err := os.Link(f.target, filepath.Join(f.root, "second-name")); err != nil {
					f.t.Fatal(err)
				}
				mkdirMode(f.t, filepath.Join(f.targetDir, "..chirpstack.env.tmp-abcd1234"), 0o700)
			}, reasonUnsafeEntry, 2, true},
			{"FIFO", func(f *credFixture) {
				if err := unix.Mkfifo(f.target, 0o600); err != nil {
					f.t.Fatal(err)
				}
			}, reasonUnsafeEntry, 0, false},
			{"directory", func(f *credFixture) { mkdirMode(f.t, f.target, 0o700) }, reasonUnsafeEntry, 0, false},
			{"group-readable file", func(f *credFixture) {
				writeFile(f.t, f.target, []byte("CHIRPSTACK_API_KEY=x\n"), 0o640)
			}, reasonUnsafeMetadata, 0, false},
		}
		for _, tc := range kinds {
			t.Run(tc.name, func(t *testing.T) {
				f := newCredFixture(t, ModeImportKeyOnly)
				tc.make(f)
				before, _ := os.Lstat(f.target)
				s := f.mustOpen()
				done := make(chan error, 1)
				go func() { done <- s.prepareCandidate(ctx) }()
				var err error
				select {
				case err = <-done:
				case <-time.After(10 * time.Second):
					t.Fatal("prepareCandidate blocked on a special file")
				}
				ce := wantCredentialError(t, err, tc.reason)
				if ce.LinkCount != tc.links || ce.StagingLeftover != tc.left {
					t.Fatalf("link count %d leftover %t, want %d and %t", ce.LinkCount, ce.StagingLeftover, tc.links, tc.left)
				}
				if f.cli.calls != 0 {
					t.Fatal("the CLI ran before the target was refused")
				}
				wantEntries(t, f.workDir)
				after, _ := os.Lstat(f.target)
				if before.Mode() != after.Mode() {
					t.Fatal("the refused target's mode was changed")
				}
			})
		}
	})
	t.Run("a FIFO in place of the backup returns at once", func(t *testing.T) {
		f := newCredFixture(t, ModeImportKeyOnly)
		writeFile(t, f.target, []byte(importOriginal(credOldKey)), 0o600)
		if err := unix.Mkfifo(f.target+".pre-gen2", 0o600); err != nil {
			t.Fatal(err)
		}
		s := f.mustOpen()
		done := make(chan error, 1)
		go func() { done <- s.prepareCandidate(ctx) }()
		select {
		case err := <-done:
			wantCredentialError(t, err, reasonBackupUnsafe)
		case <-time.After(10 * time.Second):
			t.Fatal("prepareCandidate blocked on a FIFO backup")
		}
	})
	t.Run("fresh refuses a dangling symlink at the target", func(t *testing.T) {
		f := newCredFixture(t, ModeFresh)
		if err := os.Symlink(filepath.Join(f.root, "nowhere"), f.target); err != nil {
			t.Fatal(err)
		}
		s := f.mustOpen()
		wantCredentialError(t, s.prepareCandidate(ctx), reasonUnexpectedExisting)
	})
	t.Run("symlinked directories fail the walk", func(t *testing.T) {
		f := newCredFixture(t, ModeFresh)
		link := filepath.Join(f.root, "link-to-target")
		if err := os.Symlink(f.targetDir, link); err != nil {
			t.Fatal(err)
		}
		f.mutate = func(c *credentialConfig) { c.TargetPath = filepath.Join(link, ".chirpstack.env") }
		_, err := f.open()
		wantCredentialError(t, err, reasonUnsafePath)
		workLink := filepath.Join(f.root, "link-to-work")
		if err := os.Symlink(f.workDir, workLink); err != nil {
			t.Fatal(err)
		}
		f.mutate = func(c *credentialConfig) { c.WorkDir = workLink }
		_, err = f.open()
		wantCredentialError(t, err, reasonUnsafePath)
		wantEntries(t, f.workDir)
		wantEntries(t, f.targetDir)
	})
	t.Run("a symlinked work file is refused", func(t *testing.T) {
		f := newCredFixture(t, ModeFresh)
		writeFile(t, filepath.Join(f.root, "real-claim"), []byte("x"), 0o600)
		if err := os.Symlink(filepath.Join(f.root, "real-claim"), filepath.Join(f.workDir, "mint.claim")); err != nil {
			t.Fatal(err)
		}
		s := f.mustOpen()
		ce := wantCredentialError(t, s.prepareCandidate(ctx), reasonUnsafeEntry)
		if ce.Issuance != issuanceUncertain || f.cli.calls != 0 {
			t.Fatalf("issuance %q CLI %d, want uncertain and 0", ce.Issuance, f.cli.calls)
		}
	})
}

// armPublish arms hooks only after the candidate exists, so a fault applies
// to publication and not to issuance.
func prepared(t *testing.T, mode Mode) (*credFixture, *credentialSession) {
	t.Helper()
	f := newCredFixture(t, mode)
	if mode == ModeImportKeyOnly {
		writeFile(t, f.target, []byte(importOriginal(credOldKey)), 0o600)
	}
	s := f.mustOpen()
	f.mustPrepare(s)
	return f, s
}

func requireUntouched(t *testing.T, f *credFixture) {
	t.Helper()
	if f.mode == ModeImportKeyOnly {
		requireBytes(t, f.target, []byte(importOriginal(credOldKey)))
		wantEntries(t, f.targetDir, ".chirpstack.env")
	} else {
		wantEntries(t, f.targetDir)
	}
}

func TestCredentialsSnapshotAndStageFaults(t *testing.T) {
	ctx := context.Background()
	t.Run("a changed target is refused before any replace", func(t *testing.T) {
		f, s := prepared(t, ModeImportKeyOnly)
		changed := []byte(importOriginal(credOldKey) + "\nEXTRA=1")
		writeFile(t, f.target, changed, 0o600)
		_, err := s.publish(ctx, credentialPublishInput{})
		ce := wantCredentialError(t, err, reasonSnapshotChanged)
		if ce.Published {
			t.Fatal("a refused publish reported published")
		}
		requireBytes(t, f.target, changed)
		wantEntries(t, f.targetDir, ".chirpstack.env")
	})
	t.Run("a change between staging and rename is caught", func(t *testing.T) {
		f, s := prepared(t, ModeImportKeyOnly)
		changed := []byte(importOriginal(credOldKey) + "\nRACE=1")
		orig := f.ops.Fsync
		fired := false
		f.ops.Fsync = func(fd int) error {
			if !fired && fdIsDir(fd) && fd != s.targetFD && fd != s.workFD {
				fired = true
				writeFile(t, f.target, changed, 0o600)
			}
			return orig(fd)
		}
		_, err := s.publish(ctx, credentialPublishInput{})
		ce := wantCredentialError(t, err, reasonSnapshotChanged)
		if !fired || ce.Published || len(ce.CleanupErrors) != 0 {
			t.Fatalf("fired %t published %t cleanup %d, want true, false, 0", fired, ce.Published, len(ce.CleanupErrors))
		}
		requireBytes(t, f.target, changed)
		wantEntries(t, f.targetDir, ".chirpstack.env")
	})
	faults := []struct {
		name   string
		mode   Mode
		arm    func(f *credFixture, s *credentialSession)
		phase  string
		reason string
		os     string
	}{
		{"stage directory create", ModeImportKeyOnly, func(f *credFixture, s *credentialSession) {
			f.ops.Mkdirat = func(int, string, uint32) error { return unix.ENOSPC }
		}, phaseStage, reasonOSError, "ENOSPC"},
		{"stage file create", ModeImportKeyOnly, func(f *credFixture, s *credentialSession) {
			orig := f.ops.Openat
			f.ops.Openat = func(dirfd int, p string, flags int, mode uint32) (int, error) {
				if p == "env" && flags&unix.O_EXCL != 0 {
					return -1, unix.EACCES
				}
				return orig(dirfd, p, flags, mode)
			}
		}, phaseStage, reasonOSError, "EACCES"},
		{"stage write ENOSPC", ModeFresh, func(f *credFixture, s *credentialSession) {
			orig := f.ops.Write
			f.ops.Write = func(fd int, p []byte) (int, error) {
				if fdIsDir(fd) {
					return orig(fd, p)
				}
				return 0, unix.ENOSPC
			}
		}, phaseStage, reasonOSError, "ENOSPC"},
		{"stage zero-byte write", ModeFresh, func(f *credFixture, s *credentialSession) {
			f.ops.Write = func(int, []byte) (int, error) { return 0, nil }
		}, phaseStage, reasonShortWrite, ""},
		{"stage data fsync", ModeImportKeyOnly, func(f *credFixture, s *credentialSession) {
			orig := f.ops.Fsync
			f.ops.Fsync = func(fd int) error {
				if !fdIsDir(fd) {
					return unix.EIO
				}
				return orig(fd)
			}
		}, phaseFlush, reasonOSError, "EIO"},
		{"stage directory fsync", ModeFresh, func(f *credFixture, s *credentialSession) {
			orig := f.ops.Fsync
			f.ops.Fsync = func(fd int) error {
				if fdIsDir(fd) && fd != s.targetFD && fd != s.workFD {
					return unix.EIO
				}
				return orig(fd)
			}
		}, phaseFlush, reasonOSError, "EIO"},
		{"stage file close", ModeFresh, func(f *credFixture, s *credentialSession) {
			orig := f.ops.Close
			armed := true
			f.ops.Close = func(fd int) error {
				if armed {
					armed = false
					_ = orig(fd)
					return unix.EIO
				}
				return orig(fd)
			}
		}, phaseStage, reasonOSError, "EIO"},
		{"replace rename", ModeImportKeyOnly, func(f *credFixture, s *credentialSession) {
			f.ops.Renameat = func(int, string, int, string) error { return unix.EXDEV }
		}, phasePublish, reasonOSError, "EXDEV"},
		{"create-only link", ModeFresh, func(f *credFixture, s *credentialSession) {
			f.ops.Linkat = func(int, string, int, string, int) error { return unix.EPERM }
		}, phasePublish, reasonOSError, "EPERM"},
		{"create-only link finds the name taken", ModeFresh, func(f *credFixture, s *credentialSession) {
			orig := f.ops.Linkat
			f.ops.Linkat = func(od int, op string, nd int, np string, fl int) error {
				writeFile(f.t, f.target, []byte("someone else"), 0o600)
				return orig(od, op, nd, np, fl)
			}
		}, phasePublish, reasonUnexpectedExisting, "EEXIST"},
	}
	for _, tc := range faults {
		t.Run("fault: "+tc.name, func(t *testing.T) {
			f, s := prepared(t, tc.mode)
			tc.arm(f, s)
			_, err := s.publish(ctx, freshInput())
			ce := wantCredentialError(t, err, tc.reason)
			if ce.Phase != tc.phase || ce.OSCode != tc.os || ce.Published {
				t.Fatalf("phase %q os %q published %t, want %q %q false", ce.Phase, ce.OSCode, ce.Published, tc.phase, tc.os)
			}
			if len(ce.CleanupErrors) != 0 {
				t.Fatalf("cleanup errors = %d, want 0", len(ce.CleanupErrors))
			}
			if tc.name == "create-only link finds the name taken" {
				requireBytes(t, f.target, []byte("someone else"))
				wantEntries(t, f.targetDir, ".chirpstack.env")
				return
			}
			requireUntouched(t, f)
		})
	}
	t.Run("partial writes still complete", func(t *testing.T) {
		f, s := prepared(t, ModeFresh)
		orig := f.ops.Write
		f.ops.Write = func(fd int, p []byte) (int, error) {
			if len(p) > 1 {
				p = p[:1]
			}
			return orig(fd, p)
		}
		if _, err := s.publish(ctx, freshInput()); err != nil {
			t.Fatalf("publish with one-byte writes: %v", err)
		}
		requireBytes(t, f.target, []byte(ownedLines(credToken, "\n")))
	})
	t.Run("issuance faults", func(t *testing.T) {
		arms := []struct {
			name        string
			arm         func(f *credFixture, s *credentialSession)
			issuance    string
			claim       bool
			calls       int
			restart     string // reason a new process gets; "" means it reuses a candidate
			restartCall int
		}{
			{"claim file fsync", func(f *credFixture, s *credentialSession) {
				orig := f.ops.Fsync
				f.ops.Fsync = func(fd int) error {
					if !fdIsDir(fd) {
						return unix.EIO
					}
					return orig(fd)
				}
			}, issuanceNone, false, 0, "", 1},
			{"claim directory fsync", func(f *credFixture, s *credentialSession) {
				orig := f.ops.Fsync
				f.ops.Fsync = func(fd int) error {
					if fd == s.workFD {
						return unix.EIO
					}
					return orig(fd)
				}
			}, issuanceNone, true, 0, reasonIssuanceUncertain, 0},
			{"candidate write after the CLI", func(f *credFixture, s *credentialSession) {
				orig := f.ops.Write
				f.ops.Write = func(fd int, p []byte) (int, error) {
					if f.cli.calls > 0 {
						return 0, unix.ENOSPC
					}
					return orig(fd, p)
				}
			}, issuanceUncertain, true, 1, reasonIssuanceUncertain, 1},
			{"candidate rename", func(f *credFixture, s *credentialSession) {
				f.ops.Renameat = func(int, string, int, string) error { return unix.EIO }
			}, issuanceUncertain, true, 1, reasonIssuanceUncertain, 1},
			{"candidate directory fsync", func(f *credFixture, s *credentialSession) {
				orig := f.ops.Fsync
				f.ops.Fsync = func(fd int) error {
					if fd == s.workFD && f.cli.calls > 0 {
						return unix.EIO
					}
					return orig(fd)
				}
			}, issuanceUncertain, true, 1, "", 1},
		}
		for _, a := range arms {
			t.Run(a.name, func(t *testing.T) {
				f := newCredFixture(t, ModeFresh)
				s := f.mustOpen()
				a.arm(f, s)
				ce := wantCredentialError(t, s.prepareCandidate(ctx), "")
				if ce.Issuance != a.issuance || f.cli.calls != a.calls {
					t.Fatalf("issuance %q CLI %d, want %q and %d", ce.Issuance, f.cli.calls, a.issuance, a.calls)
				}
				if _, err := os.Lstat(filepath.Join(f.workDir, "mint.claim")); (err == nil) != a.claim {
					t.Fatalf("claim present = %t, want %t", err == nil, a.claim)
				}
				if err := s.Close(); err != nil {
					t.Fatal(err)
				}
				f.ops = newFSOps()
				s2 := f.mustOpen()
				err := s2.prepareCandidate(ctx)
				if a.restart != "" {
					wantCredentialError(t, err, a.restart)
				} else if err != nil {
					t.Fatalf("restart: %v", err)
				}
				if f.cli.calls != a.restartCall {
					t.Fatalf("CLI calls after restart = %d, want %d", f.cli.calls, a.restartCall)
				}
			})
		}
	})
}

func TestCredentialsPostPublicationFaultsAndResume(t *testing.T) {
	ctx := context.Background()
	faults := []struct {
		name   string
		mode   Mode
		arm    func(f *credFixture, s *credentialSession)
		phase  string
		reason string
		os     string
		link   int
		how    string
		resume string // reason a fresh process gets when it publishes again; "" means it resumes
		clean  int
	}{
		{"verify read after rename", ModeImportKeyOnly, func(f *credFixture, s *credentialSession) {
			origRename, origRead := f.ops.Renameat, f.ops.Read
			renamed := false
			f.ops.Renameat = func(od int, op string, nd int, np string) error {
				err := origRename(od, op, nd, np)
				renamed = err == nil
				return err
			}
			f.ops.Read = func(fd int, p []byte) (int, error) {
				if renamed {
					return 0, unix.EIO
				}
				return origRead(fd, p)
			}
		}, phaseRead, reasonOSError, "EIO", 0, "rename", "", 0},
		{"target directory fsync after rename", ModeImportKeyOnly, func(f *credFixture, s *credentialSession) {
			orig := f.ops.Fsync
			f.ops.Fsync = func(fd int) error {
				if fd == s.targetFD {
					return unix.EIO
				}
				return orig(fd)
			}
		}, phaseFlush, reasonOSError, "EIO", 0, "rename", "", 0},
		{"target directory fsync after link", ModeFresh, func(f *credFixture, s *credentialSession) {
			orig := f.ops.Fsync
			f.ops.Fsync = func(fd int) error {
				if fd == s.targetFD {
					return unix.EIO
				}
				return orig(fd)
			}
		}, phaseFlush, reasonOSError, "EIO", 0, "link", "", 0},
		{"stage directory removal", ModeImportKeyOnly, func(f *credFixture, s *credentialSession) {
			orig := f.ops.Unlinkat
			f.ops.Unlinkat = func(dirfd int, p string, flags int) error {
				if flags&unix.AT_REMOVEDIR != 0 {
					return unix.EBUSY
				}
				return orig(dirfd, p, flags)
			}
		}, phaseCleanup, reasonCleanupFailed, "", 0, "rename", "", 1},
		{"private stage link removal after link", ModeFresh, func(f *credFixture, s *credentialSession) {
			orig := f.ops.Unlinkat
			f.ops.Unlinkat = func(dirfd int, p string, flags int) error {
				if p == "env" {
					return unix.EIO
				}
				return orig(dirfd, p, flags)
			}
		}, phaseValidate, reasonUnsafeEntry, "", 2, "link", reasonUnsafeEntry, 2},
	}
	for _, tc := range faults {
		t.Run(tc.name, func(t *testing.T) {
			f, s := prepared(t, tc.mode)
			original := f.cli.calls
			tc.arm(f, s)
			_, err := s.publish(ctx, freshInput())
			ce := wantCredentialError(t, err, tc.reason)
			if ce.Phase != tc.phase || ce.OSCode != tc.os || !ce.Published || ce.Publication != tc.how || ce.LinkCount != tc.link || len(ce.CleanupErrors) != tc.clean {
				t.Fatalf("phase %q os %q published %t publication %q links %d cleanup %d, want %q %q true %q %d %d",
					ce.Phase, ce.OSCode, ce.Published, ce.Publication, ce.LinkCount, len(ce.CleanupErrors), tc.phase, tc.os, tc.how, tc.link, tc.clean)
			}
			if tc.link == 2 && !ce.StagingLeftover {
				t.Fatal("the link-count diagnostic did not report the staging leftover")
			}
			wantEntries(t, f.workDir, "mint.candidate", "mint.claim")
			if tc.mode == ModeImportKeyOnly {
				requireBytes(t, f.target, []byte(importWant()))
			} else {
				requireBytes(t, f.target, []byte(ownedLines(credToken, "\n")))
			}
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			f.ops = newFSOps()
			s2 := f.mustOpen()
			f.mustPrepare(s2)
			kind, err := s2.publish(ctx, freshInput())
			if tc.resume != "" {
				wantCredentialError(t, err, tc.resume)
			} else if err != nil || kind != "resume" {
				t.Fatalf("resume = %q, %v, want resume", kind, err)
			}
			if f.cli.calls != original {
				t.Fatalf("the CLI ran again (%d calls)", f.cli.calls)
			}
		})
	}
	t.Run("a close fault on the session keeps the recovery state and reports it", func(t *testing.T) {
		f, s := prepared(t, ModeFresh)
		if _, err := s.publish(ctx, freshInput()); err != nil {
			t.Fatal(err)
		}
		orig := f.ops.Close
		f.ops.Close = func(fd int) error {
			_ = orig(fd)
			return unix.EIO
		}
		ce := wantCredentialError(t, s.Close(), reasonOSError)
		if ce.Phase != phaseCleanup || !ce.Published {
			t.Fatalf("phase %q published %t, want cleanup and true", ce.Phase, ce.Published)
		}
		wantEntries(t, f.workDir, "mint.candidate", "mint.claim")
		requirePrivate(t, f.target)
	})
	t.Run("publishing before a candidate exists is refused", func(t *testing.T) {
		f := newCredFixture(t, ModeFresh)
		s := f.mustOpen()
		_, err := s.publish(ctx, freshInput())
		wantCredentialError(t, err, reasonNotPrepared)
	})
}

func TestCredentialsErrorSanitization(t *testing.T) {
	ctx := context.Background()
	canaries := []string{credToken, credOldKey, "STDOUT-CANARY", "STDERR-CANARY", "RAWERR-CANARY", "AUTHERR-CANARY", "PATHCANARY", "ARGV-CANARY"}
	check := func(t *testing.T, scenario string, err error, f *credFixture) {
		t.Helper()
		if err == nil {
			t.Fatalf("%s: no error", scenario)
		}
		if errors.Unwrap(err) != nil {
			t.Fatalf("%s: the error has a cause", scenario)
		}
		var ce *credentialError
		if !errors.As(err, &ce) {
			t.Fatalf("%s: not a credentialError", scenario)
		}
		text := err.Error() + fmt.Sprintf("|%v|%+v|%#v", err, ce, ce) + strings.Join(f.cli.argvs0(), " ")
		for _, c := range ce.CleanupErrors {
			text += c.Phase + c.Reason + c.OSCode
		}
		for i, canary := range canaries {
			if canary == credToken || canary == credOldKey || canary == "ARGV-CANARY" {
				// argv is fixed; the secrets must still not appear anywhere.
				if strings.Contains(text, canary) {
					t.Fatalf("%s: canary %d leaked", scenario, i)
				}
				continue
			}
			if strings.Contains(text, canary) {
				t.Fatalf("%s: canary %d leaked", scenario, i)
			}
		}
	}
	t.Run("CLI failure with output and error canaries", func(t *testing.T) {
		f := newCredFixture(t, ModeFresh)
		f.cli.stdout, f.cli.stderr = "STDOUT-CANARY token: "+credToken+"\ntoken: "+credToken+"\n", "STDERR-CANARY "+credToken
		f.cli.err = errors.New("RAWERR-CANARY " + credToken)
		check(t, "cli", f.mustOpen().prepareCandidate(ctx), f)
	})
	t.Run("authentication failure", func(t *testing.T) {
		f := newCredFixture(t, ModeFresh)
		f.auth.err = fmt.Errorf("AUTHERR-CANARY %s", credToken)
		check(t, "auth", f.mustOpen().prepareCandidate(ctx), f)
	})
	t.Run("unsafe target with a path error carrying a canary", func(t *testing.T) {
		f := newCredFixture(t, ModeImportKeyOnly)
		writeFile(t, f.target, []byte(importOriginal(credOldKey)), 0o600)
		orig := f.ops.Openat
		f.ops.Openat = func(dirfd int, p string, flags int, mode uint32) (int, error) {
			if p == ".chirpstack.env" {
				return -1, &os.PathError{Op: "openat", Path: f.target + "RAWERR-CANARY", Err: unix.EIO}
			}
			return orig(dirfd, p, flags, mode)
		}
		check(t, "path error", f.mustOpen().prepareCandidate(ctx), f)
	})
	t.Run("publication faults after the key exists", func(t *testing.T) {
		f, s := prepared(t, ModeFresh)
		orig := f.ops.Fsync
		f.ops.Fsync = func(fd int) error {
			if fd == s.targetFD {
				return &os.PathError{Op: "fsync", Path: f.target + "RAWERR-CANARY", Err: unix.EIO}
			}
			return orig(fd)
		}
		_, err := s.publish(ctx, freshInput())
		check(t, "publish", err, f)
	})
	t.Run("unknown errors are classified without text", func(t *testing.T) {
		for _, err := range []error{nil, errors.New("RAWERR-CANARY"), &os.PathError{Op: "x", Path: "PATHCANARY", Err: unix.EIO}, unix.Errno(9999)} {
			code := credentialOSCode(err)
			if strings.Contains(code, "CANARY") {
				t.Fatal("an OS code carries text")
			}
		}
		if credentialOSCode(&os.PathError{Err: unix.ENOSPC}) != "ENOSPC" || credentialOSCode(errors.New("x")) != "IO_FAILED" {
			t.Fatal("OS code classification is wrong")
		}
	})
}

func (c *fakeCredentialCLI) argvs0() []string {
	var all []string
	for _, argv := range c.argvs {
		all = append(all, argv...)
	}
	return all
}
