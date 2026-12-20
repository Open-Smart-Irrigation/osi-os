package provision

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/chirpstack/chirpstack/api/go/v4/api"
	"github.com/chirpstack/chirpstack/api/go/v4/common"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/known/emptypb"
)

// A stateful in-memory ChirpStack with four generated services, one
// interceptor that records every method, and synthetic ids only. The codec
// files are read from the repository by explicit relative path and never
// written. Real 4.20.2 behaviour is not claimed.

const (
	freshEUI = "0016C001F1000001"
	rpcT     = "/api.TenantService/"
	rpcA     = "/api.ApplicationService/"
	rpcP     = "/api.DeviceProfileService/"
	rpcG     = "/api.GatewayService/"
)

var freshAllowed = []string{
	rpcT + "List", rpcT + "Get", rpcT + "Create",
	rpcA + "List", rpcA + "Get", rpcA + "Create",
	rpcP + "List", rpcP + "Get", rpcP + "Create", rpcP + "Update",
	rpcG + "Get", rpcG + "Create",
}

type freshFailure struct {
	err    error
	commit bool   // the change is applied, then the error is returned
	match  string // only for this resource name; empty matches any
	used   bool
}

type freshWorld struct {
	mu       sync.Mutex
	seq      int
	tenants  []*api.Tenant
	apps     []*api.Application
	profiles []*api.DeviceProfile // TenantId "" is the global catalog
	gateways map[string]*api.Gateway
	calls    []string

	failures       map[string]*freshFailure
	lowerGatewayID bool
	dropUnknown    bool
	listTweak      func(method string, resp proto.Message)
	getTweak       func(method string, resp proto.Message)
	onCall         func(method string)
	tenantOnly     []bool
}

func newFreshWorld() *freshWorld {
	return &freshWorld{gateways: map[string]*api.Gateway{}, failures: map[string]*freshFailure{}}
}

func (w *freshWorld) newID() string {
	w.seq++
	return fmt.Sprintf("c0de0000-0000-4000-8000-%012x", w.seq)
}

func (w *freshWorld) begin(method string) {
	w.mu.Lock()
	w.calls = append(w.calls, method)
	hook := w.onCall
	w.mu.Unlock()
	if hook != nil {
		hook(method)
	}
}

func (w *freshWorld) take(method, name string) *freshFailure {
	w.mu.Lock()
	defer w.mu.Unlock()
	f := w.failures[method]
	if f == nil || f.used || (f.match != "" && f.match != name) {
		return nil
	}
	f.used = true
	return f
}

func (w *freshWorld) count(method string) int {
	w.mu.Lock()
	defer w.mu.Unlock()
	n := 0
	for _, c := range w.calls {
		if c == method {
			n++
		}
	}
	return n
}

func (w *freshWorld) requireAllowed(t *testing.T) {
	t.Helper()
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, c := range w.calls {
		if !slices.Contains(freshAllowed, c) {
			t.Fatalf("a method outside the allowlist was called: %s", c)
		}
	}
}

func (w *freshWorld) requireNoMutation(t *testing.T) {
	t.Helper()
	for _, m := range []string{rpcT + "Create", rpcA + "Create", rpcP + "Create", rpcP + "Update", rpcG + "Create"} {
		if n := w.count(m); n != 0 {
			t.Fatalf("%s ran %d times, want 0", m, n)
		}
	}
}

func (w *freshWorld) addTenant(name string, canHaveGateways bool) string {
	id := w.newID()
	w.tenants = append(w.tenants, &api.Tenant{Id: id, Name: name, CanHaveGateways: canHaveGateways})
	return id
}

func (w *freshWorld) addApp(tenantID, name string) string {
	id := w.newID()
	w.apps = append(w.apps, &api.Application{Id: id, TenantId: tenantID, Name: name})
	return id
}

func (w *freshWorld) addProfile(p *api.DeviceProfile) string {
	p.Id = w.newID()
	w.profiles = append(w.profiles, p)
	return p.Id
}

func (w *freshWorld) profileByName(tenantID, name string) *api.DeviceProfile {
	for _, p := range w.profiles {
		if p.TenantId == tenantID && p.Name == name {
			return p
		}
	}
	return nil
}

func window(total int, limit, offset uint32) (int, int) {
	lo, hi := int(offset), int(offset)+int(limit)
	if lo > total {
		lo = total
	}
	if hi > total {
		hi = total
	}
	return lo, hi
}

type freshTenantSrv struct {
	api.UnimplementedTenantServiceServer
	w *freshWorld
}

func (s freshTenantSrv) List(_ context.Context, req *api.ListTenantsRequest) (*api.ListTenantsResponse, error) {
	s.w.mu.Lock()
	defer s.w.mu.Unlock()
	lo, hi := window(len(s.w.tenants), req.GetLimit(), req.GetOffset())
	resp := &api.ListTenantsResponse{TotalCount: uint32(len(s.w.tenants))}
	for _, t := range s.w.tenants[lo:hi] {
		resp.Result = append(resp.Result, &api.TenantListItem{Id: t.Id, Name: t.Name, CanHaveGateways: t.CanHaveGateways})
	}
	if s.w.listTweak != nil {
		s.w.listTweak(rpcT+"List", resp)
	}
	return resp, nil
}

func (s freshTenantSrv) Get(_ context.Context, req *api.GetTenantRequest) (*api.GetTenantResponse, error) {
	s.w.mu.Lock()
	defer s.w.mu.Unlock()
	for _, t := range s.w.tenants {
		if t.Id == req.GetId() {
			resp := &api.GetTenantResponse{Tenant: proto.Clone(t).(*api.Tenant)}
			if s.w.getTweak != nil {
				s.w.getTweak(rpcT+"Get", resp)
			}
			return resp, nil
		}
	}
	return nil, status.Error(codes.NotFound, "object does not exist")
}

func (s freshTenantSrv) Create(_ context.Context, req *api.CreateTenantRequest) (*api.CreateTenantResponse, error) {
	f := s.w.take(rpcT+"Create", req.GetTenant().GetName())
	if f != nil && !f.commit {
		return nil, f.err
	}
	s.w.mu.Lock()
	t := proto.Clone(req.GetTenant()).(*api.Tenant)
	t.Id = s.w.newID()
	s.w.tenants = append(s.w.tenants, t)
	s.w.mu.Unlock()
	if f != nil {
		return nil, f.err
	}
	return &api.CreateTenantResponse{Id: t.Id}, nil
}

type freshAppSrv struct {
	api.UnimplementedApplicationServiceServer
	w *freshWorld
}

func (s freshAppSrv) List(_ context.Context, req *api.ListApplicationsRequest) (*api.ListApplicationsResponse, error) {
	s.w.mu.Lock()
	defer s.w.mu.Unlock()
	var mine []*api.Application
	for _, a := range s.w.apps {
		if a.TenantId == req.GetTenantId() {
			mine = append(mine, a)
		}
	}
	lo, hi := window(len(mine), req.GetLimit(), req.GetOffset())
	resp := &api.ListApplicationsResponse{TotalCount: uint32(len(mine))}
	for _, a := range mine[lo:hi] {
		resp.Result = append(resp.Result, &api.ApplicationListItem{Id: a.Id, Name: a.Name, Description: a.Description})
	}
	if s.w.listTweak != nil {
		s.w.listTweak(rpcA+"List", resp)
	}
	return resp, nil
}

