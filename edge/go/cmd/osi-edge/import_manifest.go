package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"golang.org/x/sys/unix"

	"osi-edge/internal/farmboot"
	"osi-edge/internal/jsvalue"
	"osi-edge/internal/store"
)

// The card import contract of item 14 (DESIGN.md section 10): the refusal
// codes, the strict readers of the manifest and of confirmed.json, and the
// read-only check of an imported copy that `osi-edge provision check-copy`
// runs on the host and at the first boot. Nothing here writes a file.

// importRefusal is one fixed refusal code. It is an error, so a check returns
// the code itself and no other text can reach an OSI_IMPORT line.
type importRefusal string

func (r importRefusal) Error() string { return "import refused: " + string(r) }

// ImportRefusalCode lets another package's refusal error carry a code too:
// importRefusalFor accepts any error with this method.
func (r importRefusal) ImportRefusalCode() string { return string(r) }

// The closed list of DESIGN.md 10.4. A new code needs a change to that table.
const (
	refuseSourceDirty           importRefusal = "source_dirty"
	refuseSourceChanged         importRefusal = "source_changed"
	refuseSourceReleaseMismatch importRefusal = "source_release_mismatch"
	refuseFilesystemUnsupported importRefusal = "filesystem_unsupported"
	refuseNetworkUnsupported    importRefusal = "network_unsupported"
	refuseSpaceInsufficient     importRefusal = "space_insufficient"
	refuseWriteVerifyFailed     importRefusal = "write_verify_failed"
	refuseCopyIncomplete        importRefusal = "copy_incomplete"
	refuseIDsMissing            importRefusal = "ids_missing"
	refuseTenantMismatch        importRefusal = "tenant_mismatch"
	refuseClassCPresent         importRefusal = "class_c_present"
	refuseProfileUnsafe         importRefusal = "profile_unsafe"
	refuseRegionUnsupported     importRefusal = "region_unsupported"
	refuseLoraCloud             importRefusal = "loracloud_unacknowledged"
	refuseManifestInvalid       importRefusal = "manifest_invalid"
	refuseFileMismatch          importRefusal = "file_mismatch"
	refuseSchemaMismatch        importRefusal = "schema_mismatch"
	refuseIntegrityFailed       importRefusal = "integrity_failed"
	refuseUUIDMissing           importRefusal = "uuid_missing"
	refuseUUIDMismatch          importRefusal = "uuid_mismatch"
	refuseRecoveryActive        importRefusal = "recovery_active"
	refuseEUIMismatch           importRefusal = "eui_mismatch"
	refuseWaterPending          importRefusal = "water_pending"
	refuseValveUncertain        importRefusal = "valve_uncertain"
	refuseExceptionUnapproved   importRefusal = "exception_unapproved"
	refuseHoldStateInvalid      importRefusal = "hold_state_invalid"
	refuseStageAInterrupted     importRefusal = "stage_a_interrupted"
	refuseBoardMismatch         importRefusal = "board_mismatch"
	refuseAPISecretMissing      importRefusal = "api_secret_missing"
	refuseMigrationFailed       importRefusal = "migration_failed"
	refuseKeyChangeFailed       importRefusal = "key_change_failed"
	refuseClockUntrusted        importRefusal = "clock_untrusted"
	refuseInternalError         importRefusal = "internal_error"
)

// importSource is a set of the places a code may come from.
type importSource uint8

const (
	fromHost importSource = 1 << iota
	fromCheck
	fromBoot
	fromConfirm
)

// importRefusalSources is the "From" column of DESIGN.md 10.4.
var importRefusalSources = map[importRefusal]importSource{
	refuseSourceDirty:           fromHost,
	refuseSourceChanged:         fromHost,
	refuseSourceReleaseMismatch: fromHost,
	refuseFilesystemUnsupported: fromHost,
	refuseNetworkUnsupported:    fromHost,
	refuseSpaceInsufficient:     fromHost,
	refuseWriteVerifyFailed:     fromHost,
	refuseCopyIncomplete:        fromHost,
	refuseIDsMissing:            fromHost | fromBoot,
	refuseTenantMismatch:        fromHost | fromBoot,
	refuseClassCPresent:         fromHost,
	refuseProfileUnsafe:         fromHost,
	refuseRegionUnsupported:     fromHost | fromCheck,
	refuseLoraCloud:             fromHost | fromBoot,
	refuseManifestInvalid:       fromCheck,
	refuseFileMismatch:          fromCheck,
	refuseSchemaMismatch:        fromHost | fromCheck,
	refuseIntegrityFailed:       fromHost | fromCheck,
	refuseUUIDMissing:           fromHost | fromCheck,
	refuseUUIDMismatch:          fromHost | fromCheck,
	refuseRecoveryActive:        fromHost | fromCheck,
	refuseEUIMismatch:           fromHost | fromCheck | fromBoot,
	refuseWaterPending:          fromHost | fromCheck | fromConfirm,
	refuseValveUncertain:        fromHost | fromCheck | fromConfirm,
	refuseExceptionUnapproved:   fromCheck | fromConfirm,
	refuseHoldStateInvalid:      fromCheck | fromBoot,
	refuseStageAInterrupted:     fromBoot,
	refuseBoardMismatch:         fromBoot,
	refuseAPISecretMissing:      fromBoot,
	refuseMigrationFailed:       fromBoot,
	refuseKeyChangeFailed:       fromBoot,
	refuseClockUntrusted:        fromConfirm,
	refuseInternalError:         fromHost | fromCheck | fromBoot | fromConfirm,
}

