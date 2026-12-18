package main

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	"osi-edge/internal/provision"
)

// The command side of the full provisioning entries. The real filesystem
// flows need the private filesystem policy and live in the provision tests;
// here the typed provider reaches the real entries and is refused or failed
// closed with fixed output.

func TestProvisionCommandNilProductionFailClosed(t *testing.T) {
	if productionFreshProvider != nil || productionImportProvider != nil {
		t.Fatal("a production provider exists; both must stay nil until a verified one does")
	}
	cases := []struct {
		name string
		args []string
	}{
		{"fresh", []string{"provision", "fresh"}},
		{"import-key-only", []string{"provision", "import-key-only"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var calls dispatchCalls
			var errOut bytes.Buffer
			ctx := context.Background()
			h := calls.handlers(7, 8, 9)
			// The same wiring main uses.
			h.provision = func() int { return runProvisionImportKeyOnly(ctx, &errOut, productionImportProvider) }
			h.fresh = func() int { return runProvisionFresh(ctx, &errOut, productionFreshProvider) }
			if code := dispatch(tc.args, &errOut, h); code != 1 {
				t.Fatalf("exit = %d, want 1", code)
			}
			if calls != (dispatchCalls{}) {
				t.Fatalf("calls = %+v, want none: the runtime, TLS check or old import ran", calls)
			}
			out := errOut.String()
			if !strings.Contains(out, tc.name+": unavailable") || strings.Contains(out, "not supported") || strings.Contains(out, "bindings verified") {
				t.Fatalf("stderr = %q, want the fixed unavailable line", out)
			}
		})
	}
	t.Run("the other entries are unchanged", func(t *testing.T) {
		var calls dispatchCalls
		var errOut bytes.Buffer
		h := calls.handlers(7, 8, 9)
		h.fresh = func() int { return 99 }
		if dispatch(nil, &errOut, h) != 7 || dispatch([]string{"tls-check"}, &errOut, h) != 8 {
			t.Fatal("no-argument runtime or tls-check changed")
		}
		if calls != (dispatchCalls{runtime: 1, tls: 1}) {
			t.Fatalf("calls = %+v", calls)
		}
		errOut.Reset()
		if code := dispatch([]string{"provision", "bogus-ARGV-CANARY"}, &errOut, h); code != 2 || strings.Contains(errOut.String(), "ARGV-CANARY") {
			t.Fatalf("usage exit %d, stderr %q, want 2 without the argument", code, errOut.String())
		}
	})
}

func TestProvisionCommandInjectedReachabilityAndSanitization(t *testing.T) {
	ctx := context.Background()
	t.Run("a fresh provider reaches the real fresh entry", func(t *testing.T) {
		var errOut bytes.Buffer
		loads := 0
		load := func(context.Context) (provision.FreshRequest, error) {
			loads++
			return provision.FreshRequest{TenantName: "TENANT-CANARY", LocalEndpoint: "http://CANARY-HOST:1", GatewayEUI: "EUI-CANARY"}, nil
		}
		if code := runProvisionFresh(ctx, &errOut, load); code != 1 || loads != 1 {
			t.Fatalf("exit %d loads %d, want 1 and 1", code, loads)
		}
		out := errOut.String()
		if !strings.Contains(out, "reason=unsupported_mode") || !strings.Contains(out, "hold=kept") || strings.Contains(out, "CANARY") {
			t.Fatalf("stderr = %q, want the entry's fixed refusal without the request values", out)
		}
	})
	t.Run("an import provider reaches the real import entry, not the bindings check", func(t *testing.T) {
		var errOut bytes.Buffer
		load := func(context.Context) (provision.ImportRequest, error) {
			req := provision.ImportRequest{LocalEndpoint: "http://CANARY-HOST:1", TargetPath: "/CANARY/path"}
			req.Preflight.Mode = provision.ModeImportKeyOnly
			return req, nil
		}
		if code := runProvisionImportKeyOnly(ctx, &errOut, load); code != 1 {
			t.Fatalf("exit = %d, want 1", code)
		}
		out := errOut.String()
		if !strings.Contains(out, "phase=validate") || !strings.Contains(out, "reason=hold_invalid") || strings.Contains(out, "CANARY") || strings.Contains(out, "bindings verified") {
			t.Fatalf("stderr = %q, want the entry's fixed hold refusal", out)
		}
	})
	t.Run("a zero import request is refused by mode", func(t *testing.T) {
		var errOut bytes.Buffer
		load := func(context.Context) (provision.ImportRequest, error) { return provision.ImportRequest{}, nil }
		if code := runProvisionImportKeyOnly(ctx, &errOut, load); code != 1 || !strings.Contains(errOut.String(), "reason=unsupported_mode") {
			t.Fatalf("exit %d stderr %q", code, errOut.String())
		}
	})
	t.Run("a provider failure prints a fixed line and never the error text", func(t *testing.T) {
		providerErr := errors.New("PROVIDER-CANARY")
		var errOut bytes.Buffer
		freshLoad := func(context.Context) (provision.FreshRequest, error) { return provision.FreshRequest{}, providerErr }
		importLoad := func(context.Context) (provision.ImportRequest, error) { return provision.ImportRequest{}, providerErr }
		if runProvisionFresh(ctx, &errOut, freshLoad) != 1 || runProvisionImportKeyOnly(ctx, &errOut, importLoad) != 1 {
			t.Fatal("a provider failure did not exit 1")
		}
		out := errOut.String()
		if strings.Contains(out, "CANARY") || strings.Contains(out, "phase=") || strings.Count(out, "refused") != 2 {
			t.Fatalf("stderr = %q, want two fixed refused lines from the command, not the entries", out)
		}
	})
	t.Run("dispatch reaches the new entry for both arguments", func(t *testing.T) {
		var calls dispatchCalls
		var errOut bytes.Buffer
		freshLoads, importLoads := 0, 0
		h := calls.handlers(7, 8, 9)
		h.provision = func() int {
			return runProvisionImportKeyOnly(ctx, &errOut, func(context.Context) (provision.ImportRequest, error) {
				importLoads++
				return provision.ImportRequest{}, nil
			})
		}
		h.fresh = func() int {
			return runProvisionFresh(ctx, &errOut, func(context.Context) (provision.FreshRequest, error) {
				freshLoads++
				return provision.FreshRequest{}, nil
			})
		}
		if dispatch([]string{"provision", "fresh"}, &errOut, h) != 1 || dispatch([]string{"provision", "import-key-only"}, &errOut, h) != 1 {
			t.Fatal("a refused request did not exit 1")
		}
		if freshLoads != 1 || importLoads != 1 || calls != (dispatchCalls{}) {
			t.Fatalf("fresh loads %d import loads %d calls %+v, want 1, 1 and none", freshLoads, importLoads, calls)
		}
		if strings.Count(errOut.String(), "reason=unsupported_mode") != 2 {
			t.Fatalf("stderr = %q, want two entry refusals", errOut.String())
		}
	})
}
