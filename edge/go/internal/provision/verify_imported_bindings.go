package provision

import (
	"context"
	"fmt"

	"github.com/chirpstack/chirpstack/api/go/v4/api"
)

const (
	bindingApplication   = "application"
	bindingDeviceProfile = "device profile"
)

// importedBindings is the caller-supplied saved identity of an import: the
// expected tenant plus the saved application and device profile UUIDs.
type importedBindings struct {
	TenantID         string
	ApplicationIDs   []string
	DeviceProfileIDs []string
}

// bindingError names the resource type and the position in the caller's slice
// of the first binding that failed verification.
type bindingError struct {
	Resource string
	Index    int
	Err      error
}

func (e *bindingError) Error() string {
	return fmt.Sprintf("%s %d: %v", e.Resource, e.Index, e.Err)
}

func (e *bindingError) Unwrap() error { return e.Err }

// verifyImportedBindings verifies every supplied application, then every
// supplied device profile, in caller order, with the single-resource verifiers.
// It stops at the first failure or canceled context and makes no other RPC.
// Empty identifiers are left to the single-resource verifiers to refuse; how
// many bindings a caller must supply is the caller's rule, not this function's.
func verifyImportedBindings(ctx context.Context, apps api.ApplicationServiceClient, profiles api.DeviceProfileServiceClient, in importedBindings) error {
	for i, id := range in.ApplicationIDs {
		if err := ctx.Err(); err != nil {
			return &bindingError{Resource: bindingApplication, Index: i, Err: err}
		}
		if err := verifyImportedApplication(ctx, apps, in.TenantID, id); err != nil {
			return &bindingError{Resource: bindingApplication, Index: i, Err: err}
		}
	}
	for i, id := range in.DeviceProfileIDs {
		if err := ctx.Err(); err != nil {
			return &bindingError{Resource: bindingDeviceProfile, Index: i, Err: err}
		}
		if err := verifyImportedDeviceProfile(ctx, profiles, in.TenantID, id); err != nil {
			return &bindingError{Resource: bindingDeviceProfile, Index: i, Err: err}
		}
	}
	return nil
}
