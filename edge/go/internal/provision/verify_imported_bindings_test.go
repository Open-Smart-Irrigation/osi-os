package provision

import (
	"context"
	"errors"
	"net"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/chirpstack/chirpstack/api/go/v4/api"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
)

const (
	bindWrongTenant = "44444444-4444-4444-8444-444444444444"
	bindApp0        = testAppID
	bindApp1        = "bbbbbbbb-2222-4222-8222-222222222222"
	bindApp2        = "cccccccc-2222-4222-8222-222222222222"
	bindProf0       = testProfileID
	bindProf1       = "1d2e3f4a-5b6c-4d7e-8f90-a1b2c3d4e5f6"
	bindProf2       = "7a8b9c0d-1e2f-4a3b-9c4d-5e6f7a8b9c0d"
	bindProf3       = "e0f1a2b3-c4d5-4e6f-8a7b-8c9d0e1f2a3b"
)

// bindingsLog records, in arrival order, every RPC method that reached the
// server and the resource ids of the Gets.
type bindingsLog struct {
	mu      sync.Mutex
	methods []string
	gets    []string
}

func (l *bindingsLog) method(m string) {
	l.mu.Lock()
	l.methods = append(l.methods, m)
	l.mu.Unlock()
}

func (l *bindingsLog) get(kind, id string) {
	l.mu.Lock()
	l.gets = append(l.gets, kind+":"+id)
	l.mu.Unlock()
}

type bindingsAppServer struct {
	api.UnimplementedApplicationServiceServer
	log *bindingsLog
	get func(ctx context.Context, id string) (*api.GetApplicationResponse, error)
}

func (s *bindingsAppServer) Get(ctx context.Context, req *api.GetApplicationRequest) (*api.GetApplicationResponse, error) {
	s.log.get("application", req.GetId())
	return s.get(ctx, req.GetId())
}

type bindingsProfileServer struct {
	api.UnimplementedDeviceProfileServiceServer
	log *bindingsLog
	get func(ctx context.Context, id string) (*api.GetDeviceProfileResponse, error)
}

func (s *bindingsProfileServer) Get(ctx context.Context, req *api.GetDeviceProfileRequest) (*api.GetDeviceProfileResponse, error) {
	s.log.get("device profile", req.GetId())
	return s.get(ctx, req.GetId())
}

type appGetFunc func(ctx context.Context, id string) (*api.GetApplicationResponse, error)
type profileGetFunc func(ctx context.Context, id string) (*api.GetDeviceProfileResponse, error)

// startBindingsServer serves both services on one in-memory server so one log
// shows the interleaving. Every other method stays Unimplemented.
func startBindingsServer(t *testing.T, appGet appGetFunc, profileGet profileGetFunc) (api.ApplicationServiceClient, api.DeviceProfileServiceClient, *bindingsLog) {
	t.Helper()
	log := &bindingsLog{}
	lis := bufconn.Listen(1 << 16)
	gs := grpc.NewServer(grpc.UnaryInterceptor(func(ctx context.Context, req any, info *grpc.UnaryServerInfo, h grpc.UnaryHandler) (any, error) {
		log.method(info.FullMethod)
		return h(ctx, req)
	}))
	api.RegisterApplicationServiceServer(gs, &bindingsAppServer{log: log, get: appGet})
	api.RegisterDeviceProfileServiceServer(gs, &bindingsProfileServer{log: log, get: profileGet})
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
	return api.NewApplicationServiceClient(conn), api.NewDeviceProfileServiceClient(conn), log
}

// healthyApp answers every id with a renamed application in testTenantID.
func healthyApp(_ context.Context, id string) (*api.GetApplicationResponse, error) {
	return appResponse(id, testTenantID, "Renamed "+id), nil
}

// healthyProfile answers every id with a renamed profile in testTenantID that
// carries a nondefault codec.
func healthyProfile(_ context.Context, id string) (*api.GetDeviceProfileResponse, error) {
	return &api.GetDeviceProfileResponse{DeviceProfile: &api.DeviceProfile{
		Id:                  id,
		TenantId:            testTenantID,
		Name:                "Renamed " + id,
		PayloadCodecRuntime: api.CodecRuntime_JS,
		PayloadCodecScript:  "function decodeUplink(input) { return { data: {} }; }",
	}}, nil
}

