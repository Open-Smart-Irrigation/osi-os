//go:build linux && c3integration

package provision

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/chirpstack/chirpstack/api/go/v4/api"
	"github.com/chirpstack/chirpstack/api/go/v4/common"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
)

// C3: the accepted credential, profile-repair and gateway paths against a real,
// disposable ChirpStack 4.20.2 SQLite service and Redis 6.2.14, built only with
// the c3integration tag and started by testdata/c3/run-c3.sh. Selected without
// that fixture these tests fail; they never skip. The client is the product's
// generated v4.16.2 client. No key, token or CLI output is ever printed: the
// accepted session errors are fixed words, and server or CLI text stays in
// private buffers.

const (
	// The pinned amd64 image's config digest, which podman reports as the
	// image id.
	c3ImageID = "0cb10cc95c9aae28244b946356458e689a2f13245f53d9297c3f843390839cc9"
	// A documented example gateway EUI; the service is disposable.
	c3GatewayEUI = "0016C001F1000001"
)

type c3Env struct {
	endpoint  string // http://127.0.0.1:<port>
	host      string // 127.0.0.1:<port>
	container string // the ChirpStack container
}

// c3Fixture positively identifies the disposable service: an explicit
// loopback endpoint and a container of the pinned image. That the endpoint and
// the container are one service is shown by the token test, because only that
// container's random API secret can sign a token the endpoint accepts.
func c3Fixture(t *testing.T) c3Env {
	t.Helper()
	env := c3Env{endpoint: os.Getenv("OSI_C3_ENDPOINT"), container: os.Getenv("OSI_C3_CONTAINER")}
	if env.endpoint == "" || env.container == "" {
		t.Fatal("C3 was selected without its disposable fixture: OSI_C3_ENDPOINT and OSI_C3_CONTAINER are required")
	}
	u, err := url.Parse(env.endpoint)
	if err != nil || !validateLoopbackEndpoint(env.endpoint) || u.Scheme != "http" || u.Hostname() != "127.0.0.1" || u.Path != "" {
		t.Fatal("the C3 endpoint is not a plain http://127.0.0.1:<port> fixture address")
	}
	env.host = u.Host
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	image, err := exec.CommandContext(ctx, "podman", "inspect", "--format", "{{.Image}}", env.container).Output()
	if err != nil || strings.TrimSpace(string(image)) != c3ImageID {
		t.Fatal("the C3 container is missing or does not run the pinned ChirpStack image")
	}
	return env
}

// ---- generated-client access ----

type c3Calls struct {
	mu      sync.Mutex
	methods []string
}

func (c *c3Calls) add(method string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.methods = append(c.methods, method)
}

// take returns the methods called since the last take.
func (c *c3Calls) take() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := c.methods
	c.methods = nil
	return out
}

