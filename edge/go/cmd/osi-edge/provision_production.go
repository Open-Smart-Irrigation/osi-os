package main

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"strings"

	"osi-edge/internal/jsvalue"
	"osi-edge/internal/provision"
)

// The production providers of `osi-edge provision fresh` and
// `osi-edge provision import-key-only`. They assemble one typed request from
// the existing local bindings (internal/provision/bindings.go) and the gateway
// identity the caller resolved; the orchestration entries do every check.
// They run before the runtime, never inside the service.
//
// Identity is preserved, never chosen here: DEVICE_EUI and
// DEVICE_EUI_CONFIDENCE are what the identity helper resolved (the osi-edge
// init's provision_* commands set them as start_service does), the durable
// value is the persisted UCI osi-server.cloud.device_eui, and a pending
// identity restart refuses. Fresh provisioning requires all three to agree;
// the key-only import never touches the gateway identity.
//
// The key-only import takes its ChirpStack tenant from productionImportTenant
// only, never from the environment, a flag or the destination ChirpStack. Its
// provider also proves the ChirpStack migration, so every check of the copied
// card has passed before the orchestration can create a key.

const (
	// The endpoint 0.9's chirpstack-bootstrap.js writes as CHIRPSTACK_API_URL;
	// the import correlates the copied file against it.
	provisionEndpoint    = "http://localhost:8080"
	provisionTargetPath  = "/srv/node-red/.chirpstack.env"
	provisionWorkDir     = "/data/osi-provision"
	provisionCodecDir    = "/usr/share/node-red/codecs"
	provisionUCIConfDir  = "/etc/config"
	provisionUCIBinary   = "/sbin/uci"
	provisionUCIOverride = "/var/run/uci"
	provisionGeneration  = "osi-edge-1.0"
	// identityd's restart sentinel, as cloudmqtt/recovery.go reads it.
	provisionRestartSentinel = "/var/run/osi-identity-restart.json"

	provisionImportHold   = "/etc/osi-import.hold"
	provisionRecoveryHold = "/data/db/farming.db.osi-recovery"
	provisionImportDir    = "/data/osi-import"
	// The host tool's unmigrated 0.9 copy, and the database that the running
	// ChirpStack 4.20.2 migrated.
	provisionImportCopy     = provisionImportDir + "/chirpstack-0.9.sqlite"
	provisionImportManifest = provisionImportDir + "/manifest.started"
	provisionChirpStackDB   = "/srv/chirpstack/chirpstack.sqlite"
)

var errProvisionInput = errors.New("provision: local input unavailable")

// productionImportTenant names the one tenant of the saved applications.
var productionImportTenant provision.ImportTenantReader = importCopyTenant

func importCopyTenant(ctx context.Context, apps provision.ExpectedApplicationSlots) (string, error) {
	return provision.ReadImportTenant(ctx, imagePath(provisionImportCopy), apps)
}

func productionFreshRequest(ctx context.Context) (provision.FreshRequest, error) {
	codecs, err := provision.LoadFreshCodecs(imagePath(provisionCodecDir))
	if err != nil {
		return provision.FreshRequest{}, errProvisionInput
	}
	id := readProvisionIdentity(ctx)
	work, err := provisionWork()
	if err != nil {
		return provision.FreshRequest{}, err
	}
	return provision.FreshRequest{
		Mode:               provision.ModeFresh,
		SelectedGeneration: provisionGeneration,
		HeldGeneration:     provisionGeneration,
		HoldActive:         true,
		LocalEndpoint:      provisionEndpoint,
		TargetPath:         imagePath(provisionTargetPath),
		WorkDir:            work,
		InheritedEnv:       processEnv(),
		GatewayEUI:         id.live,
		DurableEUI:         id.durable,
		EUIAuthoritative:   id.authoritative,
		RestartPending:     id.restartPending,
		Codecs:             codecs,
		UCI:                provisionUCI(),
		RunCLI:             provision.LocalChirpStackCLI,
		Bind:               provision.BindLocalFresh,
	}, nil
}

func productionImportRequest(ctx context.Context) (provision.ImportRequest, error) {
	return importRequest(ctx, provisionUCI())
}

