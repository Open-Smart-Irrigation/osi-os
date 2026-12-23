package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"osi-edge/internal/jsvalue"
)

// The checks in front of every writer of a polled cloud command (Item 14
// DESIGN.md 6.5, "Where the checks sit"). After a gateway moved from a 0.9
// card to this one, the cloud can still hold work from before the move. In
// this order:
//
//  1. Known ID. A command ID with a ledger row is never judged again. It gets
//     its stored answer, or the recovery path of its own family.
//  2. Age rule. On an imported card a command that can water runs only when
//     the cloud created it more than 60 seconds after a person confirmed the
//     import.
//  3. Force-sync guard. The cloud can repeat a refused schedule change with a
//     new ID and a new time. The stored refusal is the memory: a change of the
//     same zone that is not newer than a refused one is refused again.
//  4. Unknown device (sync_command_device.go).
//
// dispatchPolledItem runs guardDelivery for every command. The kinds that
// answerBound admits have their ID, lease, envelope and effect key checked
// there; they reach refuseBeforeImport only on its fresh miss, directly in
// front of the first write. 0.9 has none of this.

const (
	issuedBeforeImport = "issued_before_import"
	importClockMargin  = 60 * time.Second
	importFileLimit    = 1 << 20
)

// ageRuleCovers names the commands that can open a valve or change what
// opens it later. A VALVE_COMMAND is always a timed open here: pendingGuard
// refuses every other action. CLOSE, CANCEL_VALVE_ACTUATION and
// PAUSE_IRRIGATION_POLICY only stop water and always pass.
func ageRuleCovers(kind string) bool {
	switch kind {
	case "UPSERT_VALVE_SCHEDULE", "DELETE_VALVE_SCHEDULE", "SET_VALVE_SCHEDULER_STATUS", "RESEND_VALVE_PLAN", "UPSERT_VALVE_SETTINGS",
		"UPDATE_SCHEDULE", "UPSERT_SCHEDULE", "UPSERT_IRRIGATION_POLICY", "RETRY_IRRIGATION_VALVE",
		"VALVE_COMMAND", "OPEN_FOR_DURATION", "SET_STREGA_TIMED_ACTION", "SET_STREGA_PARTIAL_OPENING", "SET_STREGA_FLUSHING",
		"UC512_OPEN_FOR_DURATION":
		return true
	}
	return false
}

// answeredByBound names the kinds answerBound admits. UC512 is in the bound
// family but is refused before it.
func answeredByBound(kind string) bool {
	return boundFamily(kind) && kind != "UC512_OPEN_FOR_DURATION"
}

// --- What this card is ---

// importAgeCard is what the import left on the card. The zero value is a card
// that was not imported.
type importAgeCard struct {
	imported bool
	// ageRuleOff is set only for a farm that never had a cloud link.
	ageRuleOff bool
	// confirmedAt is zero when no valid confirmation can be read. No command
	// is newer than an unknown time, so every covered one is then refused.
	confirmedAt time.Time
}

func readImportAgeCard() importAgeCard {
	if !importedCard() {
		return importAgeCard{}
	}
	card := importAgeCard{imported: true}
	confirmation, err := readImportAgeConfirmation()
	if err != nil {
		log.Printf("import confirmation not valid, every watering command from the cloud is refused: %v", err)
		return card
	}
	card.confirmedAt, card.ageRuleOff = confirmation.at, confirmation.neverLinked
	return card
}

// importedCard fails closed: a check that cannot be made counts as imported.
func importedCard() bool {
	if _, err := os.Lstat(imagePath("/data/osi-import")); !errors.Is(err, fs.ErrNotExist) {
		return true
	}
	line, err := os.ReadFile(imagePath("/proc/cmdline"))
	if err != nil {
		return !errors.Is(err, fs.ErrNotExist)
	}
	return slices.Contains(strings.Fields(string(line)), "osi.import=1")
}

// admits is the age rule. An unreadable time on either side refuses.
func (c importAgeCard) admits(created jsvalue.Value) bool {
	if !c.imported || c.ageRuleOff {
		return true
	}
	at, ok := commandCreatedAt(created)
	return ok && !c.confirmedAt.IsZero() && at.After(c.confirmedAt.Add(importClockMargin))
}

// time.Parse accepts more than RFC 3339 (a decimal comma, a one-digit hour),
// so the form is checked first. Only Z is UTC here, not +00:00.
var strictUTC = regexp.MustCompile(`^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}(\.[0-9]+)?Z$`)

func commandCreatedAt(created jsvalue.Value) (time.Time, bool) {
	if created.Kind != jsvalue.String || !strictUTC.MatchString(created.MustString()) {
		return time.Time{}, false
	}
	at, err := time.Parse(time.RFC3339Nano, created.MustString())
	return at, err == nil
}

