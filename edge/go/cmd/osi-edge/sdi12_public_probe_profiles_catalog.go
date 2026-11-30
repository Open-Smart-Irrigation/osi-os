package main

import (
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
)

// Generated with sdi12_public_probe_profiles_catalog.mjs from the
// Node-RED listProfiles() output at 7f6fd15b9257faf396e1a50ef006e90b20a284d3.
const sdi12PublicProbeProfilesSHA256 = "e2fca291ae0256a4e11630fce8f36b29b863b910f423c636e7b656f6b917d631"

//go:embed sdi12_public_probe_profiles_catalog.json
var sdi12PublicProbeProfilesCatalog string

// sdi12PublicProbeProfilesJSON returns the verified public projection.
// Callers must treat a false result as catalog unavailable.
func sdi12PublicProbeProfilesJSON() (string, bool) {
	sum := sha256.Sum256([]byte(sdi12PublicProbeProfilesCatalog))
	if hex.EncodeToString(sum[:]) != sdi12PublicProbeProfilesSHA256 {
		return "", false
	}
	return sdi12PublicProbeProfilesCatalog, true
}
