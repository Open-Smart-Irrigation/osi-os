package provision

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/chirpstack/chirpstack/api/go/v4/api"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// slotUUID gives slot number n (1..13, in canonical verification order) its own id.
func slotUUID(n int) string {
	return fmt.Sprintf("5e1f0000-0000-4000-8000-%012x", n)
}

// completeIdentity fills the thirteen slots with slotUUID(1)..slotUUID(13) in
// the order Sensors, Actuators, FieldTester, KIWI, STREGA, STREGA_GEN2, LSN50,
// CLOVER, RAK10701, S2120, LORAIN, UC512, SDI12.
func completeIdentity() expectedImportIdentity {
	return expectedImportIdentity{
		TenantID: testTenantID,
		Applications: expectedApplicationSlots{
			Sensors: slotUUID(1), Actuators: slotUUID(2), FieldTester: slotUUID(3),
		},
		Profiles: expectedProfileSlots{
			KIWI: slotUUID(4), STREGA: slotUUID(5), STREGAGen2: slotUUID(6), LSN50: slotUUID(7), CLOVER: slotUUID(8),
			RAK10701: slotUUID(9), S2120: slotUUID(10), LORAIN: slotUUID(11), UC512: slotUUID(12), SDI12: slotUUID(13),
		},
	}
}

// slotGets lists the Gets the server must see for slot numbers first..last.
func slotGets(first, last int) []string {
	var gets []string
	for n := first; n <= last; n++ {
		if n <= 3 {
			gets = append(gets, "application:"+slotUUID(n))
		} else {
			gets = append(gets, "device profile:"+slotUUID(n))
		}
	}
	return gets
}

func requireSlot(t *testing.T, err error, slot string) {
	t.Helper()
	var se *slotError
	if !errors.As(err, &se) {
		t.Fatalf("error = %v, want *slotError", err)
	}
	if se.Slot != slot {
		t.Fatalf("failing slot = %q, want %q", se.Slot, slot)
	}
}

func TestVerifyImportedExpectedIdentityCompleteThirteenInOrder(t *testing.T) {
	apps, profiles, log := startBindingsServer(t, healthyApp, healthyProfile)
	id := completeIdentity()
	before := id
	if err := verifyImportedExpectedIdentity(context.Background(), apps, profiles, id); err != nil {
		t.Fatalf("verifyImportedExpectedIdentity() = %v, want nil", err)
	}
	requireBindingCalls(t, log, slotGets(1, 13)...)
	if id.TenantID != before.TenantID || id.Applications != before.Applications || id.Profiles != before.Profiles || !slices.Equal(id.Absent, before.Absent) {
		t.Fatalf("input was modified: %+v", id)
	}
}

func TestVerifyImportedExpectedIdentityZeroInputRefusedBeforeRPC(t *testing.T) {
	apps, profiles, log := startBindingsServer(t, healthyApp, healthyProfile)
	err := verifyImportedExpectedIdentity(context.Background(), apps, profiles, expectedImportIdentity{})
	if !errors.Is(err, errEmptyIdentifier) {
		t.Fatalf("error = %v, want errEmptyIdentifier", err)
	}
	requireBindingCalls(t, log)
}

func TestVerifyImportedExpectedIdentityEmptyTenantRefusedBeforeRPC(t *testing.T) {
	apps, profiles, log := startBindingsServer(t, healthyApp, healthyProfile)
	id := completeIdentity()
	id.TenantID = ""
	err := verifyImportedExpectedIdentity(context.Background(), apps, profiles, id)
	if !errors.Is(err, errEmptyIdentifier) {
		t.Fatalf("error = %v, want errEmptyIdentifier", err)
	}
	requireBindingCalls(t, log)
}

func TestVerifyImportedExpectedIdentityMissingApplicationSlotRefusedBeforeRPC(t *testing.T) {
	cases := []struct {
		slot  string
		blank func(*expectedImportIdentity)
	}{
		{"Sensors", func(e *expectedImportIdentity) { e.Applications.Sensors = "" }},
		{"Actuators", func(e *expectedImportIdentity) { e.Applications.Actuators = "" }},
		{"FieldTester", func(e *expectedImportIdentity) { e.Applications.FieldTester = "" }},
	}
	for _, tc := range cases {
		t.Run(tc.slot, func(t *testing.T) {
			apps, profiles, log := startBindingsServer(t, healthyApp, healthyProfile)
			id := completeIdentity()
			tc.blank(&id)
			err := verifyImportedExpectedIdentity(context.Background(), apps, profiles, id)
			if !errors.Is(err, errEmptyIdentifier) {
				t.Fatalf("error = %v, want errEmptyIdentifier", err)
			}
			requireSlot(t, err, tc.slot)
			requireBindingCalls(t, log)
		})
	}
}

