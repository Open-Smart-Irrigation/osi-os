package farmboot

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	"osi-edge/internal/jsvalue"
	"osi-edge/internal/store"
)

// Preflight is the read-only gate in front of the farm database: the exact
// ledger and the whole catalog, compared with an independently supplied
// reference before anything opens the file for writing.
//
// What it proves and what it does not. With a standalone rollback-journal
// file that nothing else is writing, it proves that every ledger row, the
// complete set of non-internal objects, every live fingerprint and every
// stored fingerprint agree with the reference, with no legacy devices_old
// reference. It does not prove ownership of the path, that the path is not
// swapped before the writable open, that no other process is about to open the
// file, or anything about authority, identity or the clock. Those belong to
// later slices. It never restamps, repairs, migrates or tolerates drift.

// Categories of a refusal. A PreflightError carries only one category and one
// detail word: never SQL, a row, a path or an error text.
type Category string

const (
	CategorySnapshot  Category = "snapshot"
	CategoryReference Category = "reference"
	CategoryLedger    Category = "ledger"
	CategoryLegacy    Category = "legacy_catalog"
	CategoryCatalog   Category = "catalog"
	CategoryStamps    Category = "stamps"
	CategoryQuery     Category = "query"
	CategoryCanceled  Category = "canceled"
	CategoryIntegrity Category = "integrity"
)

type PreflightError struct {
	Category Category
	Detail   string
}

func (e *PreflightError) Error() string {
	return "farm database preflight refused: " + string(e.Category) + "/" + e.Detail
}

func refuse(category Category, detail string) error {
	return &PreflightError{Category: category, Detail: detail}
}

// MigrationEntry is one expected ledger row.
type MigrationEntry struct {
	Version  int
	Checksum string
}

// ObjectFingerprint is one v3 fingerprint.
type ObjectFingerprint struct {
	Type, Name, Fingerprint string
}

// Reference is the approved expectation: the full ledger, every v3
// fingerprint and the normalized SQL of every view. Its content is private and
// copied on the way in and out, so a caller cannot change it between checks.
// It is built from an independently pinned seed and manifest, never from the
// database under test.
type Reference struct {
	ledger []MigrationEntry
	prints []ObjectFingerprint
	views  map[string]string
}

func (r *Reference) clone() *Reference {
	c := &Reference{
		ledger: append([]MigrationEntry(nil), r.ledger...),
		prints: append([]ObjectFingerprint(nil), r.prints...),
		views:  make(map[string]string, len(r.views)),
	}
	for k, v := range r.views {
		c.views[k] = v
	}
	return c
}