// requireBindingCalls fails unless the server saw exactly these Gets in this
// order and no other RPC of any kind.
func requireBindingCalls(t *testing.T, log *bindingsLog, wantGets ...string) {
	t.Helper()
	log.mu.Lock()
	defer log.mu.Unlock()
	var wantMethods []string
	for _, g := range wantGets {
		if strings.HasPrefix(g, "application:") {
			wantMethods = append(wantMethods, api.ApplicationService_Get_FullMethodName)
		} else {
			wantMethods = append(wantMethods, api.DeviceProfileService_Get_FullMethodName)
		}
	}
	if !slices.Equal(log.methods, wantMethods) {
		t.Fatalf("server methods = %v, want %v", log.methods, wantMethods)
	}
	if !slices.Equal(log.gets, wantGets) {
		t.Fatalf("server Gets = %v, want %v", log.gets, wantGets)
	}
}

func requireBindingError(t *testing.T, err error, resource string, index int) *bindingError {
	t.Helper()
	var be *bindingError
	if !errors.As(err, &be) {
		t.Fatalf("error = %v, want *bindingError", err)
	}
	if be.Resource != resource || be.Index != index {
		t.Fatalf("failing binding = %s[%d], want %s[%d]", be.Resource, be.Index, resource, index)
	}
	if be.Error() == "" || !strings.Contains(be.Error(), resource) {
		t.Fatalf("bindingError text %q does not name %q", be.Error(), resource)
	}
	return be
}

func standardBindings() importedBindings {
	return importedBindings{
		TenantID:         testTenantID,
		ApplicationIDs:   []string{bindApp0, bindApp1},
		DeviceProfileIDs: []string{bindProf0, bindProf1, bindProf2},
	}
}

func TestVerifyImportedBindingsAcceptsAndCallsEveryVerifierOnce(t *testing.T) {
	apps, profiles, log := startBindingsServer(t, healthyApp, healthyProfile)
	in := standardBindings()
	wantApps := slices.Clone(in.ApplicationIDs)
	wantProfiles := slices.Clone(in.DeviceProfileIDs)

	if err := verifyImportedBindings(context.Background(), apps, profiles, in); err != nil {
		t.Fatalf("verifyImportedBindings() = %v, want nil", err)
	}
	requireBindingCalls(t, log,
		"application:"+bindApp0, "application:"+bindApp1,
		"device profile:"+bindProf0, "device profile:"+bindProf1, "device profile:"+bindProf2)
	if in.TenantID != testTenantID || !slices.Equal(in.ApplicationIDs, wantApps) || !slices.Equal(in.DeviceProfileIDs, wantProfiles) {
		t.Fatalf("input was modified: %+v", in)
	}
}

func TestVerifyImportedBindingsApplicationsOnlyAndProfilesOnly(t *testing.T) {
	t.Run("applications only", func(t *testing.T) {
		apps, profiles, log := startBindingsServer(t, healthyApp, healthyProfile)
		in := importedBindings{TenantID: testTenantID, ApplicationIDs: []string{bindApp0}}
		if err := verifyImportedBindings(context.Background(), apps, profiles, in); err != nil {
			t.Fatalf("verifyImportedBindings() = %v, want nil", err)
		}
		requireBindingCalls(t, log, "application:"+bindApp0)
	})
	t.Run("profiles only", func(t *testing.T) {
		apps, profiles, log := startBindingsServer(t, healthyApp, healthyProfile)
		in := importedBindings{TenantID: testTenantID, DeviceProfileIDs: []string{bindProf0}}
		if err := verifyImportedBindings(context.Background(), apps, profiles, in); err != nil {
			t.Fatalf("verifyImportedBindings() = %v, want nil", err)
		}
		requireBindingCalls(t, log, "device profile:"+bindProf0)
	})
	t.Run("nothing supplied makes no RPC", func(t *testing.T) {
		apps, profiles, log := startBindingsServer(t, healthyApp, healthyProfile)
		if err := verifyImportedBindings(context.Background(), apps, profiles, importedBindings{TenantID: testTenantID}); err != nil {
			t.Fatalf("verifyImportedBindings() = %v, want nil", err)
		}
		requireBindingCalls(t, log)
	})
}

