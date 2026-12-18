package provision

import (
	"context"
	"errors"
	"fmt"

	"github.com/chirpstack/chirpstack/api/go/v4/api"
)

// Mode selects the provisioning path a caller asks for.
type Mode string

const (
	ModeImportKeyOnly Mode = "import-key-only"
	ModeFresh         Mode = "fresh"
)

// The expected identity is the accepted fixed-slot type; these aliases only
// let another package build it without a second copy of the thirteen slots.
type (
	ExpectedApplicationSlots = expectedApplicationSlots
	ExpectedProfileSlots     = expectedProfileSlots
	ExpectedImportIdentity   = expectedImportIdentity
)

var (
	ErrUnsupportedMode = errors.New("provision: unsupported mode")
	ErrInvalidHold     = errors.New("provision: selected generation and held generation do not correlate")
)

// ImportPreflightRequest is the caller's in-process claim about one import:
// the mode, the selected destination generation, the generation a hold was
// taken for, whether that hold is active, and the expected identity.
//
// The generation and hold fields are only checked for structural agreement.
// They are not a durable hold and not proof of where the identity came from.
type ImportPreflightRequest struct {
	Mode               Mode
	SelectedGeneration string
	HeldGeneration     string
	HoldActive         bool
	Expected           ExpectedImportIdentity
}

// RunImportPreflight refuses a request that is not an import with an active
// hold for the selected generation, then runs the read-only fixed-slot
// verification. It cannot mint, write a marker or release a hold, and a pass
// admits nothing by itself.
func RunImportPreflight(ctx context.Context, apps api.ApplicationServiceClient, profiles api.DeviceProfileServiceClient, req ImportPreflightRequest) error {
	if req.Mode != ModeImportKeyOnly {
		return ErrUnsupportedMode
	}
	if req.SelectedGeneration == "" {
		return fmt.Errorf("%w: no selected generation", ErrInvalidHold)
	}
	if !req.HoldActive {
		return fmt.Errorf("%w: hold is not active", ErrInvalidHold)
	}
	if req.HeldGeneration != req.SelectedGeneration {
		return fmt.Errorf("%w: held generation differs from the selected one", ErrInvalidHold)
	}
	return verifyImportedExpectedIdentity(ctx, apps, profiles, req.Expected)
}
