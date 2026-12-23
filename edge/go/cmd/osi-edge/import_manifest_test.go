package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// importWantSources is DESIGN.md 10.4 written out a second time.
const importWantSources = `source_dirty host
source_changed host
source_release_mismatch host
filesystem_unsupported host
network_unsupported host
space_insufficient host
write_verify_failed host
copy_incomplete host
ids_missing host boot
tenant_mismatch host boot
class_c_present host
profile_unsafe host
region_unsupported host check
loracloud_unacknowledged host boot
manifest_invalid check
file_mismatch check
schema_mismatch host check
integrity_failed host check
uuid_missing host check
uuid_mismatch host check
recovery_active host check
eui_mismatch host check boot
water_pending host check confirm
valve_uncertain host check confirm
exception_unapproved check confirm
hold_state_invalid check boot
stage_a_interrupted boot
board_mismatch boot
api_secret_missing boot
migration_failed boot
key_change_failed boot
clock_untrusted confirm
internal_error host check boot confirm`

func TestImportRefusalCodes(t *testing.T) {
	names := map[string]importSource{"host": fromHost, "check": fromCheck, "boot": fromBoot, "confirm": fromConfirm}
	lines := strings.Split(importWantSources, "\n")
	if len(lines) != 33 || len(importRefusalSources) != 33 {
		t.Fatalf("%d wanted codes, %d defined, want 33", len(lines), len(importRefusalSources))
	}
	for _, line := range lines {
		fields := strings.Fields(line)
		var want importSource
		for _, name := range fields[1:] {
			want |= names[name]
		}
		if got := importRefusalSources[importRefusal(fields[0])]; got != want {
			t.Errorf("%s comes from %b, want %b", fields[0], got, want)
		}
		if isBootRefusalCode(fields[0]) != (want&fromBoot != 0) {
			t.Errorf("isBootRefusalCode(%s) is wrong", fields[0])
		}
	}
	for _, code := range []string{"", "import_held", "list_changed", "old_card_not_retired", "IDS_MISSING"} {
		if isBootRefusalCode(code) {
			t.Errorf("%q counts as a boot code", code)
		}
	}
	for _, tc := range []struct {
		err    error
		source importSource
		want   string
	}{
		{refuseWaterPending, fromCheck, "OSI_IMPORT REFUSED water_pending\n"},
		{fmt.Errorf("CANARY: %w", refuseTenantMismatch), fromBoot, "OSI_IMPORT REFUSED tenant_mismatch\n"},
		{refuseTenantMismatch, fromCheck, "OSI_IMPORT REFUSED internal_error\n"},
		{errors.New("CANARY"), fromCheck, "OSI_IMPORT REFUSED internal_error\n"},
		{importRefusal("CANARY"), fromBoot, "OSI_IMPORT REFUSED internal_error\n"},
		{importForeignRefusal("migration_failed"), fromBoot, "OSI_IMPORT REFUSED migration_failed\n"},
		{errors.Join(errors.New("CANARY"), fmt.Errorf("CANARY: %w", importForeignRefusal("tenant_mismatch"))), fromBoot, "OSI_IMPORT REFUSED tenant_mismatch\n"},
		{importForeignRefusal("water_pending"), fromBoot, "OSI_IMPORT REFUSED internal_error\n"},
		{importForeignRefusal("CANARY"), fromBoot, "OSI_IMPORT REFUSED internal_error\n"},
	} {
		var out bytes.Buffer
		if printImportRefusal(&out, tc.err, tc.source); out.String() != tc.want {
			t.Errorf("line = %q, want %q", out.String(), tc.want)
		}
	}
	fixed := []string{importLineCheckCopyOK, importLineStageAOK, importLineHeld, importLineConfirmed, importLineRefused}
	if !slices.Equal(fixed, []string{"OSI_IMPORT CHECK_COPY OK", "OSI_IMPORT STAGE_A OK", "OSI_IMPORT HELD", "OSI_IMPORT CONFIRMED", "OSI_IMPORT REFUSED "}) {
		t.Errorf("output lines = %q", fixed)
	}
}

func importTestManifest() map[string]any {
	return map[string]any{
		"createdAt": "2026-12-23T10:00:00Z", "installationUuid": importTestInstallation, "gatewayEui": importTestGateway,
		"sourceImageSha256": strings.Repeat("a", 64), "sourceRelease": strings.Repeat("b", 40),
		"boardFact": map[string]any{"macSuffix": "A1B2C3", "source": "hostname"},
		"files": []any{
			map[string]any{"path": "/a", "sha256": strings.Repeat("c", 64), "size": 0},
			map[string]any{"path": "/b/c", "sha256": strings.Repeat("d", 64), "size": 12},
		},
		"rowCounts":             map[string]any{"farm": map[string]any{"devices": 1}, "radio": nil, "chirpstack": map[string]any{"device": 0}},
		"loraCloudAcknowledged": []any{"11111111-1111-1111-1111-111111111111", "22222222-2222-2222-2222-222222222222"},
		"valveExceptions":       []any{importTestException()},
	}
}

func importTestException() map[string]any {
	return map[string]any{"deviceEui": importTestGen1, "kind": "water_shut", "recordedBy": "Operator", "approvedBy": "Approver", "recordedAt": "2026-12-23T10:00:00Z"}
}