var (
	manifestName     = regexp.MustCompile(`^([0-9]{4})__([a-z0-9_]+)\.sql$`)
	manifestChecksum = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// ParseChecksumsManifest reads CHECKSUMS.json the way migration-manifest.js
// does: strict UTF-8, string keys named NNNN__slug.sql, one lower-case SHA-256
// each, no duplicate name or version, no empty or trailing input. Entries come
// back ordered by version.
func ParseChecksumsManifest(raw []byte) ([]MigrationEntry, error) {
	bad := func() ([]MigrationEntry, error) { return nil, refuse(CategoryReference, "manifest") }
	if !utf8.Valid(raw) {
		return bad()
	}
	text := string(raw)
	i := 0
	white := func() {
		for i < len(text) && (text[i] == '\t' || text[i] == '\n' || text[i] == '\r' || text[i] == ' ') {
			i++
		}
	}
	expect := func(ch byte) bool {
		white()
		if i >= len(text) || text[i] != ch {
			return false
		}
		i++
		return true
	}
	str := func() (string, bool) {
		white()
		if i >= len(text) || text[i] != '"' {
			return "", false
		}
		start := i
		i++
		for i < len(text) {
			ch := text[i]
			i++
			if ch == '\\' {
				i++
				continue
			}
			if ch == '"' {
				var s string
				if json.Unmarshal([]byte(text[start:i]), &s) != nil {
					return "", false
				}
				return s, true
			}
		}
		return "", false
	}
	if !expect('{') {
		return bad()
	}
	white()
	if i < len(text) && text[i] == '}' {
		return bad()
	}
	names, versions := map[string]bool{}, map[int]bool{}
	var entries []MigrationEntry
	for {
		name, ok := str()
		m := manifestName.FindStringSubmatch(name)
		if !ok || names[name] || m == nil {
			return bad()
		}
		names[name] = true
		version, _ := strconv.Atoi(m[1])
		if versions[version] {
			return bad()
		}
		versions[version] = true
		if !expect(':') {
			return bad()
		}
		checksum, ok := str()
		if !ok || !manifestChecksum.MatchString(checksum) {
			return bad()
		}
		entries = append(entries, MigrationEntry{Version: version, Checksum: checksum})
		white()
		if i < len(text) && text[i] == '}' {
			i++
			break
		}
		if !expect(',') {
			return bad()
		}
	}
	white()
	if i != len(text) {
		return bad()
	}
	sort.Slice(entries, func(a, b int) bool { return entries[a].Version < entries[b].Version })
	return entries, nil
}

// legacyCatalogSQL is LEGACY_CATALOG_SQL from lib/osi-migrate/legacy-device-catalog.js.
const legacyCatalogSQL = "SELECT type, name, tbl_name, sql FROM sqlite_master WHERE type IN ('table','trigger','index','view') AND ((' ' || lower(coalesce(sql,'')) || ' ') GLOB ('*[^a-z0-9_$' || char(128) || '-' || char(1114111) || ']devices_old[^a-z0-9_$' || char(128) || '-' || char(1114111) || ']*') OR lower(tbl_name) = 'devices_old') ORDER BY type, name"

type ledgerRow struct {
	version  int64
	checksum string
	status   string
}

// snapshot is everything one read transaction learns about a database.
type snapshot struct {
	ledger  []ledgerRow
	legacy  int
	prints  []ObjectFingerprint
	stored  []ObjectFingerprint
	views   map[string]string
	objects map[[2]string]bool
	opaque  int // non-internal objects with no SQL text
	unknown int // non-internal objects of a type the check does not know
}

func queryFailure(ctx context.Context, err error) error {
	if cerr := ctx.Err(); cerr != nil {
		return cerr
	}
	return refuse(CategoryQuery, "read")
}

func readSnapshot(ctx context.Context, tx *sql.Tx) (*snapshot, error) {
	s := &snapshot{views: map[string]string{}, objects: map[[2]string]bool{}}
	rows, err := tx.QueryContext(ctx, "SELECT version, name, checksum, status FROM schema_migrations ORDER BY version")
	if err != nil {
		return nil, ledgerUnreadable(ctx, err)
	}
	for rows.Next() {
		var r ledgerRow
		var name sql.NullString
		if err := rows.Scan(&r.version, &name, &r.checksum, &r.status); err != nil {
			rows.Close()
			return nil, ledgerUnreadable(ctx, err)
		}
		s.ledger = append(s.ledger, r)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, ledgerUnreadable(ctx, err)
	}
	rows.Close()

	legacy, err := tx.QueryContext(ctx, legacyCatalogSQL)
	if err != nil {
		return nil, queryFailure(ctx, err)
	}
	for legacy.Next() {
		s.legacy++
	}
	err = legacy.Err()
	legacy.Close()
	if err != nil {
		return nil, queryFailure(ctx, err)
	}

	if err := s.readObjects(ctx, tx); err != nil {
		return nil, err
	}
	stored, err := tx.QueryContext(ctx, "SELECT object_type, object_name, fingerprint FROM schema_object_fingerprints ORDER BY object_type, object_name")
	if err != nil {
		return nil, queryFailure(ctx, err)
	}
	for stored.Next() {
		var f ObjectFingerprint
		if err := stored.Scan(&f.Type, &f.Name, &f.Fingerprint); err != nil {
			stored.Close()
			return nil, queryFailure(ctx, err)
		}
		s.stored = append(s.stored, f)
	}
	err = stored.Err()
	stored.Close()
	if err != nil {
		return nil, queryFailure(ctx, err)
	}
	return s, nil
}

// integrityOK runs PRAGMA integrity_check in the caller's read transaction and
// accepts only the single row "ok". A finding is never echoed. Only
// PreflightImportedCopy runs it; the start-up ownership check does not.
func integrityOK(ctx context.Context, tx *sql.Tx) error {
	rows, err := tx.QueryContext(ctx, "PRAGMA integrity_check")
	if err != nil {
		return queryFailure(ctx, err)
	}
	defer rows.Close()
	count, ok := 0, false
	for rows.Next() {
		var finding string
		if err := rows.Scan(&finding); err != nil {
			return queryFailure(ctx, err)
		}
		count++
		ok = finding == "ok"
	}
	if err := rows.Err(); err != nil {
		return queryFailure(ctx, err)
	}
	if count != 1 || !ok {
		return refuse(CategoryIntegrity, "failed")
	}
	return nil
}

func ledgerUnreadable(ctx context.Context, err error) error {
	if cerr := ctx.Err(); cerr != nil {
		return cerr
	}
	return refuse(CategoryLedger, "unreadable")
}

// readObjects lists every non-internal object, normalizes the views and
// computes the v3 fingerprints of tables, indexes and triggers.
func (s *snapshot) readObjects(ctx context.Context, tx *sql.Tx) error {
	rows, err := tx.QueryContext(ctx, "SELECT type, name, sql FROM sqlite_master WHERE name NOT LIKE 'sqlite_%' ORDER BY type, name")
	if err != nil {
		return queryFailure(ctx, err)
	}
	type object struct{ kind, name, sql string }
	var all []object
	for rows.Next() {
		var kind, name string
		var text sql.NullString
		if err := rows.Scan(&kind, &name, &text); err != nil {
			rows.Close()
			return queryFailure(ctx, err)
		}
		switch kind {
		case "table", "index", "trigger", "view":
		default:
			s.unknown++
			continue
		}
		if !text.Valid {
			s.opaque++
			continue
		}
		s.objects[[2]string{kind, name}] = true
		all = append(all, object{kind, name, text.String})
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return queryFailure(ctx, err)
	}
	ddl := map[[2]string]string{}
	for _, o := range all {
		normalized, err := NormalizeSQLV3(o.sql)
		if err != nil {
			return refuse(CategoryCatalog, "normalize")
		}
		ddl[[2]string{o.kind, o.name}] = normalized
		if o.kind == "view" {
			s.views[o.name] = normalized
		}
	}
	tag := jsvalue.Obj(jsvalue.Property("normalizer", jsvalue.Num(3)))
	for _, o := range all {
		if o.kind != "table" {
			continue
		}
		columns, err := pragmaRows(ctx, tx, "PRAGMA table_xinfo("+quoteIdent(o.name)+")")
		if err != nil {
			return err
		}
		fks, err := pragmaRows(ctx, tx, "PRAGMA foreign_key_list("+quoteIdent(o.name)+")")
		if err != nil {
			return err
		}
		indexes, err := pragmaRows(ctx, tx, "PRAGMA index_list("+quoteIdent(o.name)+")")
		if err != nil {
			return err
		}
		var indexCols []jsvalue.Field
		for _, index := range indexes {
			name := index.Get("name").MustString()
			cols, err := pragmaRows(ctx, tx, "PRAGMA index_xinfo("+quoteIdent(name)+")")
			if err != nil {
				return err
			}
			indexCols = append(indexCols, jsvalue.Property(name, jsvalue.Arr(cols...)))
		}
		fp, err := hashValue(jsvalue.Obj(
			jsvalue.Property("tag", tag),
			jsvalue.Property("columns", jsvalue.Arr(columns...)),
			jsvalue.Property("fks", jsvalue.Arr(fks...)),
			jsvalue.Property("indexes", jsvalue.Arr(indexes...)),
			jsvalue.Property("indexCols", jsvalue.Obj(indexCols...)),
			jsvalue.Property("ddl", jsvalue.Str(ddl[[2]string{"table", o.name}])),
		))
		if err != nil {
			return refuse(CategoryCatalog, "fingerprint")
		}
		s.prints = append(s.prints, ObjectFingerprint{Type: "table", Name: o.name, Fingerprint: fp})
	}
	for _, o := range all {
		var key string
		switch o.kind {
		case "index":
			key = "ddl"
		case "trigger":
			key = "body"
		default:
			continue
		}
		fp, err := hashValue(jsvalue.Obj(
			jsvalue.Property("tag", tag),
			jsvalue.Property(key, jsvalue.Str(ddl[[2]string{o.kind, o.name}])),
		))
		if err != nil {
			return refuse(CategoryCatalog, "fingerprint")
		}
		s.prints = append(s.prints, ObjectFingerprint{Type: o.kind, Name: o.name, Fingerprint: fp})
	}
	sortPrints(s.prints)
	return nil
}

func quoteIdent(name string) string {
	return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
}

func sortPrints(p []ObjectFingerprint) {
	sort.Slice(p, func(a, b int) bool {
		if p[a].Type != p[b].Type {
			return p[a].Type < p[b].Type
		}
		return p[a].Name < p[b].Name
	})
}

func hashValue(v jsvalue.Value) (string, error) {
	raw, err := jsvalue.Stringify(v)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}

// pragmaRows returns each row of a PRAGMA as an object with the PRAGMA's own
// column names in the PRAGMA's own order, as the fingerprints are hashed.
func pragmaRows(ctx context.Context, tx *sql.Tx, query string) ([]jsvalue.Value, error) {
	rows, err := tx.QueryContext(ctx, query)
	if err != nil {
		return nil, queryFailure(ctx, err)
	}
	defer rows.Close()
	columns, err := rows.Columns()
	if err != nil {
		return nil, queryFailure(ctx, err)
	}
	var out []jsvalue.Value
	for rows.Next() {
		values := make([]any, len(columns))
		targets := make([]any, len(columns))
		for i := range values {
			targets[i] = &values[i]
		}
		if err := rows.Scan(targets...); err != nil {
			return nil, queryFailure(ctx, err)
		}
		fields := make([]jsvalue.Field, len(columns))
		for i, name := range columns {
			v, ok := toJS(values[i])
			if !ok {
				return nil, refuse(CategoryCatalog, "value")
			}
			fields[i] = jsvalue.Property(name, v)
		}
		out = append(out, jsvalue.Obj(fields...))
	}
	if err := rows.Err(); err != nil {
		return nil, queryFailure(ctx, err)
	}
	return out, nil
}

func toJS(v any) (jsvalue.Value, bool) {
	switch x := v.(type) {
	case nil:
		return jsvalue.Nil(), true
	case int64:
		return jsvalue.Num(float64(x)), true
	case float64:
		return jsvalue.Num(x), true
	case string:
		return jsvalue.Str(x), true
	case []byte:
		return jsvalue.Str(string(x)), true
	case bool:
		return jsvalue.Bool(x), true
	}
	return jsvalue.Value{}, false
}

func sameLedger(rows []ledgerRow, want []MigrationEntry) error {
	for _, r := range rows {
		if r.status != "applied" {
			return refuse(CategoryLedger, "status")
		}
	}
	if len(rows) != len(want) {
		return refuse(CategoryLedger, "length")
	}
	for i, r := range rows {
		if r.version != int64(want[i].Version) {
			return refuse(CategoryLedger, "version")
		}
		if r.checksum != want[i].Checksum {
			return refuse(CategoryLedger, "checksum")
		}
	}
	return nil
}

func samePrints(a, b []ObjectFingerprint) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func sameViews(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if w, ok := b[k]; !ok || w != v {
			return false
		}
	}
	return true
}