func (s freshAppSrv) Get(_ context.Context, req *api.GetApplicationRequest) (*api.GetApplicationResponse, error) {
	s.w.mu.Lock()
	defer s.w.mu.Unlock()
	for _, a := range s.w.apps {
		if a.Id == req.GetId() {
			resp := &api.GetApplicationResponse{Application: proto.Clone(a).(*api.Application)}
			if s.w.getTweak != nil {
				s.w.getTweak(rpcA+"Get", resp)
			}
			return resp, nil
		}
	}
	return nil, status.Error(codes.NotFound, "object does not exist")
}

func (s freshAppSrv) Create(_ context.Context, req *api.CreateApplicationRequest) (*api.CreateApplicationResponse, error) {
	f := s.w.take(rpcA+"Create", req.GetApplication().GetName())
	if f != nil && !f.commit {
		return nil, f.err
	}
	s.w.mu.Lock()
	a := proto.Clone(req.GetApplication()).(*api.Application)
	a.Id = s.w.newID()
	s.w.apps = append(s.w.apps, a)
	s.w.mu.Unlock()
	if f != nil {
		return nil, f.err
	}
	return &api.CreateApplicationResponse{Id: a.Id}, nil
}

type freshProfileSrv struct {
	api.UnimplementedDeviceProfileServiceServer
	w *freshWorld
}

func (s freshProfileSrv) List(_ context.Context, req *api.ListDeviceProfilesRequest) (*api.ListDeviceProfilesResponse, error) {
	s.w.mu.Lock()
	defer s.w.mu.Unlock()
	s.w.tenantOnly = append(s.w.tenantOnly, req.GetTenantOnly())
	var mine []*api.DeviceProfile
	for _, p := range s.w.profiles {
		if p.TenantId == req.GetTenantId() || (!req.GetTenantOnly() && p.TenantId == "") {
			mine = append(mine, p)
		}
	}
	lo, hi := window(len(mine), req.GetLimit(), req.GetOffset())
	resp := &api.ListDeviceProfilesResponse{TotalCount: uint32(len(mine))}
	for _, p := range mine[lo:hi] {
		resp.Result = append(resp.Result, &api.DeviceProfileListItem{Id: p.Id, Name: p.Name})
	}
	if s.w.listTweak != nil {
		s.w.listTweak(rpcP+"List", resp)
	}
	return resp, nil
}

func (s freshProfileSrv) Get(_ context.Context, req *api.GetDeviceProfileRequest) (*api.GetDeviceProfileResponse, error) {
	s.w.mu.Lock()
	defer s.w.mu.Unlock()
	for _, p := range s.w.profiles {
		if p.Id == req.GetId() {
			resp := &api.GetDeviceProfileResponse{DeviceProfile: proto.Clone(p).(*api.DeviceProfile)}
			if s.w.getTweak != nil {
				s.w.getTweak(rpcP+"Get", resp)
			}
			return resp, nil
		}
	}
	return nil, status.Error(codes.NotFound, "object does not exist")
}

func (s freshProfileSrv) Create(_ context.Context, req *api.CreateDeviceProfileRequest) (*api.CreateDeviceProfileResponse, error) {
	f := s.w.take(rpcP+"Create", req.GetDeviceProfile().GetName())
	if f != nil && !f.commit {
		return nil, f.err
	}
	s.w.mu.Lock()
	p := proto.Clone(req.GetDeviceProfile()).(*api.DeviceProfile)
	p.Id = s.w.newID()
	s.w.profiles = append(s.w.profiles, p)
	s.w.mu.Unlock()
	if f != nil {
		return nil, f.err
	}
	return &api.CreateDeviceProfileResponse{Id: p.Id}, nil
}

func (s freshProfileSrv) Update(_ context.Context, req *api.UpdateDeviceProfileRequest) (*emptypb.Empty, error) {
	f := s.w.take(rpcP+"Update", req.GetDeviceProfile().GetName())
	if f != nil && !f.commit {
		return nil, f.err
	}
	s.w.mu.Lock()
	for i, p := range s.w.profiles {
		if p.Id == req.GetDeviceProfile().GetId() {
			n := proto.Clone(req.GetDeviceProfile()).(*api.DeviceProfile)
			if s.w.dropUnknown {
				n.ProtoReflect().SetUnknown(nil)
			}
			s.w.profiles[i] = n
		}
	}
	s.w.mu.Unlock()
	if f != nil {
		return nil, f.err
	}
	return &emptypb.Empty{}, nil
}

type freshGatewaySrv struct {
	api.UnimplementedGatewayServiceServer
	w *freshWorld
}

func (s freshGatewaySrv) Get(_ context.Context, req *api.GetGatewayRequest) (*api.GetGatewayResponse, error) {
	s.w.mu.Lock()
	defer s.w.mu.Unlock()
	if f := s.w.failures[rpcG+"Get"]; f != nil && !f.used {
		f.used = true
		return nil, f.err
	}
	g, ok := s.w.gateways[req.GetGatewayId()]
	if !ok {
		return nil, status.Error(codes.NotFound, "object does not exist")
	}
	out := proto.Clone(g).(*api.Gateway)
	if s.w.lowerGatewayID {
		out.GatewayId = strings.ToLower(out.GatewayId)
	}
	return &api.GetGatewayResponse{Gateway: out}, nil
}

func (s freshGatewaySrv) Create(_ context.Context, req *api.CreateGatewayRequest) (*emptypb.Empty, error) {
	f := s.w.take(rpcG+"Create", "")
	if f != nil && !f.commit {
		return nil, f.err
	}
	s.w.mu.Lock()
	s.w.gateways[req.GetGateway().GetGatewayId()] = proto.Clone(req.GetGateway()).(*api.Gateway)
	s.w.mu.Unlock()
	if f != nil {
		return nil, f.err
	}
	return &emptypb.Empty{}, nil
}

type freshUCIFake struct {
	store       map[string]string
	reads       int
	applies     int
	applied     [][]string
	readFailOn  int // 1-based read that fails
	applyErr    error
	applyCommit bool
	dropKey     string
	extra       map[string]string
	mutate      bool // clear the map the callback was given
}

func newFreshUCIFake() *freshUCIFake { return &freshUCIFake{store: map[string]string{}} }

func (u *freshUCIFake) read(_ context.Context, keys []string) (map[string]string, error) {
	u.reads++
	if u.readFailOn == u.reads {
		return nil, errors.New("uci read failed")
	}
	out := map[string]string{}
	for _, k := range keys {
		if v, ok := u.store[k]; ok {
			out[k] = v
		}
	}
	for k, v := range u.extra {
		out[k] = v
	}
	return out, nil
}