func importJSON(t *testing.T, v any) []byte {
	t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestImportManifestStrict(t *testing.T) {
	valid := importJSON(t, importTestManifest())
	m, err := parseImportManifest(valid)
	if err != nil {
		t.Fatalf("the valid manifest was refused: %v", err)
	}
	if m.InstallationUUID != importTestInstallation || m.GatewayEUI != importTestGateway || m.BoardMACSuffix != "A1B2C3" || len(m.Files) != 2 ||
		m.Files[1] != (importFile{"/b/c", strings.Repeat("d", 64), 12}) || m.FarmRows["devices"] != 1 || m.RadioRows != nil ||
		len(m.LoraCloudAcknowledged) != 2 || len(m.ValveExceptions) != 1 || m.ValveExceptions[0].ApprovedBy != "Approver" {
		t.Fatalf("manifest = %+v", m)
	}

	at := func(m map[string]any, key string) map[string]any { return m[key].(map[string]any) }
	file := func(m map[string]any) map[string]any { return m["files"].([]any)[0].(map[string]any) }
	exception := func(m map[string]any) map[string]any { return m["valveExceptions"].([]any)[0].(map[string]any) }
	number := func(s string) json.RawMessage { return json.RawMessage(s) }
	type edit = func(map[string]any)
	accepted := map[string]edit{
		"null installation":        func(m map[string]any) { m["installationUuid"] = nil },
		"radio rows":               func(m map[string]any) { at(m, "rowCounts")["radio"] = map[string]any{"t": 3} },
		"no LoraCloud, no valves":  func(m map[string]any) { m["loraCloudAcknowledged"], m["valveExceptions"] = []any{}, []any{} },
		"80 characters":            func(m map[string]any) { exception(m)["recordedBy"] = strings.Repeat("é", 80) },
		"fractional time":          func(m map[string]any) { m["createdAt"] = "2026-12-23T10:00:00.123456Z" },
		"FFFE of another board":    func(m map[string]any) { m["gatewayEui"] = "0016C0FFFEA1B2C4" },
		"operator":                 func(m map[string]any) { at(m, "boardFact")["source"] = "operator" },
		"a name with .. inside it": func(m map[string]any) { file(m)["path"] = "/a..b" },
	}
	for name, change := range accepted {
		m := importTestManifest()
		change(m)
		if _, err := parseImportManifest(importJSON(t, m)); err != nil {
			t.Errorf("%s was refused: %v", name, err)
		}
	}

	refused := map[string]edit{
		"unknown top key":            func(m map[string]any) { m["integrationId"] = "x" },
		"key in another case":        func(m map[string]any) { m["CreatedAt"] = m["createdAt"]; delete(m, "createdAt") },
		"unknown board key":          func(m map[string]any) { at(m, "boardFact")["x"] = 1 },
		"unknown file key":           func(m map[string]any) { file(m)["mode"] = 1 },
		"unknown rowCounts key":      func(m map[string]any) { at(m, "rowCounts")["redis"] = nil },
		"unknown exception key":      func(m map[string]any) { exception(m)["note"] = "" },
		"created not UTC":            func(m map[string]any) { m["createdAt"] = "2026-12-23T10:00:00+00:00" },
		"created not a date":         func(m map[string]any) { m["createdAt"] = "2026-02-30T10:00:00Z" },
		"created lower case":         func(m map[string]any) { m["createdAt"] = "2026-12-23t10:00:00z" },
		"created number":             func(m map[string]any) { m["createdAt"] = 1 },
		"upper-case UUID":            func(m map[string]any) { m["installationUuid"] = "1111111A-2222-4333-8444-555555555555" },
		"version 1 UUID":             func(m map[string]any) { m["installationUuid"] = "11111111-2222-1333-8444-555555555555" },
		"wrong UUID variant":         func(m map[string]any) { m["installationUuid"] = "11111111-2222-4333-7444-555555555555" },
		"empty UUID":                 func(m map[string]any) { m["installationUuid"] = "" },
		"lower-case EUI":             func(m map[string]any) { m["gatewayEui"] = "0016c001f1000001" },
		"EUI with a line end":        func(m map[string]any) { m["gatewayEui"] = importTestGateway + "\n" },
		"placeholder EUI":            func(m map[string]any) { m["gatewayEui"] = "0101010101010101" },
		"EUI from the board's MAC":   func(m map[string]any) { m["gatewayEui"] = "0016C0FFFEA1B2C3" },
		"short image hash":           func(m map[string]any) { m["sourceImageSha256"] = strings.Repeat("a", 63) },
		"upper-case release":         func(m map[string]any) { m["sourceRelease"] = strings.Repeat("B", 40) },
		"MAC suffix":                 func(m map[string]any) { at(m, "boardFact")["macSuffix"] = "a1b2c3" },
		"board source":               func(m map[string]any) { at(m, "boardFact")["source"] = "guess" },
		"no files":                   func(m map[string]any) { m["files"] = []any{} },
		"files not a list":           func(m map[string]any) { m["files"] = map[string]any{} },
		"files not sorted":           func(m map[string]any) { slices.Reverse(m["files"].([]any)) },
		"a path twice":               func(m map[string]any) { file(m)["path"] = "/b/c" },
		"relative path":              func(m map[string]any) { file(m)["path"] = "a" },
		"dot part":                   func(m map[string]any) { file(m)["path"] = "/a/./b" },
		"dot-dot part":               func(m map[string]any) { file(m)["path"] = "/a/../b" },
		"double slash":               func(m map[string]any) { file(m)["path"] = "//a" },
		"trailing slash":             func(m map[string]any) { file(m)["path"] = "/a/" },
		"control character in path":  func(m map[string]any) { file(m)["path"] = "/a\x7f" },
		"file hash":                  func(m map[string]any) { file(m)["sha256"] = strings.Repeat("C", 64) },
		"negative size":              func(m map[string]any) { file(m)["size"] = -1 },
		"float size":                 func(m map[string]any) { file(m)["size"] = number("1.0") },
		"exponent size":              func(m map[string]any) { file(m)["size"] = number("1e3") },
		"string size":                func(m map[string]any) { file(m)["size"] = "1" },
		"huge size":                  func(m map[string]any) { file(m)["size"] = number("9223372036854775808") },
		"null farm rows":             func(m map[string]any) { at(m, "rowCounts")["farm"] = nil },
		"null chirpstack rows":       func(m map[string]any) { at(m, "rowCounts")["chirpstack"] = nil },
		"radio false":                func(m map[string]any) { at(m, "rowCounts")["radio"] = false },
		"float row count":            func(m map[string]any) { at(m, "rowCounts")["farm"] = map[string]any{"t": 1.5} },
		"negative row count":         func(m map[string]any) { at(m, "rowCounts")["farm"] = map[string]any{"t": -1} },
		"LoraCloud not sorted":       func(m map[string]any) { slices.Reverse(m["loraCloudAcknowledged"].([]any)) },
		"LoraCloud twice":            func(m map[string]any) { a := m["loraCloudAcknowledged"].([]any); a[1] = a[0] },
		"LoraCloud upper case":       func(m map[string]any) { m["loraCloudAcknowledged"] = []any{"AAAAAAAA-1111-1111-1111-111111111111"} },
		"LoraCloud integrationId":    func(m map[string]any) { m["loraCloudAcknowledged"] = []any{map[string]any{"integrationId": "x"}} },
		"LoraCloud null":             func(m map[string]any) { m["loraCloudAcknowledged"] = nil },
		"a valve twice":              func(m map[string]any) { m["valveExceptions"] = []any{importTestException(), importTestException()} },
		"exception EUI":              func(m map[string]any) { exception(m)["deviceEui"] = "a840410000000001" },
		"exception kind":             func(m map[string]any) { exception(m)["kind"] = "bluetooth" },
		"blank recordedBy":           func(m map[string]any) { exception(m)["recordedBy"] = " \u00a0" },
		"blank approvedBy":           func(m map[string]any) { exception(m)["approvedBy"] = "  " },
		"empty recordedBy":           func(m map[string]any) { exception(m)["recordedBy"] = "" },
		"81 characters":              func(m map[string]any) { exception(m)["approvedBy"] = strings.Repeat("é", 81) },
		"control in approvedBy":      func(m map[string]any) { exception(m)["approvedBy"] = "a\tb" },
		"approvedBy null":            func(m map[string]any) { exception(m)["approvedBy"] = nil },
		"recorded after creation":    func(m map[string]any) { exception(m)["recordedAt"] = "2026-12-23T10:00:00.001Z" },
		"recorded without a zone":    func(m map[string]any) { exception(m)["recordedAt"] = "2026-12-23T09:00:00" },
		"unapproved and a bad field": func(m map[string]any) { exception(m)["approvedBy"], m["sourceRelease"] = "", "x" },
	}
	for key := range importTestManifest() {
		refused["missing "+key] = func(m map[string]any) { delete(m, key) }
	}
	for name, change := range refused {
		m := importTestManifest()
		change(m)
		if _, err := parseImportManifest(importJSON(t, m)); err != refuseManifestInvalid {
			t.Errorf("%s: error = %v, want manifest_invalid", name, err)
		}
	}

	unapproved := importTestManifest()
	exception(unapproved)["approvedBy"] = ""
	if _, err := parseImportManifest(importJSON(t, unapproved)); err != refuseExceptionUnapproved {
		t.Errorf("an empty approvedBy: error = %v, want exception_unapproved", err)
	}

	text := string(valid)
	swap := func(old, new string) string {
		if !strings.Contains(text, old) {
			t.Fatalf("the manifest has no %q", old)
		}
		return strings.Replace(text, old, new, 1)
	}
	for name, raw := range map[string]string{
		"byte-order mark":         "\ufeff" + text,
		"trailing object":         text + "{}",
		"trailing word":           text + " x",
		"empty":                   "",
		"a list":                  "[" + text + "]",
		"null":                    "null",
		"invalid UTF-8":           swap("Operator", "Oper\xff"),
		"over 1 MiB":              text + strings.Repeat(" ", importJSONMax),
		"duplicate top key":       swap(`{"boardFact"`, `{"createdAt":"2026-12-23T10:00:00Z","boardFact"`),
		"duplicate board key":     swap(`"macSuffix":`, `"source":"hostname","macSuffix":`),
		"duplicate file key":      swap(`"path":"/a"`, `"path":"/a","path":"/a"`),
		"duplicate table":         swap(`"devices":1`, `"devices":1,"devices":1`),
		"duplicate exception key": swap(`"kind":`, `"kind":"water_shut","kind":`),
		"duplicate escaped key":   swap(`"kind":`, `"k\u0069nd":"water_shut","kind":`),
		"deep nesting":            strings.Repeat("[", importJSONMax-1),
	} {
		if _, err := parseImportManifest([]byte(raw)); err != refuseManifestInvalid {
			t.Errorf("%s: error = %v, want manifest_invalid", name, err)
		}
	}
	if _, err := parseImportManifest([]byte(text + strings.Repeat(" ", importJSONMax-len(text)))); err != nil {
		t.Errorf("exactly 1 MiB was refused: %v", err)
	}
}

func TestImportUCIReader(t *testing.T) {
	sections, err := parseUCI([]byte("package x\n# comment\nconfig global\n\toption a 'one two' # note\n\toption b \"q\\\"x\"\n\toption c 'it'\\''s'\n" +
		"\toption empty ''\n\toption multi 'x\ny'\nconfig named 'cloud'\n\tlist l eu868\n\tlist l 'us915'\n\toption u un#quoted\n"))
	if err != nil || len(sections) != 2 {
		t.Fatalf("sections %+v, error %v", sections, err)
	}
	want := map[string]string{"a": "one two", "b": `q"x`, "c": "it's", "empty": "", "multi": "x\ny"}
	if !maps.Equal(sections[0].options, want) || sections[0].kind != "global" {
		t.Fatalf("options = %q", sections[0].options)
	}
	if sections[1].name != "cloud" || !slices.Equal(sections[1].lists["l"], []string{"eu868", "us915"}) || sections[1].options["u"] != "un" {
		t.Fatalf("named section = %+v", sections[1])
	}
	for name, text := range map[string]string{
		"option before a section":  "option a b\n",
		"option twice":             "config x\noption a b\noption a c\n",
		"option and list":          "config x\noption a b\nlist a c\n",
		"list and option":          "config x\nlist a c\noption a b\n",
		"open quote":               "config x\noption a 'b\n",
		"open double quote":        "config x\noption a \"b\\",
		"missing value":            "config x\noption a\n",
		"extra word":               "config x\noption a b c\n",
		"unknown word":             "config x\nset a b\n",
		"NUL":                      "config x\noption a 'b\x00'\n",
		"trailing backslash":       "config x\noption a b\\",
		"package after a section":  "config x\npackage y\n",
		"config without its type":  "config\n",
		"invalid UTF-8 in a value": "config x\noption a '\xff'\n",
	} {
		if _, err := parseUCI([]byte(text)); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
}

// importCopyCard is one synthetic card under a scratch root.
type importCopyCard struct {
	t        *testing.T
	root     string
	manifest map[string]any
}

const importStockConcentratord = "../../../../feeds/chirpstack-openwrt-feed/chirpstack/chirpstack-concentratord-target-rpi/files/chirpstack-concentratord.config"

func newImportCopyCard(t *testing.T) *importCopyCard {
	t.Helper()
	c := &importCopyCard{t: t, root: t.TempDir()}
	farmBootStageRelease(t, c.root)
	farm, chirpstack := importTemplateFiles(t)
	c.write(importFarmPath, farm)
	c.write(importChirpStackPath, chirpstack)
	c.write(importOldChirpStack, chirpstack)
	c.write(importSettingsPath, []byte("system.hostname=synthetic\n"))
	c.write(importHoldPath, nil)
	c.write(importRecoveryHoldPath, nil)
	c.write(provisionTargetPath, []byte("CHIRPSTACK_API_URL=http://localhost:8080\n"))
	// The stock file with its inactive 2g4 section, as LuCI saves an SX1301.
	stock := string(readFixture(t, importStockConcentratord))
	c.write(importUCIConcentrator, []byte(strings.NewReplacer("option chipset          ''", "option chipset          'sx1301'", "0101010101010101", importTestGateway).Replace(stock)))
	c.write(importUCIChirpStack, []byte("config network\n\toption net_id '000000'\n\tlist enabled_regions 'eu868'\n"))
	c.write(importUCIForwarder, []byte("config global\n\toption enabled '1'\n\nconfig mqtt\n\toption topic_prefix 'eu868'\n"))
	c.write(importUCIServer, []byte("config cloud 'cloud'\n\toption device_eui '"+importTestGateway+"'\n\toption device_eui_confidence 'authoritative'\n"+
		"\toption chirpstack_profile_strega '"+importWaterTestProfile+"1'\n\toption chirpstack_profile_strega_gen2 '"+importWaterTestProfile+"2'\n"))
	return c
}

func (c *importCopyCard) path(name string) string { return filepath.Join(c.root, name) }

func (c *importCopyCard) write(name string, data []byte) {
	c.t.Helper()
	path := c.path(name)
	writeFixture(c.t, path, data)
	if err := os.Chmod(path, 0o600); err != nil {
		c.t.Fatal(err)
	}
}

func (c *importCopyCard) edit(name, old, new string) {
	c.t.Helper()
	text := string(readFixture(c.t, c.path(name)))
	if !strings.Contains(text, old) {
		c.t.Fatalf("%s has no %q", name, old)
	}
	c.write(name, []byte(strings.Replace(text, old, new, 1)))
}

func (c *importCopyCard) counts(name string) map[string]any {
	c.t.Helper()
	db, err := sql.Open("sqlite", "file:"+c.path(name)+"?mode=ro")
	if err != nil {
		c.t.Fatal(err)
	}
	defer db.Close()
	var tables []string
	if err := importEach(context.Background(), db, "SELECT name FROM sqlite_master WHERE type='table'", func(rows *sql.Rows) error {
		var name string
		tables = append(tables, "")
		err := rows.Scan(&name)
		tables[len(tables)-1] = name
		return err
	}); err != nil {
		c.t.Fatal(err)
	}
	counts := map[string]any{}
	for _, table := range tables {
		var n int64
		if err := db.QueryRow(`SELECT COUNT(*) FROM "` + table + `"`).Scan(&n); err != nil {
			c.t.Fatal(err)
		}
		counts[table] = n
	}
	return counts
}

// seal builds the manifest of the card as it now stands.
func (c *importCopyCard) seal() {
	c.t.Helper()
	paths := []string{importFarmPath, importChirpStackPath, importOldChirpStack, importSettingsPath, provisionTargetPath,
		importUCIConcentrator, importUCIChirpStack, importUCIForwarder, importUCIServer}
	slices.Sort(paths)
	var files []any
	for _, path := range paths {
		data := readFixture(c.t, c.path(path))
		files = append(files, map[string]any{"path": path, "sha256": sha256Hex(data), "size": len(data)})
	}
	c.manifest = importTestManifest()
	c.manifest["files"] = files
	c.manifest["rowCounts"] = map[string]any{"farm": c.counts(importFarmPath), "radio": nil, "chirpstack": c.counts(importChirpStackPath)}
	c.manifest["loraCloudAcknowledged"], c.manifest["valveExceptions"] = []any{}, []any{}
	c.save()
}

func (c *importCopyCard) save() { c.write(importManifestReady, importJSON(c.t, c.manifest)) }

// tree records every entry below the root, so a write by the check shows.
func (c *importCopyCard) tree() map[string]string {
	c.t.Helper()
	out := map[string]string{}
	err := filepath.WalkDir(c.root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := entry.Info()
		out[path] = fmt.Sprint(info.Mode(), info.Size(), info.ModTime().UnixNano())
		return err
	})
	if err != nil {
		c.t.Fatal(err)
	}
	return out
}

// run checks the card, requires one fixed line and an unchanged card, and
// returns the code, or "" for a pass.
func (c *importCopyCard) run() string {
	c.t.Helper()
	before := c.tree()
	var out bytes.Buffer
	exit := copyCheck{root: c.root, uid: uint32(os.Getuid()), gid: uint32(os.Getgid())}.print(context.Background(), &out)
	if !maps.Equal(before, c.tree()) {
		c.t.Fatal("check-copy changed the card")
	}
	if exit == 0 && out.String() == "OSI_IMPORT CHECK_COPY OK\n" {
		return ""
	}
	code, ok := strings.CutPrefix(out.String(), "OSI_IMPORT REFUSED ")
	code, line := strings.CutSuffix(code, "\n")
	if exit != 1 || !ok || !line || importRefusalSources[importRefusal(code)]&fromCheck == 0 {
		c.t.Fatalf("exit %d, output %q", exit, out.String())
	}
	return code
}

// Another package's refusal, with the method importRefusalFor looks for.
type importForeignRefusal string

func (importForeignRefusal) Error() string               { return "CANARY" }
func (r importForeignRefusal) ImportRefusalCode() string { return string(r) }

type importCardCase struct {
	name string
	// change runs before the manifest is built, spoil after it.
	change, spoil func(*importCopyCard)
	want          importRefusal
}

func runImportCards(t *testing.T, cases []importCardCase) {
	t.Helper()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c := newImportCopyCard(t)
			if tc.change != nil {
				tc.change(c)
			}
			c.seal()
			if tc.spoil != nil {
				tc.spoil(c)
			}
			if got := c.run(); got != string(tc.want) {
				t.Fatalf("code = %q, want %q", got, tc.want)
			}
		})
	}
}