// isBootRefusalCode reports whether code may come from stage A.
func isBootRefusalCode(code string) bool {
	return importRefusalSources[importRefusal(code)]&fromBoot != 0
}

// importRefusalFor is the code err stands for when source prints it: that of
// the first error in its chain that names one. Any error without a code of
// that source is internal_error.
func importRefusalFor(err error, source importSource) importRefusal {
	var coded interface{ ImportRefusalCode() string }
	if errors.As(err, &coded) {
		if r := importRefusal(coded.ImportRefusalCode()); importRefusalSources[r]&source != 0 {
			return r
		}
	}
	return refuseInternalError
}

// The fixed output lines of DESIGN.md 10.3. None carries an ID, an EUI, a
// path, a name or a secret.
const (
	importLineCheckCopyOK = "OSI_IMPORT CHECK_COPY OK"
	importLineStageAOK    = "OSI_IMPORT STAGE_A OK"
	importLineHeld        = "OSI_IMPORT HELD"
	importLineConfirmed   = "OSI_IMPORT CONFIRMED"
	importLineRefused     = "OSI_IMPORT REFUSED "
)

func printImportRefusal(out io.Writer, err error, source importSource) {
	fmt.Fprintln(out, importLineRefused+string(importRefusalFor(err, source)))
}

// The files of DESIGN.md 10.1.
const (
	importHoldPath         = "/etc/osi-import.hold"
	importRecoveryHoldPath = "/data/db/farming.db.osi-recovery"
	importDir              = "/data/osi-import"
	importManifestReady    = importDir + "/manifest"
	importManifestChecked  = importDir + "/manifest.checked"
	importManifestStarted  = importDir + "/manifest.started"
	importOldChirpStack    = importDir + "/chirpstack-0.9.sqlite"
	importSettingsPath     = importDir + "/settings"
	importConfirmedPath    = importDir + "/confirmed.json"

	importFarmPath        = "/data/db/farming.db"
	importRadioPath       = "/data/db/radio.db"
	importChirpStackPath  = "/srv/chirpstack/chirpstack.sqlite"
	importUCIChirpStack   = "/etc/config/chirpstack"
	importUCIConcentrator = "/etc/config/chirpstack-concentratord"
	importUCIForwarder    = "/etc/config/chirpstack-mqtt-forwarder"
	importUCIServer       = "/etc/config/osi-server"
)

// importStateIs reports whether root is in the state that both holds and one
// manifest name make: ready for importManifestReady, started for
// importManifestStarted. Another manifest name, a confirmed.json, a missing
// hold, a link on the way or a path that cannot be read is another state.
func importStateIs(root, manifest string) bool {
	present := func(path string) (exists, regular bool) {
		_, err := importLstat(root, path, unix.S_IFREG)
		return !errors.Is(err, fs.ErrNotExist), err == nil
	}
	for _, path := range []string{importHoldPath, importRecoveryHoldPath, manifest} {
		if _, regular := present(path); !regular {
			return false
		}
	}
	for _, path := range []string{importManifestReady, importManifestChecked, importManifestStarted, importConfirmedPath} {
		if exists, _ := present(path); exists && path != manifest {
			return false
		}
	}
	return true
}

// ---- strict JSON

const importJSONMax = 1 << 20

var errImportJSON = errors.New("import json: refused")