func (u *freshUCIFake) apply(_ context.Context, values map[string]string) error {
	u.applies++
	var keys []string
	for k := range values {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	u.applied = append(u.applied, keys)
	if u.applyErr != nil && !u.applyCommit {
		return u.applyErr
	}
	for k, v := range values {
		if k != u.dropKey {
			u.store[k] = v
		}
	}
	if u.mutate {
		for k := range values {
			delete(values, k)
		}
	}
	return u.applyErr
}

type freshFixture struct {
	t      *testing.T
	world  *freshWorld
	uci    *freshUCIFake
	req    freshRequest
	assets freshCodecAssets
}

func loadFreshAssets(t *testing.T) freshCodecAssets {
	t.Helper()
	dir := "../../../../conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/codecs/"
	read := func(name string) []byte {
		b, err := os.ReadFile(dir + name)
		if err != nil {
			t.Fatalf("read codec asset %s: %v", name, err)
		}
		return b
	}
	return freshCodecAssets{
		StregaGen1: read("strega_gen1_decoder.js"), StregaGen2: read("strega_gen2_decoder.js"),
		LSN50: read("dragino_lsn50_decoder.js"), S2120: read("sensecap_s2120_decoder.js"),
		LoRain: read("aquascope_lorain_decoder.js"), UC512: read("milesight_uc512_decoder.js"),
		SDI12: read("dragino_sdi12_decoder.js"), Tektelic: read("tektelic_agriculture_decoder.js"),
	}
}

func newFreshFixture(t *testing.T) *freshFixture {
	t.Helper()
	w := newFreshWorld()
	lis := bufconn.Listen(1 << 20)
	gs := grpc.NewServer(grpc.UnaryInterceptor(func(ctx context.Context, req any, info *grpc.UnaryServerInfo, h grpc.UnaryHandler) (any, error) {
		w.begin(info.FullMethod)
		if !slices.Contains(freshAllowed, info.FullMethod) {
			return nil, status.Error(codes.PermissionDenied, "fresh fixture method refused")
		}
		return h(ctx, req)
	}))
	api.RegisterTenantServiceServer(gs, freshTenantSrv{w: w})
	api.RegisterApplicationServiceServer(gs, freshAppSrv{w: w})
	api.RegisterDeviceProfileServiceServer(gs, freshProfileSrv{w: w})
	api.RegisterGatewayServiceServer(gs, freshGatewaySrv{w: w})
	go func() { _ = gs.Serve(lis) }()
	conn, err := grpc.NewClient("passthrough:///bufnet",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return lis.DialContext(ctx) }),
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatalf("dial bufconn: %v", err)
	}
	t.Cleanup(func() {
		_ = conn.Close()
		gs.Stop()
	})
	f := &freshFixture{t: t, world: w, uci: newFreshUCIFake(), assets: loadFreshAssets(t)}
	f.req = freshRequest{
		Mode: ModeFresh, SelectedGeneration: "gen-7", HeldGeneration: "gen-7", HoldActive: true,
		LocalEndpoint: "http://localhost:8080",
		GatewayEUI:    freshEUI, DurableEUI: freshEUI, EUIAuthoritative: true,
		Codecs:  f.assets,
		Tenants: api.NewTenantServiceClient(conn), Applications: api.NewApplicationServiceClient(conn),
		Profiles: api.NewDeviceProfileServiceClient(conn), Gateways: api.NewGatewayServiceClient(conn),
		UCI: f.uci.uciCallbacks(),
	}
	return f
}

func (u *freshUCIFake) uciCallbacks() freshUCI { return freshUCI{Read: u.read, ApplyBatch: u.apply} }

func (f *freshFixture) run(ctx context.Context) (freshResult, error) {
	f.t.Helper()
	return reconcileFresh(ctx, f.req)
}

func (f *freshFixture) mustRun() freshResult {
	f.t.Helper()
	res, err := f.run(context.Background())
	if err != nil {
		f.t.Fatalf("reconcileFresh: %v", err)
	}
	f.world.requireAllowed(f.t)
	return res
}

// snapshotCalls clears the call log so a later phase can be counted alone.
func (w *freshWorld) resetCalls() {
	w.mu.Lock()
	w.calls = nil
	w.mu.Unlock()
}

func (f *freshFixture) tenantID() string {
	f.t.Helper()
	if len(f.world.tenants) == 0 || f.world.tenants[0] == nil {
		f.t.Fatal("expected a populated tenant fixture")
	}
	return f.world.tenants[0].Id
}

func (f *freshFixture) profile(name string) *api.DeviceProfile {
	f.t.Helper()
	p := f.world.profileByName(f.tenantID(), name)
	if p == nil {
		f.t.Fatal("expected a populated profile fixture")
	}
	return p
}

func (f *freshFixture) gateway() *api.Gateway {
	f.t.Helper()
	g := f.world.gateways[freshEUI]
	if g == nil {
		f.t.Fatal("expected a populated gateway fixture")
	}
	return g
}

func unknownField(p *api.DeviceProfile) []byte {
	raw := protowire.AppendTag(nil, 58, protowire.VarintType)
	raw = protowire.AppendVarint(raw, 7)
	p.ProtoReflect().SetUnknown(protoreflect.RawFields(raw))
	return raw
}

func TestFreshReconcilePreflightAndCodecs(t *testing.T) {
	t.Run("method allowlist records and refuses a forbidden gateway update", func(t *testing.T) {
		f := newFreshFixture(t)
		_, err := f.req.Gateways.Update(context.Background(), &api.UpdateGatewayRequest{})
		if status.Code(err) != codes.PermissionDenied {
			t.Fatal("the fixture did not refuse the forbidden method")
		}
		if len(f.world.calls) != 1 || f.world.count(rpcG+"Update") != 1 {
			t.Fatal("the fixture did not record the forbidden method exactly once")
		}
	})
	cases := []struct {
		name string
		edit func(r *freshRequest)
		want error
	}{
		{"import mode", func(r *freshRequest) { r.Mode = ModeImportKeyOnly }, ErrUnsupportedMode},
		{"no mode", func(r *freshRequest) { r.Mode = "" }, ErrUnsupportedMode},
		{"hold inactive", func(r *freshRequest) { r.HoldActive = false }, ErrInvalidHold},
		{"held generation differs", func(r *freshRequest) { r.HeldGeneration = "gen-6" }, ErrInvalidHold},
		{"no generation", func(r *freshRequest) { r.SelectedGeneration, r.HeldGeneration = "", "" }, ErrInvalidHold},
		{"remote endpoint", func(r *freshRequest) { r.LocalEndpoint = "http://example.com:8080" }, errFreshInvalid},
		{"lower-case EUI", func(r *freshRequest) { r.GatewayEUI = strings.ToLower(freshEUI) }, errFreshInvalid},
		{"short EUI", func(r *freshRequest) { r.GatewayEUI, r.DurableEUI = "0016C001F100", "0016C001F100" }, errFreshInvalid},
		{"sentinel EUI", func(r *freshRequest) { r.GatewayEUI, r.DurableEUI = freshSentinelEUI, freshSentinelEUI }, errFreshInvalid},
		{"EUI differs from the durable one", func(r *freshRequest) { r.DurableEUI = "0016C001F1000002" }, errFreshInvalid},
		{"provisional identity", func(r *freshRequest) { r.EUIAuthoritative = false }, errFreshInvalid},
		{"restart pending", func(r *freshRequest) { r.RestartPending = true }, errFreshInvalid},
		{"nil tenant client", func(r *freshRequest) { r.Tenants = nil }, errFreshInvalid},
		{"nil application client", func(r *freshRequest) { r.Applications = nil }, errFreshInvalid},
		{"nil profile client", func(r *freshRequest) { r.Profiles = nil }, errFreshInvalid},
		{"nil gateway client", func(r *freshRequest) { r.Gateways = nil }, errFreshInvalid},
		{"nil UCI read", func(r *freshRequest) { r.UCI.Read = nil }, errFreshInvalid},
		{"nil UCI apply", func(r *freshRequest) { r.UCI.ApplyBatch = nil }, errFreshInvalid},
		{"unknown region", func(r *freshRequest) { r.Region = "eu868" }, errFreshInvalid},
		{"tenant name with a space at the end", func(r *freshRequest) { r.TenantName = "Farm " }, errFreshInvalid},
		{"missing codec", func(r *freshRequest) { r.Codecs.LSN50 = nil }, errFreshInvalid},
		{"empty codec", func(r *freshRequest) { r.Codecs.SDI12 = []byte{} }, errFreshInvalid},
		{"codec not UTF-8", func(r *freshRequest) { r.Codecs.UC512 = []byte{0xff, 0xfe} }, errFreshInvalid},
		{"codec with a changed byte", func(r *freshRequest) {
			b := append([]byte(nil), r.Codecs.S2120...)
			b[len(b)/2] ^= 1
			r.Codecs.S2120 = b
		}, errFreshInvalid},
		{"codecs swapped", func(r *freshRequest) {
			r.Codecs.StregaGen1, r.Codecs.StregaGen2 = r.Codecs.StregaGen2, r.Codecs.StregaGen1
		}, errFreshInvalid},
		{"codec with a trailing newline added", func(r *freshRequest) {
			r.Codecs.LoRain = append(append([]byte(nil), r.Codecs.LoRain...), '\n')
		}, errFreshInvalid},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFreshFixture(t)
			tc.edit(&f.req)
			_, err := f.run(context.Background())
			if !errors.Is(err, tc.want) {
				t.Fatalf("error = %v, want %v", err, tc.want)
			}
			f.world.mu.Lock()
			calls := len(f.world.calls)
			f.world.mu.Unlock()
			if calls != 0 || f.uci.reads != 0 || f.uci.applies != 0 {
				t.Fatalf("RPCs %d, UCI reads %d applies %d, want none", calls, f.uci.reads, f.uci.applies)
			}
		})
	}
	t.Run("the shipped codec files match their pinned digests and normalize as the bootstrap does", func(t *testing.T) {
		assets := loadFreshAssets(t)
		before := slices.Clone(assets.Tektelic)
		scripts, err := validateFreshCodecs(assets)
		if err != nil || len(scripts) != 8 {
			t.Fatalf("validateFreshCodecs = %d scripts, %v", len(scripts), err)
		}
		if !bytes.Equal(before, assets.Tektelic) {
			t.Fatal("validation changed an asset")
		}
		for id, wire := range scripts {
			crlf := strings.ReplaceAll(wire, "\n", "\r\n") + "\r\n\r\n"
			if freshNormalizeText(crlf) != wire || freshNormalizeText(wire) != wire {
				t.Fatalf("codec %d: normalization is not stable", id)
			}
		}
	})
	t.Run("the request is not changed by a run", func(t *testing.T) {
		f := newFreshFixture(t)
		before := slices.Clone(f.req.Codecs.Tektelic)
		eui := f.req.GatewayEUI
		f.mustRun()
		if !bytes.Equal(before, f.req.Codecs.Tektelic) || f.req.GatewayEUI != eui || f.req.TenantName != "" || f.req.Region != "" {
			t.Fatal("the request was modified")
		}
	})
	t.Run("the catalog is the import slot catalog", func(t *testing.T) {
		for i, s := range freshProfiles {
			if s.slot != importProfileSlots[i] {
				t.Fatalf("profile slot %d is %s, want %s", i, s.slot, importProfileSlots[i])
			}
		}
		for i, s := range freshApps {
			if s.slot != importApplicationSlots[i] {
				t.Fatalf("application slot %d is %s, want %s", i, s.slot, importApplicationSlots[i])
			}
		}
		if len(freshUCIKeys) != 13 {
			t.Fatal("the UCI key list is not thirteen keys")
		}
	})
}