func TestVerifyImportedExpectedIdentityMissingProfileSlotRefusedBeforeRPC(t *testing.T) {
	cases := []struct {
		slot  string
		blank func(*expectedImportIdentity)
	}{
		{"KIWI", func(e *expectedImportIdentity) { e.Profiles.KIWI = "" }},
		{"STREGA", func(e *expectedImportIdentity) { e.Profiles.STREGA = "" }},
		{"STREGA_GEN2", func(e *expectedImportIdentity) { e.Profiles.STREGAGen2 = "" }},
		{"LSN50", func(e *expectedImportIdentity) { e.Profiles.LSN50 = "" }},
		{"CLOVER", func(e *expectedImportIdentity) { e.Profiles.CLOVER = "" }},
		{"RAK10701", func(e *expectedImportIdentity) { e.Profiles.RAK10701 = "" }},
		{"S2120", func(e *expectedImportIdentity) { e.Profiles.S2120 = "" }},
		{"LORAIN", func(e *expectedImportIdentity) { e.Profiles.LORAIN = "" }},
		{"UC512", func(e *expectedImportIdentity) { e.Profiles.UC512 = "" }},
		{"SDI12", func(e *expectedImportIdentity) { e.Profiles.SDI12 = "" }},
	}
	for _, tc := range cases {
		t.Run(tc.slot, func(t *testing.T) {
			apps, profiles, log := startBindingsServer(t, healthyApp, healthyProfile)
			id := completeIdentity()
			tc.blank(&id)
			err := verifyImportedExpectedIdentity(context.Background(), apps, profiles, id)
			if !errors.Is(err, errEmptyIdentifier) {
				t.Fatalf("error = %v, want errEmptyIdentifier", err)
			}
			requireSlot(t, err, tc.slot)
			requireBindingCalls(t, log)
		})
	}
}

func TestVerifyImportedExpectedIdentityNilClientRefusedBeforeRPC(t *testing.T) {
	t.Run("nil applications client", func(t *testing.T) {
		_, profiles, log := startBindingsServer(t, healthyApp, healthyProfile)
		err := verifyImportedExpectedIdentity(context.Background(), nil, profiles, completeIdentity())
		if !errors.Is(err, errNilClient) {
			t.Fatalf("error = %v, want errNilClient", err)
		}
		requireBindingCalls(t, log)
	})
	t.Run("nil profiles client", func(t *testing.T) {
		apps, _, log := startBindingsServer(t, healthyApp, healthyProfile)
		err := verifyImportedExpectedIdentity(context.Background(), apps, nil, completeIdentity())
		if !errors.Is(err, errNilDeviceProfileClient) {
			t.Fatalf("error = %v, want errNilDeviceProfileClient", err)
		}
		requireBindingCalls(t, log)
	})
}

func TestVerifyImportedExpectedIdentityDelegatedFailureNamesSlotAndStops(t *testing.T) {
	apps, profiles, log := startBindingsServer(t, healthyApp, func(ctx context.Context, id string) (*api.GetDeviceProfileResponse, error) {
		if id == slotUUID(7) { // LSN50
			return nil, status.Error(codes.NotFound, "object does not exist")
		}
		return healthyProfile(ctx, id)
	})
	err := verifyImportedExpectedIdentity(context.Background(), apps, profiles, completeIdentity())
	requireSlot(t, err, "LSN50")
	requireCode(t, err, codes.NotFound)
	var be *bindingError
	if !errors.As(err, &be) || be.Resource != bindingDeviceProfile || be.Index != 3 {
		t.Fatalf("delegated error = %v, want bindingError for device profile index 3", err)
	}
	requireBindingCalls(t, log, slotGets(1, 7)...)
}

func TestVerifyImportedExpectedIdentityAbsenceInventoryRefusedBeforeRPC(t *testing.T) {
	cases := []struct {
		name string
		id   func() expectedImportIdentity
	}{
		{"absent slot declared on an otherwise complete identity", func() expectedImportIdentity {
			id := completeIdentity()
			id.Absent = []string{"STREGA_GEN2"}
			return id
		}},
		{"absent slot declared with its id left empty", func() expectedImportIdentity {
			id := completeIdentity()
			id.Profiles.STREGAGen2 = ""
			id.Absent = []string{"STREGA_GEN2"}
			return id
		}},
		{"absence declared on a zero identity", func() expectedImportIdentity {
			return expectedImportIdentity{Absent: []string{"Sensors"}}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			apps, profiles, log := startBindingsServer(t, healthyApp, healthyProfile)
			err := verifyImportedExpectedIdentity(context.Background(), apps, profiles, tc.id())
			if !errors.Is(err, errUnsupportedImportVariant) {
				t.Fatalf("error = %v, want errUnsupportedImportVariant", err)
			}
			requireBindingCalls(t, log)
		})
	}
}
