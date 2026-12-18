package provision

import (
	"context"
	"errors"
	"fmt"

	"github.com/chirpstack/chirpstack/api/go/v4/api"
)

// The fixed OSI slots, in the order the bindings are verified: three
// applications, then ten device profiles.
var (
	importApplicationSlots = [...]string{"Sensors", "Actuators", "FieldTester"}
	importProfileSlots     = [...]string{"KIWI", "STREGA", "STREGA_GEN2", "LSN50", "CLOVER", "RAK10701", "S2120", "LORAIN", "UC512", "SDI12"}
)

var errUnsupportedImportVariant = errors.New("provision: only the complete 13-slot import variant is supported")

type expectedApplicationSlots struct {
	Sensors, Actuators, FieldTester string
}

type expectedProfileSlots struct {
	KIWI, STREGA, STREGAGen2, LSN50, CLOVER, RAK10701, S2120, LORAIN, UC512, SDI12 string
}

// expectedImportIdentity is the in-process expected identity of a key-only
// import: the caller-supplied tenant and the saved UUID of every fixed slot.
// Absent lists slots the caller declares legitimately absent; only the empty
// inventory (the complete 13-slot variant) is supported here.
type expectedImportIdentity struct {
	TenantID     string
	Applications expectedApplicationSlots
	Profiles     expectedProfileSlots
	Absent       []string
}

// slotError names the fixed slot that failed.
type slotError struct {
	Slot string
	Err  error
}

func (e *slotError) Error() string {
	return fmt.Sprintf("slot %s: %v", e.Slot, e.Err)
}

func (e *slotError) Unwrap() error { return e.Err }

// verifyImportedExpectedIdentity refuses a declared absence, an empty tenant,
// an empty slot or a nil client before any RPC, then verifies the thirteen slots through
// verifyImportedBindings and names the failing slot on a delegated error.
func verifyImportedExpectedIdentity(ctx context.Context, apps api.ApplicationServiceClient, profiles api.DeviceProfileServiceClient, exp expectedImportIdentity) error {
	if len(exp.Absent) > 0 {
		return fmt.Errorf("%w: declared absent %v", errUnsupportedImportVariant, exp.Absent)
	}
	if exp.TenantID == "" {
		return fmt.Errorf("%w: tenant id", errEmptyIdentifier)
	}
	appIDs := []string{exp.Applications.Sensors, exp.Applications.Actuators, exp.Applications.FieldTester}
	profileIDs := []string{
		exp.Profiles.KIWI, exp.Profiles.STREGA, exp.Profiles.STREGAGen2, exp.Profiles.LSN50, exp.Profiles.CLOVER,
		exp.Profiles.RAK10701, exp.Profiles.S2120, exp.Profiles.LORAIN, exp.Profiles.UC512, exp.Profiles.SDI12,
	}
	for i, id := range appIDs {
		if id == "" {
			return &slotError{Slot: importApplicationSlots[i], Err: errEmptyIdentifier}
		}
	}
	for i, id := range profileIDs {
		if id == "" {
			return &slotError{Slot: importProfileSlots[i], Err: errEmptyIdentifier}
		}
	}
	if apps == nil {
		return errNilClient
	}
	if profiles == nil {
		return errNilDeviceProfileClient
	}
	err := verifyImportedBindings(ctx, apps, profiles, importedBindings{
		TenantID:         exp.TenantID,
		ApplicationIDs:   appIDs,
		DeviceProfileIDs: profileIDs,
	})
	var be *bindingError
	if errors.As(err, &be) {
		switch {
		case be.Resource == bindingApplication && be.Index >= 0 && be.Index < len(importApplicationSlots):
			return &slotError{Slot: importApplicationSlots[be.Index], Err: err}
		case be.Resource == bindingDeviceProfile && be.Index >= 0 && be.Index < len(importProfileSlots):
			return &slotError{Slot: importProfileSlots[be.Index], Err: err}
		}
	}
	return err
}