// importRequest checks the copied card, then assembles the request. A refusal
// carries its fixed code for provision.ImportRefusalCode.
func importRequest(ctx context.Context, uci provision.FreshUCI) (provision.ImportRequest, error) {
	expected, err := importIdentity(ctx, uci)
	if err != nil {
		return provision.ImportRequest{}, errors.Join(errProvisionInput, err)
	}
	work, err := provisionWork()
	if err != nil {
		return provision.ImportRequest{}, err
	}
	return provision.ImportRequest{
		Preflight: provision.ImportPreflightRequest{
			Mode:               provision.ModeImportKeyOnly,
			SelectedGeneration: provisionGeneration,
			HeldGeneration:     provisionGeneration,
			HoldActive:         true,
			Expected:           expected,
		},
		LocalEndpoint: provisionEndpoint,
		TargetPath:    imagePath(provisionTargetPath),
		WorkDir:       work,
		InheritedEnv:  processEnv(),
		RunCLI:        provision.LocalChirpStackCLI,
		Bind:          provision.BindLocalImport,
		PreEvidence:   provisionIdentityQuiet,
		PostEvidence:  provisionIdentityQuiet,
	}, nil
}

// importIdentity runs the checks in the order that decides the reported code:
// state, saved ids, tenant, LoraCloud set, migration. It writes nothing.
func importIdentity(ctx context.Context, uci provision.FreshUCI) (provision.ExpectedImportIdentity, error) {
	var none provision.ExpectedImportIdentity
	if err := provision.CheckImportStarted(imagePath(provisionImportHold), imagePath(provisionRecoveryHold), imagePath(provisionImportDir)); err != nil {
		return none, err
	}
	expected, err := provision.ReadImportIdentity(ctx, uci, provisionEndpoint, imagePath(provisionTargetPath), productionImportTenant)
	if err != nil {
		return none, err
	}
	acknowledged, err := provision.ReadImportLoraCloudAcknowledged(imagePath(provisionImportManifest))
	if err != nil {
		return none, err
	}
	if err := provision.CheckImportLoraCloud(ctx, imagePath(provisionImportCopy), acknowledged); err != nil {
		return none, err
	}
	if err := provision.CheckImportMigration(ctx, imagePath(provisionChirpStackDB), imagePath(provisionImportCopy), acknowledged); err != nil {
		return none, err
	}
	return expected, nil
}

func provisionUCI() provision.FreshUCI {
	return provision.LocalUCI(provisionUCIBinary, imagePath(provisionUCIConfDir), provisionUCIOverride, os.TempDir())
}

// provisionWork makes the credential session's private work directory if it
// is absent, after every other input has been read. The session itself checks
// its owner and mode.
func provisionWork() (string, error) {
	work := imagePath(provisionWorkDir)
	if err := os.Mkdir(work, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return "", errProvisionInput
	}
	return work, nil
}

func processEnv() map[string]string {
	env := map[string]string{}
	for _, entry := range os.Environ() {
		if key, value, ok := strings.Cut(entry, "="); ok {
			env[key] = value
		}
	}
	return env
}

type provisionIdentity struct {
	live, durable  string
	authoritative  bool
	restartPending bool
}

func readProvisionIdentity(ctx context.Context) provisionIdentity {
	confidence := jsvalue.Lower(jsvalue.Trim(os.Getenv("DEVICE_EUI_CONFIDENCE")))
	return provisionIdentity{
		live:           canonicalProvisionEUI(os.Getenv("DEVICE_EUI")),
		durable:        canonicalProvisionEUI(provisionUCIGet(ctx, "osi-server.cloud.device_eui")),
		authoritative:  confidence == "authoritative" || confidence == "persisted",
		restartPending: provisionIdentityQuiet(ctx) != nil,
	}
}

// provisionIdentityQuiet refuses while an identity restart is pending or its
// sentinel cannot be read. It is also the import's pre- and post-evidence: the
// gateway identity did not start changing around the run.
func provisionIdentityQuiet(context.Context) error {
	if _, err := os.Lstat(imagePath(provisionRestartSentinel)); !errors.Is(err, fs.ErrNotExist) {
		return errProvisionInput
	}
	return nil
}

// canonicalProvisionEUI accepts sixteen hex digits after a trim and returns
// them upper case; anything else is empty, which the fresh entry refuses.
func canonicalProvisionEUI(raw string) string {
	value := jsvalue.Trim(raw)
	if len(value) != 16 {
		return ""
	}
	for _, c := range value {
		if !strings.ContainsRune("0123456789ABCDEFabcdef", c) {
			return ""
		}
	}
	return jsvalue.Upper(value)
}

// provisionUCIGet reads one committed UCI value with the native CLI. A missing
// key or a failed read is empty.
func provisionUCIGet(ctx context.Context, key string) string {
	var out bytes.Buffer
	cmd := exec.CommandContext(ctx, provisionUCIBinary, "-q", "-c", imagePath(provisionUCIConfDir), "get", key)
	cmd.Stdout = &out
	if err := cmd.Run(); err != nil {
		return ""
	}
	return strings.TrimSuffix(out.String(), "\n")
}
