package provision

import (
	"context"
	"errors"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/chirpstack/chirpstack/api/go/v4/api"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
)

const testProfileID = "9f3c2a1e-5b7d-4c8a-9e1f-0a2b3c4d5e6f"

type profileGetHandler func(ctx context.Context, req *api.GetDeviceProfileRequest) (*api.GetDeviceProfileResponse, error)

// profileServer answers DeviceProfileService.Get only. Every other method stays
// Unimplemented, and the interceptor records every method that reaches it.
type profileServer struct {
	api.UnimplementedDeviceProfileServiceServer
	get profileGetHandler

	mu      sync.Mutex
	methods []string
	reqIDs  []string
	hadDL   []bool
	md      []metadata.MD
}

func (s *profileServer) Get(ctx context.Context, req *api.GetDeviceProfileRequest) (*api.GetDeviceProfileResponse, error) {
	s.mu.Lock()
	s.reqIDs = append(s.reqIDs, req.GetId())
	_, ok := ctx.Deadline()
	s.hadDL = append(s.hadDL, ok)
	in, _ := metadata.FromIncomingContext(ctx)
	s.md = append(s.md, in)
	s.mu.Unlock()
	return s.get(ctx, req)
}

func (s *profileServer) record(method string) {
	s.mu.Lock()
	s.methods = append(s.methods, method)
	s.mu.Unlock()
}

func startProfileServer(t *testing.T, get profileGetHandler) (api.DeviceProfileServiceClient, *profileServer) {
	t.Helper()
	srv := &profileServer{get: get}
	lis := bufconn.Listen(1 << 16)
	gs := grpc.NewServer(grpc.UnaryInterceptor(func(ctx context.Context, req any, info *grpc.UnaryServerInfo, h grpc.UnaryHandler) (any, error) {
		srv.record(info.FullMethod)
		return h(ctx, req)
	}))
	api.RegisterDeviceProfileServiceServer(gs, srv)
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
	return api.NewDeviceProfileServiceClient(conn), srv
}

func profileResponse(id, tenantID, name string) *api.GetDeviceProfileResponse {
	return &api.GetDeviceProfileResponse{DeviceProfile: &api.DeviceProfile{Id: id, TenantId: tenantID, Name: name}}
}

// requireOnlyProfileGet fails when anything other than exactly one Get reached the server.
func requireOnlyProfileGet(t *testing.T, srv *profileServer, wantID string) {
	t.Helper()
	srv.mu.Lock()
	defer srv.mu.Unlock()
	if len(srv.methods) != 1 || srv.methods[0] != api.DeviceProfileService_Get_FullMethodName {
		t.Fatalf("server saw methods %v, want exactly one DeviceProfileService.Get (no List/Create/Update/Delete)", srv.methods)
	}
	if len(srv.reqIDs) != 1 || srv.reqIDs[0] != wantID {
		t.Fatalf("Get request ids = %v, want [%q]", srv.reqIDs, wantID)
	}
}

func requireNoProfileRPC(t *testing.T, srv *profileServer) {
	t.Helper()
	srv.mu.Lock()
	defer srv.mu.Unlock()
	if len(srv.methods) != 0 {
		t.Fatalf("server saw methods %v, want no RPC", srv.methods)
	}
}

func TestVerifyImportedDeviceProfileAccepts(t *testing.T) {
	cases := []struct {
		name string
		resp *api.GetDeviceProfileResponse
	}{
		{"plain profile", profileResponse(testProfileID, testTenantID, "Original")},
		{"renamed profile", profileResponse(testProfileID, testTenantID, "Renamed by an operator")},
		{"empty name", profileResponse(testProfileID, testTenantID, "")},
		{"nondefault codec and fields", &api.GetDeviceProfileResponse{DeviceProfile: &api.DeviceProfile{
			Id:                  testProfileID,
			TenantId:            testTenantID,
			Name:                "Custom sensor",
			PayloadCodecRuntime: api.CodecRuntime_JS,
			PayloadCodecScript:  "function decodeUplink(input) { return { data: {} }; }",
		}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			client, srv := startProfileServer(t, func(context.Context, *api.GetDeviceProfileRequest) (*api.GetDeviceProfileResponse, error) {
				return tc.resp, nil
			})
			if err := verifyImportedDeviceProfile(context.Background(), client, testTenantID, testProfileID); err != nil {
				t.Fatalf("verifyImportedDeviceProfile() = %v, want nil", err)
			}
			requireOnlyProfileGet(t, srv, testProfileID)
		})
	}
}

