package main

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"osi-edge/internal/provision"
)

// Fixtures for the production provisioning providers under a scratch image
// root. Nothing here reaches ChirpStack, a CLI or the host UCI: every run
// stops at a provider refusal or at the orchestration's local validation.

const provisionTestEUI = "0016C001F1000001"

// provisionRoot prepares an image root with the shipped codec files, an
// empty /data and /srv/node-red, and synthetic identity variables.
func provisionRoot(t *testing.T, codecs bool) string {
	t.Helper()
	root := t.TempDir()
	for _, dir := range []string{"data", "srv/node-red", "var/run"} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if codecs {
		const shipped = "../../../../conf/full_raspberrypi_bcm27xx_bcm2709/files/usr/share/node-red/codecs"
		for _, name := range []string{
			"strega_gen1_decoder.js", "strega_gen2_decoder.js", "dragino_lsn50_decoder.js", "sensecap_s2120_decoder.js",
			"aquascope_lorain_decoder.js", "milesight_uc512_decoder.js", "dragino_sdi12_decoder.js", "tektelic_agriculture_decoder.js",
		} {
			writeFixture(t, filepath.Join(root, provisionCodecDir, name), readFixture(t, filepath.Join(shipped, name)))
		}
	}
	t.Setenv("OSI_EDGE_DATA_ROOT", root)
	t.Setenv("DEVICE_EUI", " 0016c001f1000001 ")
	t.Setenv("DEVICE_EUI_CONFIDENCE", "Authoritative")
	for _, key := range []string{"CHIRPSTACK_API_URL", "CHIRPSTACK_API_KEY", "CHIRPSTACK_APP_SENSORS"} {
		t.Setenv(key, "")
	}
	return root
}

func TestProvisionProductionFreshRequest(t *testing.T) {
	root := provisionRoot(t, true)
	ctx := context.Background()
	req, err := productionFreshRequest(ctx)
	if err != nil {
		t.Fatalf("the fresh provider refused: %v", err)
	}
	if req.Mode != provision.ModeFresh || req.SelectedGeneration != provisionGeneration || req.HeldGeneration != provisionGeneration || !req.HoldActive {
		t.Fatal("the fresh request does not carry the fixed mode, generation and hold")
	}
	if req.LocalEndpoint != "http://localhost:8080" || req.TargetPath != filepath.Join(root, "srv/node-red/.chirpstack.env") ||
		req.WorkDir != filepath.Join(root, "data/osi-provision") {
		t.Fatal("the fresh request names another endpoint, target or work directory")
	}
	if info, err := os.Stat(req.WorkDir); err != nil || info.Mode().Perm() != 0o700 {
		t.Fatal("the work directory is missing or not private")
	}
	if req.GatewayEUI != provisionTestEUI || !req.EUIAuthoritative || req.RestartPending {
		t.Fatal("the fresh request did not carry the resolved identity")
	}
	if req.RunCLI == nil || req.Bind == nil || req.UCI.Read == nil || req.UCI.ApplyBatch == nil {
		t.Fatal("a local binding is missing")
	}

	t.Run("a pending identity restart is carried, and the entry refuses before any write", func(t *testing.T) {
		writeFixture(t, filepath.Join(root, provisionRestartSentinel), []byte("{}"))
		req, err := productionFreshRequest(ctx)
		if err != nil || !req.RestartPending {
			t.Fatalf("the sentinel was not seen: %v", err)
		}
		var errOut bytes.Buffer
		if code := runProvisionFresh(ctx, &errOut, productionFreshRequest); code != 1 {
			t.Fatalf("exit = %d, want 1", code)
		}
		out := errOut.String()
		if !strings.Contains(out, "phase=validate reason=identity_invalid") || strings.Contains(out, provisionTestEUI) {
			t.Fatalf("stderr = %q, want the fixed identity refusal without the EUI", out)
		}
		if _, err := os.Lstat(req.TargetPath); !errors.Is(err, fs.ErrNotExist) {
			t.Fatal("the refused run wrote the credential file")
		}
	})
}