// --- confirmed.json and the manifest (DESIGN.md 10.2) ---

type importAgeConfirmation struct {
	at          time.Time
	neverLinked bool
}

var sha256Text = regexp.MustCompile(`^[0-9a-f]{64}$`)

// readImportAgeConfirmation returns an error for every departure from the
// contract. "never_linked" is valid only together with the very manifest that
// was confirmed, and only when that manifest has no installation: otherwise
// the time in the file may come from an unsynchronized clock and proves
// nothing. A "trusted" time stands on its own.
func readImportAgeConfirmation() (c importAgeConfirmation, err error) {
	data, err := readImportAgeFile("confirmed.json")
	if err != nil {
		return c, err
	}
	fields, err := strictAgeJSONObject(data)
	if err != nil {
		return c, fmt.Errorf("confirmed.json: %w", err)
	}
	text := map[string]string{}
	for _, name := range []string{"confirmedAt", "clock", "confirmedBy", "manifestSha256"} {
		value, ok := jsonText(fields[name])
		if !ok || value == "" {
			return c, fmt.Errorf("confirmed.json: no valid %s", name)
		}
		text[name] = value
	}
	if len(fields) != len(text) {
		return c, errors.New("confirmed.json: unknown key")
	}
	at, err := time.Parse(time.RFC3339Nano, text["confirmedAt"])
	if err != nil || !renameUTC.MatchString(text["confirmedAt"]) {
		return c, errors.New("confirmed.json: confirmedAt is not a UTC time with milliseconds")
	}
	if !sha256Text.MatchString(text["manifestSha256"]) {
		return c, errors.New("confirmed.json: manifestSha256 is not a SHA-256")
	}
	switch text["clock"] {
	case "trusted":
		return importAgeConfirmation{at: at}, nil
	case "never_linked":
		if err := manifestNeverLinked(text["manifestSha256"]); err != nil {
			return c, fmt.Errorf("confirmed.json says never_linked: %w", err)
		}
		return importAgeConfirmation{at: at, neverLinked: true}, nil
	}
	return c, errors.New("confirmed.json: unknown clock")
}

// manifestNeverLinked checks that the confirmed manifest records a farm
// without an installation. First boot already checked its other fields, and
// the hash proves that it is still that file.
func manifestNeverLinked(confirmed string) error {
	data, err := readImportAgeFile("manifest.started")
	if errors.Is(err, fs.ErrNotExist) {
		data, err = readImportAgeFile("manifest")
	}
	if err != nil {
		return err
	}
	if sum := sha256.Sum256(data); hex.EncodeToString(sum[:]) != confirmed {
		return errors.New("the manifest is not the confirmed one")
	}
	fields, err := strictAgeJSONObject(data)
	if err != nil {
		return fmt.Errorf("manifest: %w", err)
	}
	if string(fields["installationUuid"]) != "null" {
		return errors.New("the manifest does not record a farm without an installation")
	}
	return nil
}

func readImportAgeFile(name string) ([]byte, error) {
	path := imagePath("/data/osi-import/" + name)
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() > importFileLimit {
		return nil, fmt.Errorf("%s is not a regular file of at most 1 MiB", name)
	}
	return os.ReadFile(path)
}

// strictAgeJSONObject is the fields of one UTF-8 JSON object with nothing in
// front of or behind it and no key twice at any level.
func strictAgeJSONObject(data []byte) (fields map[string]json.RawMessage, err error) {
	if !utf8.Valid(data) || !json.Valid(data) {
		return nil, errors.New("not strict JSON")
	}
	if err := uniqueJSONKeys(json.NewDecoder(bytes.NewReader(data))); err != nil {
		return nil, err
	}
	if err := json.Unmarshal(data, &fields); err != nil || fields == nil {
		return nil, errors.New("not a JSON object")
	}
	return fields, nil
}

func uniqueJSONKeys(d *json.Decoder) error {
	token, err := d.Token()
	if err != nil {
		return err
	}
	open, nested := token.(json.Delim)
	if !nested {
		return nil
	}
	seen := map[json.Token]bool{}
	for d.More() {
		if open == '{' {
			key, err := d.Token()
			if err != nil {
				return err
			}
			if seen[key] {
				return errors.New("duplicate key")
			}
			seen[key] = true
		}
		if err := uniqueJSONKeys(d); err != nil {
			return err
		}
	}
	_, err = d.Token()
	return err
}

// jsonText is a JSON string. A null would unmarshal into "" without an error.
func jsonText(raw json.RawMessage) (text string, ok bool) {
	if len(raw) == 0 || raw[0] != '"' {
		return "", false
	}
	return text, json.Unmarshal(raw, &text) == nil
}

// --- Step 1: known ID ---