func TestFreshReconcileEmptyAndConvergedRepeat(t *testing.T) {
	t.Run("an empty install is built once with the helper defaults", func(t *testing.T) {
		f := newFreshFixture(t)
		res := f.mustRun()
		w := f.world
		for method, want := range map[string]int{
			rpcT + "List": 1, rpcT + "Create": 1, rpcT + "Get": 1,
			rpcA + "List": 1, rpcA + "Create": 3, rpcA + "Get": 3,
			rpcP + "List": 1, rpcP + "Create": 10, rpcP + "Get": 10, rpcP + "Update": 0,
			rpcG + "Get": 2, rpcG + "Create": 1,
		} {
			if got := w.count(method); got != want {
				t.Fatalf("%s ran %d times, want %d", method, got, want)
			}
		}
		if f.uci.reads != 2 || f.uci.applies != 1 || len(f.uci.applied[0]) != 13 {
			t.Fatalf("UCI reads %d applies %d, want 2 and one batch of 13", f.uci.reads, f.uci.applies)
		}
		if len(w.tenants) != 1 || w.tenants[0].Name != freshDefaultTenantName || !w.tenants[0].CanHaveGateways {
			t.Fatal("the tenant was not created with the default name")
		}
		for _, only := range w.tenantOnly {
			if !only {
				t.Fatal("a profile list was not scoped to the tenant")
			}
		}
		scripts, _ := validateFreshCodecs(f.assets)
		for _, spec := range freshProfiles {
			p := w.profileByName(f.tenantID(), spec.name)
			if p == nil || p.Description != spec.description {
				t.Fatalf("profile %s is missing or has another description", spec.slot)
			}
			if p.Region != common.Region_EU868 || p.MacVersion != common.MacVersion_LORAWAN_1_0_3 || p.RegParamsRevision != common.RegParamsRevision_RP002_1_0_3 ||
				p.AdrAlgorithmId != "default" || !p.SupportsOtaa || !p.FlushQueueOnActivate || p.UplinkInterval != 3600 ||
				p.DeviceStatusReqInterval != 1 || p.AbpRx1Delay != 0 || p.AbpRx1DrOffset != 0 || p.AbpRx2Dr != 0 || p.AbpRx2Freq != 0 {
				t.Fatalf("profile %s does not have the helper defaults", spec.slot)
			}
			if spec.codec == codecNone {
				if p.PayloadCodecRuntime != api.CodecRuntime_NONE || p.PayloadCodecScript != "" || p.AutoDetectMeasurements {
					t.Fatalf("profile %s has a codec", spec.slot)
				}
				continue
			}
			if p.PayloadCodecRuntime != api.CodecRuntime_JS || p.PayloadCodecScript != scripts[spec.codec] || !p.AutoDetectMeasurements {
				t.Fatalf("profile %s has the wrong codec", spec.slot)
			}
		}
		g := w.gateways[freshEUI]
		if g == nil || g.Name != freshEUI || g.TenantId != f.tenantID() {
			t.Fatal("the gateway was not created under its EUI in the tenant")
		}
		if res.GatewayEUI != freshEUI || res.Expected.TenantID != f.tenantID() || len(res.UCIMappings) != 13 {
			t.Fatal("the result does not carry the tenant, the EUI and thirteen mappings")
		}
		if res.Expected.Applications.Sensors != w.apps[0].Id || res.Expected.Profiles.RAK10701 == res.Expected.Profiles.CLOVER {
			t.Fatal("the expected identity does not match the created resources")
		}
		if f.uci.store[freshUCIKeys[7]] != res.Expected.Profiles.CLOVER || f.uci.store[freshUCIKeys[0]] != res.Expected.Applications.Sensors {
			t.Fatal("UCI does not hold the result mappings")
		}
	})
	t.Run("a converged install is read and left alone", func(t *testing.T) {
		f := newFreshFixture(t)
		first := f.mustRun()
		f.world.resetCalls()
		reads, applies := f.uci.reads, f.uci.applies
		second := f.mustRun()
		f.world.requireNoMutation(t)
		w := f.world
		for method, want := range map[string]int{
			rpcT + "List": 1, rpcT + "Get": 0, rpcA + "List": 1, rpcA + "Get": 3,
			rpcP + "List": 1, rpcP + "Get": 10, rpcG + "Get": 1,
		} {
			if got := w.count(method); got != want {
				t.Fatalf("%s ran %d times, want %d", method, got, want)
			}
		}
		if f.uci.reads != reads+1 || f.uci.applies != applies {
			t.Fatalf("UCI reads %d applies %d, want one read and no apply more", f.uci.reads-reads, f.uci.applies-applies)
		}
		if first.Expected.TenantID != second.Expected.TenantID || first.Expected.Applications != second.Expected.Applications ||
			first.Expected.Profiles != second.Expected.Profiles {
			t.Fatal("a repeat resolved other ids")
		}
	})
	t.Run("custom KIWI and CLOVER codecs and an existing gateway are kept", func(t *testing.T) {
		f := newFreshFixture(t)
		f.mustRun()
		w := f.world
		kiwi, clover := f.profile("OSI KIWI Sensor"), f.profile("OSI CLOVER Sensor")
		kiwi.PayloadCodecScript, clover.PayloadCodecScript = "// custom kiwi\n", "// custom clover\n"
		kiwi.Description = "operator text"
		g := f.gateway()
		g.Name, g.Tags = "Barn gateway", map[string]string{"site": "barn"}
		g.Location = &common.Location{Latitude: 1.5, Longitude: 2.5}
		g.Metadata = map[string]string{"k": "v"}
		wantKiwi, wantClover, wantGW := proto.Clone(kiwi), proto.Clone(clover), proto.Clone(g)
		w.resetCalls()
		f.mustRun()
		f.world.requireNoMutation(t)
		if !proto.Equal(kiwi, wantKiwi) || !proto.Equal(clover, wantClover) || !proto.Equal(w.gateways[freshEUI], wantGW) {
			t.Fatal("a custom codec or the gateway record was changed")
		}
	})
	t.Run("a configured region and tenant name are used", func(t *testing.T) {
		f := newFreshFixture(t)
		f.req.Region, f.req.TenantName = "AU915", "Farm Tenant"
		f.mustRun()
		if len(f.world.tenants) != 1 || f.world.tenants[0] == nil || f.world.tenants[0].Name != "Farm Tenant" {
			t.Fatal("the configured tenant name was not used")
		}
		for _, p := range f.world.profiles {
			if p.Region != common.Region_AU915 {
				t.Fatalf("profile %s has region %v", p.Name, p.Region)
			}
		}
	})
}