// strictJSONObject parses one JSON object: valid UTF-8 without a byte-order
// mark, at most 1 MiB, nothing after the object, and no key twice at any
// level. encoding/json alone would keep the last of two keys and match keys
// without regard to case, so the callers check the exact key sets themselves.
func strictJSONObject(data []byte) (map[string]any, error) {
	// json.Valid refuses a byte-order mark and trailing data, and bounds the
	// nesting depth before the recursion below.
	if len(data) > importJSONMax || !utf8.Valid(data) || !json.Valid(data) {
		return nil, errImportJSON
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	value, err := strictJSONValue(dec)
	if err != nil {
		return nil, err
	}
	object, ok := value.(map[string]any)
	if !ok {
		return nil, errImportJSON
	}
	return object, nil
}

func strictJSONValue(dec *json.Decoder) (any, error) {
	token, err := dec.Token()
	if err != nil {
		return nil, errImportJSON
	}
	switch token {
	case json.Delim('{'):
		object := map[string]any{}
		for dec.More() {
			key, err := dec.Token()
			if err != nil {
				return nil, errImportJSON
			}
			name, ok := key.(string)
			if _, twice := object[name]; twice || !ok {
				return nil, errImportJSON
			}
			if object[name], err = strictJSONValue(dec); err != nil {
				return nil, err
			}
		}
		_, err = dec.Token()
		return object, err
	case json.Delim('['):
		list := []any{}
		for dec.More() {
			item, err := strictJSONValue(dec)
			if err != nil {
				return nil, err
			}
			list = append(list, item)
		}
		_, err = dec.Token()
		return list, err
	}
	return token, nil
}

// importObject returns v as an object with exactly the named keys.
func importObject(v any, keys ...string) (map[string]any, bool) {
	object, ok := v.(map[string]any)
	if !ok || len(object) != len(keys) {
		return nil, false
	}
	for _, key := range keys {
		if _, ok := object[key]; !ok {
			return nil, false
		}
	}
	return object, true
}

func importMatch(v any, re *regexp.Regexp) (string, bool) {
	s, ok := v.(string)
	return s, ok && re.MatchString(s)
}

// importCount accepts a JSON integer of 0 or more, written without a sign,
// fraction or exponent.
func importCount(v any) (int64, bool) {
	number, ok := v.(json.Number)
	if !ok || strings.HasPrefix(number.String(), "-") {
		return 0, false
	}
	n, err := strconv.ParseInt(number.String(), 10, 64)
	return n, err == nil
}

func importTime(v any, re *regexp.Regexp) (time.Time, bool) {
	s, ok := importMatch(v, re)
	if !ok {
		return time.Time{}, false
	}
	at, err := time.Parse(time.RFC3339Nano, s)
	return at, err == nil
}

func hasControl(s string) bool { return strings.ContainsFunc(s, unicode.IsControl) }

var (
	importTimeRE   = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(\.\d{1,9})?Z$`)
	importUUID4RE  = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)
	importUUIDRE   = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	importEUIRE    = regexp.MustCompile(`^[0-9A-F]{16}$`)
	importSHA256RE = regexp.MustCompile(`^[0-9a-f]{64}$`)
	importCommitRE = regexp.MustCompile(`^[0-9a-f]{40}$`)
	importMACRE    = regexp.MustCompile(`^[0-9A-F]{6}$`)
)

// ---- the manifest

type importManifest struct {
	CreatedAt             time.Time
	InstallationUUID      string // empty for null: a farm proven never linked
	GatewayEUI            string
	SourceImageSHA256     string
	SourceRelease         string
	BoardMACSuffix        string
	BoardSource           string
	Files                 []importFile
	FarmRows              map[string]int64
	RadioRows             map[string]int64 // nil for null: no radio.db
	ChirpStackRows        map[string]int64
	LoraCloudAcknowledged []string
	ValveExceptions       []importValveException
}

type importFile struct {
	Path   string
	SHA256 string
	Size   int64
}

const importWaterShut = "water_shut"

// importValveException is one recorded water isolation (DESIGN.md 3.3). An
// empty ApprovedBy is an exception nobody approved.
type importValveException struct {
	DeviceEUI  string `json:"deviceEui"`
	Kind       string `json:"kind"`
	RecordedBy string `json:"recordedBy"`
	ApprovedBy string `json:"approvedBy"`
	RecordedAt string `json:"recordedAt"`
}

// parseImportManifest reads the manifest by every rule of DESIGN.md 10.2. It
// returns refuseManifestInvalid for any violation, and
// refuseExceptionUnapproved when an empty approvedBy is the only one.
func parseImportManifest(data []byte) (importManifest, error) {
	var m importManifest
	invalid := func() (importManifest, error) { return importManifest{}, refuseManifestInvalid }
	raw, err := strictJSONObject(data)
	if err != nil {
		return invalid()
	}
	top, ok := importObject(raw, "createdAt", "installationUuid", "gatewayEui", "sourceImageSha256", "sourceRelease",
		"boardFact", "files", "rowCounts", "loraCloudAcknowledged", "valveExceptions")
	if !ok {
		return invalid()
	}
	if m.CreatedAt, ok = importTime(top["createdAt"], importTimeRE); !ok {
		return invalid()
	}
	if top["installationUuid"] != nil {
		if m.InstallationUUID, ok = importMatch(top["installationUuid"], importUUID4RE); !ok {
			return invalid()
		}
	}
	if m.GatewayEUI, ok = importMatch(top["gatewayEui"], importEUIRE); !ok {
		return invalid()
	}
	if m.SourceImageSHA256, ok = importMatch(top["sourceImageSha256"], importSHA256RE); !ok {
		return invalid()
	}
	if m.SourceRelease, ok = importMatch(top["sourceRelease"], importCommitRE); !ok {
		return invalid()
	}
	board, ok := importObject(top["boardFact"], "macSuffix", "source")
	if !ok {
		return invalid()
	}
	if m.BoardMACSuffix, ok = importMatch(board["macSuffix"], importMACRE); !ok {
		return invalid()
	}
	m.BoardSource, _ = board["source"].(string)
	if !slices.Contains([]string{"hostname", "access_point", "operator"}, m.BoardSource) {
		return invalid()
	}
	if importEUIProvisional(m.GatewayEUI, m.BoardMACSuffix) {
		return invalid()
	}
	if m.Files, ok = importFiles(top["files"]); !ok {
		return invalid()
	}
	rows, ok := importObject(top["rowCounts"], "farm", "radio", "chirpstack")
	if !ok {
		return invalid()
	}
	if m.FarmRows, ok = importRowCounts(rows["farm"]); !ok {
		return invalid()
	}
	if m.ChirpStackRows, ok = importRowCounts(rows["chirpstack"]); !ok {
		return invalid()
	}
	if rows["radio"] != nil {
		if m.RadioRows, ok = importRowCounts(rows["radio"]); !ok {
			return invalid()
		}
	}
	apps, ok := top["loraCloudAcknowledged"].([]any)
	if !ok {
		return invalid()
	}
	for _, v := range apps {
		app, ok := importMatch(v, importUUIDRE)
		if n := len(m.LoraCloudAcknowledged); !ok || n > 0 && app <= m.LoraCloudAcknowledged[n-1] {
			return invalid()
		}
		m.LoraCloudAcknowledged = append(m.LoraCloudAcknowledged, app)
	}
	exceptions, ok := top["valveExceptions"].([]any)
	if !ok {
		return invalid()
	}
	seen, unapproved := map[string]bool{}, false
	for _, v := range exceptions {
		e, ok := importException(v, m.CreatedAt)
		if !ok || seen[e.DeviceEUI] {
			return invalid()
		}
		seen[e.DeviceEUI] = true
		unapproved = unapproved || e.ApprovedBy == ""
		m.ValveExceptions = append(m.ValveExceptions, e)
	}
	if unapproved {
		return importManifest{}, refuseExceptionUnapproved
	}
	return m, nil
}

// importEUIProvisional reports an EUI that identifies no concentrator: the
// stock placeholder, an all-zero or all-one value, or the EUI the identity
// helper derives from this board's own MAC (MAC, FFFE, MAC) when no
// concentrator answered.
func importEUIProvisional(eui, macSuffix string) bool {
	switch eui {
	case "0101010101010101", "0000000000000000", "FFFFFFFFFFFFFFFF":
		return true
	}
	return eui[6:] == "FFFE"+macSuffix
}

func importFiles(v any) ([]importFile, bool) {
	list, _ := v.([]any)
	files := make([]importFile, 0, len(list))
	for _, item := range list {
		object, ok := importObject(item, "path", "sha256", "size")
		if !ok {
			return nil, false
		}
		var f importFile
		f.Path, ok = object["path"].(string)
		// filepath.Clean changes a path with a "." or ".." part, a "//" or a
		// trailing slash.
		if !ok || !strings.HasPrefix(f.Path, "/") || f.Path == "/" || filepath.Clean(f.Path) != f.Path || hasControl(f.Path) {
			return nil, false
		}
		if n := len(files); n > 0 && f.Path <= files[n-1].Path {
			return nil, false
		}
		if f.SHA256, ok = importMatch(object["sha256"], importSHA256RE); !ok {
			return nil, false
		}
		if f.Size, ok = importCount(object["size"]); !ok {
			return nil, false
		}
		files = append(files, f)
	}
	return files, len(files) > 0
}

func importRowCounts(v any) (map[string]int64, bool) {
	object, ok := v.(map[string]any)
	if !ok {
		return nil, false
	}
	counts := make(map[string]int64, len(object))
	for table, raw := range object {
		if counts[table], ok = importCount(raw); !ok {
			return nil, false
		}
	}
	return counts, true
}

func importException(v any, createdAt time.Time) (e importValveException, ok bool) {
	object, ok := importObject(v, "deviceEui", "kind", "recordedBy", "approvedBy", "recordedAt")
	if !ok {
		return e, false
	}
	if e.DeviceEUI, ok = importMatch(object["deviceEui"], importEUIRE); !ok {
		return e, false
	}
	if e.Kind, ok = object["kind"].(string); !ok || e.Kind != importWaterShut {
		return e, false
	}
	if e.RecordedBy, ok = object["recordedBy"].(string); !ok || strings.TrimSpace(e.RecordedBy) == "" {
		return e, false
	}
	// Empty means that nobody approved it, which has its own code. Only spaces
	// is no name and no such statement either.
	if e.ApprovedBy, ok = object["approvedBy"].(string); !ok || e.ApprovedBy != "" && strings.TrimSpace(e.ApprovedBy) == "" {
		return e, false
	}
	for _, name := range []string{e.RecordedBy, e.ApprovedBy} {
		if utf8.RuneCountInString(name) > 80 || hasControl(name) {
			return e, false
		}
	}
	at, ok := importTime(object["recordedAt"], importTimeRE)
	if !ok || at.After(createdAt) {
		return e, false
	}
	e.RecordedAt = object["recordedAt"].(string)
	return e, true
}

var errImportKind = errors.New("import file: a link or another kind of file")

// importLstat returns the status of a file of one kind below root, with real
// directories above it. A link anywhere below root could name a file of the
// host, so each part is checked before anything is read through it.
func importLstat(root, path string, kind uint32) (unix.Stat_t, error) {
	var st unix.Stat_t
	parts := strings.Split(strings.TrimPrefix(path, "/"), "/")
	for i := range parts {
		if err := unix.Lstat(filepath.Join(root, filepath.Join(parts[:i+1]...)), &st); err != nil {
			return st, err
		}
		want := uint32(unix.S_IFDIR)
		if i == len(parts)-1 {
			want = kind
		}
		if uint32(st.Mode)&unix.S_IFMT != want {
			return st, errImportKind
		}
	}
	return st, nil
}

// readImportFile reads a regular file of at most 1 MiB below root. A larger
// one is errImportJSON: the manifest and confirmed.json have that limit, and
// no other file read here comes near it.
func readImportFile(root, path string) ([]byte, error) {
	st, err := importLstat(root, path, unix.S_IFREG)
	if err != nil {
		return nil, err
	}
	if st.Size > importJSONMax {
		return nil, errImportJSON
	}
	return os.ReadFile(filepath.Join(root, path))
}

// ---- UCI files, read without the uci binary

type uciSection struct {
	kind, name string
	options    map[string]string
	lists      map[string][]string
}

var errImportUCI = errors.New("import uci: refused")

// parseUCI reads a committed UCI file the way libuci's file.c does: words with
// single quotes, double quotes and backslashes, "#" comments, and ";" or a line
// end after a statement. It refuses what uci itself never writes, such as an
// option given twice, so a value can have only one reading.
func parseUCI(data []byte) ([]uciSection, error) {
	if !utf8.Valid(data) || bytes.IndexByte(data, 0) >= 0 {
		return nil, errImportUCI
	}
	statements, err := uciStatements(string(data))
	if err != nil {
		return nil, err
	}
	var sections []uciSection
	for _, words := range statements {
		switch {
		case words[0] == "package" && len(words) == 2 && len(sections) == 0:
		case words[0] == "config" && (len(words) == 2 || len(words) == 3):
			section := uciSection{kind: words[1], options: map[string]string{}, lists: map[string][]string{}}
			if len(words) == 3 {
				section.name = words[2]
			}
			sections = append(sections, section)
		case (words[0] == "option" || words[0] == "list") && len(words) == 3 && len(sections) > 0:
			section, name := sections[len(sections)-1], words[1]
			_, option := section.options[name]
			_, list := section.lists[name]
			if option || list && words[0] == "option" {
				return nil, errImportUCI
			}
			if words[0] == "option" {
				section.options[name] = words[2]
			} else {
				section.lists[name] = append(section.lists[name], words[2])
			}
		default:
			return nil, errImportUCI
		}
	}
	return sections, nil
}

func uciStatements(text string) ([][]string, error) {
	var statements [][]string
	var words []string
	var word strings.Builder
	inWord := false
	endWord := func() {
		if inWord {
			words = append(words, word.String())
			word.Reset()
			inWord = false
		}
	}
	endStatement := func() {
		endWord()
		if len(words) > 0 {
			statements = append(statements, words)
			words = nil
		}
	}
	for i := 0; i < len(text); i++ {
		switch c := text[i]; c {
		case '\n', ';':
			endStatement()
		case ' ', '\t', '\r', '\v', '\f':
			endWord()
		case '#':
			for i+1 < len(text) && text[i+1] != '\n' {
				i++
			}
			endWord()
		case '\\':
			i++
			if i == len(text) {
				return nil, errImportUCI
			}
			if text[i] != '\n' { // an escaped line end continues the line
				word.WriteByte(text[i])
				inWord = true
			}
		case '\'', '"':
			inWord = true
			for i++; ; i++ {
				if i >= len(text) {
					return nil, errImportUCI
				}
				if text[i] == c {
					break
				}
				if c == '"' && text[i] == '\\' {
					i++
					if i == len(text) {
						return nil, errImportUCI
					}
					if text[i] == '\n' {
						continue
					}
				}
				word.WriteByte(text[i])
			}
		default:
			word.WriteByte(c)
			inWord = true
		}
	}
	endStatement()
	return statements, nil
}

// readUCI reads one UCI file under root.
func readUCI(root, path string) ([]uciSection, error) {
	data, err := readImportFile(root, path)
	if err != nil {
		return nil, err
	}
	return parseUCI(data)
}

// oneUCISection returns the only section of a type. The init scripts apply
// every section of a type in turn, so two of them have no single value.
func oneUCISection(sections []uciSection, kind string) (uciSection, bool) {
	var found uciSection
	n := 0
	for _, section := range sections {
		if section.kind == kind {
			found = section
			n++
		}
	}
	return found, n == 1
}

// importCloudSection is osi-server.cloud. A file without it has no values. A
// file that cannot be read, or that has the section twice, is an error.
func importCloudSection(root string) (uciSection, error) {
	sections, err := readUCI(root, importUCIServer)
	if err != nil {
		return uciSection{}, err
	}
	var cloud uciSection
	found := false
	for _, section := range sections {
		if section.name != "cloud" {
			continue
		}
		if found {
			return uciSection{}, errImportUCI
		}
		cloud, found = section, true
	}
	return cloud, nil
}

// activeConcentrator returns the chipset and its section. Only that section
// counts: the stock file always holds an inactive 2g4 section with ISM2400.
func activeConcentrator(root string) (string, uciSection, bool) {
	sections, err := readUCI(root, importUCIConcentrator)
	if err != nil {
		return "", uciSection{}, false
	}
	global, ok := oneUCISection(sections, "global")
	chipset := global.options["chipset"]
	if !ok || chipset != "sx1301" && chipset != "sx1302" {
		return "", uciSection{}, false
	}
	active, ok := oneUCISection(sections, chipset)
	return chipset, active, ok
}

// ---- check-copy

// copyCheck checks the copy under root. uid and gid are the owner the card
// must have; the command always asks for root, and only tests ask for another.
type copyCheck struct {
	root     string
	uid, gid uint32
}

// runProvisionCheckCopy is `osi-edge provision check-copy <root>`. It writes
// nothing below root and prints exactly one fixed line.
func runProvisionCheckCopy(ctx context.Context, out io.Writer, root string) int {
	return copyCheck{root: root}.print(ctx, out)
}

func (c copyCheck) print(ctx context.Context, out io.Writer) int {
	if err := c.run(ctx); err != nil {
		printImportRefusal(out, err, fromCheck)
		return 1
	}
	fmt.Fprintln(out, importLineCheckCopyOK)
	return 0
}

// run returns the first refusal, or nil.
func (c copyCheck) run(ctx context.Context) error {
	if !importStateIs(c.root, importManifestReady) {
		return refuseHoldStateInvalid
	}
	data, err := readImportFile(c.root, importManifestReady)
	if errors.Is(err, errImportJSON) {
		return refuseManifestInvalid
	}
	if err != nil {
		return err
	}
	m, err := parseImportManifest(data)
	if err != nil {
		return err
	}
	if err := c.files(ctx, m); err != nil {
		return err
	}
	return c.databases(ctx, m)
}

func (c copyCheck) path(name string) string { return filepath.Join(c.root, name) }

// importRequired are the files check-copy itself reads, and the unmigrated
// ChirpStack copy that stage A trusts after the manifest is spent. They must
// be listed, so that their hashes are checked before anything trusts them.
var importRequired = []string{importFarmPath, importChirpStackPath, importOldChirpStack, importUCIChirpStack, importUCIConcentrator, importUCIForwarder, importUCIServer}

// The owner and mode rules of DESIGN.md 4.6 and 10.1.
var (
	importDatabases = []string{importFarmPath, importRadioPath, importChirpStackPath, importOldChirpStack}
	importSecrets   = []string{
		importHoldPath, importRecoveryHoldPath, importManifestReady, importOldChirpStack, importSettingsPath,
		provisionTargetPath, "/srv/node-red/flows_cred.json",
		"/data/db/osi_auth_token_secret", "/data/db/osi_session_refresh_v1",
	}
)

func (c copyCheck) files(ctx context.Context, m importManifest) error {
	listed := map[string]bool{}
	for _, file := range m.Files {
		listed[file.Path] = true
	}
	for _, path := range importRequired {
		if !listed[path] {
			return refuseFileMismatch
		}
	}
	for _, file := range m.Files {
		if err := ctx.Err(); err != nil {
			return err
		}
		st, err := c.lstat(file.Path, unix.S_IFREG)
		if err != nil {
			return err
		}
		if st.Size != file.Size {
			return refuseFileMismatch
		}
		sum, err := fileSHA256(c.path(file.Path))
		if err != nil {
			return err
		}
		if sum != file.SHA256 {
			return refuseFileMismatch
		}
	}
	if err := c.unlisted(listed); err != nil {
		return err
	}
	return c.modes()
}

// lstat is importLstat for a file the card must have: an absent one, a link or
// another kind is file_mismatch.
func (c copyCheck) lstat(path string, kind uint32) (unix.Stat_t, error) {
	st, err := importLstat(c.root, path, kind)
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, errImportKind) {
		return st, refuseFileMismatch
	}
	return st, err
}

// unlisted refuses any file under /data/osi-import that is neither in the
// manifest nor named in DESIGN.md 10.1.
func (c copyCheck) unlisted(listed map[string]bool) error {
	return filepath.WalkDir(c.path(importDir), func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		relative, err := filepath.Rel(c.path("/"), path)
		if err != nil {
			return err
		}
		switch name := "/" + relative; {
		case listed[name], name == importManifestReady, name == importSettingsPath:
			return nil
		}
		return refuseFileMismatch
	})
}

func (c copyCheck) modes() error {
	for _, path := range importDatabases {
		st, err := c.lstatIfPresent(path, unix.S_IFREG)
		if err != nil {
			return err
		}
		if st == nil {
			continue
		}
		dir, err := c.lstat(filepath.Dir(path), unix.S_IFDIR)
		if err != nil {
			return err
		}
		if st.Uid != c.uid || dir.Uid != c.uid || (st.Mode|dir.Mode)&0o022 != 0 {
			return refuseFileMismatch
		}
	}
	for _, path := range importSecrets {
		st, err := c.lstatIfPresent(path, unix.S_IFREG)
		if err != nil {
			return err
		}
		if st != nil && (st.Uid != c.uid || st.Gid != c.gid || st.Mode&0o7777 != 0o600) {
			return refuseFileMismatch
		}
	}
	st, err := c.lstat(filepath.Dir(provisionTargetPath), unix.S_IFDIR)
	if err != nil {
		return err
	}
	if st.Uid != c.uid || st.Mode&0o7777 != 0o700 {
		return refuseFileMismatch
	}
	return nil
}

func (c copyCheck) lstatIfPresent(path string, kind uint32) (*unix.Stat_t, error) {
	if farmBootAbsent(c.path(path)) {
		return nil, nil
	}
	st, err := c.lstat(path, kind)
	return &st, err
}

// databases checks both databases and the configuration that belongs to them.
// Each is read in one read-only transaction on a standalone DELETE-mode file;
// a journal beside it refuses, so no committed row can be hidden.
func (c copyCheck) databases(ctx context.Context, m importManifest) error {
	ref, err := c.reference(ctx)
	if err != nil {
		return err
	}
	farmPath := c.path(importFarmPath)
	if err := farmboot.PreflightImportedCopy(ctx, farmPath, ref); err != nil {
		return copyDatabaseRefusal(err)
	}
	cloud, err := importCloudSection(c.root)
	if err != nil {
		return err
	}
	return copyDatabaseRefusal(store.WithReadOnlySnapshot(ctx, farmPath, func(ctx context.Context, farm *sql.Tx) error {
		damaged := false
		if err := importEach(ctx, farm, "PRAGMA foreign_key_check", func(*sql.Rows) error { damaged = true; return nil }); err != nil {
			return err
		}
		if damaged {
			return refuseIntegrityFailed
		}
		if err := importRowsMatch(ctx, farm, m.FarmRows); err != nil {
			return err
		}
		if err := c.radio(ctx, m); err != nil {
			return err
		}
		if err := c.identity(ctx, farm, m, cloud); err != nil {
			return err
		}
		if err := c.region(); err != nil {
			return err
		}
		return store.WithReadOnlySnapshot(ctx, c.path(importChirpStackPath), func(ctx context.Context, chirpstack *sql.Tx) error {
			if err := importRowsMatch(ctx, chirpstack, m.ChirpStackRows); err != nil {
				return err
			}
			if err := importProfileRegions(ctx, chirpstack); err != nil {
				return err
			}
			report, err := checkUnsafeWatering(ctx, farm, chirpstack, m.ValveExceptions, importValveProfileIDs(cloud)...)
			if err != nil {
				return err
			}
			return report.refusal()
		})
	}))
}

// reference builds the 0.9 reference from the two release files of the image.
// Both are pinned by digest, so their place needs no trust.
func (c copyCheck) reference(ctx context.Context) (*farmboot.Reference, error) {
	manifestPath, err := c.releaseFile(farmReleaseManifestPath)
	if err != nil {
		return nil, err
	}
	seedPath, err := c.releaseFile(farmReleaseSeedPath)
	if err != nil {
		return nil, err
	}
	manifest, err := os.ReadFile(manifestPath)
	if err != nil {
		return nil, err
	}
	return farmboot.ReferenceFromSeed(ctx, seedPath, farmReleaseSeedSHA, manifest, farmReleaseManifestSHA)
}

// releaseFile finds one release file. On the gateway it is under root. On the
// host, root is the card's writable overlay and the file is in the SquashFS
// below it, so an absent one comes from the image at OSI_EDGE_DATA_ROOT.
func (c copyCheck) releaseFile(path string) (string, error) {
	_, err := importLstat(c.root, path, unix.S_IFREG)
	if errors.Is(err, fs.ErrNotExist) {
		return imagePath(path), nil
	}
	return c.path(path), err
}

// copyDatabaseRefusal gives a preflight or snapshot error its code. An error
// without one is returned as it is and becomes internal_error.
func copyDatabaseRefusal(err error) error {
	category := ""
	var pe *farmboot.PreflightError
	var se *store.SnapshotError
	switch {
	case errors.As(err, &pe):
		switch pe.Category {
		case farmboot.CategoryLedger, farmboot.CategoryLegacy, farmboot.CategoryCatalog, farmboot.CategoryStamps:
			return refuseSchemaMismatch
		case farmboot.CategoryIntegrity, farmboot.CategoryQuery:
			return refuseIntegrityFailed
		case farmboot.CategorySnapshot:
			category = pe.Detail
		}
	case errors.As(err, &se):
		category = se.Category
	}
	switch category {
	case store.SnapshotMissing, store.SnapshotNotRegular, store.SnapshotSidecar, store.SnapshotNotDelete:
		return refuseFileMismatch
	case store.SnapshotTooSmall, store.SnapshotBadHeader:
		return refuseIntegrityFailed
	}
	return err
}

// importRowsMatch compares every table with the manifest. The files already
// have the right hashes, so a difference is a wrong manifest. SQLite's own
// tables may be left out of it, but a count that is given must be right.
func importRowsMatch(ctx context.Context, db importQuerier, want map[string]int64) error {
	var tables []string
	err := importEach(ctx, db, "SELECT name FROM sqlite_master WHERE type='table' ORDER BY name", func(rows *sql.Rows) error {
		var name string
		err := rows.Scan(&name)
		tables = append(tables, name)
		return err
	})
	if err != nil {
		return err
	}
	known := 0
	for _, table := range tables {
		expected, given := want[table]
		if !given {
			if strings.HasPrefix(table, "sqlite_") {
				continue
			}
			return refuseManifestInvalid
		}
		known++
		var count int64
		err := importEach(ctx, db, `SELECT COUNT(*) FROM "`+strings.ReplaceAll(table, `"`, `""`)+`"`, func(rows *sql.Rows) error {
			return rows.Scan(&count)
		})
		if err != nil {
			return err
		}
		if count != expected {
			return refuseManifestInvalid
		}
	}
	if known != len(want) {
		return refuseManifestInvalid
	}
	return nil
}

