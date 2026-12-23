package main

import (
	"os"

	"osi-edge/internal/jsvalue"
)

// defaultFirmwareVersion is the version every report gives when nothing names
// one: the heartbeat, the support report and the sync identity. The image
// writes the version to UCI and the init passes it as FIRMWARE_VERSION, empty
// when UCI has none.
const defaultFirmwareVersion = "1.0.0"

// runtimeFirmwareVersion is FIRMWARE_VERSION, then the first non-blank
// alternate, then defaultFirmwareVersion, without surrounding whitespace.
func runtimeFirmwareVersion(alternates ...string) string {
	for _, value := range append([]string{os.Getenv("FIRMWARE_VERSION")}, alternates...) {
		if version := jsvalue.Trim(value); version != "" {
			return version
		}
	}
	return defaultFirmwareVersion
}