func TestFreshReconcileTenantAndListingGuards(t *testing.T) {
	t.Run("tenant selection", func(t *testing.T) {
		cases := []struct {
			name    string
			setup   func(w *freshWorld)
			wantErr error
			created int
		}{
			{"the named tenant on the last page", func(w *freshWorld) {
				for i := 0; i < 139; i++ {
					w.addTenant(fmt.Sprintf("other %d", i), true)
				}
				w.addTenant(freshDefaultTenantName, true)
				w.addTenant("trailing", true)
			}, nil, 0},
			{"the sole eligible tenant is the default", func(w *freshWorld) { w.addTenant("Some other name", true) }, nil, 0},
			{"the sole tenant cannot have gateways", func(w *freshWorld) { w.addTenant("Some other name", false) }, errFreshRefused, 0},
			{"several unmatched tenants, one eligible", func(w *freshWorld) {
				w.addTenant("a", false)
				w.addTenant("b", true)
			}, errFreshRefused, 0},
			{"the named tenant cannot have gateways", func(w *freshWorld) { w.addTenant(freshDefaultTenantName, false) }, errFreshRefused, 0},
			{"two tenants share the configured name", func(w *freshWorld) {
				w.addTenant(freshDefaultTenantName, true)
				w.addTenant(freshDefaultTenantName, true)
			}, errFreshRefused, 0},
			{"no tenant creates one", func(w *freshWorld) {}, nil, 1},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				f := newFreshFixture(t)
				tc.setup(f.world)
				_, err := f.run(context.Background())
				if tc.wantErr == nil && err != nil {
					t.Fatalf("reconcileFresh: %v", err)
				}
				if tc.wantErr != nil {
					if !errors.Is(err, tc.wantErr) {
						t.Fatalf("error = %v, want %v", err, tc.wantErr)
					}
					f.world.requireNoMutation(t)
				}
				if got := f.world.count(rpcT + "Create"); got != tc.created {
					t.Fatalf("tenant creates = %d, want %d", got, tc.created)
				}
				f.world.requireAllowed(t)
			})
		}
	})
	// A tenant Go creates is used only after its readback matches: the same
	// id, the configured name and gateways allowed. Otherwise the run is
	// refused after the one create, before any application, profile,
	// gateway or UCI write.
	t.Run("a created tenant whose readback differs is refused", func(t *testing.T) {
		cases := []struct {
			name  string
			tweak func(tenant *api.Tenant)
		}{
			{"another name", func(tenant *api.Tenant) { tenant.Name = "Some other name" }},
			{"gateways not allowed", func(tenant *api.Tenant) { tenant.CanHaveGateways = false }},
			{"another id", func(tenant *api.Tenant) { tenant.Id = "11111111-1111-4111-8111-111111111111" }},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				f := newFreshFixture(t)
				f.world.getTweak = func(method string, resp proto.Message) {
					if r, ok := resp.(*api.GetTenantResponse); ok {
						tc.tweak(r.Tenant)
					}
				}
				_, err := f.run(context.Background())
				if !errors.Is(err, errFreshRefused) || !strings.Contains(err.Error(), "tenant readback differs") {
					t.Fatalf("error = %v, want the tenant readback refusal", err)
				}
				if got := f.world.count(rpcT + "Create"); got != 1 {
					t.Fatalf("tenant creates = %d, want 1", got)
				}
				if got := f.world.count(rpcT + "Get"); got != 1 {
					t.Fatalf("tenant reads = %d, want 1", got)
				}
				for _, m := range []string{rpcA + "Create", rpcP + "Create", rpcP + "Update", rpcG + "Create"} {
					if got := f.world.count(m); got != 0 {
						t.Fatalf("%s ran %d times after the refusal", m, got)
					}
				}
				if f.uci.reads != 0 || f.uci.applies != 0 {
					t.Fatal("UCI ran after the refusal")
				}
				f.world.requireAllowed(t)
			})
		}
	})
	t.Run("resources found on later pages are reused", func(t *testing.T) {
		f := newFreshFixture(t)
		f.mustRun()
		w := f.world
		tid := f.tenantID()
		var filler []*api.Application
		for i := 0; i < 130; i++ {
			filler = append(filler, &api.Application{Id: w.newID(), TenantId: tid, Name: fmt.Sprintf("x%d", i)})
		}
		w.apps = append(filler, w.apps...)
		var pfill []*api.DeviceProfile
		for i := 0; i < 205; i++ {
			pfill = append(pfill, &api.DeviceProfile{Id: w.newID(), TenantId: tid, Name: fmt.Sprintf("y%d", i)})
		}
		w.profiles = append(pfill, w.profiles...)
		w.resetCalls()
		f.mustRun()
		w.requireNoMutation(t)
		if w.count(rpcA+"List") != 2 || w.count(rpcP+"List") != 3 {
			t.Fatalf("application lists %d, profile lists %d, want 2 and 3", w.count(rpcA+"List"), w.count(rpcP+"List"))
		}
	})
	t.Run("the global profile catalog is not used", func(t *testing.T) {
		f := newFreshFixture(t)
		f.world.addProfile(&api.DeviceProfile{TenantId: "", Name: "OSI KIWI Sensor"})
		f.mustRun()
		if p := f.world.profileByName(f.tenantID(), "OSI KIWI Sensor"); p == nil {
			t.Fatal("the tenant's own KIWI profile was not created")
		}
		for _, only := range f.world.tenantOnly {
			if !only {
				t.Fatal("a profile list was not tenant-only")
			}
		}
	})
	t.Run("listings that cannot be trusted are refused", func(t *testing.T) {
		bad := []struct {
			name   string
			method string
			tweak  func(resp proto.Message)
			setup  func(f *freshFixture)
		}{
			{"truncated tenant page", rpcT + "List", func(resp proto.Message) {
				r := resp.(*api.ListTenantsResponse)
				r.TotalCount = 150
			}, func(f *freshFixture) { f.world.addTenant("a", true) }},
			{"more rows than the total", rpcT + "List", func(resp proto.Message) {
				resp.(*api.ListTenantsResponse).TotalCount = 0
			}, func(f *freshFixture) { f.world.addTenant("a", true) }},
			{"invalid tenant id", rpcT + "List", func(resp proto.Message) {
				resp.(*api.ListTenantsResponse).Result[0].Id = "not-a-uuid"
			}, func(f *freshFixture) { f.world.addTenant("a", true) }},
			{"repeated application id", rpcA + "List", func(resp proto.Message) {
				r := resp.(*api.ListApplicationsResponse)
				r.Result = append(r.Result, r.Result[0])
				r.TotalCount = 2
			}, func(f *freshFixture) {
				f.world.addTenant(freshDefaultTenantName, true)
				f.world.addApp(f.world.tenants[0].Id, "OSI Sensors")
			}},
			{"oversized profile page", rpcP + "List", func(resp proto.Message) {
				r := resp.(*api.ListDeviceProfilesResponse)
				for i := 0; i < 101; i++ {
					r.Result = append(r.Result, &api.DeviceProfileListItem{Id: fmt.Sprintf("bad00000-0000-4000-8000-%012x", i), Name: "z"})
				}
				r.TotalCount = uint32(len(r.Result))
			}, func(f *freshFixture) { f.world.addTenant(freshDefaultTenantName, true) }},
			{"empty page before the total", rpcP + "List", func(resp proto.Message) {
				r := resp.(*api.ListDeviceProfilesResponse)
				r.Result = nil
				r.TotalCount = 5
			}, func(f *freshFixture) { f.world.addTenant(freshDefaultTenantName, true) }},
		}
		for _, tc := range bad {
			t.Run(tc.name, func(t *testing.T) {
				f := newFreshFixture(t)
				tc.setup(f)
				f.world.listTweak = func(method string, resp proto.Message) {
					if method == tc.method {
						tc.tweak(resp)
					}
				}
				_, err := f.run(context.Background())
				if !errors.Is(err, errFreshRefused) {
					t.Fatalf("error = %v, want a refusal", err)
				}
				if f.world.count(rpcP+"Create") != 0 || f.world.count(rpcP+"Update") != 0 || f.world.count(rpcG+"Create") != 0 || f.uci.reads != 0 {
					t.Fatal("a later phase ran after a refused listing")
				}
			})
		}
	})
	t.Run("duplicates and cross-tenant readbacks are refused", func(t *testing.T) {
		cases := []struct {
			name  string
			setup func(f *freshFixture)
		}{
			{"two applications with one name", func(f *freshFixture) {
				tid := f.world.addTenant(freshDefaultTenantName, true)
				f.world.addApp(tid, "OSI Actuators")
				f.world.addApp(tid, "OSI Actuators")
			}},
			{"two profiles with one name", func(f *freshFixture) {
				tid := f.world.addTenant(freshDefaultTenantName, true)
				f.world.addProfile(&api.DeviceProfile{TenantId: tid, Name: "OSI STREGA Valve"})
				f.world.addProfile(&api.DeviceProfile{TenantId: tid, Name: "OSI STREGA Valve"})
			}},
			{"an application that belongs to another tenant", func(f *freshFixture) {
				tid := f.world.addTenant(freshDefaultTenantName, true)
				f.world.addApp(tid, "OSI Sensors")
				f.world.getTweak = func(method string, resp proto.Message) {
					if r, ok := resp.(*api.GetApplicationResponse); ok {
						r.Application.TenantId = "11111111-1111-4111-8111-111111111111"
					}
				}
			}},
			{"a profile that belongs to another tenant", func(f *freshFixture) {
				tid := f.world.addTenant(freshDefaultTenantName, true)
				f.world.addProfile(&api.DeviceProfile{TenantId: tid, Name: "OSI KIWI Sensor"})
				f.world.getTweak = func(method string, resp proto.Message) {
					if r, ok := resp.(*api.GetDeviceProfileResponse); ok {
						r.DeviceProfile.TenantId = "11111111-1111-4111-8111-111111111111"
					}
				}
			}},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				f := newFreshFixture(t)
				tc.setup(f)
				_, err := f.run(context.Background())
				if !errors.Is(err, errFreshRefused) {
					t.Fatalf("error = %v, want a refusal", err)
				}
				if f.world.count(rpcP+"Update") != 0 || f.world.count(rpcG+"Create") != 0 || f.uci.applies != 0 {
					t.Fatal("a later mutation ran after the refusal")
				}
			})
		}
	})
	t.Run("two slots must not share an id", func(t *testing.T) {
		if err := freshDistinct([]string{"a", "b", "A"}, "device profile"); !errors.Is(err, errFreshRefused) {
			t.Fatalf("error = %v, want a refusal", err)
		}
		if err := freshDistinct([]string{"a", "b", "c"}, "application"); err != nil {
			t.Fatalf("error = %v", err)
		}
	})
}

