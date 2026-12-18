package provision

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"unicode/utf8"

	"osi-edge/internal/jsvalue"
)

// This file is the pure side of the credential module: it reads and renders
// the node-red environment file exactly as cmd/osi-edge's loader and
// settings.js read it, without touching the process environment or any file.

const (
	credentialKeyAPIURL = "CHIRPSTACK_API_URL"
	credentialKeyAPIKey = "CHIRPSTACK_API_KEY"
	credentialMaxEnv    = 1 << 20
)

// The fifteen keys this module owns, in the order a fresh file is written.
var credentialOwnedKeys = [...]string{
	credentialKeyAPIURL,
	credentialKeyAPIKey,
	"CHIRPSTACK_APP_SENSORS",
	"CHIRPSTACK_APP_ACTUATORS",
	"CHIRPSTACK_APP_FIELD_TESTER",
	"CHIRPSTACK_PROFILE_KIWI",
	"CHIRPSTACK_PROFILE_STREGA",
	"CHIRPSTACK_PROFILE_STREGA_GEN2",
	"CHIRPSTACK_PROFILE_LSN50",
	"CHIRPSTACK_PROFILE_CLOVER",
	"CHIRPSTACK_PROFILE_RAK10701",
	"CHIRPSTACK_PROFILE_S2120",
	"CHIRPSTACK_PROFILE_LORAIN",
	"CHIRPSTACK_PROFILE_UC512",
	"CHIRPSTACK_PROFILE_SDI12",
}

// Mirrors nodeRedEnvProtected in cmd/osi-edge: the loader never reads these.
var credentialProtectedKeys = map[string]bool{
	"DEVICE_EUI":                  true,
	"DEVICE_EUI_SOURCE":           true,
	"DEVICE_EUI_CONFIDENCE":       true,
	"DEVICE_EUI_LAST_VERIFIED_AT": true,
	"LINK_GATEWAY_DEVICE_EUI":     true,
}

// Pure-parser refusal reasons.
const (
	reasonNonLosslessUTF8   = "non_lossless_utf8"
	reasonNULByte           = "nul_byte"
	reasonDuplicateOwnedKey = "duplicate_owned_key"
	reasonExportAmbiguity   = "export_ambiguity"
	reasonInheritedConflict = "inherited_env_conflict"
	reasonTokenMissing      = "token_missing"
	reasonTokenConflict     = "token_conflict"
	reasonTokenInvalid      = "token_invalid"
	reasonTokenQuoted       = "token_quote_delimited"
	reasonTokenRoundTrip    = "token_round_trip"
	reasonValueInvalid      = "value_invalid"
	reasonEndpointInvalid   = "endpoint_invalid"
)

func credentialOwned(key string) bool {
	for _, owned := range credentialOwnedKeys {
		if owned == key {
			return true
		}
	}
	return false
}

// credentialEnvValue is one owned key's value as the loader sees it, plus the
// byte span of the trimmed value (quotes included) inside the parsed data.
type credentialEnvValue struct {
	Value      string
	Start, End int
}

type credentialEnv struct {
	owned map[string]credentialEnvValue
}

// parseCredentialEnv reads data the way loadNodeRedEnvFile does: split on
// "\n", drop one "\r", trim with the JavaScript whitespace set, skip blanks,
// comments and lines without a key, strip one leading and one trailing quote
// from the value. It adds refusals the loader does not need: invalid UTF-8,
// NUL bytes, a repeated owned key, an "export KEY=..." form of an owned key,
// and an owned key already set in the inherited environment (which would win
// over the file). inherited is a read-only copy; os.Environ is never touched.
func parseCredentialEnv(data []byte, inherited map[string]string) (credentialEnv, string) {
	env := credentialEnv{owned: make(map[string]credentialEnvValue)}
	if !utf8.Valid(data) {
		return env, reasonNonLosslessUTF8
	}
	if bytes.IndexByte(data, 0) >= 0 {
		return env, reasonNULByte
	}
	offset := 0
	for _, line := range strings.Split(string(data), "\n") {
		lineStart := offset
		offset += len(line) + 1
		noCR := strings.TrimSuffix(line, "\r")
		trimmed := jsvalue.Trim(noCR)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		equals := strings.IndexByte(trimmed, '=')
		if equals <= 0 {
			continue
		}
		key := jsvalue.Trim(trimmed[:equals])
		rest := trimmed[equals+1:]
		rawValue := jsvalue.Trim(rest)
		if fields := strings.Fields(key); len(fields) > 1 && fields[0] == "export" && credentialOwned(fields[len(fields)-1]) {
			return env, reasonExportAmbiguity
		}
		if !credentialOwned(key) {
			continue
		}
		if _, dup := env.owned[key]; dup {
			return env, reasonDuplicateOwnedKey
		}
		start := lineStart + strings.Index(noCR, trimmed) + equals + 1 + strings.Index(rest, rawValue)
		env.owned[key] = credentialEnvValue{Value: credentialLoaderValue(rawValue), Start: start, End: start + len(rawValue)}
	}
	for _, key := range credentialOwnedKeys {
		if inherited[key] != "" {
			return env, reasonInheritedConflict
		}
	}
	return env, ""
}

