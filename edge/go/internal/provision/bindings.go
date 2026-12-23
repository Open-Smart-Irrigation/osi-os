//go:build linux

package provision

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/chirpstack/chirpstack/api/go/v4/api"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
)

// Local host bindings for the seams of a FreshRequest: the fixed ChirpStack
// CLI, generated clients on loopback, the shipped codec files and the native
// uci CLI. The osi-edge provision commands construct them
// (cmd/osi-edge/provision_production.go). The caller still owns identity,
// hold and any installer lock.

const (
	uciPackage = "osi-server"
	// uciSnapshot names the private copy that readback parses, so that no
	// pending change recorded for uciPackage is applied to it.
	uciSnapshot = "osisnapshot"
	// provisionRPCTimeout bounds every live ChirpStack gRPC call when the
	// caller did not already supply an earlier deadline.
	provisionRPCTimeout = 30 * time.Second
)

var (
	errLocalRun  = errors.New("provision: local command did not run")
	errLocalBind = errors.New("provision: local client binding failed")
	errLocalUCI  = errors.New("provision: local uci failed")
)

func runLocal(ctx context.Context, name string, args []string, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin, stdout, stderr
	err := cmd.Run()
	var exit *exec.ExitError
	switch {
	case err == nil:
		return 0, nil
	case errors.As(err, &exit) && exit.ExitCode() > 0:
		return exit.ExitCode(), nil
	}
	return -1, errLocalRun
}

// LocalChirpStackCLI is the CredentialCLI for a host that has chirpstack on
// PATH. It runs the session's fixed argument vector and nothing else.
func LocalChirpStackCLI(ctx context.Context, argv []string, stdout, stderr io.Writer) (int, error) {
	if !slices.Equal(argv, credentialCLIArgv[:]) {
		return -1, errLocalRun
	}
	return runLocal(ctx, argv[0], argv[1:], nil, stdout, stderr)
}

// BindLocalFresh is the FreshClientBinder for a plain-text loopback endpoint.
// An https endpoint is refused, never connected to without TLS. The token is
// accepted only after a read that needs an administrator. As FreshClientBinder
// requires, Close is returned with a failed read too.
func BindLocalFresh(ctx context.Context, endpoint, token string) (FreshClients, error) {
	u, err := url.Parse(endpoint)
	if err != nil || u.Scheme != "http" || !validateLoopbackEndpoint(endpoint) {
		return FreshClients{}, errLocalBind
	}
	conn, err := grpc.NewClient("passthrough:///"+u.Host,
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithUnaryInterceptor(func(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoke grpc.UnaryInvoker, opts ...grpc.CallOption) error {
			if _, hasDeadline := ctx.Deadline(); !hasDeadline {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, provisionRPCTimeout)
				defer cancel()
			}
			return invoke(metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+token), method, req, reply, cc, opts...)
		}))
	if err != nil {
		return FreshClients{}, errLocalBind
	}
	clients := FreshClients{
		Tenants: api.NewTenantServiceClient(conn), Applications: api.NewApplicationServiceClient(conn),
		Profiles: api.NewDeviceProfileServiceClient(conn), Gateways: api.NewGatewayServiceClient(conn),
		Close: conn.Close,
	}
	if _, err := clients.Tenants.List(ctx, &api.ListTenantsRequest{Limit: 1}); err != nil {
		return FreshClients{Close: conn.Close}, errLocalBind
	}
	return clients, nil
}

// LoadFreshCodecs reads the eight shipped decoder files from dir and applies
// the same pinned-digest check the reconciliation applies.
func LoadFreshCodecs(dir string) (FreshCodecAssets, error) {
	var a FreshCodecAssets
	for name, into := range map[string]*[]byte{
		"strega_gen1_decoder.js": &a.StregaGen1, "strega_gen2_decoder.js": &a.StregaGen2,
		"dragino_lsn50_decoder.js": &a.LSN50, "sensecap_s2120_decoder.js": &a.S2120,
		"aquascope_lorain_decoder.js": &a.LoRain, "milesight_uc512_decoder.js": &a.UC512,
		"dragino_sdi12_decoder.js": &a.SDI12, "tektelic_agriculture_decoder.js": &a.Tektelic,
	} {
		data, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			return FreshCodecAssets{}, err
		}
		*into = data
	}
	if _, err := validateFreshCodecs(a); err != nil {
		return FreshCodecAssets{}, err
	}
	return a, nil
}