// commandNumber is a command ID as normalizeQueueAck reads it: a positive
// safe integer, given as a number or as its text.
func commandNumber(id jsvalue.Value) (jsvalue.Value, bool) {
	n, err := strconv.ParseUint(dispatchText(id), 10, 53)
	return jsvalue.Num(float64(n)), err == nil && n > 0
}

// numberKnownID gives a delivery whose ID is text the number instead when the
// ledger holds that ID, because every replay path takes only a number. An ID
// without a row stays as it arrived: no writer accepts text, as before.
func (b *backend) numberKnownID(ctx context.Context, item, source jsvalue.Value) (jsvalue.Value, jsvalue.Value, error) {
	given := item.Get("_pendingCommandEnvelope").Get("commandId")
	id, ok := commandNumber(given)
	if given.Kind != jsvalue.String || !ok {
		return item, source, nil
	}
	row, err := b.storedCommand(ctx, id)
	if err != nil || !row.known {
		return item, source, err
	}
	source = editCopy(source)
	source.Set(jsvalue.Property("commandId", id))
	item, err = pendingEnvelope(source)
	return item, source, err
}

type storedCommand struct {
	known bool
	// refused marks a refusal of steps 2 to 4 that replayStored may repeat.
	refused bool
}

func (b *backend) storedCommand(ctx context.Context, id jsvalue.Value) (storedCommand, error) {
	var kind, result, reason sql.NullString
	var protected bool
	b.writes.RLock()
	err := b.db.QueryRowContext(ctx, `SELECT command_type,result,CASE WHEN json_valid(result_detail) THEN json_extract(result_detail,'$.reason') END,
 binding_hash IS NOT NULL OR intent_hash IS NOT NULL FROM applied_commands WHERE command_id=?`, id.MustString()).Scan(&kind, &result, &reason, &protected)
	b.writes.RUnlock()
	if errors.Is(err, sql.ErrNoRows) {
		return storedCommand{}, nil
	}
	if err != nil {
		return storedCommand{}, err
	}
	refused := result.String == "REJECTED_PERMANENT" && (reason.String == issuedBeforeImport || reason.String == deviceNotFound)
	return storedCommand{known: true, refused: refused && !protected && !ackProtectedType(jsvalue.Upper(kind.String))}, nil
}

// guardDelivery runs steps 1 to 3 for one command. done reports that the
// command got its answer, or gets none, and must not reach a writer.
func (b *backend) guardDelivery(ctx context.Context, peer dispatchPeer, cmd, source jsvalue.Value, kind string, clock func() time.Time) (done bool, err error) {
	env := cmd.Get("_pendingCommandEnvelope")
	id, ok := commandNumber(env.Get("commandId"))
	if !ok {
		log.Printf("pending command: malformed delivery id, not dispatched")
		return true, nil
	}
	if answeredByBound(kind) {
		return false, nil
	}
	row, err := b.storedCommand(ctx, id)
	switch {
	case err != nil:
		return true, err
	case row.refused:
		_, err := b.replayStored(ctx, peer, env, clock)
		return true, err
	case row.known:
		// Its family gives the original answer or recovers the row.
		return false, nil
	}
	return b.refuseBeforeImport(ctx, peer, cmd, source, kind, clock)
}

// --- Steps 2 and 3: age rule and force-sync guard ---

// refuseBeforeImport refuses a covered command of an imported card that is
// too old, or that repeats a refused schedule change. The refusal is the only
// thing it writes.
func (b *backend) refuseBeforeImport(ctx context.Context, peer dispatchPeer, cmd, source jsvalue.Value, kind string, clock func() time.Time) (refused bool, err error) {
	if !ageRuleCovers(kind) {
		return false, nil
	}
	card := readImportAgeCard()
	if !card.imported {
		return false, nil
	}
	env := cmd.Get("_pendingCommandEnvelope")
	refused = !card.admits(source.Get("createdAt"))
	version := requestedVersion(cmd, env)
	ack := commandRefusal(cmd, env, kind, issuedBeforeImport, clock())
	p := jsvalue.Property
	if kind == "UPSERT_SCHEDULE" || kind == "UPDATE_SCHEDULE" {
		zone, err := b.scheduleZone(ctx, env)
		if err != nil {
			return true, err
		}
		if nullish(env.Get("aggregateKey")).Kind == jsvalue.Null && zone.id != "" {
			ack.Set(p("aggregateKey", jsvalue.Str(zone.name)))
		}
		if !refused {
			if refused, err = b.repeatsRefusedSchedule(ctx, zone.id, version); err != nil {
				return true, err
			}
		}
	}
	if !refused {
		return false, nil
	}
	// The version is evidence for step 3. normalizeQueueAck would store an
	// explicit null as version 0, so an unreadable one is left out.
	if version > 0 {
		ack.Set(p("requestedSyncVersion", jsvalue.Num(version)))
	}
	log.Printf("pending command=%s %s refused: %s", env.Get("commandId").MustString(), kind, issuedBeforeImport)
	return true, b.queueAndNotify(ctx, peer, commandAckMessage(peer.gateway, ack), clock)
}