// credentialLoaderValue is value.replace(/^['"]|['"]$/g, ”) on a trimmed value.
func credentialLoaderValue(value string) string {
	if value != "" && (value[0] == '\'' || value[0] == '"') {
		value = value[1:]
	}
	if value != "" && (value[len(value)-1] == '\'' || value[len(value)-1] == '"') {
		value = value[:len(value)-1]
	}
	return value
}

// credentialReplaceValue swaps the span of one parsed value for newValue and
// keeps every other byte, including line endings and the end of the file.
func credentialReplaceValue(data []byte, v credentialEnvValue, newValue string) []byte {
	out := make([]byte, 0, len(data)-(v.End-v.Start)+len(newValue))
	out = append(out, data[:v.Start]...)
	out = append(out, newValue...)
	return append(out, data[v.End:]...)
}

func credentialSum(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// credentialMaskedSum identifies a file apart from one value: the hash covers
// the position of the span and every byte outside it. It lets a restarted
// publisher recognise its own earlier output without keeping the old bytes.
func credentialMaskedSum(data []byte, v credentialEnvValue) string {
	h := sha256.New()
	h.Write([]byte(strconv.Itoa(v.Start) + "|"))
	h.Write(data[:v.Start])
	h.Write([]byte{0})
	h.Write(data[v.End:])
	return hex.EncodeToString(h.Sum(nil))
}

// credentialSafeValue reports whether value survives the loader unchanged on
// one line: printable, no edge quote, no surrounding whitespace.
func credentialSafeValue(value string) bool {
	if value == "" || value != jsvalue.Trim(value) || credentialLoaderValue(value) != value {
		return false
	}
	for i := 0; i < len(value); i++ {
		if value[i] < 0x21 || value[i] > 0x7e {
			return false
		}
	}
	return true
}

// parseCredentialToken extracts the one token from CLI standard output. The
// legacy bootstrap took the first "token:" line; this refuses a second one,
// refuses anything outside printable ASCII or wrapped in a quote, and proves
// the loader reads the same value back from a rendered key line.
func parseCredentialToken(stdout []byte) (string, string) {
	token := ""
	count := 0
	for _, line := range strings.Split(string(stdout), "\n") {
		line = strings.TrimSuffix(line, "\r")
		if !strings.HasPrefix(line, "token:") {
			continue
		}
		count++
		token = jsvalue.Trim(strings.TrimPrefix(line, "token:"))
	}
	switch {
	case count > 1:
		return "", reasonTokenConflict
	case count == 0 || token == "":
		return "", reasonTokenMissing
	}
	for i := 0; i < len(token); i++ {
		if token[i] < 0x21 || token[i] > 0x7e {
			return "", reasonTokenInvalid
		}
	}
	if first, last := token[0], token[len(token)-1]; first == '\'' || first == '"' || last == '\'' || last == '"' {
		return "", reasonTokenQuoted
	}
	env, reason := parseCredentialEnv([]byte(credentialKeyAPIKey+"="+token+"\n"), nil)
	if reason != "" || env.owned[credentialKeyAPIKey].Value != token {
		return "", reasonTokenRoundTrip
	}
	return token, ""
}

// renderFreshCredentialEnv writes the fifteen owned keys in a fixed order.
// Every value must survive the loader unchanged, which is checked by parsing
// the rendered bytes back.
func renderFreshCredentialEnv(endpoint, token string, apps expectedApplicationSlots, profiles expectedProfileSlots) ([]byte, string) {
	values := []string{
		endpoint, token,
		apps.Sensors, apps.Actuators, apps.FieldTester,
		profiles.KIWI, profiles.STREGA, profiles.STREGAGen2, profiles.LSN50, profiles.CLOVER,
		profiles.RAK10701, profiles.S2120, profiles.LORAIN, profiles.UC512, profiles.SDI12,
	}
	var out bytes.Buffer
	for i, key := range credentialOwnedKeys {
		if !credentialSafeValue(values[i]) {
			return nil, reasonValueInvalid
		}
		out.WriteString(key + "=" + values[i] + "\n")
	}
	env, reason := parseCredentialEnv(out.Bytes(), nil)
	if reason != "" {
		return nil, reason
	}
	for i, key := range credentialOwnedKeys {
		if env.owned[key].Value != values[i] {
			return nil, reasonTokenRoundTrip
		}
	}
	return out.Bytes(), ""
}

// validateLoopbackEndpoint accepts only http or https to localhost or a
// loopback address with an explicit port and nothing else.
func validateLoopbackEndpoint(endpoint string) bool {
	if !credentialSafeValue(endpoint) || len(endpoint) > 256 {
		return false
	}
	u, err := url.Parse(endpoint)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return false
	}
	if u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.Opaque != "" || (u.Path != "" && u.Path != "/") {
		return false
	}
	port, err := strconv.Atoi(u.Port())
	if err != nil || port < 1 || port > 65535 || u.Port() != strconv.Itoa(port) {
		return false
	}
	host := u.Hostname()
	if host == "localhost" {
		return true
	}
	addr, err := netip.ParseAddr(host)
	return err == nil && addr.IsLoopback()
}
