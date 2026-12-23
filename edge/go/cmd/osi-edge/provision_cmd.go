package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"osi-edge/internal/jsvalue"
	"osi-edge/internal/provision"
)

const (
	exitUsage = 2
	usageText = "usage: osi-edge [tls-check | provision fresh | provision import-key-only | provision check-copy <root>]"
	// provisionCLITimeout bounds live CLI provisioning runs (fresh and
	// import-key-only) when no earlier deadline is attached to ctx.
	provisionCLITimeout = 60 * time.Second
)

func withProvisionCLITimeout(ctx context.Context) (context.Context, context.CancelFunc) {
	if _, hasDeadline := ctx.Deadline(); hasDeadline {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, provisionCLITimeout)
}

// dispatchHandlers are the three things main can start. dispatch decides
// which one runs; nothing else in the process starts before it returns.
type dispatchHandlers struct {
	runtime   func() int
	tls       func() int
	provision func() int
	// fresh is optional. Left nil, "provision fresh" keeps its original
	// "not supported" answer.
	fresh func() int
	// checkCopy is optional. Left nil, "provision check-copy" runs the real
	// check, which only reads and needs nothing from main.
	checkCopy func(root string) int
}

// dispatch maps the command line, without the program name, to one handler.
// It echoes none of the arguments. Anything it does not recognise exits with
// usage before the runtime, the environment file or the database are touched.
func dispatch(args []string, errOut io.Writer, h dispatchHandlers) int {
	switch {
	case len(args) == 0:
		return h.runtime()
	case len(args) == 1 && args[0] == "tls-check":
		return h.tls()
	case len(args) == 2 && args[0] == "provision" && args[1] == "fresh":
		if h.fresh != nil {
			return h.fresh()
		}
		fmt.Fprintln(errOut, "osi-edge provision fresh: not supported")
		return 1
	case len(args) == 2 && args[0] == "provision" && args[1] == "import-key-only":
		return h.provision()
	case len(args) == 3 && args[0] == "provision" && args[1] == "check-copy" && args[2] != "":
		if h.checkCopy != nil {
			return h.checkCopy(args[2])
		}
		return runProvisionCheckCopy(context.Background(), os.Stdout, args[2])
	}
	fmt.Fprintln(errOut, usageText)
	return exitUsage
}

// freshProvider and importProvider supply one run's typed request in process.
// The production values assemble it from the local bindings and the resolved
// gateway identity (provision_production.go); a nil provider fails closed.
type freshProvider func(ctx context.Context) (provision.FreshRequest, error)

type importProvider func(ctx context.Context) (provision.ImportRequest, error)

var (
	productionFreshProvider  freshProvider  = productionFreshRequest
	productionImportProvider importProvider = importWhenStarted(productionImportRequest)
)

// importWhenStarted puts the two checks that decide before every other cause
// (DESIGN.md 10.3) in front of a provider: stage A must be running, and the 13
// saved IDs must be complete and the same in UCI and the environment file.
func importWhenStarted(next importProvider) importProvider {
	return func(ctx context.Context) (provision.ImportRequest, error) {
		root := imagePath("/")
		if !importStateIs(root, importManifestStarted) {
			return provision.ImportRequest{}, refuseHoldStateInvalid
		}
		if err := importSavedIDsAgree(root); err != nil {
			return provision.ImportRequest{}, err
		}
		return next(ctx)
	}
}

// importSavedIDKeys are the 13 saved IDs by their environment name. The UCI
// option in osi-server.cloud is the same name in lower case.
var importSavedIDKeys = []string{
	"CHIRPSTACK_APP_SENSORS", "CHIRPSTACK_APP_ACTUATORS", "CHIRPSTACK_APP_FIELD_TESTER",
	"CHIRPSTACK_PROFILE_KIWI", "CHIRPSTACK_PROFILE_STREGA", "CHIRPSTACK_PROFILE_STREGA_GEN2", "CHIRPSTACK_PROFILE_LSN50",
	"CHIRPSTACK_PROFILE_CLOVER", "CHIRPSTACK_PROFILE_RAK10701", "CHIRPSTACK_PROFILE_S2120", "CHIRPSTACK_PROFILE_LORAIN",
	"CHIRPSTACK_PROFILE_UC512", "CHIRPSTACK_PROFILE_SDI12",
}

var errImportEnv = errors.New("import env file: refused")

// importSavedIDsAgree compares the endpoint and the 13 IDs before anything
// asks ChirpStack for them. The import compares them again on the pinned file.
// It returns refuseIDsMissing for a missing or different value, or for a card
// without the env file. A file that cannot be read or has no single reading is
// another error.
//
// UCI is the committed file, as in provision.LocalUCI's Read, which also leaves
// the /var/run/uci overrides out.
func importSavedIDsAgree(root string) error {
	data, err := readImportFile(root, provisionTargetPath)
	if errors.Is(err, fs.ErrNotExist) {
		return refuseIDsMissing
	}
	if err != nil {
		return err
	}
	env, err := importEnv(data)
	if err != nil {
		return err
	}
	cloud, err := importCloudSection(root)
	if err != nil {
		return err
	}
	if env["CHIRPSTACK_API_URL"] != provisionEndpoint {
		return refuseIDsMissing
	}
	for _, key := range importSavedIDKeys {
		if id := cloud.options[jsvalue.Lower(key)]; id == "" || id != env[key] {
			return refuseIDsMissing
		}
	}
	return nil
}