func TestVerifyImportedDeviceProfileRefusesEmptyIdentifiersBeforeRPC(t *testing.T) {
	cases := []struct{ name, tenant, profile string }{
		{"empty tenant", "", testProfileID},
		{"empty profile", testTenantID, ""},
		{"both empty", "", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			client, srv := startProfileServer(t, func(context.Context, *api.GetDeviceProfileRequest) (*api.GetDeviceProfileResponse, error) {
				return profileResponse(testProfileID, testTenantID, "x"), nil
			})
			err := verifyImportedDeviceProfile(context.Background(), client, tc.tenant, tc.profile)
			if !errors.Is(err, errEmptyIdentifier) {
				t.Fatalf("error = %v, want errEmptyIdentifier", err)
			}
			requireNoProfileRPC(t, srv)
		})
	}
}

func TestVerifyImportedDeviceProfileRefusesNilClient(t *testing.T) {
	err := verifyImportedDeviceProfile(context.Background(), nil, testTenantID, testProfileID)
	if !errors.Is(err, errNilDeviceProfileClient) {
		t.Fatalf("error = %v, want errNilDeviceProfileClient", err)
	}
}

func TestVerifyImportedDeviceProfileRefusesNotFound(t *testing.T) {
	client, srv := startProfileServer(t, func(context.Context, *api.GetDeviceProfileRequest) (*api.GetDeviceProfileResponse, error) {
		return nil, status.Error(codes.NotFound, "object does not exist")
	})
	err := verifyImportedDeviceProfile(context.Background(), client, testTenantID, testProfileID)
	requireCode(t, err, codes.NotFound)
	requireOnlyProfileGet(t, srv, testProfileID)
}

func TestVerifyImportedDeviceProfilePreservesRPCErrors(t *testing.T) {
	for _, code := range []codes.Code{codes.PermissionDenied, codes.Unavailable, codes.Internal} {
		t.Run(code.String(), func(t *testing.T) {
			client, srv := startProfileServer(t, func(context.Context, *api.GetDeviceProfileRequest) (*api.GetDeviceProfileResponse, error) {
				return nil, status.Error(code, "upstream said no")
			})
			err := verifyImportedDeviceProfile(context.Background(), client, testTenantID, testProfileID)
			requireCode(t, err, code)
			requireOnlyProfileGet(t, srv, testProfileID)
		})
	}
}

func TestVerifyImportedDeviceProfileRefusesMissingBody(t *testing.T) {
	t.Run("empty response body", func(t *testing.T) {
		client, srv := startProfileServer(t, func(context.Context, *api.GetDeviceProfileRequest) (*api.GetDeviceProfileResponse, error) {
			return &api.GetDeviceProfileResponse{}, nil
		})
		err := verifyImportedDeviceProfile(context.Background(), client, testTenantID, testProfileID)
		if !errors.Is(err, errNilDeviceProfile) {
			t.Fatalf("error = %v, want errNilDeviceProfile", err)
		}
		requireOnlyProfileGet(t, srv, testProfileID)
	})
	t.Run("nil response and nil error", func(t *testing.T) {
		err := verifyImportedDeviceProfile(context.Background(), nilProfileResponseClient{}, testTenantID, testProfileID)
		if !errors.Is(err, errNilDeviceProfile) {
			t.Fatalf("error = %v, want errNilDeviceProfile", err)
		}
	})
}

// nilProfileResponseClient returns (nil, nil), which gRPC cannot produce on the
// wire. Any method other than Get dereferences the nil embedded interface and panics.
type nilProfileResponseClient struct{ api.DeviceProfileServiceClient }

func (nilProfileResponseClient) Get(context.Context, *api.GetDeviceProfileRequest, ...grpc.CallOption) (*api.GetDeviceProfileResponse, error) {
	return nil, nil
}