// referenceObjects lists the objects a reference expects.
func (r *Reference) objects() map[[2]string]bool {
	set := map[[2]string]bool{}
	for _, p := range r.prints {
		set[[2]string{p.Type, p.Name}] = true
	}
	for name := range r.views {
		set[[2]string{"view", name}] = true
	}
	return set
}

func sameObjects(a, b map[[2]string]bool) bool {
	if len(a) != len(b) {
		return false
	}
	for k := range a {
		if !b[k] {
			return false
		}
	}
	return true
}

// Preflight checks the database at path against ref in one read-only
// transaction. It reads every ledger row whatever its status, refuses a
// legacy devices_old reference, requires the complete non-internal object set,
// every live fingerprint, every stored fingerprint and every view to equal the
// reference, and changes nothing. A nil reference refuses.
func Preflight(ctx context.Context, path string, ref *Reference) error {
	return preflight(ctx, path, ref, false)
}

// PreflightImportedCopy is the gate for an imported farm database: an offline,
// consistent copy of another card's database, checked at its
// staging path before it is published at the runtime path. It is Preflight
// plus the full PRAGMA integrity_check, in the same read-only transaction, so
// both verdicts are about one snapshot. A finding refuses as integrity/failed;
// any Preflight refusal comes first and stands as Preflight reports it. The
// copy has Preflight's shape: a standalone rollback-journal file with no
// -wal, -shm or -journal beside it (a WAL-mode copy refuses as
// snapshot/not_delete_mode), so the caller makes it so before the check.
//
// The start-up ownership check does not run integrity_check, so a damaged
// copy published without this gate would start and only be reported by the
// runtime's quick_check. The caller must not publish the copy on any error,
// and must not hand the live runtime database to this check: it is a full
// read of every page, meant for a file nothing is writing.
func PreflightImportedCopy(ctx context.Context, path string, ref *Reference) error {
	return preflight(ctx, path, ref, true)
}