func TestFreshReconcileProfileUpdatePreservation(t *testing.T) {
	converged := func(t *testing.T) *freshFixture {
		f := newFreshFixture(t)
		f.mustRun()
		return f
	}
	tamper := func(f *freshFixture, name string, edit func(p *api.DeviceProfile)) (*api.DeviceProfile, []byte) {
		p := f.profile(name)
		p.Description = "operator description"
		p.Tags = map[string]string{"owner": "farm"}
		p.Rx1Delay, p.UplinkInterval = 3, 900
		raw := unknownField(p)
		edit(p)
		return p, raw
	}
	scripts, _ := validateFreshCodecs(loadFreshAssets(t))
	cases := []struct {
		name string
		prof string
		edit func(p *api.DeviceProfile)
		want freshCodecID
	}{
		{"no codec", "OSI STREGA Valve", func(p *api.DeviceProfile) {
			p.PayloadCodecRuntime, p.PayloadCodecScript, p.AutoDetectMeasurements = api.CodecRuntime_NONE, "", false
		}, codecStregaGen1},
		{"another script", "OSI Dragino LSN50", func(p *api.DeviceProfile) { p.PayloadCodecScript = "// old\n" }, codecLSN50},
		{"measurements detection off", "OSI SenseCAP S2120", func(p *api.DeviceProfile) { p.AutoDetectMeasurements = false }, codecS2120},
		{"KIWI with no codec", "OSI KIWI Sensor", func(p *api.DeviceProfile) { p.PayloadCodecRuntime, p.PayloadCodecScript = api.CodecRuntime_NONE, "" }, codecTektelic},
		{"CLOVER with an empty JS script", "OSI CLOVER Sensor", func(p *api.DeviceProfile) { p.PayloadCodecScript = "  \n" }, codecTektelic},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := converged(t)
			p, raw := tamper(f, tc.prof, tc.edit)
			before := proto.Clone(p).(*api.DeviceProfile)
			f.world.resetCalls()
			f.mustRun()
			if got := f.world.count(rpcP + "Update"); got != 1 {
				t.Fatalf("updates = %d, want 1", got)
			}
			now := f.profile(tc.prof)
			if now.PayloadCodecRuntime != api.CodecRuntime_JS || now.PayloadCodecScript != scripts[tc.want] || !now.AutoDetectMeasurements {
				t.Fatal("the codec fields were not repaired")
			}
			want := proto.Clone(before).(*api.DeviceProfile)
			want.PayloadCodecRuntime, want.PayloadCodecScript, want.AutoDetectMeasurements = now.PayloadCodecRuntime, now.PayloadCodecScript, now.AutoDetectMeasurements
			if !proto.Equal(now, want) {
				t.Fatal("a field other than the codec fields changed")
			}
			if now.Description != "operator description" || now.Rx1Delay != 3 || now.UplinkInterval != 900 || now.Tags["owner"] != "farm" ||
				!bytes.Equal(now.ProtoReflect().GetUnknown(), raw) {
				t.Fatal("a known or unknown field was not preserved")
			}
			f.world.requireNoMutationExcept(t, rpcP+"Update")
		})
	}
	t.Run("a script that differs only by line endings and outer whitespace needs no update", func(t *testing.T) {
		f := converged(t)
		p := f.profile("OSI Milesight UC512")
		p.PayloadCodecScript = "\n  " + strings.ReplaceAll(p.PayloadCodecScript, "\n", "\r\n") + "\r\n\r\n"
		f.world.resetCalls()
		f.mustRun()
		f.world.requireNoMutation(t)
	})
	t.Run("the RAK profile is never given a codec", func(t *testing.T) {
		f := converged(t)
		p := f.profile("OSI RAK Field Tester")
		p.Description = "operator"
		want := proto.Clone(p)
		f.world.resetCalls()
		f.mustRun()
		f.world.requireNoMutation(t)
		if !proto.Equal(f.world.profileByName(f.tenantID(), "OSI RAK Field Tester"), want) {
			t.Fatal("the RAK profile changed")
		}
	})
	t.Run("a lost update reply that did commit is verified, not resent", func(t *testing.T) {
		f := converged(t)
		tamper(f, "OSI Aqua-Scope LoRain", func(p *api.DeviceProfile) { p.PayloadCodecScript = "// stale\n" })
		f.world.failures[rpcP+"Update"] = &freshFailure{err: status.Error(codes.Unavailable, "gone"), commit: true}
		f.world.resetCalls()
		f.mustRun()
		if got := f.world.count(rpcP + "Update"); got != 1 {
			t.Fatalf("updates = %d, want 1", got)
		}
	})
	t.Run("a lost update reply that did not commit holds without a second update", func(t *testing.T) {
		f := converged(t)
		tamper(f, "OSI Aqua-Scope LoRain", func(p *api.DeviceProfile) { p.PayloadCodecScript = "// stale\n" })
		f.world.failures[rpcP+"Update"] = &freshFailure{err: status.Error(codes.Unavailable, "gone")}
		f.world.resetCalls()
		applies := f.uci.applies
		_, err := f.run(context.Background())
		if !errors.Is(err, errFreshHeld) || f.world.count(rpcP+"Update") != 1 || f.world.count(rpcG+"Get") != 0 || f.uci.applies != applies {
			t.Fatalf("error = %v, updates %d, want a hold after one update", err, f.world.count(rpcP+"Update"))
		}
	})
	t.Run("a definitive refusal of the update stops the run", func(t *testing.T) {
		f := converged(t)
		tamper(f, "OSI STREGA Valve Gen2", func(p *api.DeviceProfile) { p.PayloadCodecScript = "// stale\n" })
		f.world.failures[rpcP+"Update"] = &freshFailure{err: status.Error(codes.PermissionDenied, "no")}
		f.world.resetCalls()
		applies := f.uci.applies
		_, err := f.run(context.Background())
		if got := status.Code(err); got != codes.PermissionDenied {
			t.Fatalf("code = %v, want PermissionDenied through the chain", got)
		}
		if f.world.count(rpcP+"Update") != 1 || f.world.count(rpcG+"Get") != 0 || f.uci.applies != applies {
			t.Fatal("work continued after the refusal")
		}
	})
	t.Run("an update that loses unknown fields is not accepted", func(t *testing.T) {
		f := converged(t)
		tamper(f, "OSI Dragino LSN50", func(p *api.DeviceProfile) { p.PayloadCodecScript = "// stale\n" })
		f.world.dropUnknown = true
		_, err := f.run(context.Background())
		if !errors.Is(err, errFreshHeld) {
			t.Fatalf("error = %v, want a hold", err)
		}
	})
}

