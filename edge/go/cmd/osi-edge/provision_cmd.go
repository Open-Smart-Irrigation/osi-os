package main

import (
	"context"
	"errors"
	"fmt"
	"io"

	"github.com/chirpstack/chirpstack/api/go/v4/api"

	"osi-edge/internal/provision"
)

const (
	exitUsage = 2
	usageText = "usage: osi-edge [tls-check | provision fresh | provision import-key-only]"
)

// dispatchHandlers are the three things main can start. dispatch decides
// which one runs; nothing else in the process starts before it returns.
type dispatchHandlers struct {
	runtime   func() int
	tls       func() int
	provision func() int
	// fresh is optional. Left nil, "provision fresh" keeps its original
	// "not supported" answer.
	fresh func() int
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
	}
	fmt.Fprintln(errOut, usageText)
	return exitUsage
}

// importLoader is the in-process source of one import's verified evidence: the
// request and the generated clients for the destination. No production loader
// exists yet, so the production value below is nil.
type importLoader func(ctx context.Context) (provision.ImportPreflightRequest, api.ApplicationServiceClient, api.DeviceProfileServiceClient, error)

var productionImportLoader importLoader

var errCoordinatorUnavailable = errors.New("provision: no in-process import coordinator is available")

// importKeyOnly loads the evidence and runs the read-only preflight. It
// returns the loader's or the preflight's own error, wrapped, for in-process
// callers; runProvisionImport decides what a terminal may see.
func importKeyOnly(ctx context.Context, load importLoader) error {
	if load == nil {
		return errCoordinatorUnavailable
	}
	req, apps, profiles, err := load(ctx)
	if err != nil {
		return fmt.Errorf("provision: load import evidence: %w", err)
	}
	return provision.RunImportPreflight(ctx, apps, profiles, req)
}

// runProvisionImport is the terminal face of importKeyOnly: it prints one
// fixed line, never an error's text or any value, and returns the exit code.
func runProvisionImport(ctx context.Context, errOut io.Writer, load importLoader) int {
	err := importKeyOnly(ctx, load)
	switch {
	case err == nil:
		fmt.Fprintln(errOut, "osi-edge provision import-key-only: bindings verified; nothing was imported")
		return 0
	case errors.Is(err, errCoordinatorUnavailable):
		fmt.Fprintln(errOut, "osi-edge provision import-key-only: coordinator unavailable")
	default:
		fmt.Fprintln(errOut, "osi-edge provision import-key-only: refused")
	}
	return 1
}

// freshProvider and importProvider supply one run's typed request in process.
// The production values assemble it from the local bindings and the resolved
// gateway identity (provision_production.go); a nil provider fails closed.
type freshProvider func(ctx context.Context) (provision.FreshRequest, error)

type importProvider func(ctx context.Context) (provision.ImportRequest, error)

var (
	productionFreshProvider  freshProvider  = productionFreshRequest
	productionImportProvider importProvider = productionImportRequest
)

// runProvisionFresh runs the full fresh orchestration for a provided request
// and prints one fixed line. It never prints a provider's error text, a
// value, a path or an argument.
func runProvisionFresh(ctx context.Context, errOut io.Writer, load freshProvider) int {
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
// the bindings-only check.
func runProvisionImportKeyOnly(ctx context.Context, errOut io.Writer, load importProvider) int {
	const name = "osi-edge provision import-key-only: "
	if load == nil {
		fmt.Fprintln(errOut, name+"unavailable")
		return 1
	}
	req, err := load(ctx)
	if err != nil {
		fmt.Fprintln(errOut, name+"refused")
		return 1
	}
	return finishProvision(errOut, name, func() error { _, err := provision.RunImportKeyOnly(ctx, req); return err })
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