func preflight(ctx context.Context, path string, ref *Reference, integrity bool) error {
	if ref == nil {
		return refuse(CategoryReference, "missing")
	}
	own := ref.clone()
	err := store.WithReadOnlySnapshot(ctx, path, func(ctx context.Context, tx *sql.Tx) error {
		snap, err := readSnapshot(ctx, tx)
		if err != nil {
			return err
		}
		if err := snap.compare(own); err != nil {
			return err
		}
		if !integrity {
			return nil
		}
		return integrityOK(ctx, tx)
	})
	return classify(ctx, err)
}

func (s *snapshot) compare(ref *Reference) error {
	if err := sameLedger(s.ledger, ref.ledger); err != nil {
		return err
	}
	if s.legacy > 0 {
		return refuse(CategoryLegacy, "devices_old")
	}
	if s.unknown > 0 || s.opaque > 0 || !sameObjects(s.objects, ref.objects()) {
		return refuse(CategoryCatalog, "objects")
	}
	if !samePrints(s.prints, ref.prints) {
		return refuse(CategoryCatalog, "fingerprints")
	}
	if !sameViews(s.views, ref.views) {
		return refuse(CategoryCatalog, "views")
	}
	if !samePrints(s.stored, ref.prints) {
		return refuse(CategoryStamps, "stored")
	}
	return nil
}