func TestVerifyImportedBindingsStopsAtFirstWrongTenantApplication(t *testing.T) {
	apps, profiles, log := startBindingsServer(t, func(ctx context.Context, id string) (*api.GetApplicationResponse, error) {
		if id == bindApp1 {
			return appResponse(id, bindWrongTenant, "elsewhere"), nil
		}
		return healthyApp(ctx, id)
	}, healthyProfile)
	in := standardBindings()
	in.ApplicationIDs = []string{bindApp0, bindApp1, bindApp2}

	err := verifyImportedBindings(context.Background(), apps, profiles, in)
	requireBindingError(t, err, bindingApplication, 1)
	if !errors.Is(err, errApplicationMismatch) {
		t.Fatalf("error = %v, want errApplicationMismatch", err)
	}
	requireBindingCalls(t, log, "application:"+bindApp0, "application:"+bindApp1)
}

func TestVerifyImportedBindingsStopsAtFirstWrongTenantProfile(t *testing.T) {
	apps, profiles, log := startBindingsServer(t, healthyApp, func(ctx context.Context, id string) (*api.GetDeviceProfileResponse, error) {
		if id == bindProf2 {
			return profileResponse(id, bindWrongTenant, "elsewhere"), nil
		}
		return healthyProfile(ctx, id)
	})
	in := standardBindings()
	in.DeviceProfileIDs = []string{bindProf0, bindProf1, bindProf2, bindProf3}

	err := verifyImportedBindings(context.Background(), apps, profiles, in)
	requireBindingError(t, err, bindingDeviceProfile, 2)
	if !errors.Is(err, errDeviceProfileMismatch) {
		t.Fatalf("error = %v, want errDeviceProfileMismatch", err)
	}
	requireBindingCalls(t, log,
		"application:"+bindApp0, "application:"+bindApp1,
		"device profile:"+bindProf0, "device profile:"+bindProf1, "device profile:"+bindProf2)
}

func TestVerifyImportedBindingsMissingResourceStopsLaterCalls(t *testing.T) {
	t.Run("application NotFound skips remaining applications and all profiles", func(t *testing.T) {
		apps, profiles, log := startBindingsServer(t, func(context.Context, string) (*api.GetApplicationResponse, error) {
			return nil, status.Error(codes.NotFound, "object does not exist")
		}, healthyProfile)
		err := verifyImportedBindings(context.Background(), apps, profiles, standardBindings())
		requireBindingError(t, err, bindingApplication, 0)
		requireCode(t, err, codes.NotFound)
		requireBindingCalls(t, log, "application:"+bindApp0)
	})
	t.Run("profile NotFound skips remaining profiles", func(t *testing.T) {
		apps, profiles, log := startBindingsServer(t, healthyApp, func(ctx context.Context, id string) (*api.GetDeviceProfileResponse, error) {
			if id == bindProf1 {
				return nil, status.Error(codes.NotFound, "object does not exist")
			}
			return healthyProfile(ctx, id)
		})
		err := verifyImportedBindings(context.Background(), apps, profiles, standardBindings())
		requireBindingError(t, err, bindingDeviceProfile, 1)
		requireCode(t, err, codes.NotFound)
		requireBindingCalls(t, log,
			"application:"+bindApp0, "application:"+bindApp1,
			"device profile:"+bindProf0, "device profile:"+bindProf1)
	})
	t.Run("empty application body", func(t *testing.T) {
		apps, profiles, log := startBindingsServer(t, func(context.Context, string) (*api.GetApplicationResponse, error) {
			return &api.GetApplicationResponse{}, nil
		}, healthyProfile)
		err := verifyImportedBindings(context.Background(), apps, profiles, standardBindings())
		requireBindingError(t, err, bindingApplication, 0)
		if !errors.Is(err, errNilResponse) {
			t.Fatalf("error = %v, want errNilResponse", err)
		}
		requireBindingCalls(t, log, "application:"+bindApp0)
	})
}