func (w *freshWorld) requireNoMutationExcept(t *testing.T, allowed string) {
	t.Helper()
	for _, m := range []string{rpcT + "Create", rpcA + "Create", rpcP + "Create", rpcP + "Update", rpcG + "Create"} {
		if m != allowed && w.count(m) != 0 {
			t.Fatalf("%s ran, want only %s", m, allowed)
		}
	}
}

func TestFreshReconcileGatewayAndLostReplies(t *testing.T) {
	t.Run("a lower-case gateway id is accepted and kept", func(t *testing.T) {
		f := newFreshFixture(t)
		f.mustRun()
		f.world.lowerGatewayID = true
		f.world.resetCalls()
		f.mustRun()
		f.world.requireNoMutation(t)
	})
	t.Run("a gateway of another tenant is refused and not moved", func(t *testing.T) {
		f := newFreshFixture(t)
		f.mustRun()
		f.gateway().TenantId = "11111111-1111-4111-8111-111111111111"
		f.world.resetCalls()
		_, err := f.run(context.Background())
		if !errors.Is(err, errFreshRefused) {
			t.Fatalf("error = %v, want a refusal", err)
		}
		f.world.requireNoMutation(t)
		if f.gateway().TenantId != "11111111-1111-4111-8111-111111111111" {
			t.Fatal("the gateway was reparented")
		}
	})
	t.Run("only a definitive NotFound creates the gateway", func(t *testing.T) {
		for _, code := range []codes.Code{codes.PermissionDenied, codes.Unavailable, codes.Internal} {
			f := newFreshFixture(t)
			f.world.failures[rpcG+"Get"] = &freshFailure{err: status.Error(code, "x")}
			_, err := f.run(context.Background())
			if err == nil || status.Code(err) != code || f.world.count(rpcG+"Create") != 0 {
				t.Fatalf("code %v: error = %v, gateway creates %d, want a refusal and none", code, err, f.world.count(rpcG+"Create"))
			}
		}
	})
	lost := []struct {
		name    string
		method  string
		match   string
		err     error
		commit  bool
		wantErr error
		creates int
		lists   int
	}{
		{"tenant reply lost, created", rpcT + "Create", "", status.Error(codes.Unavailable, "x"), true, nil, 1, 2},
		{"tenant reply lost, not created", rpcT + "Create", "", status.Error(codes.Unavailable, "x"), false, errFreshHeld, 1, 2},
		{"tenant already exists", rpcT + "Create", "", status.Error(codes.AlreadyExists, "x"), true, nil, 1, 2},
		{"tenant create refused", rpcT + "Create", "", status.Error(codes.PermissionDenied, "x"), false, nil, 1, 1},
		{"application reply lost, created", rpcA + "Create", "OSI Actuators", status.Error(codes.DeadlineExceeded, "x"), true, nil, 3, 2},
		{"application reply lost, not created", rpcA + "Create", "OSI Actuators", status.Error(codes.Unknown, "x"), false, errFreshHeld, 2, 2},
		{"application already exists", rpcA + "Create", "OSI Sensors", status.Error(codes.AlreadyExists, "x"), true, nil, 3, 2},
		{"application create refused", rpcA + "Create", "OSI Sensors", status.Error(codes.InvalidArgument, "x"), false, nil, 1, 1},
		{"profile reply lost, created", rpcP + "Create", "OSI STREGA Valve", status.Error(codes.Aborted, "x"), true, nil, 10, 2},
		{"profile reply lost, not created", rpcP + "Create", "OSI STREGA Valve", status.Error(codes.DataLoss, "x"), false, errFreshHeld, 2, 2},
		{"gateway reply lost, created", rpcG + "Create", "", status.Error(codes.Internal, "x"), true, nil, 1, 0},
		{"gateway create refused", rpcG + "Create", "", status.Error(codes.FailedPrecondition, "x"), false, nil, 1, 0},
	}
	for _, tc := range lost {
		t.Run(tc.name, func(t *testing.T) {
			f := newFreshFixture(t)
			f.world.failures[tc.method] = &freshFailure{err: tc.err, commit: tc.commit, match: tc.match}
			_, err := f.run(context.Background())
			refused := tc.err != nil && classifyFreshRPC(tc.err) == outcomeDefinitive
			switch {
			case tc.wantErr != nil:
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("error = %v, want %v", err, tc.wantErr)
				}
			case refused:
				if err == nil || status.Code(err) != status.Code(tc.err) {
					t.Fatalf("error = %v, want the refusal", err)
				}
			default:
				if err != nil {
					t.Fatalf("reconcileFresh: %v", err)
				}
			}
			if got := f.world.count(tc.method); got != tc.creates {
				t.Fatalf("%s ran %d times, want %d", tc.method, got, tc.creates)
			}
			switch tc.method {
			case rpcT + "Create":
				if got := f.world.count(rpcT + "List"); got != tc.lists {
					t.Fatalf("tenant lists = %d, want %d", got, tc.lists)
				}
			case rpcA + "Create":
				if got := f.world.count(rpcA + "List"); got != tc.lists {
					t.Fatalf("application lists = %d, want %d", got, tc.lists)
				}
			case rpcP + "Create":
				if got := f.world.count(rpcP + "List"); got != tc.lists {
					t.Fatalf("profile lists = %d, want %d", got, tc.lists)
				}
			}
			if f.world.count(rpcP+"Update") != 0 {
				t.Fatal("an update ran")
			}
			if tc.wantErr != nil || refused {
				if f.uci.applies != 0 {
					t.Fatal("UCI was written after a failure")
				}
			}
			f.world.requireAllowed(t)
		})
	}
}

