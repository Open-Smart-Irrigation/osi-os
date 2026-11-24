package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestCloudConnectRetainsProvisionedValues(t *testing.T) {
	root := t.TempDir()
	t.Setenv("OSI_EDGE_DATA_ROOT", root)
	if err := os.MkdirAll(filepath.Join(root, "data/db"), 0o755); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name, eui, password, clientID, user, retainedPassword string
	}{
		{"fresh", "", "", "device_${DEVICE_EUI}", "", ""},
		{"linked", "first", "synthetic-first", "device_first", "first", "synthetic-first"},
		{"restarted without identity", "", "synthetic-second", "device_first", "first", "synthetic-first"},
		{"changed identity without password", "second", "", "device_second", "first", "synthetic-first"},
		{"restarted without identity or password", "", "", "device_second", "first", "synthetic-first"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := resolveCloudConnect(tc.eui, tc.password)
			if err != nil {
				t.Fatal(err)
			}
			if got.ClientID != tc.clientID || got.User != tc.user || got.Password != tc.retainedPassword {
				t.Fatal("effective CONNECT values differ")
			}
		})
	}
	info, err := os.Stat(imagePath("/data/db/osi-edge-cloud-connect.json"))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("CONNECT state mode is %o", info.Mode().Perm())
	}
}
