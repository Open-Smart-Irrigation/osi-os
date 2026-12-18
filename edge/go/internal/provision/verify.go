// Package provision holds ChirpStack provisioning checks for the gateway.
package provision

import (
	"context"
	"errors"
	"fmt"

	"github.com/chirpstack/chirpstack/api/go/v4/api"
)

var (
	errEmptyIdentifier     = errors.New("provision: empty identifier")
	errNilClient           = errors.New("provision: nil application client")
	errNilResponse         = errors.New("provision: application response has no application")
	errApplicationMismatch = errors.New("provision: application does not match saved identity")
)

// verifyImportedApplication checks that the application saved by UUID still
// exists in the expected tenant. It issues exactly one ApplicationService.Get.
// A renamed application is accepted: only the UUID and tenant are compared.
// The caller's context goes to the RPC unchanged, and RPC errors are wrapped
// with %w so the gRPC status code stays readable through status.FromError.
func verifyImportedApplication(ctx context.Context, client api.ApplicationServiceClient, tenantID, appID string) error {
	if tenantID == "" {
		return fmt.Errorf("%w: tenant id", errEmptyIdentifier)
	}
	if appID == "" {
		return fmt.Errorf("%w: application id", errEmptyIdentifier)
	}
	if client == nil {
		return errNilClient
	}
	resp, err := client.Get(ctx, &api.GetApplicationRequest{Id: appID})
	if err != nil {
		return fmt.Errorf("get application %s: %w", appID, err)
	}
	app := resp.GetApplication()
	if app == nil {
		return fmt.Errorf("%w: %s", errNilResponse, appID)
	}
	if app.GetId() != appID || app.GetTenantId() != tenantID {
		return fmt.Errorf("%w: want application %s in tenant %s, got application %q in tenant %q",
			errApplicationMismatch, appID, tenantID, app.GetId(), app.GetTenantId())
	}
	return nil
}