func importFarmExec(statements string) func(*importCopyCard) {
	return func(c *importCopyCard) { importExec(c.t, c.path(importFarmPath), statements) }
}

func importChirpStackExec(statements string) func(*importCopyCard) {
	return func(c *importCopyCard) { importExec(c.t, c.path(importChirpStackPath), statements) }
}

func importEdit(path, old, new string) func(*importCopyCard) {
	return func(c *importCopyCard) { c.edit(path, old, new) }
}

func importManifestEdit(change func(map[string]any)) func(*importCopyCard) {
	return func(c *importCopyCard) { change(c.manifest); c.save() }
}

func importChmod(path string, mode os.FileMode) func(*importCopyCard) {
	return func(c *importCopyCard) {
		if err := os.Chmod(c.path(path), mode); err != nil {
			c.t.Fatal(err)
		}
	}
}

// Row 4 of the proof matrix, with the state check.
func TestCheckCopyFilesAndState(t *testing.T) {
	remove := func(path string) func(*importCopyCard) {
		return func(c *importCopyCard) {
			if err := os.Remove(c.path(path)); err != nil {
				c.t.Fatal(err)
			}
		}
	}
	add := func(path string) func(*importCopyCard) { return func(c *importCopyCard) { c.write(path, []byte("x")) } }
	link := func(path string) func(*importCopyCard) {
		return func(c *importCopyCard) {
			target := c.path(path) + ".real"
			if err := os.Rename(c.path(path), target); err != nil {
				c.t.Fatal(err)
			}
			if err := os.Symlink(target, c.path(path)); err != nil {
				c.t.Fatal(err)
			}
		}
	}
	drop := func(path string) func(map[string]any) {
		return func(m map[string]any) {
			m["files"] = slices.DeleteFunc(m["files"].([]any), func(f any) bool { return f.(map[string]any)["path"] == path })
		}
	}
	runImportCards(t, []importCardCase{
		{name: "a clean linked card passes"},
		{name: "no import hold", spoil: remove(importHoldPath), want: refuseHoldStateInvalid},
		{name: "no recovery hold", spoil: remove(importRecoveryHoldPath), want: refuseHoldStateInvalid},
		{name: "no manifest", spoil: remove(importManifestReady), want: refuseHoldStateInvalid},
		{name: "already checked", spoil: add(importManifestChecked), want: refuseHoldStateInvalid},
		{name: "already started", spoil: add(importManifestStarted), want: refuseHoldStateInvalid},
		{name: "already confirmed", spoil: add(importConfirmedPath), want: refuseHoldStateInvalid},
		{name: "a hold that is a link", spoil: link(importHoldPath), want: refuseHoldStateInvalid},
		// Decided before the manifest behind the link is read: that file would
		// give manifest_invalid.
		{name: "a linked import folder", spoil: func(c *importCopyCard) {
			c.write(importManifestReady, []byte("host file"))
			link(importDir)(c)
		}, want: refuseHoldStateInvalid},

		{name: "unknown manifest key", spoil: importManifestEdit(func(m map[string]any) { m["x"] = 1 }), want: refuseManifestInvalid},
		{name: "duplicate manifest key", spoil: importEdit(importManifestReady, `{"boardFact"`, `{"createdAt":"2026-12-23T10:00:00Z","boardFact"`), want: refuseManifestInvalid},
		{name: "manifest over 1 MiB", spoil: func(c *importCopyCard) {
			c.write(importManifestReady, append(readFixture(c.t, c.path(importManifestReady)), bytes.Repeat([]byte(" "), importJSONMax)...))
		}, want: refuseManifestInvalid},
		{name: "unapproved exception", spoil: importManifestEdit(func(m map[string]any) {
			e := importTestException()
			e["approvedBy"] = ""
			m["valveExceptions"] = []any{e}
		}), want: refuseExceptionUnapproved},
		{name: "wrong farm row count", spoil: importManifestEdit(func(m map[string]any) {
			m["rowCounts"].(map[string]any)["farm"].(map[string]any)["devices"] = 2
		}), want: refuseManifestInvalid},
		{name: "a table missing from the counts", spoil: importManifestEdit(func(m map[string]any) {
			delete(m["rowCounts"].(map[string]any)["farm"].(map[string]any), "devices")
		}), want: refuseManifestInvalid},
		{name: "a table the database does not have", spoil: importManifestEdit(func(m map[string]any) {
			m["rowCounts"].(map[string]any)["farm"].(map[string]any)["other"] = 0
		}), want: refuseManifestInvalid},
		{name: "wrong chirpstack row count", spoil: importManifestEdit(func(m map[string]any) {
			m["rowCounts"].(map[string]any)["chirpstack"].(map[string]any)["device"] = 9
		}), want: refuseManifestInvalid},
		{name: "radio rows without radio.db", spoil: importManifestEdit(func(m map[string]any) {
			m["rowCounts"].(map[string]any)["radio"] = map[string]any{}
		}), want: refuseManifestInvalid},

		{name: "one changed byte", spoil: importEdit(provisionTargetPath, "8080", "8081"), want: refuseFileMismatch},
		{name: "one more byte", spoil: importEdit(provisionTargetPath, "8080", "80800"), want: refuseFileMismatch},
		{name: "a missing file", spoil: remove(importSettingsPath), want: refuseFileMismatch},
		{name: "a linked file", spoil: link(provisionTargetPath), want: refuseFileMismatch},
		{name: "a linked folder", spoil: link("/etc/config"), want: refuseFileMismatch},
		{name: "a row added after the manifest", spoil: importFarmExec("INSERT INTO app_settings(key,value) VALUES('x','y')"), want: refuseFileMismatch},
		{name: "the farm is not listed", spoil: importManifestEdit(drop(importFarmPath)), want: refuseFileMismatch},
		{name: "a region file is not listed", spoil: importManifestEdit(drop(importUCIForwarder)), want: refuseFileMismatch},
		{name: "the unmigrated copy is missing", spoil: func(c *importCopyCard) {
			remove(importOldChirpStack)(c)
			importManifestEdit(drop(importOldChirpStack))(c)
		}, want: refuseFileMismatch},
		{name: "the unmigrated copy is not listed", spoil: importManifestEdit(drop(importOldChirpStack)), want: refuseFileMismatch},
		{name: "the unmigrated copy has another hash", spoil: func(c *importCopyCard) {
			data := readFixture(c.t, c.path(importOldChirpStack))
			data[len(data)-1] ^= 1
			c.write(importOldChirpStack, data)
		}, want: refuseFileMismatch},
		{name: "an unlisted 10.1 file passes", spoil: importManifestEdit(drop(importSettingsPath))},
		{name: "an unlisted file", spoil: add(importDir + "/extra"), want: refuseFileMismatch},
		{name: "an unlisted file in a folder", spoil: add(importDir + "/folder/manifest"), want: refuseFileMismatch},
		{name: "an unlisted radio.db", spoil: add(importRadioPath), want: refuseFileMismatch},
		{name: "a journal beside the farm", spoil: add(importFarmPath + "-journal"), want: refuseFileMismatch},
		{name: "a WAL beside ChirpStack", spoil: add(importChirpStackPath + "-wal"), want: refuseFileMismatch},

		{name: "group-writable farm", spoil: importChmod(importFarmPath, 0o620), want: refuseFileMismatch},
		{name: "readable farm passes", spoil: importChmod(importFarmPath, 0o644)},
		{name: "world-writable ChirpStack", spoil: importChmod(importChirpStackPath, 0o602), want: refuseFileMismatch},
		{name: "group-writable database folder", spoil: importChmod("/data/db", 0o770), want: refuseFileMismatch},
		{name: "readable credentials", spoil: importChmod(provisionTargetPath, 0o640), want: refuseFileMismatch},
		{name: "readable settings", spoil: importChmod(importSettingsPath, 0o604), want: refuseFileMismatch},
		{name: "readable manifest", spoil: importChmod(importManifestReady, 0o644), want: refuseFileMismatch},
		{name: "readable hold", spoil: importChmod(importHoldPath, 0o644), want: refuseFileMismatch},
		{name: "open node-red folder", spoil: importChmod("/srv/node-red", 0o755), want: refuseFileMismatch},

		{name: "one ledger row changed", change: importFarmExec("UPDATE schema_migrations SET checksum='" + strings.Repeat("b", 64) + "' WHERE version=86"), want: refuseSchemaMismatch},
		{name: "one table more", change: importFarmExec("CREATE TABLE extra(a)"), want: refuseSchemaMismatch},
		{name: "one table less", change: importFarmExec("DROP TABLE command_ack_outbox"), want: refuseSchemaMismatch},
		{name: "foreign key violation", change: importFarmExec("PRAGMA foreign_keys=OFF; INSERT INTO valve_settings(device_eui) VALUES('" + importTestStranger + "')"), want: refuseIntegrityFailed},
		{name: "a farm in WAL mode", change: importFarmExec("PRAGMA journal_mode=WAL"), want: refuseFileMismatch},
		{name: "another release seed on the card", spoil: importEdit(farmReleaseSeedPath, "SQLite format 3", "SQLite format 4"), want: refuseInternalError},
		{name: "a linked release seed", spoil: link(farmReleaseSeedPath), want: refuseInternalError},
		{name: "a linked release manifest", spoil: link(farmReleaseManifestPath), want: refuseInternalError},
		{name: "a linked release folder", spoil: link("/usr/share"), want: refuseInternalError},
		{name: "unreadable osi-server file", change: importEdit(importUCIServer, "'authoritative'", "'authoritative"), want: refuseInternalError},
		{name: "two cloud sections", change: importEdit(importUCIServer, "config cloud 'cloud'\n", "config cloud 'cloud'\n\nconfig cloud 'cloud'\n"), want: refuseInternalError},
	})
	t.Run("another owner", func(t *testing.T) {
		c := newImportCopyCard(t)
		c.seal()
		check := copyCheck{root: c.root, uid: uint32(os.Getuid()) + 1, gid: uint32(os.Getgid())}
		if err := check.run(context.Background()); err != refuseFileMismatch {
			t.Fatalf("error = %v, want file_mismatch", err)
		}
	})
	t.Run("radio.db with its counts", func(t *testing.T) {
		c := newImportCopyCard(t)
		importExec(t, c.path(importRadioPath), "CREATE TABLE frames(a); INSERT INTO frames VALUES(1)")
		importChmod(importRadioPath, 0o600)(c)
		c.seal()
		data := readFixture(t, c.path(importRadioPath))
		files := append(c.manifest["files"].([]any), map[string]any{"path": importRadioPath, "sha256": sha256Hex(data), "size": len(data)})
		slices.SortFunc(files, func(a, b any) int {
			return strings.Compare(a.(map[string]any)["path"].(string), b.(map[string]any)["path"].(string))
		})
		c.manifest["files"] = files
		for count, want := range map[int]string{1: "", 2: "manifest_invalid"} {
			c.manifest["rowCounts"].(map[string]any)["radio"] = map[string]any{"frames": count}
			c.save()
			if got := c.run(); got != want {
				t.Fatalf("radio count %d: code = %q, want %q", count, got, want)
			}
		}
	})
}

