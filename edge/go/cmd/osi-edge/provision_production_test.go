package main

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/chirpstack/chirpstack/api/go/v4/api"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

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

const (
	importTestTenant  = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	importTestProfile = "44444444-4444-4444-8444-444444444444"
)

// importTestApps are the saved Sensors, Actuators and Field Tester ids.
var importTestApps = [3]string{
	"11111111-1111-4111-8111-111111111111", "22222222-2222-4222-8222-222222222222", "33333333-3333-4333-8333-333333333333",
}

// importTestUCI answers the saved application ids, and one id for every
// profile slot.
func importTestUCI() provision.FreshUCI {
	return provision.FreshUCI{Read: func(_ context.Context, keys []string) (map[string]string, error) {
		values := map[string]string{}
		for i, key := range keys {
			values[key] = importTestProfile
			if i < len(importTestApps) {
				values[key] = importTestApps[i]
			}
		}
		return values, nil
	}}
}

func importTestEnv() string {
	lines := []string{"CHIRPSTACK_API_URL=" + provisionEndpoint, "CHIRPSTACK_API_KEY=old"}
	for i, name := range []string{"SENSORS", "ACTUATORS", "FIELD_TESTER"} {
		lines = append(lines, "CHIRPSTACK_APP_"+name+"="+importTestApps[i])
	}
	for _, name := range []string{"KIWI", "STREGA", "STREGA_GEN2", "LSN50", "CLOVER", "RAK10701", "S2120", "LORAIN", "UC512", "SDI12"} {
		lines = append(lines, "CHIRPSTACK_PROFILE_"+name+"="+importTestProfile)
	}
	return strings.Join(lines, "\n") + "\n"
}

// importTestMigrations reads the upstream ChirpStack 4.20.2 migrations from
// the tests of internal/provision, so that the SQL exists once.
func importTestMigrations(t *testing.T) []string {
	t.Helper()
	file, err := parser.ParseFile(token.NewFileSet(), "../../internal/provision/import_copy_test.go", nil, parser.SkipObjectResolution)
	if err != nil {
		t.Fatal(err)
	}
	for _, decl := range file.Decls {
		gen, ok := decl.(*ast.GenDecl)
		if !ok || gen.Tok != token.CONST {
			continue
		}
		for _, spec := range gen.Specs {
			if v := spec.(*ast.ValueSpec); v.Names[0].Name == "chirpstackUpstreamSQL" {
				text, err := strconv.Unquote(v.Values[0].(*ast.BasicLit).Value)
				if err != nil {
					t.Fatal(err)
				}
				return strings.Split(text, "--! ")[1:]
			}
		}
	}
	t.Fatal("no upstream migrations")
	return nil
}

func importTestExec(t *testing.T, path string, statements ...string) {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=foreign_keys(0)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	for _, s := range statements {
		if _, err := db.Exec(s); err != nil {
			t.Fatalf("fixture: %v", err)
		}
	}
}