// c3Dial connects the generated client, adding the bearer header when a token
// is given.
func c3Dial(t *testing.T, env c3Env, token string, calls *c3Calls) *grpc.ClientConn {
	t.Helper()
	conn, err := grpc.NewClient("passthrough:///"+env.host,
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithUnaryInterceptor(func(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoke grpc.UnaryInvoker, opts ...grpc.CallOption) error {
			if calls != nil {
				calls.add(method)
			}
			if token != "" {
				ctx = metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+token)
			}
			return invoke(ctx, method, req, reply, cc, opts...)
		}))
	if err != nil {
		t.Fatalf("create the generated client: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

// c3Await waits for the service to answer an unauthenticated read with
// Unauthenticated, which also means its migrations have finished before any CLI
// call opens the same database.
func c3Await(t *testing.T, env c3Env) {
	t.Helper()
	tenants := api.NewTenantServiceClient(c3Dial(t, env, "", nil))
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	for {
		_, err := tenants.List(ctx, &api.ListTenantsRequest{Limit: 1}, grpc.WaitForReady(true))
		switch status.Code(err) {
		case codes.Unauthenticated:
			return
		case codes.Unavailable:
			select {
			case <-time.After(500 * time.Millisecond):
				continue
			case <-ctx.Done():
			}
		}
		t.Fatalf("the service did not refuse an unauthenticated read: status %s", status.Code(err))
	}
}

// ---- the accepted credential path ----

var c3Shared struct {
	token    string
	cliCalls int
}

// c3CLI runs exactly the argument vector the accepted session passes, inside
// the pinned container. Nothing secret is in an argument or the environment.
func c3CLI(env c3Env) credentialCLI {
	return func(ctx context.Context, argv []string, stdout, stderr io.Writer) (int, error) {
		if !slices.Equal(argv, credentialCLIArgv[:]) {
			return -1, errors.New("c3: unexpected argument vector")
		}
		c3Shared.cliCalls++
		cmd := exec.CommandContext(ctx, "podman", append([]string{"exec", env.container}, argv...)...)
		cmd.Stdout, cmd.Stderr = stdout, stderr
		err := cmd.Run()
		var exit *exec.ExitError
		switch {
		case err == nil:
			return 0, nil
		case errors.As(err, &exit) && exit.ExitCode() > 0:
			return exit.ExitCode(), nil
		}
		return -1, errors.New("c3: the CLI did not run")
	}
}

// c3AdminRead is the auth proof: a real read only an administrator may make.
func c3AdminRead(t *testing.T, ctx context.Context, env c3Env, token string) error {
	t.Helper()
	_, err := api.NewTenantServiceClient(c3Dial(t, env, token, nil)).List(ctx, &api.ListTenantsRequest{Limit: 1})
	return err
}

// c3CredentialConfig is a fresh-mode session configuration over private temp
// directories, with the test filesystem policy the package's tests use.
func c3CredentialConfig(t *testing.T, env c3Env, auth credentialAuth) credentialConfig {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	targetDir, workDir := filepath.Join(root, "node-red"), filepath.Join(root, "work")
	mkdirMode(t, targetDir, 0o755)
	mkdirMode(t, workDir, 0o700)
	policy := fsPolicy{UID: uint32(os.Getuid()), GID: uint32(os.Getgid()), AncestorUIDs: ancestorOwners(t, root)}
	return credentialConfig{
		Mode: ModeFresh, SelectedGeneration: "c3-gen-1", HeldGeneration: "c3-gen-1", HoldActive: true,
		LocalEndpoint: env.endpoint, TargetPath: filepath.Join(targetDir, ".chirpstack.env"), WorkDir: workDir,
		RunCLI: c3CLI(env), AuthCheck: auth, policy: &policy,
	}
}

// c3Prepare opens one accepted session, makes the authenticated candidate and
// closes it, returning the token in memory only.
func c3Prepare(t *testing.T, ctx context.Context, cfg credentialConfig) string {
	t.Helper()
	session, err := openCredentialSession(cfg)
	if err != nil {
		t.Fatalf("open the credential session: %v", err)
	}
	defer func() {
		if err := session.Close(); err != nil {
			t.Errorf("close the credential session: %v", err)
		}
	}()
	if err := session.prepareCandidate(ctx); err != nil {
		t.Fatalf("prepareCandidate against the real CLI: %v", err)
	}
	return session.token
}

// c3Token reuses the key the authentication test made, or makes one through the
// same accepted path when another group runs alone, so a full run calls the CLI
// once.
func c3Token(t *testing.T, ctx context.Context, env c3Env) string {
	t.Helper()
	if c3Shared.token == "" {
		c3Shared.token = c3Prepare(t, ctx, c3CredentialConfig(t, env, func(ctx context.Context, _, token string) error {
			return c3AdminRead(t, ctx, env, token)
		}))
	}
	return c3Shared.token
}

// TestMain checks the final service log after every selected group and its
// cleanup, including late failures and standalone profile/gateway runs.
func TestMain(m *testing.M) {
	code := m.Run()
	if c3Shared.token != "" {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		logs, err := exec.CommandContext(ctx, "podman", "logs", os.Getenv("OSI_C3_CONTAINER")).CombinedOutput()
		cancel()
		if err != nil || bytes.Contains(logs, []byte(c3Shared.token)) {
			_, _ = io.WriteString(os.Stderr, "c3: final issued-token canary failed or service log unreadable\n")
			code = 1
		}
	}
	os.Exit(code)
}

func TestC3CLIAuthentication(t *testing.T) {
	env := c3Fixture(t)
	c3Await(t, env)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	t.Run("the fixed CLI issues one key with the admin read scope and a later session reuses it", func(t *testing.T) {
		before, checks := c3Shared.cliCalls, 0
		cfg := c3CredentialConfig(t, env, func(ctx context.Context, endpoint, token string) error {
			checks++
			if endpoint != env.endpoint {
				return errors.New("c3: another endpoint")
			}
			return c3AdminRead(t, ctx, env, token)
		})
		first := c3Prepare(t, ctx, cfg)
		second := c3Prepare(t, ctx, cfg)
		if first == "" || first != second {
			t.Fatal("the second session did not reuse the first candidate")
		}
		if got := c3Shared.cliCalls - before; got != 1 || checks != 2 {
			t.Fatalf("CLI calls = %d and authentication checks = %d, want 1 and 2", got, checks)
		}
		c3Shared.token = first
	})
	t.Run("an absent, malformed or wrongly signed bearer is refused", func(t *testing.T) {
		token := c3Token(t, ctx, env)
		i := len(token) - 10 // inside the signature
		if i < 0 {
			t.Fatal("the issued token is implausibly short")
		}
		swapped := "A"
		if token[i] == 'A' {
			swapped = "B"
		}
		for name, bearer := range map[string]string{
			"absent": "", "malformed": "c3-not-a-token", "wrong signature": token[:i] + swapped + token[i+1:],
		} {
			if code := status.Code(c3AdminRead(t, ctx, env, bearer)); code != codes.Unauthenticated {
				t.Errorf("%s bearer: status %s, want Unauthenticated", name, code)
			}
		}
	})
}

// ---- the accepted fresh reconciliation steps ----

type c3Clients struct {
	tenants      api.TenantServiceClient
	applications api.ApplicationServiceClient
	profiles     api.DeviceProfileServiceClient
	gateways     api.GatewayServiceClient
	calls        *c3Calls
}

func c3Connect(t *testing.T, ctx context.Context, env c3Env) c3Clients {
	t.Helper()
	calls := &c3Calls{}
	conn := c3Dial(t, env, c3Token(t, ctx, env), calls)
	return c3Clients{
		tenants: api.NewTenantServiceClient(conn), applications: api.NewApplicationServiceClient(conn),
		profiles: api.NewDeviceProfileServiceClient(conn), gateways: api.NewGatewayServiceClient(conn), calls: calls,
	}
}

// c3FreshRun is the accepted reconciliation with its own request checks and
// pinned codecs. The steps used here never touch UCI.
func c3FreshRun(t *testing.T, env c3Env, c c3Clients) *freshRun {
	t.Helper()
	run, err := newFreshRun(freshRequest{
		Mode: ModeFresh, SelectedGeneration: "c3-gen-1", HeldGeneration: "c3-gen-1", HoldActive: true,
		LocalEndpoint: env.endpoint, GatewayEUI: c3GatewayEUI, DurableEUI: c3GatewayEUI, EUIAuthoritative: true,
		Codecs:  loadFreshAssets(t),
		Tenants: c.tenants, Applications: c.applications, Profiles: c.profiles, Gateways: c.gateways,
		UCI: freshUCI{
			Read: func(context.Context, []string) (map[string]string, error) {
				return nil, errors.New("c3: UCI is not part of this check")
			},
			ApplyBatch: func(context.Context, map[string]string) error {
				return errors.New("c3: UCI is not part of this check")
			},
		},
	})
	if err != nil {
		t.Fatalf("newFreshRun: %v", err)
	}
	return run
}

// c3Tenant seeds a synthetic tenant with a direct create.
func c3Tenant(t *testing.T, ctx context.Context, c c3Clients, name string) string {
	t.Helper()
	created, err := c.tenants.Create(ctx, &api.CreateTenantRequest{Tenant: &api.Tenant{Name: name, CanHaveGateways: true}})
	if err != nil {
		t.Fatalf("seed the tenant: status %s", status.Code(err))
	}
	return created.GetId()
}

// c3Unknown lists the fields the old generated client does not know, with the
// value of each varint.
func c3Unknown(t *testing.T, m proto.Message) map[protowire.Number]uint64 {
	t.Helper()
	out := map[protowire.Number]uint64{}
	raw := []byte(m.ProtoReflect().GetUnknown())
	for len(raw) > 0 {
		number, kind, n := protowire.ConsumeTag(raw)
		if n < 0 {
			t.Fatal("unknown fields are not decodable")
		}
		raw = raw[n:]
		var value uint64
		if kind == protowire.VarintType {
			value, n = protowire.ConsumeVarint(raw)
		} else {
			n = protowire.ConsumeFieldValue(number, kind, raw)
		}
		if n < 0 {
			t.Fatal("unknown fields are not decodable")
		}
		raw = raw[n:]
		out[number] = value
	}
	return out
}

// c3Changed names every known field that differs between two profiles.
func c3Changed(a, b *api.DeviceProfile) []string {
	var out []string
	fields := a.ProtoReflect().Descriptor().Fields()
	for i := 0; i < fields.Len(); i++ {
		field := fields.Get(i)
		only := func(from *api.DeviceProfile) *api.DeviceProfile {
			m := &api.DeviceProfile{}
			if from.ProtoReflect().Has(field) {
				m.ProtoReflect().Set(field, from.ProtoReflect().Get(field))
			}
			return m
		}
		if !proto.Equal(only(a), only(b)) {
			out = append(out, string(field.Name()))
		}
	}
	slices.Sort(out)
	return out
}

func TestC3ProfileUpdateRoundTrip(t *testing.T) {
	env := c3Fixture(t)
	c3Await(t, env)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	c := c3Connect(t, ctx, env)
	run := c3FreshRun(t, env, c)
	tenantID := c3Tenant(t, ctx, c, "C3 profile tenant")

	var spec freshProfileSpec
	for _, p := range freshProfiles {
		if p.slot == "LSN50" {
			spec = p
		}
	}
	if spec.name == "" || spec.keepExisting || spec.codec == codecNone {
		t.Fatal("the catalog no longer has a repairable LSN50 entry")
	}
	// A class B profile, because the server stores field 58 only with class B;
	// a codec that differs, so the accepted repair has to Update; and unrelated
	// values that are not defaults.
	seed := &api.DeviceProfile{
		TenantId: tenantID, Name: spec.name, Description: "C3 synthetic profile",
		Region: common.Region_EU868, MacVersion: common.MacVersion_LORAWAN_1_0_3,
		RegParamsRevision: common.RegParamsRevision_RP002_1_0_3, AdrAlgorithmId: "default",
		SupportsOtaa: true, FlushQueueOnActivate: true, UplinkInterval: 1234, DeviceStatusReqInterval: 7,
		SupportsClassB: true, ClassBTimeout: 10, ClassBPingSlotPeriodicity: 2, ClassBPingSlotDr: 3, ClassBPingSlotFreq: 869525000,
		Tags:                map[string]string{"osi-c3": "fixture"},
		PayloadCodecRuntime: api.CodecRuntime_JS,
		PayloadCodecScript:  "function decodeUplink(input) { return { data: {} }; }",
	}
	field58 := protowire.AppendVarint(protowire.AppendTag(nil, 58, protowire.VarintType), 1)
	seed.ProtoReflect().SetUnknown(protoreflect.RawFields(field58))
	created, err := c.profiles.Create(ctx, &api.CreateDeviceProfileRequest{DeviceProfile: seed})
	if err != nil {
		t.Fatalf("seed the profile: status %s", status.Code(err))
	}
	id := created.GetId()
	read := func() *api.DeviceProfile {
		t.Helper()
		got, err := c.profiles.Get(ctx, &api.GetDeviceProfileRequest{Id: id})
		if err != nil {
			t.Fatalf("read the profile: status %s", status.Code(err))
		}
		return got.GetDeviceProfile()
	}
	before := read()
	if value, ok := c3Unknown(t, before)[58]; !ok || value != 1 || !before.GetSupportsClassB() || before.GetUplinkInterval() != 1234 {
		t.Fatalf("precondition: the server did not keep the seeded class B profile (unknown fields %v)", c3Unknown(t, before))
	}
	c.calls.take()

	// The accepted repair compares its own readback strictly. A refusal here is
	// C3 evidence about the real server; the diagnostics below say which fields.
	repairErr := run.ensureProfile(ctx, tenantID, id, spec)
	if repairErr != nil {
		t.Errorf("the accepted codec repair refused: held=%t status=%s", errors.Is(repairErr, errFreshHeld), status.Code(repairErr))
	}
	const profileService = "/api.DeviceProfileService/"
	if got, want := c.calls.take(), []string{profileService + "Get", profileService + "Update", profileService + "Get"}; !slices.Equal(got, want) {
		t.Errorf("repair calls = %v, want %v", got, want)
	}
	after := read()
	if got, want := c3Changed(before, after), []string{"auto_detect_measurements", "payload_codec_script"}; !slices.Equal(got, want) {
		t.Errorf("known fields changed by the Update = %v, want only %v", got, want)
	}
	if !bytes.Equal(before.ProtoReflect().GetUnknown(), after.ProtoReflect().GetUnknown()) {
		t.Errorf("fields unknown to the old client changed: before %v, after %v", c3Unknown(t, before), c3Unknown(t, after))
	}
	if value, ok := c3Unknown(t, after)[58]; !ok || value != 1 {
		t.Errorf("class_b_downlink_only (field 58) did not survive the Get-Update round trip")
	}
	if after.GetPayloadCodecRuntime() != api.CodecRuntime_JS || freshNormalizeText(after.GetPayloadCodecScript()) != run.scripts[spec.codec] || !after.GetAutoDetectMeasurements() {
		t.Errorf("the codec fields are not the accepted ones")
	}
	if repairErr != nil {
		return
	}
	c.calls.take()
	if err := run.ensureProfile(ctx, tenantID, id, spec); err != nil {
		t.Errorf("a second repair refused: held=%t status=%s", errors.Is(err, errFreshHeld), status.Code(err))
	}
	if got, want := c.calls.take(), []string{profileService + "Get"}; !slices.Equal(got, want) {
		t.Errorf("converged repair calls = %v, want one read and no Update", got)
	}
}

func TestC3GatewayCreateDefaults(t *testing.T) {
	env := c3Fixture(t)
	c3Await(t, env)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	c := c3Connect(t, ctx, env)
	run := c3FreshRun(t, env, c)
	tenantID := c3Tenant(t, ctx, c, "C3 gateway tenant")
	c.calls.take()

	if err := run.gateway(ctx, tenantID); err != nil {
		t.Fatalf("the accepted gateway step refused: held=%t status=%s", errors.Is(err, errFreshHeld), status.Code(err))
	}
	const gatewayService = "/api.GatewayService/"
	if got, want := c.calls.take(), []string{gatewayService + "Get", gatewayService + "Create", gatewayService + "Get"}; !slices.Equal(got, want) {
		t.Errorf("gateway calls = %v, want %v", got, want)
	}
	got, err := c.gateways.Get(ctx, &api.GetGatewayRequest{GatewayId: c3GatewayEUI})
	if err != nil {
		t.Fatalf("read the gateway: status %s", status.Code(err))
	}
	g := got.GetGateway()
	unknown := c3Unknown(t, g)
	t.Logf("observed: stats_interval=%d, fields unknown to the old client=%v", g.GetStatsInterval(), unknown)
	if !freshEUIMatches(g.GetGatewayId(), c3GatewayEUI) || g.GetTenantId() != tenantID || g.GetName() != c3GatewayEUI {
		t.Errorf("identity, tenant or name differs from what was created")
	}
	// Pinned 4.20.2 source (api/gateway.rs, create): stats_interval is stored as
	// sent. OpenWrt concentratord uses a 30 s cadence; priority 0 becomes 10.
	if g.GetStatsInterval() != 30 {
		t.Errorf("stats_interval = %d, want the OpenWrt concentratord cadence of 30 seconds", g.GetStatsInterval())
	}
	if value, ok := unknown[9]; !ok || value != 10 {
		t.Errorf("downlink_priority (field 9) = %d present=%t, want the server default 10", value, ok)
	}
	c.calls.take()
	if err := run.gateway(ctx, tenantID); err != nil {
		t.Errorf("a second gateway step refused: held=%t status=%s", errors.Is(err, errFreshHeld), status.Code(err))
	}
	if got, want := c.calls.take(), []string{gatewayService + "Get"}; !slices.Equal(got, want) {
		t.Errorf("converged gateway calls = %v, want one read and no Create", got)
	}
}