// radio compares radio.db with the manifest: rowCounts.radio is null exactly
// when the card had no such file.
func (c copyCheck) radio(ctx context.Context, m importManifest) error {
	listed := slices.ContainsFunc(m.Files, func(f importFile) bool { return f.Path == importRadioPath })
	if listed != (m.RadioRows != nil) {
		return refuseManifestInvalid
	}
	if !listed {
		if !farmBootAbsent(c.path(importRadioPath)) {
			return refuseFileMismatch
		}
		return nil
	}
	return store.WithReadOnlySnapshot(ctx, c.path(importRadioPath), func(ctx context.Context, tx *sql.Tx) error {
		return importRowsMatch(ctx, tx, m.RadioRows)
	})
}

// identity checks the recovery state, the installation UUID and every stored
// gateway EUI (DESIGN.md 4.3 and 4.4).
func (c copyCheck) identity(ctx context.Context, farm importQuerier, m importManifest, cloud uciSection) error {
	stored, installation, installationEUI, recovery := false, "", "", ""
	err := importEach(ctx, farm, `SELECT installation_uuid, COALESCE(current_gateway_device_eui,''), recovery_state
		FROM installation_identity`, func(rows *sql.Rows) error {
		stored = true
		return rows.Scan(&installation, &installationEUI, &recovery)
	})
	if err != nil {
		return err
	}
	if stored && recovery != "ACTIVE" {
		return refuseRecoveryActive
	}
	if !stored {
		linked, err := importEverLinked(ctx, farm)
		if err != nil {
			return err
		}
		if linked || m.InstallationUUID != "" {
			return refuseUUIDMissing
		}
	} else if installation != m.InstallationUUID {
		return refuseUUIDMismatch
	}

	euis := []string{cloud.options["device_eui"]}
	if stored {
		euis = append(euis, installationEUI)
	}
	err = importEach(ctx, farm, "SELECT linked<>0, COALESCE(gateway_device_eui,''), COALESCE(installation_uuid,'') FROM sync_link_state", func(rows *sql.Rows) error {
		var linked bool
		var eui, id string
		if err := rows.Scan(&linked, &eui, &id); err != nil {
			return err
		}
		if id != "" && id != installation {
			return refuseUUIDMismatch
		}
		if linked {
			euis = append(euis, eui)
		}
		return nil
	})
	if err != nil {
		return err
	}
	// An SX1301 has no EUI of its own, so its section must name one. Without a
	// valid active section the region check refuses next.
	if chipset, active, ok := activeConcentrator(c.root); ok {
		if id := active.options["gateway_id"]; id != "" || chipset == "sx1301" {
			euis = append(euis, id)
		}
	}
	for _, eui := range euis {
		if canonicalProvisionEUI(eui) != m.GatewayEUI {
			return refuseEUIMismatch
		}
	}
	switch jsvalue.Lower(cloud.options["device_eui_confidence"]) {
	case "", "authoritative", "persisted": // as gateway_identity_read_persisted
		return nil
	}
	return refuseEUIMismatch
}