func TestVerifyImportedBindingsEmptyIdentifiersReachExistingRefusal(t *testing.T) {
	t.Run("empty tenant makes no RPC", func(t *testing.T) {
		apps, profiles, log := startBindingsServer(t, healthyApp, healthyProfile)
		in := standardBindings()
		in.TenantID = ""
		err := verifyImportedBindings(context.Background(), apps, profiles, in)
		requireBindingError(t, err, bindingApplication, 0)
		if !errors.Is(err, errEmptyIdentifier) {
			t.Fatalf("error = %v, want errEmptyIdentifier", err)
		}
		requireBindingCalls(t, log)
	})
	t.Run("empty application id after one good application", func(t *testing.T) {
		apps, profiles, log := startBindingsServer(t, healthyApp, healthyProfile)
		in := standardBindings()
		in.ApplicationIDs = []string{bindApp0, ""}
		err := verifyImportedBindings(context.Background(), apps, profiles, in)
		requireBindingError(t, err, bindingApplication, 1)
		if !errors.Is(err, errEmptyIdentifier) {
			t.Fatalf("error = %v, want errEmptyIdentifier", err)
		}
		requireBindingCalls(t, log, "application:"+bindApp0)
	})
	t.Run("empty profile id after applications pass", func(t *testing.T) {
		apps, profiles, log := startBindingsServer(t, healthyApp, healthyProfile)
		in := standardBindings()
		in.DeviceProfileIDs = []string{""}
		err := verifyImportedBindings(context.Background(), apps, profiles, in)
		requireBindingError(t, err, bindingDeviceProfile, 0)
		if !errors.Is(err, errEmptyIdentifier) {
			t.Fatalf("error = %v, want errEmptyIdentifier", err)
		}
		requireBindingCalls(t, log, "application:"+bindApp0, "application:"+bindApp1)
	})
}

func TestVerifyImportedBindingsNilClientsAreRefusedOnlyWhenNeeded(t *testing.T) {
	t.Run("nil application client", func(t *testing.T) {
		_, profiles, log := startBindingsServer(t, healthyApp, healthyProfile)
		err := verifyImportedBindings(context.Background(), nil, profiles, standardBindings())
		requireBindingError(t, err, bindingApplication, 0)
		if !errors.Is(err, errNilClient) {
			t.Fatalf("error = %v, want errNilClient", err)
		}
		requireBindingCalls(t, log)
	})
	t.Run("nil profile client", func(t *testing.T) {
		apps, _, log := startBindingsServer(t, healthyApp, healthyProfile)
		err := verifyImportedBindings(context.Background(), apps, nil, standardBindings())
		requireBindingError(t, err, bindingDeviceProfile, 0)
		if !errors.Is(err, errNilDeviceProfileClient) {
			t.Fatalf("error = %v, want errNilDeviceProfileClient", err)
		}
		requireBindingCalls(t, log, "application:"+bindApp0, "application:"+bindApp1)
	})
	t.Run("nil clients with nothing to verify", func(t *testing.T) {
		if err := verifyImportedBindings(context.Background(), nil, nil, importedBindings{TenantID: testTenantID}); err != nil {
			t.Fatalf("verifyImportedBindings() = %v, want nil", err)
		}
	})
}

func isCanceled(err error) bool {
	if errors.Is(err, context.Canceled) {
		return true
	}
	st, ok := status.FromError(err)
	return ok && st.Code() == codes.Canceled
}

func TestVerifyImportedBindingsCanceledContextStops(t *testing.T) {
	t.Run("already canceled makes no RPC", func(t *testing.T) {
		apps, profiles, log := startBindingsServer(t, healthyApp, healthyProfile)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		err := verifyImportedBindings(ctx, apps, profiles, standardBindings())
		requireBindingError(t, err, bindingApplication, 0)
		if !isCanceled(err) {
			t.Fatalf("error = %v, want a canceled error", err)
		}
		requireBindingCalls(t, log)
	})
	t.Run("canceled during the first Get stops everything after it", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		apps, profiles, log := startBindingsServer(t, func(c context.Context, id string) (*api.GetApplicationResponse, error) {
			cancel()
			return healthyApp(c, id)
		}, healthyProfile)
		err := verifyImportedBindings(ctx, apps, profiles, standardBindings())
		if err == nil || !isCanceled(err) {
			t.Fatalf("error = %v, want a canceled error", err)
		}
		requireBindingCalls(t, log, "application:"+bindApp0)
	})
}