// importCard writes a card in the started state under a new image root: the
// 4.12.1 copy, the same database migrated to 4.20.2 at the live path, the
// credential file, the manifest and both holds.
func importCard(t *testing.T) string {
	t.Helper()
	root := provisionRoot(t, false)
	for _, dir := range []string{"etc", "data/db", "data/osi-import", "srv/chirpstack"} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	apply := func(part string) string {
		version, body, _ := strings.Cut(part, "\n")
		return body + ";INSERT INTO __diesel_schema_migrations (version) VALUES ('" + version + "')"
	}
	migrations := importTestMigrations(t)
	old := []string{"CREATE TABLE __diesel_schema_migrations (version VARCHAR(50) PRIMARY KEY NOT NULL, run_on TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP)"}
	for _, part := range migrations[:5] {
		old = append(old, apply(part))
	}
	old = append(old, "INSERT INTO tenant (id, created_at, updated_at, name, description, can_have_gateways, max_device_count, max_gateway_count, private_gateways_up) VALUES ('"+
		importTestTenant+"', '2026-01-02', '2026-01-02', 'synthetic', '', 1, 0, 0, 0)")
	for _, app := range importTestApps {
		old = append(old, "INSERT INTO application (id, tenant_id, created_at, updated_at, name, description) VALUES ('"+
			app+"', '"+importTestTenant+"', '2026-01-02', '2026-01-02', 'synthetic', '')")
	}
	old = append(old, "INSERT INTO application_integration VALUES ('"+importTestApps[0]+"', 'LoraCloud', '2026-01-02', '2026-01-02', '{}')")
	path, live := filepath.Join(root, provisionImportCopy), filepath.Join(root, provisionChirpStackDB)
	importTestExec(t, path, old...)
	writeFixture(t, live, readFixture(t, path))
	var added []string
	for _, part := range migrations[5:] {
		added = append(added, apply(part))
	}
	importTestExec(t, live, added...)
	writeFixture(t, filepath.Join(root, provisionTargetPath), []byte(importTestEnv()))
	writeFixture(t, filepath.Join(root, provisionImportManifest), []byte(`{"loraCloudAcknowledged":["`+importTestApps[0]+`"]}`))
	writeFixture(t, filepath.Join(root, provisionImportHold), nil)
	writeFixture(t, filepath.Join(root, provisionRecoveryHold), nil)
	return root
}