func TestFreshReconcileUCIAndStopOnFailure(t *testing.T) {
	t.Run("all thirteen keys go in one batch and are read back", func(t *testing.T) {
		f := newFreshFixture(t)
		res := f.mustRun()
		if f.uci.applies != 1 || f.uci.reads != 2 {
			t.Fatalf("applies %d reads %d, want 1 and 2", f.uci.applies, f.uci.reads)
		}
		want := slices.Clone(freshUCIKeys[:])
		slices.Sort(want)
		if !slices.Equal(f.uci.applied[0], want) {
			t.Fatal("the batch is not exactly the thirteen keys")
		}
		for _, k := range f.uci.applied[0] {
			if !strings.HasPrefix(k, "osi-server.cloud.chirpstack_") || strings.Contains(k, "device_eui") || strings.Contains(k, "link") {
				t.Fatalf("an unrelated key was written: %s", k)
			}
		}
		if len(res.UCIMappings) != 13 {
			t.Fatal("the result has no thirteen mappings")
		}
	})
	t.Run("a matching UCI state is not written again", func(t *testing.T) {
		f := newFreshFixture(t)
		f.mustRun()
		applies := f.uci.applies
		f.mustRun()
		if f.uci.applies != applies {
			t.Fatal("a repeat wrote UCI again")
		}
	})
	t.Run("a different UCI state is replaced in one batch", func(t *testing.T) {
		f := newFreshFixture(t)
		f.uci.store[freshUCIKeys[3]] = "stale"
		f.uci.store[freshUCIKeys[12]] = "stale"
		f.mustRun()
		if f.uci.applies != 1 || f.uci.store[freshUCIKeys[3]] == "stale" {
			t.Fatal("the stale keys were not replaced in one batch")
		}
	})
	t.Run("a lost apply reply that did commit is accepted after the readback", func(t *testing.T) {
		f := newFreshFixture(t)
		f.uci.applyErr, f.uci.applyCommit = errors.New("reply lost"), true
		f.mustRun()
		if f.uci.applies != 1 || f.uci.reads != 2 {
			t.Fatalf("applies %d reads %d, want 1 and 2", f.uci.applies, f.uci.reads)
		}
	})
	holds := []struct {
		name string
		edit func(u *freshUCIFake)
	}{
		{"an apply that did not commit", func(u *freshUCIFake) { u.applyErr = errors.New("failed") }},
		{"a commit that drops a key", func(u *freshUCIFake) { u.dropKey = freshUCIKeys[5] }},
		{"a read before any write that fails", func(u *freshUCIFake) { u.readFailOn = 1 }},
		{"a readback that fails", func(u *freshUCIFake) { u.readFailOn = 2 }},
		{"a read that returns an extra key", func(u *freshUCIFake) { u.extra = map[string]string{"osi-server.cloud.device_eui": "x"} }},
	}
	for _, tc := range holds {
		t.Run("hold: "+tc.name, func(t *testing.T) {
			f := newFreshFixture(t)
			tc.edit(f.uci)
			_, err := f.run(context.Background())
			if !errors.Is(err, errFreshHeld) {
				t.Fatalf("error = %v, want a hold", err)
			}
			for _, m := range []string{rpcT + "Create", rpcA + "Create", rpcP + "Create", rpcG + "Create"} {
				if f.world.count(m) == 0 {
					t.Fatalf("%s did not run before the UCI hold", m)
				}
			}
			if len(f.world.gateways) != 1 || len(f.world.profiles) != 10 {
				t.Fatal("a ChirpStack resource was rolled back")
			}
		})
	}
	t.Run("the caller's callback may change its map without changing the result", func(t *testing.T) {
		f := newFreshFixture(t)
		f.uci.mutate = true
		res := f.mustRun()
		if len(res.UCIMappings) != 13 {
			t.Fatal("the result was affected by the callback")
		}
	})
	t.Run("a cancelled context stops before any RPC", func(t *testing.T) {
		f := newFreshFixture(t)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, err := f.run(ctx)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("error = %v, want context.Canceled", err)
		}
		f.world.mu.Lock()
		calls := len(f.world.calls)
		f.world.mu.Unlock()
		if calls != 0 || f.uci.reads != 0 {
			t.Fatal("work started on a cancelled context")
		}
	})
	t.Run("cancelling during a profile create stops every later phase", func(t *testing.T) {
		f := newFreshFixture(t)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		f.world.onCall = func(method string) {
			if method == rpcP+"Create" && f.world.count(rpcP+"Create") == 3 {
				cancel()
			}
		}
		_, err := f.run(ctx)
		if err == nil {
			t.Fatal("reconcileFresh succeeded after cancellation")
		}
		if got := f.world.count(rpcP + "Create"); got > 4 {
			t.Fatalf("profile creates = %d, want the run to stop within one call", got)
		}
		if f.world.count(rpcG+"Get") != 0 || f.world.count(rpcG+"Create") != 0 || f.uci.reads != 0 || f.uci.applies != 0 {
			t.Fatal("a later phase ran after the cancellation")
		}
	})
	t.Run("a service failure stops later phases", func(t *testing.T) {
		f := newFreshFixture(t)
		f.mustRun()
		f.world.resetCalls()
		reads := f.uci.reads
		f.world.profiles = f.world.profiles[:0]
		f.world.failures[rpcP+"Create"] = &freshFailure{err: status.Error(codes.PermissionDenied, "x")}
		_, err := f.run(context.Background())
		if err == nil || f.world.count(rpcP+"Create") != 1 || f.world.count(rpcG+"Get") != 0 || f.uci.reads != reads {
			t.Fatalf("error = %v, creates %d, want one refused create and no later phase", err, f.world.count(rpcP+"Create"))
		}
	})
}