// importEverLinked looks for any trace of a cloud link. An empty identity row
// proves nothing, and neither does an unlink.
//
// The cloud numbers its commands, while the gateway gives its own commands a
// random UUID, sometimes with a word in front ("close:"). originator alone
// does not tell them apart, because some cloud commands are stored as 'edge'.
func importEverLinked(ctx context.Context, farm importQuerier) (bool, error) {
	const local = `lower(CAST(command_id AS TEXT)) GLOB '*????????-????-4???-????-????????????'`
	linked := false
	err := importEach(ctx, farm, `SELECT
		EXISTS(SELECT 1 FROM sync_link_state WHERE linked<>0 OR COALESCE(server_url,'')<>'' OR COALESCE(cloud_user_id,'')<>''
			OR COALESCE(gateway_device_eui,'')<>'' OR COALESCE(installation_uuid,'')<>'' OR COALESCE(link_attempt_json,'')<>''
			OR COALESCE(peer_capabilities_json,'')<>'')
		OR EXISTS(SELECT 1 FROM users WHERE COALESCE(server_linked_at,'')<>'' OR auth_mode<>'local')
		OR EXISTS(SELECT 1 FROM applied_commands WHERE COALESCE(originator,'')='cloud' OR NOT (`+local+`))
		OR EXISTS(SELECT 1 FROM command_ack_outbox WHERE NOT (`+local+`))
		OR EXISTS(SELECT 1 FROM sync_outbox WHERE delivered_at IS NOT NULL)`, func(rows *sql.Rows) error {
		return rows.Scan(&linked)
	})
	return linked, err
}