// On the host, root is only the card's writable overlay. The two release files
// are in the image below it, which OSI_EDGE_DATA_ROOT names.
func TestCheckCopyOverlayOnly(t *testing.T) {
	image := t.TempDir()
	farmBootStageRelease(t, image)
	c := newImportCopyCard(t)
	c.seal()
	if err := os.RemoveAll(c.path("/usr")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("OSI_EDGE_DATA_ROOT", image)
	if got := c.run(); got != "" {
		t.Fatalf("an overlay without /usr/share: code = %q, want a pass", got)
	}
	// The digests stay in force for the image, and a file on the card is
	// never skipped for the image's.
	seed := readFixture(t, filepath.Join(image, farmReleaseSeedPath))
	c.write(farmReleaseSeedPath, append(slices.Clone(seed), 0))
	if got := c.run(); got != string(refuseInternalError) {
		t.Fatalf("another seed on the card: code = %q", got)
	}
	if err := os.RemoveAll(c.path("/usr")); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{farmReleaseSeedPath, farmReleaseManifestPath} {
		name := filepath.Join(image, path)
		data := readFixture(t, name)
		writeFixture(t, name, append(slices.Clone(data), ' '))
		if got := c.run(); got != string(refuseInternalError) {
			t.Fatalf("another %s in the image: code = %q", path, got)
		}
		writeFixture(t, name, data)
	}
	if got := c.run(); got != "" {
		t.Fatalf("the restored image: code = %q, want a pass", got)
	}
	t.Setenv("OSI_EDGE_DATA_ROOT", t.TempDir())
	if got := c.run(); got != string(refuseInternalError) {
		t.Fatalf("no release files anywhere: code = %q", got)
	}
}

// Row 5: the same checker decides in check-copy. The states themselves are in
// TestUnsafeWaterPending and TestUnsafeWaterValves.
func TestCheckCopyUnsafeWater(t *testing.T) {
	strangerValve := "INSERT INTO device VALUES(x'" + importTestStranger + "','" + importWaterTestProfile + "1','Stranger');"
	except := func(eui string) func(*importCopyCard) {
		return importManifestEdit(func(m map[string]any) {
			e := importTestException()
			e["deviceEui"] = eui
			m["valveExceptions"] = []any{e}
		})
	}
	runImportCards(t, []importCardCase{
		{name: "queued valve frame", change: importChirpStackExec(importQueueSQL("q", importTestGen1)), want: refuseWaterPending},
		{name: "queued frame for a valve the farm does not know", change: importChirpStackExec(strangerValve + importQueueSQL("q", importTestStranger)), spoil: except(importTestStranger), want: refuseWaterPending},
		{name: "enabled schedule", change: importFarmExec("UPDATE valve_schedules SET enabled=1"), want: refuseWaterPending},
		{name: "a valve only ChirpStack knows", change: importChirpStackExec(strangerValve), want: refuseValveUncertain},
		{name: "a valve only ChirpStack knows on a renamed profile", change: importChirpStackExec("UPDATE device_profile SET name='Renamed';" + strangerValve), want: refuseValveUncertain},
		{name: "a valve that never answered", change: importFarmExec("DELETE FROM valve_schedule_pushes"), want: refuseValveUncertain},
		{name: "an approved exception passes", change: importChirpStackExec(strangerValve), spoil: except(importTestStranger)},
	})
}

// Row 7: every accepted region value, one at a time, and the control: the
// stock file whose inactive 2g4 section says ISM2400.
func TestCheckCopyRegion(t *testing.T) {
	concentrator := func(old, new string) func(*importCopyCard) { return importEdit(importUCIConcentrator, old, new) }
	sx1301 := "config sx1301\n    option model            'imst_ic880a'\n"
	region := func(statement string) importCardCase {
		return importCardCase{name: statement, change: importChirpStackExec(statement), want: refuseRegionUnsupported}
	}
	cases := []importCardCase{
		{name: "stock EU868 card with its inactive 2g4 section passes", change: func(c *importCopyCard) {
			if text := string(readFixture(c.t, c.path(importUCIConcentrator))); !strings.Contains(text, "config 2g4") || !strings.Contains(text, "'ISM2400'") {
				c.t.Fatal("the control has no 2g4 section")
			}
		}},
		{name: "SX1302 without a gateway_id passes", change: concentrator("'sx1301'", "'sx1302'")},
		{name: "chipset empty", change: concentrator("'sx1301'", "''"), want: refuseRegionUnsupported},
		{name: "chipset missing", change: concentrator("option chipset ", "option other "), want: refuseRegionUnsupported},
		{name: "chipset 2g4", change: concentrator("'sx1301'", "'2g4'"), want: refuseRegionUnsupported},
		{name: "chipset unknown", change: concentrator("'sx1301'", "'sx1303'"), want: refuseRegionUnsupported},
		{name: "no section for the chipset", change: concentrator("config sx1301", "config other"), want: refuseRegionUnsupported},
		{name: "two sections for the chipset", change: concentrator("config 2g4", "config sx1301"), want: refuseRegionUnsupported},
		{name: "region US915", change: concentrator(sx1301+"    option region           'EU868'", sx1301+"    option region           'US915'"), want: refuseRegionUnsupported},
		{name: "region in lower case", change: concentrator(sx1301+"    option region           'EU868'", sx1301+"    option region           'eu868'"), want: refuseRegionUnsupported},
		{name: "region removed", change: concentrator(sx1301+"    option region           'EU868'\n", sx1301), want: refuseRegionUnsupported},
		{name: "channel plan us915_0", change: concentrator("'eu868'", "'us915_0'"), want: refuseRegionUnsupported},
		{name: "channel plan removed", change: concentrator("    option channel_plan     'eu868'\n", ""), want: refuseRegionUnsupported},
		{name: "unreadable concentratord file", change: concentrator("'sx1301'", "'sx1301"), want: refuseRegionUnsupported},
		{name: "enabled region us915_0", change: importEdit(importUCIChirpStack, "eu868", "us915_0"), want: refuseRegionUnsupported},
		{name: "two enabled regions", change: importEdit(importUCIChirpStack, "list enabled_regions 'eu868'", "list enabled_regions 'eu868'\n\tlist enabled_regions 'us915_0'"), want: refuseRegionUnsupported},
		{name: "no enabled region", change: importEdit(importUCIChirpStack, "\tlist enabled_regions 'eu868'\n", ""), want: refuseRegionUnsupported},
		{name: "enabled region as an option", change: importEdit(importUCIChirpStack, "list enabled", "option enabled"), want: refuseRegionUnsupported},
		{name: "topic prefix us915_0", change: importEdit(importUCIForwarder, "eu868", "us915_0"), want: refuseRegionUnsupported},
		{name: "topic prefix removed", change: importEdit(importUCIForwarder, "\toption topic_prefix 'eu868'\n", ""), want: refuseRegionUnsupported},
		{name: "region_config_id eu868 passes", change: importChirpStackExec("UPDATE device_profile SET region_config_id='eu868'")},
		{name: "region_config_id empty passes", change: importChirpStackExec("UPDATE device_profile SET region_config_id=''")},
		region("UPDATE device_profile SET region='US915' WHERE name='OSI LSN50'"),
		region("UPDATE device_profile SET region='' WHERE name='OSI LSN50'"),
		region("UPDATE device_profile SET region_config_id='us915_0' WHERE name='OSI LSN50'"),
		region("INSERT INTO device_profile VALUES('foreign','Not from OSI','US915',NULL)"),
		region("INSERT INTO device_profile VALUES('foreign','Not from OSI','EU868','us915_0')"),
	}
	runImportCards(t, cases)
}

// Row 15 and the gateway EUI: who counts as linked, and which identities agree.
func TestCheckCopyIdentity(t *testing.T) {
	noRow := "DELETE FROM installation_identity;"
	never := noRow + "DELETE FROM sync_link_state;"
	unlinked := "UPDATE sync_link_state SET linked=0,server_url=NULL,cloud_user_id=NULL,gateway_device_eui=NULL;"
	null := importManifestEdit(func(m map[string]any) { m["installationUuid"] = nil })
	command := func(id, originator string) string {
		return "INSERT INTO applied_commands(command_id,device_eui,command_type,applied_at,result,originator) VALUES('" + id + "','" + importTestGen1 + "','OPEN_FOR_DURATION','2026-12-20','APPLIED'," + originator + ");"
	}
	const localID = "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"
	otherUUID := "99999999-2222-4333-8444-555555555555"
	runImportCards(t, []importCardCase{
		{name: "never linked passes with null", change: importFarmExec(never), spoil: null},
		{name: "never linked with a bare link row passes", change: importFarmExec(never + "INSERT INTO sync_link_state(peer_node,linked,updated_at) VALUES('cloud',0,'2026-01-01')"), spoil: null},
		{name: "never linked with local openings passes", change: importFarmExec(never + command(localID, "'edge'") + command("close:"+localID, "'0123456789abcdef0123456789abcdef'")), spoil: null},
		{name: "never linked, but the manifest names a UUID", change: importFarmExec(never), want: refuseUUIDMissing},
		{name: "linked without its row", change: importFarmExec(noRow), want: refuseUUIDMissing},
		{name: "linked without its row, manifest null", change: importFarmExec(noRow), spoil: null, want: refuseUUIDMissing},
		{name: "once linked: link row keeps the UUID", change: importFarmExec(noRow + unlinked), spoil: null, want: refuseUUIDMissing},
		{name: "once linked: user link time", change: importFarmExec(never + "UPDATE users SET server_linked_at='2026-01-01'"), spoil: null, want: refuseUUIDMissing},
		{name: "once linked: user sign-in mode", change: importFarmExec(never + "UPDATE users SET auth_mode='server'"), spoil: null, want: refuseUUIDMissing},
		{name: "once linked: cloud command", change: importFarmExec(never + command("4711", "'cloud'")), spoil: null, want: refuseUUIDMissing},
		{name: "once linked: cloud command stored as edge", change: importFarmExec(never + command("4711", "'edge'")), spoil: null, want: refuseUUIDMissing},
		{name: "once linked: queued acknowledgement", change: importFarmExec(never + "INSERT INTO command_ack_outbox(command_id,payload_json,created_at) VALUES('4711','{}','2026-01-01')"), spoil: null, want: refuseUUIDMissing},
		{name: "once linked: delivered event", change: importFarmExec(never + "UPDATE sync_outbox SET delivered_at='2026-01-01' WHERE rowid=(SELECT MIN(rowid) FROM sync_outbox)"), spoil: null, want: refuseUUIDMissing},
		{name: "unlinked farm keeps its UUID", change: importFarmExec(unlinked)},
		{name: "a stored UUID with a null manifest", spoil: null, want: refuseUUIDMismatch},
		{name: "another UUID in the manifest", spoil: importManifestEdit(func(m map[string]any) { m["installationUuid"] = otherUUID }), want: refuseUUIDMismatch},
		{name: "another UUID in the link state", change: importFarmExec("UPDATE sync_link_state SET installation_uuid='" + otherUUID + "'"), want: refuseUUIDMismatch},
		{name: "recovery active", change: importFarmExec("UPDATE installation_identity SET recovery_state='RESTORING',recovery_operation_uuid='x'"), want: refuseRecoveryActive},
		{name: "recovery before the UUID", change: importFarmExec("UPDATE installation_identity SET recovery_state='BLOCKED',recovery_operation_uuid='x',installation_uuid='" + otherUUID + "'"), want: refuseRecoveryActive},

		{name: "another EUI in the installation row", change: importFarmExec("UPDATE installation_identity SET current_gateway_device_eui='0016C001F1000002'"), want: refuseEUIMismatch},
		{name: "no EUI in the installation row", change: importFarmExec("UPDATE installation_identity SET current_gateway_device_eui=NULL"), want: refuseEUIMismatch},
		{name: "another EUI in the link state", change: importFarmExec("UPDATE sync_link_state SET gateway_device_eui='0016C001F1000002'"), want: refuseEUIMismatch},
		{name: "another EUI in an unlinked state passes", change: importFarmExec("UPDATE sync_link_state SET linked=0,gateway_device_eui='0016C001F1000002'")},
		{name: "another EUI in UCI", change: importEdit(importUCIServer, importTestGateway, "0016C001F1000002"), want: refuseEUIMismatch},
		{name: "no EUI in UCI", change: importEdit(importUCIServer, "\toption device_eui '"+importTestGateway+"'\n", ""), want: refuseEUIMismatch},
		{name: "a provisional EUI in UCI", change: importEdit(importUCIServer, "authoritative", "provisional"), want: refuseEUIMismatch},
		{name: "another EUI in the active section", change: importEdit(importUCIConcentrator, importTestGateway, "0016C001F1000002"), want: refuseEUIMismatch},
		{name: "an SX1301 without an EUI", change: importEdit(importUCIConcentrator, "    option gateway_id       '"+importTestGateway+"'\n", ""), want: refuseEUIMismatch},
		{name: "another EUI in the manifest", spoil: importManifestEdit(func(m map[string]any) { m["gatewayEui"] = "0016C001F1000002" }), want: refuseEUIMismatch},
	})
}