// importEnv reads the endpoint, the key and the 13 IDs from the env file by
// the line rules of loadNodeRedEnvFile. Like the import's own parser it refuses
// one of them given twice or with "export", and text that is not plain UTF-8.
func importEnv(data []byte) (map[string]string, error) {
	if !utf8.Valid(data) || bytes.IndexByte(data, 0) >= 0 {
		return nil, errImportEnv
	}
	env := map[string]string{}
	for _, line := range strings.Split(string(data), "\n") {
		key, value, ok := strings.Cut(jsvalue.Trim(strings.TrimSuffix(line, "\r")), "=")
		if !ok || strings.HasPrefix(key, "#") {
			continue
		}
		key = jsvalue.Trim(key)
		words := strings.Fields(key)
		if len(words) == 0 {
			continue
		}
		if name := words[len(words)-1]; name != "CHIRPSTACK_API_URL" && name != "CHIRPSTACK_API_KEY" && !slices.Contains(importSavedIDKeys, name) {
			continue
		}
		if _, twice := env[key]; twice || len(words) > 1 && words[0] == "export" {
			return nil, errImportEnv
		}
		value = jsvalue.Trim(value)
		if value != "" && strings.ContainsRune(`'"`, rune(value[0])) {
			value = value[1:]
		}
		if value != "" && strings.ContainsRune(`'"`, rune(value[len(value)-1])) {
			value = value[:len(value)-1]
		}
		env[key] = value
	}
	return env, nil
}

// runProvisionFresh runs the full fresh orchestration for a provided request
// and prints one fixed line. It never prints a provider's error text, a
// value, a path or an argument.
func runProvisionFresh(ctx context.Context, errOut io.Writer, load freshProvider) int {
	ctx, cancel := withProvisionCLITimeout(ctx)
	defer cancel()
	const name = "osi-edge provision fresh: "
	if load == nil {
		fmt.Fprintln(errOut, name+"unavailable")
		return 1
	}
	req, err := load(ctx)
	if err != nil {
		fmt.Fprintln(errOut, name+"refused")
		return 1
	}
	return finishProvision(errOut, name, func() error { _, err := provision.RunFresh(ctx, req); return err })
}

// runProvisionImportKeyOnly runs the full key-only import orchestration, not
// the bindings-only check. Its free text goes to errOut; a refusal also prints
// one fixed OSI_IMPORT line to standard output, and a success prints nothing
// there.
func runProvisionImportKeyOnly(ctx context.Context, errOut io.Writer, load importProvider) int {
	ctx, cancel := withProvisionCLITimeout(ctx)
	defer cancel()
	return importKeyOnly(ctx, os.Stdout, errOut, load, provision.RunImportKeyOnly)
}

type importRun func(context.Context, provision.ImportRequest) (provision.Result, error)

func importKeyOnly(ctx context.Context, out, errOut io.Writer, load importProvider, run importRun) int {
	const name = "osi-edge provision import-key-only: "
	if load == nil {
		fmt.Fprintln(errOut, name+"unavailable")
		printImportRefusal(out, refuseInternalError, fromBoot)
		return 1
	}
	req, err := load(ctx)
	if err != nil {
		fmt.Fprintln(errOut, name+"refused")
		printImportRefusal(out, err, fromBoot)
		return 1
	}
	// The two evidence callbacks stand directly before phase candidate and
	// directly after phase post_check. Between them a failure may carry any of
	// the credential session's own phase names, so the callbacks mark the span
	// and the names do not have to.
	changing := false
	if evidence := req.PreEvidence; evidence != nil {
		req.PreEvidence = func(ctx context.Context) error {
			err := evidence(ctx)
			changing = err == nil
			return err
		}
	}
	if evidence := req.PostEvidence; evidence != nil {
		req.PostEvidence = func(ctx context.Context) error {
			changing = false
			return evidence(ctx)
		}
	}
	var failure error
	code := finishProvision(errOut, name, func() error { _, failure = run(ctx, req); return failure })
	if code != 0 {
		printImportRefusal(out, importRunRefusal(failure, changing), fromBoot)
	}
	return code
}

// importRunRefusal maps a failure of the key-only import to its code. changing
// says that the run stopped between the two evidence callbacks. That is phase
// candidate to phase post_check, except for a run canceled on its way into the
// second callback, which reports phase evidence.
func importRunRefusal(err error, changing bool) error {
	var oe *provision.OrchestrationError
	known := errors.As(err, &oe)
	if changing && !(known && oe.Phase == "evidence") {
		return refuseKeyChangeFailed
	}
	if known && (oe.Reason == "correlation_mismatch" || oe.Phase == "validate" && oe.Reason == "identity_invalid") {
		return refuseIDsMissing
	}
	return err
}

func finishProvision(errOut io.Writer, name string, run func() error) int {
	err := run()
	if err == nil {
		fmt.Fprintln(errOut, name+"completed; hold kept")
		return 0
	}
	var oe *provision.OrchestrationError
	if errors.As(err, &oe) {
		fmt.Fprintln(errOut, name+"refused: "+oe.Error())
		return 1
	}
	fmt.Fprintln(errOut, name+"refused")
	return 1
}