// LocalUCI binds the native uci CLI at binary to the osi-server package in
// confDir. Each call keeps its pending changes in its own directory under
// scratchDir and removes it, so a refused batch leaves nothing to commit. A
// commit also takes in changes already pending in uci's default delta
// directory, as any uci commit does.
func LocalUCI(binary, confDir, overrideDir, scratchDir string) FreshUCI {
	run := func(ctx context.Context, conf, override, delta string, stdin io.Reader, args ...string) (string, string, int, error) {
		var stdout, stderr bytes.Buffer
		code, err := runLocal(ctx, binary, append([]string{"-c", conf, "-C", override, "-t", delta}, args...), stdin, &stdout, &stderr)
		return stdout.String(), stderr.String(), code, err
	}
	// Read parses a fresh copy of the committed file.
	read := func(ctx context.Context, keys []string) (map[string]string, error) {
		for _, key := range keys {
			if !slices.Contains(freshUCIKeys[:], key) {
				return nil, errLocalUCI
			}
		}
		data, err := os.ReadFile(filepath.Join(confDir, uciPackage))
		if err != nil {
			return nil, errLocalUCI
		}
		work, err := os.MkdirTemp(scratchDir, "uci-read-")
		if err != nil {
			return nil, errLocalUCI
		}
		defer os.RemoveAll(work)
		if err := os.WriteFile(filepath.Join(work, uciSnapshot), data, 0o600); err != nil {
			return nil, errLocalUCI
		}
		values := make(map[string]string, len(keys))
		for _, key := range keys {
			out, stderr, code, err := run(ctx, work, filepath.Join(work, "override"), filepath.Join(work, "delta"), nil,
				"get", uciSnapshot+strings.TrimPrefix(key, uciPackage))
			switch {
			case err == nil && code == 0 && stderr == "":
				values[key] = strings.TrimSuffix(out, "\n")
			case err == nil && code == 1 && strings.HasSuffix(stderr, ": Entry not found\n"):
			default:
				return nil, errLocalUCI
			}
		}
		return values, nil
	}
	apply := func(ctx context.Context, values map[string]string) error {
		// Thirteen entries, each expected key holding a UUID: no other name or
		// text can reach the batch.
		if len(values) != len(freshUCIKeys) {
			return errLocalUCI
		}
		var batch strings.Builder
		for _, key := range freshUCIKeys {
			if !freshUUID(values[key]) {
				return errLocalUCI
			}
			batch.WriteString("set " + key + "=" + values[key] + "\n")
		}
		delta, err := os.MkdirTemp(scratchDir, "uci-write-")
		if err != nil {
			return errLocalUCI
		}
		defer os.RemoveAll(delta)
		// batch can exit 0 after a failed line, so any stderr stops the commit.
		_, stderr, code, err := run(ctx, confDir, overrideDir, delta, strings.NewReader(batch.String()), "batch")
		if err != nil || code != 0 || stderr != "" {
			return errLocalUCI
		}
		_, stderr, code, err = run(ctx, confDir, overrideDir, delta, nil, "commit", uciPackage)
		if err != nil || code != 0 || stderr != "" {
			return errLocalUCI
		}
		return nil
	}
	return FreshUCI{Read: read, ApplyBatch: apply}
}

// BindLocalImport is the ImportClientBinder for the same plain-text loopback
// endpoint: BindLocalFresh's checks and administrator read, returning only the
// two clients an import uses. Close is returned with a failed read too.
func BindLocalImport(ctx context.Context, endpoint, token string) (ImportClients, error) {
	c, err := BindLocalFresh(ctx, endpoint, token)
	if err != nil {
		return ImportClients{Close: c.Close}, err
	}
	return ImportClients{Apps: c.Applications, Profiles: c.Profiles, Close: c.Close}, nil
}

// ImportTenantLookup names the ChirpStack tenant that owns one saved
// application id, read from a read-only snapshot of the 0.9 installation being
// imported. It must not ask the destination being checked and must not write
// to the source.
type ImportTenantLookup func(ctx context.Context, applicationID string) (string, error)

var errImportTenant = errors.New("provision: the import tenant is missing or ambiguous")

// ImportIdentityFromUCI reads the thirteen fixed-slot ids through uci in the
// slot order the fresh path writes them, then asks lookup for the tenant of
// each of the three saved applications. A missing lookup refuses before the
// read. A failed lookup, an empty application slot, an empty tenant or two
// different tenants refuse with errImportTenant; nothing is inferred, so the
// caller refuses before any key exists. A missing profile key leaves its slot
// empty, which the import refuses.
func ImportIdentityFromUCI(ctx context.Context, uci FreshUCI, lookup ImportTenantLookup) (ExpectedImportIdentity, error) {
	if lookup == nil {
		return ExpectedImportIdentity{}, errImportTenant
	}
	if uci.Read == nil {
		return ExpectedImportIdentity{}, errLocalUCI
	}
	values, err := uci.Read(ctx, append([]string(nil), freshUCIKeys[:]...))
	if err != nil {
		return ExpectedImportIdentity{}, err
	}
	id := func(i int) string { return values[freshUCIKeys[i]] }
	apps := ExpectedApplicationSlots{Sensors: id(0), Actuators: id(1), FieldTester: id(2)}
	tenant := ""
	for _, app := range []string{apps.Sensors, apps.Actuators, apps.FieldTester} {
		if app == "" {
			return ExpectedImportIdentity{}, errImportTenant
		}
		got, err := lookup(ctx, app)
		if err != nil || got == "" || (tenant != "" && got != tenant) {
			return ExpectedImportIdentity{}, errImportTenant
		}
		tenant = got
	}
	return ExpectedImportIdentity{
		TenantID:     tenant,
		Applications: apps,
		Profiles: ExpectedProfileSlots{
			KIWI: id(3), STREGA: id(4), STREGAGen2: id(5), LSN50: id(6), CLOVER: id(7),
			RAK10701: id(8), S2120: id(9), LORAIN: id(10), UC512: id(11), SDI12: id(12),
		},
	}, nil
}