// region checks the UCI values of DESIGN.md 4.4 in exactly the case the
// software writes them. A file that cannot be read has no accepted value.
func (c copyCheck) region() error {
	_, active, ok := activeConcentrator(c.root)
	if !ok || active.options["region"] != "EU868" || active.options["channel_plan"] != "eu868" {
		return refuseRegionUnsupported
	}
	sections, err := readUCI(c.root, importUCIChirpStack)
	network, ok := oneUCISection(sections, "network")
	if err != nil || !ok || !slices.Equal(network.lists["enabled_regions"], []string{"eu868"}) {
		return refuseRegionUnsupported
	}
	sections, err = readUCI(c.root, importUCIForwarder)
	mqtt, ok := oneUCISection(sections, "mqtt")
	if err != nil || !ok || mqtt.options["topic_prefix"] != "eu868" {
		return refuseRegionUnsupported
	}
	return nil
}

// importProfileRegions requires EU868 in every profile, also in one OSI did
// not create. Valid only on the unmigrated ChirpStack 4.12.1 copy; 4.20 keeps
// its public profile catalogue in device_profile.
func importProfileRegions(ctx context.Context, chirpstack importQuerier) error {
	return importEach(ctx, chirpstack, "SELECT 1 FROM device_profile WHERE region<>'EU868' OR COALESCE(region_config_id,'') NOT IN ('','eu868') LIMIT 1",
		func(*sql.Rows) error { return refuseRegionUnsupported })
}

func importValveProfileIDs(cloud uciSection) []string {
	var ids []string
	for _, key := range []string{"chirpstack_profile_strega", "chirpstack_profile_strega_gen2", "chirpstack_profile_uc512"} {
		if id := cloud.options[key]; id != "" {
			ids = append(ids, id)
		}
	}
	return ids
}