func TestVerifyImportedDeviceProfileRefusesWrongIdentity(t *testing.T) {
	if strings.ToUpper(testProfileID) == testProfileID {
		t.Fatal("testProfileID must contain a hex letter so the case-only mismatch case differs")
	}
	cases := []struct{ name, id, tenant string }{
		{"wrong profile id", "33333333-3333-4333-8333-333333333333", testTenantID},
		{"wrong tenant", testProfileID, "44444444-4444-4444-8444-444444444444"},
		{"both wrong", "33333333-3333-4333-8333-333333333333", "44444444-4444-4444-8444-444444444444"},
		{"empty returned id", "", testTenantID},
		{"empty returned tenant", testProfileID, ""},
		{"id differs only by case", strings.ToUpper(testProfileID), testTenantID},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			client, srv := startProfileServer(t, func(context.Context, *api.GetDeviceProfileRequest) (*api.GetDeviceProfileResponse, error) {
				return profileResponse(tc.id, tc.tenant, "same name"), nil
			})
			err := verifyImportedDeviceProfile(context.Background(), client, testTenantID, testProfileID)
			if !errors.Is(err, errDeviceProfileMismatch) {
				t.Fatalf("error = %v, want errDeviceProfileMismatch", err)
			}
			requireOnlyProfileGet(t, srv, testProfileID)
		})
	}
}

func TestVerifyImportedDeviceProfilePreservesContext(t *testing.T) {
	t.Run("deadline and metadata reach the server", func(t *testing.T) {
		client, srv := startProfileServer(t, func(context.Context, *api.GetDeviceProfileRequest) (*api.GetDeviceProfileResponse, error) {
			return profileResponse(testProfileID, testTenantID, "x"), nil
		})
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		ctx = metadata.AppendToOutgoingContext(ctx, "x-osi-test", "kept")
		if err := verifyImportedDeviceProfile(ctx, client, testTenantID, testProfileID); err != nil {
			t.Fatalf("verifyImportedDeviceProfile() = %v, want nil", err)
		}
		requireOnlyProfileGet(t, srv, testProfileID)
		srv.mu.Lock()
		defer srv.mu.Unlock()
		if len(srv.hadDL) != 1 || !srv.hadDL[0] {
			t.Fatalf("server did not see the caller's deadline: %v", srv.hadDL)
		}
		if got := srv.md[0].Get("x-osi-test"); len(got) != 1 || got[0] != "kept" {
			t.Fatalf("server metadata x-osi-test = %v, want [kept]", got)
		}
	})
	t.Run("deadline expiry surfaces DeadlineExceeded", func(t *testing.T) {
		entered := make(chan struct{})
		var once sync.Once
		client, srv := startProfileServer(t, func(ctx context.Context, _ *api.GetDeviceProfileRequest) (*api.GetDeviceProfileResponse, error) {
			once.Do(func() { close(entered) })
			<-ctx.Done()
			return nil, ctx.Err()
		})
		// Generous against the in-memory dial; the handler holds the call open until it expires.
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		err := verifyImportedDeviceProfile(ctx, client, testTenantID, testProfileID)
		select {
		case <-entered:
		default:
			t.Fatal("deadline expired before the Get reached the server")
		}
		requireCode(t, err, codes.DeadlineExceeded)
		requireOnlyProfileGet(t, srv, testProfileID)
	})
	t.Run("cancellation after server entry surfaces Canceled", func(t *testing.T) {
		entered := make(chan struct{})
		var once sync.Once
		client, srv := startProfileServer(t, func(ctx context.Context, _ *api.GetDeviceProfileRequest) (*api.GetDeviceProfileResponse, error) {
			once.Do(func() { close(entered) })
			<-ctx.Done()
			return nil, ctx.Err()
		})
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		done := make(chan error, 1)
		go func() { done <- verifyImportedDeviceProfile(ctx, client, testTenantID, testProfileID) }()
		select {
		case <-entered:
		case <-time.After(10 * time.Second):
			t.Fatal("Get never reached the server")
		}
		cancel()
		var err error
		select {
		case err = <-done:
		case <-time.After(10 * time.Second):
			t.Fatal("verifyImportedDeviceProfile did not return after cancel")
		}
		requireCode(t, err, codes.Canceled)
		requireOnlyProfileGet(t, srv, testProfileID)
	})
}
