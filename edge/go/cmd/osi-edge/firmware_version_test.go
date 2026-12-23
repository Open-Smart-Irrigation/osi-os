package main

import (
	"os"
	"testing"
	"time"

	"osi-edge/internal/jsvalue"
)

// TestFirmwareVersionReports: the heartbeat, the support report and the sync
// identity give the same version, the one the init passes from UCI or, when
// it passes none, defaultFirmwareVersion.
func TestFirmwareVersionReports(t *testing.T) {
	h := refreshRig(t)
	t.Setenv("DEVICE_EUI", jwrTestGateway)
	for _, name := range []string{"IMAGE_VERSION", "BUILD_VERSION", "EDGE_BUILD_VERSION"} {
		t.Setenv(name, "")
	}
	if defaultFirmwareVersion != "1.0.0" {
		t.Fatalf("default version %q", defaultFirmwareVersion)
	}
	for _, c := range []struct {
		name string
		env  *string
		want string
	}{
		{"unset", nil, "1.0.0"},
		{"empty, as the init passes it without a UCI value", ptr(""), "1.0.0"},
		{"blank", ptr("  "), "1.0.0"},
		{"from UCI", ptr("1.2.3-fixture"), "1.2.3-fixture"},
		{"from UCI with whitespace", ptr(" 1.2.3 "), "1.2.3"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Setenv("FIRMWARE_VERSION", "") // restores the variable afterwards
			if c.env == nil {
				os.Unsetenv("FIRMWARE_VERSION")
			} else {
				os.Setenv("FIRMWARE_VERSION", *c.env)
			}
			want := `"` + c.want + `"`

			_, payload, err := (&backend{}).buildHeartbeat(jsvalue.Obj(), hbNow)
			if err != nil {
				t.Fatal(err)
			}
			jwrWant(t, jwoTestParse(t, string(payload)), want, "firmwareVersion")

			support := &supportRuntime{now: func() time.Time { return hbNow }, env: stockSupportEnv()}
			report, err := support.diagnostics(t.Context(), h.b.db, hbNow, jsvalue.Nil())
			if err != nil {
				t.Fatal(err)
			}
			jwrWant(t, report, want, "build", "firmware_version")
			jwrWant(t, report, `"1.0.0"`, "build", "fallback_version")

			identity, err := bootstrapIdentity(t.Context(), h.b.db, outboxPeer{gateway: jwrTestGateway, installation: grantAdmin}, false)
			if err != nil {
				t.Fatal(err)
			}
			jwrWant(t, identity, want, "edgeBuildVersion")
		})
	}
}
