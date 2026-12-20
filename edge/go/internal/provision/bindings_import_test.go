//go:build linux

package provision

import (
	"context"
	"errors"
	"testing"
)

// The import-side local bindings: the slot order read back from UCI, the one
// consistent tenant from the lookup seam (refused when missing or ambiguous,
// before any session), and the import binder's loopback rule.

func importUCIValues() map[string]string {
	values := map[string]string{}
	for i, key := range freshUCIKeys {
		values[key] = "slot-" + string(rune('a'+i))
	}
	return values
}

func TestImportIdentityFromUCI(t *testing.T) {
	ctx := context.Background()
	values := importUCIValues()
	var asked []string
	uci := FreshUCI{Read: func(_ context.Context, keys []string) (map[string]string, error) {
		asked = append([]string(nil), keys...)
		return values, nil
	}}
	var looked []string
	lookup := func(_ context.Context, app string) (string, error) {
		looked = append(looked, app)
		return "tenant-synthetic", nil
	}
	got, err := ImportIdentityFromUCI(ctx, uci, lookup)
	if err != nil {
		t.Fatal(err)
	}
	if len(asked) != len(freshUCIKeys) {
		t.Fatalf("read %d keys, want the %d fixed slots", len(asked), len(freshUCIKeys))
	}
	if len(looked) != 3 || looked[0] != "slot-a" || looked[1] != "slot-b" || looked[2] != "slot-c" {
		t.Fatalf("looked up %v, want the three saved application ids", looked)
	}
	want := ExpectedImportIdentity{
		TenantID:     "tenant-synthetic",
		Applications: ExpectedApplicationSlots{Sensors: "slot-a", Actuators: "slot-b", FieldTester: "slot-c"},
		Profiles: ExpectedProfileSlots{
			KIWI: "slot-d", STREGA: "slot-e", STREGAGen2: "slot-f", LSN50: "slot-g", CLOVER: "slot-h",
			RAK10701: "slot-i", S2120: "slot-j", LORAIN: "slot-k", UC512: "slot-l", SDI12: "slot-m",
		},
	}
	if got.TenantID != want.TenantID || got.Applications != want.Applications || got.Profiles != want.Profiles || len(got.Absent) != 0 {
		t.Fatalf("identity = %+v, want the fresh slot order", got)
	}
	// The same order the fresh path and the credential file use.
	if orchWant("e", "k", got) != orchWant("e", "k", want) {
		t.Fatal("the slots differ from the credential file order")
	}

	t.Run("a read failure is returned", func(t *testing.T) {
		failing := FreshUCI{Read: func(context.Context, []string) (map[string]string, error) { return nil, errLocalUCI }}
		if _, err := ImportIdentityFromUCI(ctx, failing, lookup); !errors.Is(err, errLocalUCI) {
			t.Fatalf("err = %v", err)
		}
		if _, err := ImportIdentityFromUCI(ctx, FreshUCI{}, lookup); !errors.Is(err, errLocalUCI) {
			t.Fatalf("a nil reader returned %v", err)
		}
	})

	t.Run("no lookup refuses before the read", func(t *testing.T) {
		read := false
		probe := FreshUCI{Read: func(context.Context, []string) (map[string]string, error) { read = true; return values, nil }}
		if _, err := ImportIdentityFromUCI(ctx, probe, nil); !errors.Is(err, errImportTenant) {
			t.Fatalf("err = %v, want the tenant refusal", err)
		}
		if read {
			t.Fatal("UCI was read without a tenant lookup")
		}
	})

	t.Run("a missing or ambiguous tenant is refused", func(t *testing.T) {
		emptyApp := importUCIValues()
		emptyApp[freshUCIKeys[2]] = ""
		cases := map[string]struct {
			values map[string]string
			lookup ImportTenantLookup
		}{
			"lookup error": {values, func(context.Context, string) (string, error) { return "", errors.New("snapshot unreadable") }},
			"empty tenant": {values, func(context.Context, string) (string, error) { return "", nil }},
			"two tenants": {values, func(_ context.Context, app string) (string, error) {
				if app == "slot-b" {
					return "tenant-other", nil
				}
				return "tenant-synthetic", nil
			}},
			"empty application slot": {emptyApp, lookup},
		}
		for name, tc := range cases {
			src := FreshUCI{Read: func(context.Context, []string) (map[string]string, error) { return tc.values, nil }}
			got, err := ImportIdentityFromUCI(ctx, src, tc.lookup)
			if !errors.Is(err, errImportTenant) || got.TenantID != "" {
				t.Fatalf("%s: tenant %q err %v, want the tenant refusal", name, got.TenantID, err)
			}
		}
	})

	t.Run("an empty tenant is refused before any session", func(t *testing.T) {
		expected := want
		expected.TenantID = ""
		_, err := RunImportKeyOnly(ctx, ImportRequest{
			Preflight: ImportPreflightRequest{
				Mode: ModeImportKeyOnly, SelectedGeneration: "gen-1", HeldGeneration: "gen-1", HoldActive: true, Expected: expected,
			},
			LocalEndpoint: "http://localhost:8080", TargetPath: "/nonexistent/node-red/.chirpstack.env", WorkDir: "/nonexistent/work",
		})
		var oe *OrchestrationError
		if !errors.As(err, &oe) || oe.Phase != orchPhaseValidate || oe.Reason != orchReasonIdentity {
			t.Fatalf("err = %v, want validate/%s", err, orchReasonIdentity)
		}
	})
}

func TestBindLocalImportRefusesWithoutDialing(t *testing.T) {
	for _, endpoint := range []string{"https://localhost:8080", "http://192.0.2.1:8080", "http://localhost"} {
		clients, err := BindLocalImport(context.Background(), endpoint, "synthetic-token")
		if !errors.Is(err, errLocalBind) || clients.Apps != nil || clients.Profiles != nil || clients.Close != nil {
			t.Fatalf("%s: clients %+v err %v, want a refusal with nothing bound", endpoint, clients, err)
		}
	}
}