// requestedVersion is the version the schedule writer would use, or 0 when it
// is missing, null, not an integer, zero or negative.
func requestedVersion(cmd, env jsvalue.Value) float64 {
	version, err := func() (version jsvalue.Value, err error) {
		defer jsvalue.CatchConversion(&err)
		_, version, err = lifecycleFields(env.Get("payload"), cmd, env)
		return version, err
	}()
	if err != nil || version.Kind != jsvalue.Number {
		return 0
	}
	return version.Num
}

// scheduleZone is the zone a schedule command names. id is the compared form;
// it is empty when no zone is named, or when the payload and the aggregate
// key do not name the same one. name is the zone as the payload spells it.
type scheduleZone struct{ name, id string }

// zoneIdentity is a zone UUID in lower case without dashes, or "" for any
// other value.
func zoneIdentity(v jsvalue.Value) string {
	if v.Kind != jsvalue.String {
		return ""
	}
	id := strings.ReplaceAll(jsvalue.Lower(dispatchText(v)), "-", "")
	if !dispatchHex.MatchString(id) {
		return ""
	}
	return id
}

// scheduleZone reads the zone from the payload, by UUID or else by the local
// zone of its zoneId, and from the aggregate key. All that are given must
// agree: the writer uses the payload, and a later copy finds the refusal by
// its aggregate key.
func (b *backend) scheduleZone(ctx context.Context, env jsvalue.Value) (scheduleZone, error) {
	payload := env.Get("payload")
	var names []jsvalue.Value
	add := func(v jsvalue.Value) {
		if nullish(v).Kind != jsvalue.Null {
			names = append(names, v)
		}
	}
	add(payload.Get("zoneUuid"))
	add(payload.Get("zone_uuid"))
	if len(names) == 0 {
		local, err := b.localScheduleZone(ctx, commandFirst(payload.Get("zoneId"), payload.Get("zone_id")))
		if err != nil {
			return scheduleZone{}, err
		}
		add(local)
	}
	add(env.Get("aggregateKey"))
	if len(names) == 0 {
		return scheduleZone{}, nil
	}
	id := zoneIdentity(names[0])
	for _, name := range names {
		if id == "" || zoneIdentity(name) != id {
			return scheduleZone{}, nil
		}
	}
	return scheduleZone{name: names[0].MustString(), id: id}, nil
}

// localScheduleZone is the UUID of the live local zone the writer would find
// for ref, or null.
func (b *backend) localScheduleZone(ctx context.Context, ref jsvalue.Value) (jsvalue.Value, error) {
	b.writes.RLock()
	defer b.writes.RUnlock()
	conn, err := b.db.Conn(ctx)
	if err != nil {
		return jsvalue.Nil(), err
	}
	defer conn.Close()
	_, uuid, err := legacyScheduleZone(ctx, conn, jsvalue.Obj(jsvalue.Property("zoneId", ref)))
	if errors.Is(err, sql.ErrNoRows) {
		return jsvalue.Nil(), nil
	}
	return uuid.json(), err
}

// repeatsRefusedSchedule reports whether this card already refused a schedule
// change of the same zone with this version or a higher one. The aggregate
// type and the exact command type do not matter: one force sync can repeat
// several kinds of the same change. A change without a clear zone or version
// cannot be compared and counts as a repeat.
func (b *backend) repeatsRefusedSchedule(ctx context.Context, zone string, version float64) (bool, error) {
	if zone == "" || version <= 0 {
		return true, nil
	}
	b.writes.RLock()
	rows, err := queryValues(ctx, b.db, `SELECT result_detail FROM applied_commands WHERE command_type IN ('UPSERT_SCHEDULE','UPDATE_SCHEDULE')
 AND result='REJECTED_PERMANENT' AND instr(result_detail,?)>0`, issuedBeforeImport)
	b.writes.RUnlock()
	if err != nil {
		return false, err
	}
	for _, row := range rows {
		refusal, err := jsvalue.Parse([]byte(row.Get("result_detail").MustString()))
		if err != nil {
			continue
		}
		stored := refusal.Get("requestedSyncVersion")
		if stationString(refusal.Get("reason"), issuedBeforeImport) && zoneIdentity(refusal.Get("aggregateKey")) == zone &&
			stored.Kind == jsvalue.Number && stored.Num >= version {
			return true, nil
		}
	}
	return false, nil
}