// classify turns store and context errors into the preflight's own categories.
func classify(ctx context.Context, err error) error {
	if err == nil {
		return nil
	}
	var pe *PreflightError
	if errors.As(err, &pe) {
		return err
	}
	var se *store.SnapshotError
	if errors.As(err, &se) {
		return refuse(CategorySnapshot, se.Category)
	}
	if ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return refuse(CategoryCanceled, "context")
	}
	return refuse(CategoryQuery, "read")
}

// ReferenceFromSeed builds a Reference from an independently pinned seed and
// the matching CHECKSUMS.json. The caller supplies both expected SHA-256
// digests; nothing is derived from the database under test. The seed's ledger
// must equal the manifest with every row applied, its live fingerprints must
// equal its stored ones, and it must hold no devices_old reference. This is a
// way to turn a verified pin into a Reference, not an approval of any release.
func ReferenceFromSeed(ctx context.Context, seedPath, seedSHA256 string, manifest []byte, manifestSHA256 string) (*Reference, error) {
	sum := sha256.Sum256(manifest)
	if hex.EncodeToString(sum[:]) != manifestSHA256 {
		return nil, refuse(CategoryReference, "manifest_digest")
	}
	entries, err := ParseChecksumsManifest(manifest)
	if err != nil {
		return nil, err
	}
	seed, err := os.ReadFile(seedPath)
	if err != nil {
		return nil, refuse(CategoryReference, "seed_read")
	}
	seedSum := sha256.Sum256(seed)
	if hex.EncodeToString(seedSum[:]) != seedSHA256 {
		return nil, refuse(CategoryReference, "seed_digest")
	}
	var ref *Reference
	err = store.WithReadOnlySnapshot(ctx, seedPath, func(ctx context.Context, tx *sql.Tx) error {
		snap, err := readSnapshot(ctx, tx)
		if err != nil {
			return err
		}
		if err := sameLedger(snap.ledger, entries); err != nil {
			return refuse(CategoryReference, "seed_ledger")
		}
		if snap.legacy > 0 || snap.unknown > 0 || snap.opaque > 0 || !samePrints(snap.prints, snap.stored) {
			return refuse(CategoryReference, "seed_catalog")
		}
		ref = &Reference{ledger: entries, prints: snap.prints, views: snap.views}
		return nil
	})
	if err = classify(ctx, err); err != nil {
		return nil, err
	}
	return ref.clone(), nil
}