// fakeChirpStack puts a chirpstack command on PATH that leaves a file behind,
// and reports whether it ran.
func fakeChirpStack(t *testing.T) func() bool {
	t.Helper()
	bin := t.TempDir()
	marker := filepath.Join(bin, "ran")
	if err := os.WriteFile(filepath.Join(bin, "chirpstack"), []byte("#!/bin/sh\n: > '"+marker+"'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	return func() bool { _, err := os.Lstat(marker); return err == nil }
}

func TestProvisionProductionImportCard(t *testing.T) {
	ctx := context.Background()
	root := importCard(t)
	ran := fakeChirpStack(t)
	copied := readFixture(t, filepath.Join(root, provisionImportCopy))
	req, err := importRequest(ctx, importTestUCI())
	if err != nil {
		code, _ := provision.ImportRefusalCode(err)
		t.Fatalf("a good card was refused: %s", code)
	}
	expected := req.Preflight.Expected
	if expected.TenantID != importTestTenant || expected.Profiles.SDI12 != importTestProfile || expected.Applications != (provision.ExpectedApplicationSlots{
		Sensors: importTestApps[0], Actuators: importTestApps[1], FieldTester: importTestApps[2],
	}) {
		t.Fatalf("expected identity = %+v", expected)
	}
	if req.Preflight.Mode != provision.ModeImportKeyOnly || !req.Preflight.HoldActive || req.TargetPath != filepath.Join(root, provisionTargetPath) || req.Bind == nil {
		t.Fatal("the import request is incomplete")
	}
	if info, err := os.Stat(req.WorkDir); err != nil || info.Mode().Perm() != 0o700 {
		t.Fatal("the work directory is missing or not private")
	}
	if !bytes.Equal(readFixture(t, filepath.Join(root, provisionImportCopy)), copied) {
		t.Fatal("the checks changed the unmigrated copy")
	}
	// The provider itself runs no command; the marker does see one.
	if ran() {
		t.Fatal("the provider ran the ChirpStack CLI")
	}
	argv := []string{"chirpstack", "-c", "/var/etc/chirpstack", "create-api-key", "--name", "osi-nodered"}
	if code, err := req.RunCLI(ctx, argv, io.Discard, io.Discard); code != 0 || err != nil || !ran() {
		t.Fatalf("the control CLI call was not seen: %d, %v", code, err)
	}
}

func TestProvisionProductionImportRefusals(t *testing.T) {
	ctx := context.Background()
	manifest := func(text string) func(*testing.T, string) {
		return func(t *testing.T, root string) {
			writeFixture(t, filepath.Join(root, provisionImportManifest), []byte(text))
		}
	}
	remove := func(path string) func(*testing.T, string) {
		return func(t *testing.T, root string) {
			if err := os.Remove(filepath.Join(root, path)); err != nil {
				t.Fatal(err)
			}
		}
	}
	change := func(path, statement string) func(*testing.T, string) {
		return func(t *testing.T, root string) { importTestExec(t, filepath.Join(root, path), statement) }
	}
	for _, tc := range []struct {
		name, code string
		edit       func(t *testing.T, root string)
	}{
		{"no import hold", provision.ImportHoldStateInvalid, remove(provisionImportHold)},
		{"no recovery hold", provision.ImportHoldStateInvalid, remove(provisionRecoveryHold)},
		{"no started manifest", provision.ImportHoldStateInvalid, remove(provisionImportManifest)},
		{"a copied endpoint that differs", provision.ImportIDsMissing, func(t *testing.T, root string) {
			writeFixture(t, filepath.Join(root, provisionTargetPath), []byte(strings.Replace(importTestEnv(), ":8080", ":9090", 1)))
		}},
		{"no unmigrated copy", provision.ImportTenantMismatch, remove(provisionImportCopy)},
		{"a missing application", provision.ImportTenantMismatch, change(provisionImportCopy, "DELETE FROM application WHERE id = '"+importTestApps[1]+"'")},
		{"a manifest without the list", provision.ImportInternalError, manifest(`{}`)},
		{"one LoraCloud application too few", provision.ImportLoraCloudUnacknowledged, manifest(`{"loraCloudAcknowledged":[]}`)},
		{"one LoraCloud application too many", provision.ImportLoraCloudUnacknowledged,
			manifest(`{"loraCloudAcknowledged":["` + importTestApps[0] + `","` + importTestApps[1] + `"]}`)},
		{"a migration that stopped", provision.ImportMigrationFailed, change(provisionChirpStackDB, "DELETE FROM __diesel_schema_migrations WHERE version = '202606301506410000'")},
		{"no live database", provision.ImportMigrationFailed, remove(provisionChirpStackDB)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := importCard(t)
			ran := fakeChirpStack(t)
			// No variable can stand in for the copy.
			t.Setenv("CHIRPSTACK_TENANT_ID", importTestTenant)
			tc.edit(t, root)
			target := filepath.Join(root, provisionTargetPath)
			before := readFixture(t, target)
			load := func(ctx context.Context) (provision.ImportRequest, error) { return importRequest(ctx, importTestUCI()) }
			_, err := load(ctx)
			if code, ok := provision.ImportRefusalCode(err); !errors.Is(err, errProvisionInput) || !ok || code != tc.code {
				t.Fatalf("err = %v, code %q, want %q", err, code, tc.code)
			}
			var errOut bytes.Buffer
			if code := runProvisionImportKeyOnly(ctx, &errOut, load); code != 1 || !strings.Contains(errOut.String(), "refused") {
				t.Fatalf("exit %d, stderr %q, want a refusal", code, errOut.String())
			}
			for _, secret := range append(importTestApps[:], importTestTenant, root) {
				if strings.Contains(errOut.String()+err.Error(), secret) {
					t.Fatal("the refusal names an id or a path")
				}
			}
			if ran() {
				t.Fatal("the ChirpStack CLI ran before the refusal")
			}
			if !bytes.Equal(readFixture(t, target), before) {
				t.Fatal("the refused import changed the copied credential file")
			}
			if _, err := os.Lstat(filepath.Join(root, provisionWorkDir)); !errors.Is(err, fs.ErrNotExist) {
				t.Fatal("a refused provider created the work directory")
			}
		})
	}
}

// TestProvisionProductionImportWithoutUCI: this host has no committed UCI
// identity under the root, so the stock provider refuses before it asks for a
// tenant.
func TestProvisionProductionImportWithoutUCI(t *testing.T) {
	importCard(t)
	if productionImportTenant == nil {
		t.Fatal("no production tenant reader is wired")
	}
	saved := productionImportTenant
	t.Cleanup(func() { productionImportTenant = saved })
	productionImportTenant = func(context.Context, provision.ExpectedApplicationSlots) (string, error) {
		t.Error("the tenant reader was asked without the saved ids")
		return "", nil
	}
	_, err := productionImportRequest(context.Background())
	if code, _ := provision.ImportRefusalCode(err); !errors.Is(err, errProvisionInput) || code != provision.ImportInternalError {
		t.Fatalf("err = %v, code %q", err, code)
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

type answeringTenantServer struct {
	api.UnimplementedTenantServiceServer
	calls *atomic.Int32
}

func (s *answeringTenantServer) List(context.Context, *api.ListTenantsRequest) (*api.ListTenantsResponse, error) {
	s.calls.Add(1)
	return &api.ListTenantsResponse{TotalCount: 1, Result: []*api.TenantListItem{{Id: importTestTenant, Name: "synthetic"}}}, nil
}

// TestProvisionImportKeyOnlyAnsweringAPIFailedMigration is the combined-packet
// negative control (DESIGN.md 5.3, 10.3, 10.4, row 11): even when ChirpStack's
// gRPC API is live and answering requests, an incomplete/conflicting 4.20.2
// migration or extra device row in the live database must be refused with the
// exact CLI line "OSI_IMPORT REFUSED migration_failed\n", exit 1, zero API
// calls by import-key-only, zero key creation, and an unchanged env file.
func TestProvisionImportKeyOnlyAnsweringAPIFailedMigration(t *testing.T) {
	ctx := context.Background()
	var calls atomic.Int32
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := grpc.NewServer()
	api.RegisterTenantServiceServer(srv, &answeringTenantServer{calls: &calls})
	go srv.Serve(lis)
	t.Cleanup(srv.Stop)

	// Positive control: prove the loopback ChirpStack gRPC server really answers.
	conn, err := grpc.NewClient("passthrough:///"+lis.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	resp, err := api.NewTenantServiceClient(conn).List(ctx, &api.ListTenantsRequest{Limit: 1})
	if err != nil || resp.TotalCount != 1 {
		t.Fatalf("live gRPC control failed: resp=%v err=%v", resp, err)
	}
	calls.Store(0)

	cases := []struct {
		name string
		sql  string
	}{
		{
			name: "conflicting device_profile_vendor and missing migration",
			sql: `DELETE FROM __diesel_schema_migrations WHERE version = '202606301506410000';
				DROP TABLE device_profile_vendor;
				CREATE TABLE device_profile_vendor (id text primary key);`,
		},
		{
			name: "extra device row after migration",
			sql: `INSERT INTO device (dev_eui, application_id, device_profile_id, created_at, updated_at, name, description, external_power_source,
				enabled_class, skip_fcnt_check, is_disabled, tags, variables, join_eui, app_layer_params, f_cnt_up)
				VALUES (x'A840410000000099', '` + importTestApps[0] + `', '` + importTestProfile + `', '2026-01-02', '2026-01-02', 'extra', '', 0, 'A', 0, 0, '{}', '{}', x'0000000000000000', '{}', 0);`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := importCard(t)
			ran := fakeChirpStack(t)
			calls.Store(0)
			importTestExec(t, filepath.Join(root, provisionChirpStackDB), tc.sql)
			target := filepath.Join(root, provisionTargetPath)
			before := readFixture(t, target)
			load := func(ctx context.Context) (provision.ImportRequest, error) {
				req, err := importRequest(ctx, importTestUCI())
				if err == nil {
					req.LocalEndpoint = "http://" + lis.Addr().String()
				}
				return req, err
			}
			var out, errOut bytes.Buffer
			code := importKeyOnly(ctx, &out, &errOut, load, provision.RunImportKeyOnly)
			if code != 1 {
				t.Fatalf("exit = %d, want 1 (stdout=%q stderr=%q)", code, out.String(), errOut.String())
			}
			if out.String() != "OSI_IMPORT REFUSED migration_failed\n" {
				t.Fatalf("stdout = %q, want %q", out.String(), "OSI_IMPORT REFUSED migration_failed\n")
			}
			if calls.Load() != 0 {
				t.Fatalf("gRPC server received %d calls, want 0", calls.Load())
			}
			if ran() {
				t.Fatal("ChirpStack CLI ran despite failed migration")
			}
			if !bytes.Equal(readFixture(t, target), before) {
				t.Fatal("credential file changed despite failed migration")
			}
		})
	}
}
