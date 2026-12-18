package provision

import (
	"context"
	"errors"
	"testing"

	"github.com/chirpstack/chirpstack/api/go/v4/api"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func validImportRequest() ImportPreflightRequest {
	return ImportPreflightRequest{
		Mode:               ModeImportKeyOnly,
		SelectedGeneration: "gen-7",
		HeldGeneration:     "gen-7",
		HoldActive:         true,
		Expected:           completeIdentity(),
	}
}

func TestRunImportPreflightComplete13(t *testing.T) {
	apps, profiles, log := startBindingsServer(t, healthyApp, healthyProfile)
	if err := RunImportPreflight(context.Background(), apps, profiles, validImportRequest()); err != nil {
		t.Fatalf("RunImportPreflight() = %v, want nil", err)
	}
	requireBindingCalls(t, log, slotGets(1, 13)...)
}

func TestRunImportPreflightRefusesModeBeforeRPC(t *testing.T) {
	for _, mode := range []Mode{"", ModeFresh, "IMPORT-KEY-ONLY", "unknown"} {
		t.Run("mode "+string(mode), func(t *testing.T) {
			apps, profiles, log := startBindingsServer(t, healthyApp, healthyProfile)
			req := validImportRequest()
			req.Mode = mode
			err := RunImportPreflight(context.Background(), apps, profiles, req)
			if !errors.Is(err, ErrUnsupportedMode) {
				t.Fatalf("error = %v, want ErrUnsupportedMode", err)
			}
			requireBindingCalls(t, log)
		})
	}
}

func TestRunImportPreflightRefusesUncorrelatedHoldBeforeRPC(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*ImportPreflightRequest)
	}{
		{"no selected generation", func(r *ImportPreflightRequest) { r.SelectedGeneration = "" }},
		{"neither generation", func(r *ImportPreflightRequest) { r.SelectedGeneration, r.HeldGeneration = "", "" }},
		{"no held generation", func(r *ImportPreflightRequest) { r.HeldGeneration = "" }},
		{"held generation differs", func(r *ImportPreflightRequest) { r.HeldGeneration = "gen-6" }},
		{"held generation differs only by case", func(r *ImportPreflightRequest) { r.HeldGeneration = "GEN-7" }},
		{"hold not active", func(r *ImportPreflightRequest) { r.HoldActive = false }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			apps, profiles, log := startBindingsServer(t, healthyApp, healthyProfile)
			req := validImportRequest()
			tc.mutate(&req)
			err := RunImportPreflight(context.Background(), apps, profiles, req)
			if !errors.Is(err, ErrInvalidHold) {
				t.Fatalf("error = %v, want ErrInvalidHold", err)
			}
			requireBindingCalls(t, log)
		})
	}
}

func TestRunImportPreflightDelegatesPreflightErrorsAndCancel(t *testing.T) {
	t.Run("declared absence is refused before RPC", func(t *testing.T) {
		apps, profiles, log := startBindingsServer(t, healthyApp, healthyProfile)
		req := validImportRequest()
		req.Expected.Absent = []string{"STREGA_GEN2"}
		err := RunImportPreflight(context.Background(), apps, profiles, req)
		if !errors.Is(err, errUnsupportedImportVariant) {
			t.Fatalf("error = %v, want errUnsupportedImportVariant", err)
		}
		requireBindingCalls(t, log)
	})
	t.Run("a delegated NotFound keeps its slot and status and stops", func(t *testing.T) {
		apps, profiles, log := startBindingsServer(t, healthyApp, func(ctx context.Context, id string) (*api.GetDeviceProfileResponse, error) {
			if id == slotUUID(7) { // LSN50
				return nil, status.Error(codes.NotFound, "object does not exist")
			}
			return healthyProfile(ctx, id)
		})
		err := RunImportPreflight(context.Background(), apps, profiles, validImportRequest())
		requireSlot(t, err, "LSN50")
		requireCode(t, err, codes.NotFound)
		requireBindingCalls(t, log, slotGets(1, 7)...)
	})
	t.Run("a canceled context stops before any RPC", func(t *testing.T) {
		apps, profiles, log := startBindingsServer(t, healthyApp, healthyProfile)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		err := RunImportPreflight(ctx, apps, profiles, validImportRequest())
		if !isCanceled(err) {
			t.Fatalf("error = %v, want a canceled error", err)
		}
		requireBindingCalls(t, log)
	})
}
