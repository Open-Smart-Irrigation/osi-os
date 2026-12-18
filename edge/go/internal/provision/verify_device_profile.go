package provision

import (
	"context"
	"errors"
	"fmt"

	"github.com/chirpstack/chirpstack/api/go/v4/api"
)

var (
	errNilDeviceProfileClient = errors.New("provision: nil device profile client")
	errNilDeviceProfile       = errors.New("provision: device profile response has no device profile")
	errDeviceProfileMismatch  = errors.New("provision: device profile does not match saved identity")
)

// verifyImportedDeviceProfile checks that the device profile saved by UUID
// still exists in the expected tenant. It issues exactly one
// DeviceProfileService.Get and compares only the UUID and tenant: the name,
// codec and every other field are left as the operator set them. The caller's
// context goes to the RPC unchanged, and RPC errors are wrapped with %w so the
// gRPC status code stays readable through status.FromError.
func verifyImportedDeviceProfile(ctx context.Context, client api.DeviceProfileServiceClient, tenantID, profileID string) error {
	if tenantID == "" {
		return fmt.Errorf("%w: tenant id", errEmptyIdentifier)
	}
	if profileID == "" {
		return fmt.Errorf("%w: device profile id", errEmptyIdentifier)
	}
	if client == nil {
		return errNilDeviceProfileClient
	}
	resp, err := client.Get(ctx, &api.GetDeviceProfileRequest{Id: profileID})
	if err != nil {
		return fmt.Errorf("get device profile %s: %w", profileID, err)
	}
	dp := resp.GetDeviceProfile()
	if dp == nil {
		return fmt.Errorf("%w: %s", errNilDeviceProfile, profileID)
	}
	if dp.GetId() != profileID || dp.GetTenantId() != tenantID {
		return fmt.Errorf("%w: want device profile %s in tenant %s, got device profile %q in tenant %q",
			errDeviceProfileMismatch, profileID, tenantID, dp.GetId(), dp.GetTenantId())
	}
	return nil
}
