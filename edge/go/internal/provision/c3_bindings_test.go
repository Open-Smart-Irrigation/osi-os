//go:build linux && c3integration

package provision

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/chirpstack/chirpstack/api/go/v4/api"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

// TestC3RunFreshBindings runs RunFresh over the local bindings against the C3
// service, with a native uci built by the caller and named by OSI_C3_UCI. Only
// the ChirpStack CLI stays the fixture's Podman shim. Identity and hold are
// synthetic claims. The caller isolates uci's default delta directory.
func TestC3RunFreshBindings(t *testing.T) {
	// Not c3GatewayEUI, which the gateway test creates under its own tenant.
	const eui = "0016C001F1000002"
	env := c3Fixture(t)
	c3Await(t, env)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	binary := os.Getenv("OSI_C3_UCI")
	if !filepath.IsAbs(binary) {
		t.Fatal("OSI_C3_UCI must name the native uci binary by absolute path")
	}

	// Private target and work directories, the test policy and the CLI shim.
	base := c3CredentialConfig(t, env, nil)
	root := filepath.Dir(base.WorkDir)
	confDir, overrideDir, scratch := filepath.Join(root, "uci-conf"), filepath.Join(root, "uci-override"), filepath.Join(root, "uci-scratch")
	for _, dir := range []string{confDir, overrideDir, scratch} {
		mkdirMode(t, dir, 0o700)
	}
	conf := filepath.Join(confDir, uciPackage)
	writeFile(t, conf, []byte("config cloud 'cloud'\n\toption c3_unrelated 'keep-me'\n"), 0o600)
	codecs, err := LoadFreshCodecs("../../../../conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/codecs")
	if err != nil {
		t.Fatal("the shipped codec files did not load")
	}
	scripts, err := validateFreshCodecs(codecs)
	if err != nil {
		t.Fatal("the loaded codec files did not validate")
	}

	uci := LocalUCI(binary, confDir, overrideDir, scratch)
	applies, binds := 0, 0
	apply := uci.ApplyBatch
	uci.ApplyBatch = func(ctx context.Context, values map[string]string) error {
		applies++
		return apply(ctx, values)
	}
	req := FreshRequest{
		Mode: ModeFresh, SelectedGeneration: "c3-gen-1", HeldGeneration: "c3-gen-1", HoldActive: true,
		LocalEndpoint: env.endpoint, TargetPath: base.TargetPath, WorkDir: base.WorkDir,
		GatewayEUI: eui, DurableEUI: eui, EUIAuthoritative: true,
		Codecs: codecs, UCI: uci, RunCLI: base.RunCLI, policy: base.policy,
		Bind: func(ctx context.Context, endpoint, token string) (FreshClients, error) {
			binds++
			c3Shared.token = token // for TestMain's service-log canary
			return BindLocalFresh(ctx, endpoint, token)
		},
	}
	read := func(t *testing.T, path string) []byte {
		t.Helper()
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal("a file this check needs is unreadable")
		}
		return data
	}
	cliBefore := c3Shared.cliCalls

	t.Run("an identity that is not authoritative is refused before any effect", func(t *testing.T) {
		refused, before := req, read(t, conf)
		refused.EUIAuthoritative = false
		_, err := RunFresh(ctx, refused)
		var oe *OrchestrationError
		if !errors.As(err, &oe) || oe.Reason != orchReasonIdentity {
			t.Fatal("the run was not refused for its identity")
		}
		work, werr := os.ReadDir(req.WorkDir)
		_, terr := os.Lstat(req.TargetPath)
		if c3Shared.cliCalls != cliBefore || binds != 0 || applies != 0 || werr != nil || len(work) != 0 ||
			!errors.Is(terr, os.ErrNotExist) || !bytes.Equal(read(t, conf), before) {
			t.Fatal("the refused run had an effect")
		}
	})

	result, err := RunFresh(ctx, req)
	if err != nil {
		t.Fatalf("RunFresh over the local bindings: %v", err) // fixed words only
	}
	if !result.Published || result.Publication != publishedLink || !result.HoldKept || applies != 1 {
		t.Fatalf("first run: published=%t publication=%s hold=%t uci writes=%d", result.Published, result.Publication, result.HoldKept, applies)
	}

	// The thirteen ids, by the binding's readback and by the committed file.
	ids, err := uci.Read(ctx, freshUCIKeys[:])
	if err != nil || len(ids) != len(freshUCIKeys) {
		t.Fatal("the thirteen keys do not read back")
	}
	committed := string(read(t, conf))
	for _, key := range freshUCIKeys {
		if !strings.Contains(committed, "option "+strings.TrimPrefix(key, freshUCIPrefix)+" '"+ids[key]+"'\n") {
			t.Errorf("the committed file lacks %s", key)
		}
	}
	if !strings.Contains(committed, "option c3_unrelated 'keep-me'\n") {
		t.Error("the unrelated setting did not survive the commit")
	}
	id := func(i int) string { return ids[freshUCIKeys[i]] }
	expected := ExpectedImportIdentity{
		Applications: ExpectedApplicationSlots{Sensors: id(0), Actuators: id(1), FieldTester: id(2)},
		Profiles: ExpectedProfileSlots{
			KIWI: id(3), STREGA: id(4), STREGAGen2: id(5), LSN50: id(6), CLOVER: id(7),
			RAK10701: id(8), S2120: id(9), LORAIN: id(10), UC512: id(11), SDI12: id(12),
		},
	}
	published := read(t, req.TargetPath)
	parsed, reason := parseCredentialEnv(published, nil)
	if reason != "" || !envAgrees(parsed, orchWant(env.endpoint, c3Shared.token, expected), &c3Shared.token) {
		t.Error("the published environment does not carry the key, endpoint and thirteen ids")
	}

	clients, err := BindLocalFresh(ctx, env.endpoint, c3Shared.token)
	if err != nil {
		t.Fatal("bind the verification clients")
	}
	t.Cleanup(func() { _ = clients.Close() })
	// observe checks the thirteen ids and the gateway against the live
	// resources and returns the full reads, which carry their update times.
	observe := func() []proto.Message {
		t.Helper()
		var seen []proto.Message
		ok := func(err error) {
			t.Helper()
			if err != nil {
				t.Fatalf("read a live resource: status %s", status.Code(err))
			}
		}
		tenantID := ""
		for i, spec := range freshApps {
			resp, err := clients.Applications.Get(ctx, &api.GetApplicationRequest{Id: id(i)})
			ok(err)
			a := resp.GetApplication()
			if i == 0 {
				tenantID = a.GetTenantId()
			}
			if a.GetName() != spec.name || a.GetTenantId() != tenantID {
				t.Errorf("application slot %s differs", spec.slot)
			}
			seen = append(seen, resp)
		}
		for i, spec := range freshProfiles {
			resp, err := clients.Profiles.Get(ctx, &api.GetDeviceProfileRequest{Id: id(len(freshApps) + i)})
			ok(err)
			p := resp.GetDeviceProfile()
			if p.GetName() != spec.name || p.GetTenantId() != tenantID {
				t.Errorf("profile slot %s differs", spec.slot)
			}
			if spec.codec != codecNone && (p.GetPayloadCodecRuntime() != api.CodecRuntime_JS ||
				freshNormalizeText(p.GetPayloadCodecScript()) != scripts[spec.codec] || !p.GetAutoDetectMeasurements()) {
				t.Errorf("profile slot %s does not carry the shipped codec", spec.slot)
			}
			seen = append(seen, resp)
		}
		tenant, err := clients.Tenants.Get(ctx, &api.GetTenantRequest{Id: tenantID})
		ok(err)
		gateway, err := clients.Gateways.Get(ctx, &api.GetGatewayRequest{GatewayId: eui})
		ok(err)
		if g := gateway.GetGateway(); !freshEUIMatches(g.GetGatewayId(), eui) || g.GetTenantId() != tenantID {
			t.Error("the gateway differs")
		}
		apps, err := clients.Applications.List(ctx, &api.ListApplicationsRequest{Limit: 1, TenantId: tenantID})
		ok(err)
		profiles, err := clients.Profiles.List(ctx, &api.ListDeviceProfilesRequest{Limit: 1, TenantId: tenantID, TenantOnly: true})
		ok(err)
		if apps.GetTotalCount() != uint32(len(freshApps)) || profiles.GetTotalCount() != uint32(len(freshProfiles)) {
			t.Errorf("the tenant holds %d applications and %d profiles", apps.GetTotalCount(), profiles.GetTotalCount())
		}
		return append(seen, tenant, gateway)
	}
	before := observe()

	stat := func(path string) os.FileInfo {
		t.Helper()
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal("stat a written file")
		}
		return info
	}
	confInfo, envInfo, confBytes := stat(conf), stat(req.TargetPath), read(t, conf)

	again, err := RunFresh(ctx, req)
	if err != nil {
		t.Fatalf("the repeated run: %v", err)
	}
	if again.Publication != publishedResume || applies != 1 || c3Shared.cliCalls-cliBefore != 1 || binds != 2 {
		t.Errorf("repeat: publication=%s uci writes=%d CLI calls=%d binds=%d", again.Publication, applies, c3Shared.cliCalls-cliBefore, binds)
	}
	if after := observe(); !slices.EqualFunc(before, after, proto.Equal) {
		t.Error("the repeated run wrote to a live resource")
	}
	for path, info := range map[string]os.FileInfo{conf: confInfo, req.TargetPath: envInfo} {
		if now := stat(path); !os.SameFile(info, now) || !now.ModTime().Equal(info.ModTime()) {
			t.Error("the repeated run rewrote a file")
		}
	}
	if !bytes.Equal(read(t, conf), confBytes) || !bytes.Equal(read(t, req.TargetPath), published) {
		t.Error("the repeated run changed a file")
	}

	// Without the cloud section every set fails on stderr.
	bareDir := filepath.Join(root, "uci-bare")
	mkdirMode(t, bareDir, 0o700)
	bare := []byte("config cloud 'other'\n")
	writeFile(t, filepath.Join(bareDir, uciPackage), bare, 0o600)
	if err := LocalUCI(binary, bareDir, overrideDir, scratch).ApplyBatch(ctx, ids); err == nil {
		t.Error("a failing batch was reported as applied")
	}
	if left, err := os.ReadDir(scratch); err != nil || len(left) != 0 || !bytes.Equal(read(t, filepath.Join(bareDir, uciPackage)), bare) {
		t.Error("a failing batch left changes behind")
	}
}