func TestProvisionProductionFreshDurableMismatch(t *testing.T) {
	// No committed UCI identity under the root: the durable EUI is empty and
	// differs from the resolved one, so the entry refuses before a session.
	root := provisionRoot(t, true)
	var errOut bytes.Buffer
	if code := runProvisionFresh(context.Background(), &errOut, productionFreshRequest); code != 1 {
		t.Fatalf("exit = %d, want 1", code)
	}
	if out := errOut.String(); !strings.Contains(out, "reason=identity_invalid") || strings.Contains(out, provisionTestEUI) {
		t.Fatalf("stderr = %q", out)
	}
	for _, path := range []string{"srv/node-red/.chirpstack.env", "etc/config/osi-server"} {
		if _, err := os.Lstat(filepath.Join(root, path)); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("the refused run created %s", path)
		}
	}
}

func TestProvisionProductionFreshMissingCodecs(t *testing.T) {
	root := provisionRoot(t, false)
	var errOut bytes.Buffer
	if code := runProvisionFresh(context.Background(), &errOut, productionFreshRequest); code != 1 {
		t.Fatalf("exit = %d, want 1", code)
	}
	if out := errOut.String(); out != "osi-edge provision fresh: refused\n" {
		t.Fatalf("stderr = %q, want the fixed provider refusal", out)
	}
	if _, err := os.Lstat(filepath.Join(root, "data/osi-provision")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatal("a refused provider created the work directory")
	}
}

// TestProvisionProductionImportTenant: the production tenant lookup is nil
// until item 14, so the import refuses before reading UCI, making its work
// directory or touching the copied credential file. With a lookup but no UCI
// it still refuses, and the lookup is never asked.
func TestProvisionProductionImportTenant(t *testing.T) {
	if productionImportTenant != nil {
		t.Fatal("a production tenant lookup is wired; item 14 must bring its own tests")
	}
	for _, tc := range []struct {
		name   string
		lookup provision.ImportTenantLookup
	}{
		{"no tenant lookup", nil},
		{"a lookup without the saved UCI ids", func(context.Context, string) (string, error) {
			t.Error("the tenant lookup was asked without the saved application ids")
			return "", nil
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := provisionRoot(t, false)
			target := filepath.Join(root, "srv/node-red/.chirpstack.env")
			original := []byte("CHIRPSTACK_API_URL=http://localhost:8080\n")
			writeFixture(t, target, original)
			saved := productionImportTenant
			productionImportTenant = tc.lookup
			t.Cleanup(func() { productionImportTenant = saved })
			if _, err := productionImportRequest(context.Background()); !errors.Is(err, errProvisionInput) {
				t.Fatalf("err = %v, want the provider refusal", err)
			}
			var errOut bytes.Buffer
			if code := runProvisionImportKeyOnly(context.Background(), &errOut, productionImportRequest); code != 1 {
				t.Fatalf("exit = %d, want 1", code)
			}
			if out := errOut.String(); out != "osi-edge provision import-key-only: refused\n" {
				t.Fatalf("stderr = %q, want the fixed provider refusal", out)
			}
			if !bytes.Equal(readFixture(t, target), original) {
				t.Fatal("the refused import changed the copied credential file")
			}
			if _, err := os.Lstat(filepath.Join(root, "data/osi-provision")); !errors.Is(err, fs.ErrNotExist) {
				t.Fatal("a refused provider created the work directory")
			}
		})
	}
}

func TestProvisionProductionEUI(t *testing.T) {
	for in, want := range map[string]string{
		"0016C001F1000001":    "0016C001F1000001",
		" 0016c001f1000001\n": "0016C001F1000001",
		"00:16:c0:01:f1:00":   "",
		"0016C001F100000G":    "",
		"":                    "",
		// U+FB00 expands to FF when uppercased.
		"0016C001F10000\ufb00": "",
	} {
		if got := canonicalProvisionEUI(in); got != want {
			t.Errorf("canonicalProvisionEUI(%q) = %q, want %q", in, got, want)
		}
	}
}
