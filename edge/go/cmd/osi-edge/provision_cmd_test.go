package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/chirpstack/chirpstack/api/go/v4/api"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/test/bufconn"

	"osi-edge/internal/provision"
)

const (
	dispatchTenant = "11111111-1111-4111-8111-111111111111"
	dispatchCanary = "SECRET-CANARY-5f3a"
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

func TestDispatchProvisionImportProductionUnavailable(t *testing.T) {
	if productionImportLoader != nil {
		t.Fatal("the production loader must stay nil until a verified provider exists")
	}
	var calls dispatchCalls
	var errOut bytes.Buffer
	h := calls.handlers(7, 8, 9)
	h.provision = func() int {
		calls.provision++
		return runProvisionImport(context.Background(), &errOut, productionImportLoader)
	}
	if code := dispatch([]string{"provision", "import-key-only"}, &errOut, h); code != 1 {
		t.Fatalf("exit = %d, want 1", code)
	}
	if calls != (dispatchCalls{provision: 1}) {
		t.Fatalf("calls = %+v, want only the provision handler", calls)
	}
	if !strings.Contains(errOut.String(), "coordinator unavailable") {
		t.Fatalf("stderr = %q, want coordinator unavailable", errOut.String())
	}
	if err := importKeyOnly(context.Background(), nil); !errors.Is(err, errCoordinatorUnavailable) {
		t.Fatalf("importKeyOnly(nil) = %v, want errCoordinatorUnavailable", err)
	}
}

// getOnlyServer serves ApplicationService.Get and DeviceProfileService.Get for
// one tenant and records every method that reaches it.
type getOnlyServer struct {
	mu      sync.Mutex
	methods []string
	tenant  string
}

func (s *getOnlyServer) record(m string) {
	s.mu.Lock()
	s.methods = append(s.methods, m)
	s.mu.Unlock()
}

type fixtureApps struct {
	api.UnimplementedApplicationServiceServer
	s *getOnlyServer
}

func (f fixtureApps) Get(_ context.Context, req *api.GetApplicationRequest) (*api.GetApplicationResponse, error) {
	return &api.GetApplicationResponse{Application: &api.Application{Id: req.GetId(), TenantId: f.s.tenant, Name: dispatchCanary}}, nil
}

type fixtureProfiles struct {
	api.UnimplementedDeviceProfileServiceServer
	s *getOnlyServer
}

func (f fixtureProfiles) Get(_ context.Context, req *api.GetDeviceProfileRequest) (*api.GetDeviceProfileResponse, error) {
	return &api.GetDeviceProfileResponse{DeviceProfile: &api.DeviceProfile{Id: req.GetId(), TenantId: f.s.tenant, Name: dispatchCanary}}, nil
}

func startGetOnlyServer(t *testing.T, tenant string) (api.ApplicationServiceClient, api.DeviceProfileServiceClient, *getOnlyServer) {
	t.Helper()
	srv := &getOnlyServer{tenant: tenant}
	lis := bufconn.Listen(1 << 16)
	gs := grpc.NewServer(grpc.UnaryInterceptor(func(ctx context.Context, req any, info *grpc.UnaryServerInfo, h grpc.UnaryHandler) (any, error) {
		srv.record(info.FullMethod)
		return h(ctx, req)
	}))
	api.RegisterApplicationServiceServer(gs, fixtureApps{s: srv})
	api.RegisterDeviceProfileServiceServer(gs, fixtureProfiles{s: srv})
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
	return api.NewApplicationServiceClient(conn), api.NewDeviceProfileServiceClient(conn), srv
}

func dispatchIdentity() provision.ExpectedImportIdentity {
	id := func(n int) string { return fmt.Sprintf("7c0a0000-0000-4000-8000-%012x", n) }
	return provision.ExpectedImportIdentity{
		TenantID: dispatchTenant,
		Applications: provision.ExpectedApplicationSlots{
			Sensors: id(1), Actuators: id(2), FieldTester: id(3),
		},
		Profiles: provision.ExpectedProfileSlots{
			KIWI: id(4), STREGA: id(5), STREGAGen2: id(6), LSN50: id(7), CLOVER: id(8),
			RAK10701: id(9), S2120: id(10), LORAIN: id(11), UC512: id(12), SDI12: id(13),
		},
	}
}

func dispatchRequest() provision.ImportPreflightRequest {
	return provision.ImportPreflightRequest{
		Mode:               provision.ModeImportKeyOnly,
		SelectedGeneration: "gen-7",
		HeldGeneration:     "gen-7",
		HoldActive:         true,
		Expected:           dispatchIdentity(),
	}
}

func TestDispatchProvisionImportInjectedProvider(t *testing.T) {
	runViaDispatch := func(t *testing.T, load importLoader, errOut *bytes.Buffer, loads *int) int {
		t.Helper()
		var calls dispatchCalls
		h := calls.handlers(7, 8, 9)
		h.provision = func() int {
			calls.provision++
			return runProvisionImport(context.Background(), errOut, func(ctx context.Context) (provision.ImportPreflightRequest, api.ApplicationServiceClient, api.DeviceProfileServiceClient, error) {
				*loads++
				return load(ctx)
			})
		}
		code := dispatch([]string{"provision", "import-key-only"}, errOut, h)
		if calls != (dispatchCalls{provision: 1}) {
			t.Fatalf("calls = %+v, want only the provision handler", calls)
		}
		return code
	}

	t.Run("loader reaches the coordinator and the Get-only fixture once", func(t *testing.T) {
		apps, profiles, srv := startGetOnlyServer(t, dispatchTenant)
		var errOut bytes.Buffer
		loads := 0
		code := runViaDispatch(t, func(context.Context) (provision.ImportPreflightRequest, api.ApplicationServiceClient, api.DeviceProfileServiceClient, error) {
			return dispatchRequest(), apps, profiles, nil
		}, &errOut, &loads)
		if code != 0 || loads != 1 {
			t.Fatalf("exit = %d, loads = %d, want 0 and 1; stderr %q", code, loads, errOut.String())
		}
		var want []string
		for i := 0; i < 3; i++ {
			want = append(want, api.ApplicationService_Get_FullMethodName)
		}
		for i := 0; i < 10; i++ {
			want = append(want, api.DeviceProfileService_Get_FullMethodName)
		}
		srv.mu.Lock()
		defer srv.mu.Unlock()
		if !slices.Equal(srv.methods, want) {
			t.Fatalf("server methods = %v, want 3 application Gets then 10 profile Gets", srv.methods)
		}
		if strings.Contains(errOut.String(), dispatchCanary) {
			t.Fatalf("stderr discloses fixture data: %q", errOut.String())
		}
	})
	t.Run("loader error is preserved in process and sanitized on the terminal", func(t *testing.T) {
		apps, profiles, srv := startGetOnlyServer(t, dispatchTenant)
		loadErr := errors.New("loader failed with LOADER-SECRET-CANARY")
		load := func(context.Context) (provision.ImportPreflightRequest, api.ApplicationServiceClient, api.DeviceProfileServiceClient, error) {
			return dispatchRequest(), apps, profiles, loadErr
		}
		if err := importKeyOnly(context.Background(), load); !errors.Is(err, loadErr) {
			t.Fatalf("importKeyOnly() = %v, want the loader error", err)
		}
		var errOut bytes.Buffer
		loads := 0
		if code := runViaDispatch(t, load, &errOut, &loads); code != 1 {
			t.Fatalf("exit = %d, want 1", code)
		}
		if strings.Contains(errOut.String(), "CANARY") || errOut.Len() == 0 {
			t.Fatalf("stderr = %q, want a fixed message without the error text", errOut.String())
		}
		srv.mu.Lock()
		defer srv.mu.Unlock()
		if len(srv.methods) != 0 {
			t.Fatalf("server methods = %v, want none", srv.methods)
		}
	})
	t.Run("preflight refusal is preserved in process and sanitized on the terminal", func(t *testing.T) {
		apps, profiles, srv := startGetOnlyServer(t, dispatchTenant)
		req := dispatchRequest()
		req.Mode = provision.ModeFresh
		req.Expected.TenantID = dispatchCanary
		load := func(context.Context) (provision.ImportPreflightRequest, api.ApplicationServiceClient, api.DeviceProfileServiceClient, error) {
			return req, apps, profiles, nil
		}
		if err := importKeyOnly(context.Background(), load); !errors.Is(err, provision.ErrUnsupportedMode) {
			t.Fatalf("importKeyOnly() = %v, want ErrUnsupportedMode", err)
		}
		var errOut bytes.Buffer
		loads := 0
		if code := runViaDispatch(t, load, &errOut, &loads); code != 1 {
			t.Fatalf("exit = %d, want 1", code)
		}
		if strings.Contains(errOut.String(), dispatchCanary) {
			t.Fatalf("stderr discloses request data: %q", errOut.String())
		}
		srv.mu.Lock()
		defer srv.mu.Unlock()
		if len(srv.methods) != 0 {
			t.Fatalf("server methods = %v, want none", srv.methods)
		}
	})
	t.Run("wrong tenant is refused with a fixed message", func(t *testing.T) {
		apps, profiles, _ := startGetOnlyServer(t, "44444444-4444-4444-8444-444444444444")
		var errOut bytes.Buffer
		loads := 0
		code := runViaDispatch(t, func(context.Context) (provision.ImportPreflightRequest, api.ApplicationServiceClient, api.DeviceProfileServiceClient, error) {
			return dispatchRequest(), apps, profiles, nil
		}, &errOut, &loads)
		if code != 1 || strings.Contains(errOut.String(), dispatchTenant) {
			t.Fatalf("exit = %d, stderr = %q, want 1 and no tenant id", code, errOut.String())
		}
	})
}
