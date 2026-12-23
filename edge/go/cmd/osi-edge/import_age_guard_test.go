package main

// Item 14 DESIGN.md 12.4, rows 21 to 28: commands that were waiting on the
// cloud while a 0.9 gateway moved to this card. The rig is synthetic: a
// disposable copy of the seed with one linked account, a loopback ChirpStack
// device service, a loopback stand-in of the local broker and recorded
// notices. The import files stand under a temporary data root. Every command
// passes the production poll and dispatcher, in both response shapes.

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const (
	importConfirmedAt = "2026-01-01T12:00:00.000Z"
	importOld         = `"2026-01-01T11:59:00.000Z"` // one minute before the confirmation
	importNew         = `"2026-01-01T12:01:01.000Z"` // 61 seconds after it

	importRefused = "REJECTED_PERMANENT issued_before_import"
	importGone    = "REJECTED_PERMANENT device_not_found"
)

var importShapes = []string{"protocol 1", "protocol 2"}

type importAgeRig struct {
	*blankCard
	radio *stockRadio
	shape string
	root  *testing.T // the rig's own test, which outlives its subtests
}

// newImportAgeRig is a confirmed imported card at 12:02 with a valve, sensors,
// two zones and a disabled weekly valve schedule. With policy, zone A is under
// an enabled conditional policy.
func newImportAgeRig(t *testing.T, shape string, policy bool) *importAgeRig {
	t.Helper()
	var h *cycleRig
	if policy {
		h = legacyManaged(t)
	} else {
		h = membershipRig(t, false)
	}
	h.now = time.Date(2026, 1, 1, 12, 2, 0, 0, time.UTC)
	ownerAccount(t, h, "42", ownerLinked)
	r := &importAgeRig{&blankCard{cycleRig: h}, startStockRadio(t), shape, t}
	t.Setenv("DEVICE_MQTT_PASSWORD", "fixture-broker")
	t.Setenv("CHIRPSTACK_APP_SENSORS", sensorApp)
	service, conn := sdi12LocalBroker(t)
	t.Cleanup(service.Stop)
	h.b.ingest, r.local = service, conn
	capture(h)
	historyRun(t, h.b, `INSERT INTO valve_schedules(schedule_uuid,device_eui,kind,weekdays_mask,start_time,duration_minutes,timezone,enabled)
 VALUES('`+blankSchedule+`','`+dispatchDevice+`','WEEKLY',127,'06:00',10,'Africa/Kampala',0)`,
		`UPDATE sync_link_state SET peer_capabilities_request_id='test',peer_capabilities_json='["conditional_irrigation_v1"]',peer_capabilities_context_json=json_object('server_url',server_url,'cloud_user_id',cloud_user_id,'gateway_device_eui',gateway_device_eui,'installation_uuid',installation_uuid)`, "DELETE FROM sync_outbox")
	r.confirm(confirmationJSON(importConfirmedAt, "trusted", strings.Repeat("a", 64)))
	return r
}

// eachImportShape runs check once per response shape.
func eachImportShape(t *testing.T, policy bool, check func(t *testing.T, r *importAgeRig)) {
	for _, shape := range importShapes {
		t.Run(shape, func(t *testing.T) { check(t, newImportAgeRig(t, shape, policy)) })
	}
}

func writeImportFile(t *testing.T, path, content string) {
	t.Helper()
	path = imagePath(path)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func confirmationJSON(at, clock, manifest string) string {
	return fmt.Sprintf(`{"confirmedAt":%q,"clock":%q,"confirmedBy":%q,"manifestSha256":%q}`, at, clock, grantAdmin, manifest)
}

func (r *importAgeRig) confirm(content string) {
	r.t.Helper()
	writeImportFile(r.t, "/data/osi-import/confirmed.json", content)
}

// withoutImport runs check as on a card that was not imported.
func (r *importAgeRig) withoutImport(check func()) {
	r.t.Helper()
	folder, away := imagePath("/data/osi-import"), imagePath("/data/away")
	if err := os.Rename(folder, away); err != nil {
		r.t.Fatal(err)
	}
	check()
	if err := os.Rename(away, folder); err != nil {
		r.t.Fatal(err)
	}
}

// restart starts a new backend on the same database.
func (r *importAgeRig) restart() {
	r.t.Helper()
	service, t := r.b.ingest, r.t
	r.t = r.root
	restartBackend(r.cycleRig)
	r.t, r.b.ingest = t, service
}

// send delivers commands in one poll.
func (r *importAgeRig) send(items ...string) {
	r.t.Helper()
	if err := r.dispatch(items...); err != nil {
		r.t.Fatal(err)
	}
}

func (r *importAgeRig) dispatch(items ...string) error {
	r.t.Helper()
	body := "[" + strings.Join(items, ",") + "]"
	if r.shape == "protocol 2" {
		body = `{"protocol":"2","commands":` + body + `}`
	}
	poll := r.poll(cycleAnswer(200, body))
	if len(poll.normal) != len(items) || poll.peer.gateway != jwrTestGateway {
		r.t.Fatal("unverified poll")
	}
	return r.b.dispatchPolled(r.t.Context(), poll, r.commandClock)
}

// reply is the waiting answer of one command as "RESULT reason", or "".
func (r *importAgeRig) reply(id int) string {
	r.t.Helper()
	return strings.TrimSpace(jwrDB(r.t, r.b, `SELECT coalesce((SELECT json_extract(payload_json,'$.result')||' '||coalesce(json_extract(payload_json,'$.reason'),'')
 FROM command_ack_outbox WHERE command_id=? AND delivered_at IS NULL),'')`, fmt.Sprint(id)))
}

func (r *importAgeRig) want(id int, answer string) {
	r.t.Helper()
	if got := r.reply(id); got != answer {
		r.t.Errorf("command %d answered %q, want %q", id, got, answer)
	}
}

// unchanged runs effect and fails when it changed any table but the ledger
// and the ACK queue, or reached the radio.
func (r *importAgeRig) unchanged(what string, effect func()) {
	r.t.Helper()
	before := r.contents()
	r.radio.take()
	effect()
	if changed := changedTables(before, r.contents()); len(changed) != 0 {
		r.t.Errorf("%s changed %v", what, changed)
	}
	if calls := r.radio.take(); len(calls) != 0 {
		r.t.Errorf("%s reached the radio: %v", what, calls)
	}
}

// --- Commands ---

func importEvent(id int) string { return fmt.Sprintf("abcdef01-2345-4789-abcd-%012d", id) }

// importKey is the effect key the bound kinds are admitted with.
func importKey(id int, kind string) string {
	switch kind {
	case "VALVE_COMMAND", valveOpen, valveClose, cancelValveActuation:
		return "irrigation:manual:" + dispatchDevice + ":cloud:" + importEvent(id)
	case "SET_STREGA_TIMED_ACTION":
		return "action:" + dispatchDevice + ":timed_action:" + importEvent(id)
	case stregaPartialKind:
		return "action:" + dispatchDevice + ":partial_opening:" + importEvent(id)
	case stregaFlushingKind:
		return "action:" + dispatchDevice + ":flushing:" + importEvent(id)
	}
	if setting := boundSetting(kind); setting != "" {
		version, _ := new(big.Int).SetString(strings.ReplaceAll(importEvent(id), "-", ""), 16)
		return "config:" + dispatchDevice + ":" + setting + ":" + version.String()
	}
	return ""
}

// importItem is one leased delivery without its createdAt.
func importItem(id int, kind, payload, aggregate string) string {
	keyed, expires := "null", "null"
	payload += blankActor
	if key := importKey(id, kind); key != "" {
		keyed = `"` + key + `"`
		payload += `,"effect_key":` + keyed
		if !strings.HasPrefix(key, "config:") {
			expires = `"` + ownerExpiry + `"`
		}
	}
	return fmt.Sprintf(`{"commandId":%d,"eventUuid":%q,"commandType":%q,%s,"actorUserUuid":%q,"payload":{%s},"effectKey":%s,"expiresAt":%s,"leasedToGateway":%q}`,
		id, importEvent(id), kind, aggregate, grantAdmin, payload, keyed, expires, jwrTestGateway)
}

// dated adds createdAt, given as JSON; "" leaves it out.
func dated(created, item string) string {
	if created == "" {
		return item
	}
	return `{"createdAt":` + created + "," + item[1:]
}

const importDevice = `"aggregateType":"DEVICE","aggregateKey":"` + dispatchDevice + `"`

func importAggregate(kind, key string) string {
	return fmt.Sprintf(`"aggregateType":%q,"aggregateKey":%q`, kind, key)
}

// importSchedule is an "enable" of the trigger-based schedule.
func importSchedule(id int, kind, aggregate, zone, version string) string {
	if version != "" {
		version = "," + version
	}
	return importItem(id, kind, zone+version+`,"triggerMetric":"SWT_AVG","thresholdKpa":40,"durationMinutes":12,"enabled":true,"responseMode":"fixed"`, aggregate)
}

func importVersion(n int) string { return fmt.Sprintf(`"appliedSyncVersion":%d`, n) }

// importCommand is one command the age rule covers.
type importCommand struct {
	kind   string
	policy bool // needs a zone under a conditional policy
	item   func(id int) string
}

func importDeviceCommand(kind, payload string) importCommand {
	return importCommand{kind, false, func(id int) string { return importItem(id, kind, payload, importDevice) }}
}

var importWeekly = `,"schedule_uuid":"` + blankSchedule + `","kind":"WEEKLY","weekdays_mask":127,"start_time":"06:00","duration_minutes":10,"timezone":"Africa/Kampala","enabled":true`

// importCommands are the 15 covered kinds.
var importCommands = []importCommand{
	importDeviceCommand("UPSERT_VALVE_SCHEDULE", blankSnake+importWeekly),
	importDeviceCommand("DELETE_VALVE_SCHEDULE", blankSnake+`,"schedule_uuid":"`+blankSchedule+`"`),
	importDeviceCommand("SET_VALVE_SCHEDULER_STATUS", blankSnake+`,"status":"SKIP_TODAY"`),
	importDeviceCommand("RESEND_VALVE_PLAN", blankSnake),
	importDeviceCommand("UPSERT_VALVE_SETTINGS", blankSnake+`,"strega_generation":"GEN2"`),
	{"UPDATE_SCHEDULE", false, func(id int) string {
		return importSchedule(id, "UPDATE_SCHEDULE", importAggregate("SCHEDULE", jwrZoneA), blankZone, importVersion(id))
	}},
	{"UPSERT_SCHEDULE", false, func(id int) string {
		return importSchedule(id, "UPSERT_SCHEDULE", importAggregate("ZONE", jwrZoneA), blankZone, importVersion(id))
	}},
	{"UPSERT_IRRIGATION_POLICY", false, func(id int) string {
		return strings.ReplaceAll(upsertItem(id, editDisabled), pauseRequestID, fmt.Sprintf("44444444-4444-4444-8444-%012d", id))
	}},
	{"RETRY_IRRIGATION_VALVE", true, func(id int) string {
		return strings.ReplaceAll(retryItem(id), pauseRequestID, fmt.Sprintf("44444444-4444-4444-8444-%012d", id))
	}},
	importDeviceCommand("VALVE_COMMAND", blankSnake+`,"action":"OPEN_FOR_DURATION","duration_seconds":300`),
	importDeviceCommand("OPEN_FOR_DURATION", blankSnake+`,"duration_seconds":300`),
	importDeviceCommand("SET_STREGA_TIMED_ACTION", blankSnake+`,"action":"OPEN","duration_seconds":300`),
	importDeviceCommand("SET_STREGA_PARTIAL_OPENING", blankCamel+`,"action":"OPEN","percentage":50`),
	importDeviceCommand("SET_STREGA_FLUSHING", blankCamel+`,"returnPosition":"CLOSE","percentage":50`),
	importDeviceCommand("UC512_OPEN_FOR_DURATION", blankSnake+`,"duration_seconds":300`),
}

// importAccepted is the answer of a covered command that reaches its writer.
func importAccepted(kind string) string {
	switch kind {
	case "VALVE_COMMAND", valveOpen, "SET_STREGA_TIMED_ACTION":
		return "APPLIED transport_pending"
	case "UC512_OPEN_FOR_DURATION":
		return "REJECTED_PERMANENT no_dispatcher_on_gateway"
	}
	return "APPLIED"
}

// eachImportCommand runs check once per covered kind and shape, on one rig
// per shape for the plain kinds and one for those that need a policy.
func eachImportCommand(t *testing.T, check func(t *testing.T, r *importAgeRig, x importCommand, id int)) {
	for _, policy := range []bool{false, true} {
		eachImportShape(t, policy, func(t *testing.T, r *importAgeRig) {
			for i, x := range importCommands {
				if x.policy != policy {
					continue
				}
				t.Run(x.kind, func(t *testing.T) {
					outer := r.t
					r.t = t
					defer func() { r.t = outer }()
					check(t, r, x, 1000*(i+1))
				})
			}
		})
	}
}

func TestImportAgeRuleCovers(t *testing.T) {
	covered := map[string]bool{}
	for _, x := range importCommands {
		covered[x.kind] = true
	}
	if len(covered) != 15 {
		t.Fatal(len(covered))
	}
	for kind := range pendingRequiresDuration {
		if ageRuleCovers(kind) != covered[kind] {
			t.Error(kind, ageRuleCovers(kind))
		}
	}
}

// --- Row 21: the age rule ---

// Every covered command is refused unless it was created more than 60 seconds
// after the confirmation. Nothing but the refusal is written, and no frame
// is sent.
func TestImportOldWorkRefused(t *testing.T) {
	times := []string{importOld, `"2025-06-01T00:00:00Z"`, `"` + importConfirmedAt + `"`, `"2026-01-01T12:00:59Z"`, `"2026-01-01T12:01:00.000Z"`,
		"", "null", `""`, `"yesterday"`, "1767268920000", `{"at":"2026-01-01T12:01:30Z"}`,
		`"2026-01-01T14:01:30+02:00"`, `"2026-01-01T12:01:30+00:00"`, `"2026-01-01T12:01:30"`, `"2026-01-01T12:01:30z"`,
		`"2026-01-01 12:01:30Z"`, `"2026-01-01T12:01:30,5Z"`, `" 2026-01-01T12:01:30Z"`, `"2026-02-30T12:01:30Z"`}
	eachImportCommand(t, func(t *testing.T, r *importAgeRig, x importCommand, id int) {
		var items []string
		for i, created := range times {
			items = append(items, dated(created, x.item(id+i)))
		}
		r.unchanged("the old commands", func() { r.send(items...) })
		for i := range times {
			r.want(id+i, importRefused)
			r.check(fmt.Sprintf("SELECT command_type||' '||result FROM applied_commands WHERE command_id='%d'", id+i), x.kind+" REJECTED_PERMANENT")
		}
		if frames := r.downlinks(); len(frames) != 0 {
			t.Error(frames)
		}
		r.check("SELECT count(*) FROM valve_actuation_expectations", "0")
	})
}

// The named cases of row 21 in one poll: an "enable" of a disabled weekly
// schedule, a one-time open, openings from just before the confirmation with
// and without an expiry, a delete and another valve generation.
func TestImportOldWorkInOnePoll(t *testing.T) {
	eachImportShape(t, false, func(t *testing.T, r *importAgeRig) {
		open := importItem(3, valveOpen, blankSnake+`,"duration_seconds":300`, importDevice)
		r.unchanged("the poll", func() {
			r.send(dated(importOld, importItem(1, "UPSERT_VALVE_SCHEDULE", blankSnake+importWeekly, importDevice)),
				dated(importOld, importItem(2, "UPSERT_VALVE_SCHEDULE", blankSnake+`,"schedule_uuid":"66666666-6666-4666-8666-666666666666","kind":"ONCE","fire_at":"2026-01-01T13:00:00Z","duration_minutes":10,"timezone":"UTC","enabled":true`, importDevice)),
				dated(importOld, open),
				dated(importOld, strings.Replace(importItem(4, valveOpen, blankSnake+`,"duration_seconds":300`, importDevice), `"expiresAt":"`+ownerExpiry+`"`, `"expiresAt":null`, 1)),
				dated(importOld, importItem(5, "DELETE_VALVE_SCHEDULE", blankSnake+`,"schedule_uuid":"`+blankSchedule+`"`, importDevice)),
				dated(importOld, importItem(6, "UPSERT_VALVE_SETTINGS", blankSnake+`,"strega_generation":"GEN2"`, importDevice)))
		})
		for id := 1; id <= 6; id++ {
			r.want(id, importRefused)
		}
		// An opening past its own expiry keeps today's answer.
		r.send(dated(importOld, strings.Replace(importItem(7, valveOpen, blankSnake+`,"duration_seconds":300`, importDevice), ownerExpiry, "2026-01-01T12:00:30.000Z", 1)))
		r.want(7, "EXPIRED effect_expired")
	})
}

// A refused opening or setting is stored with the admitted effect key and
// device; the other kinds have no key of their own.
func TestImportRefusalStored(t *testing.T) {
	eachImportCommand(t, func(t *testing.T, r *importAgeRig, x importCommand, id int) {
		r.send(dated(importOld, x.item(id)))
		r.check(fmt.Sprintf("SELECT coalesce(effect_key,'') FROM applied_commands WHERE command_id='%d'", id), importKey(id, x.kind))
		if importKey(id, x.kind) != "" {
			r.check(fmt.Sprintf("SELECT device_eui FROM applied_commands WHERE command_id='%d'", id), dispatchDevice)
		}
	})
}

// The refusal precedes the device lookup; a new command for a device that is
// not here still gets device_not_found.
func TestImportUnknownDeviceOrder(t *testing.T) {
	eachImportShape(t, false, func(t *testing.T, r *importAgeRig) {
		historyRun(t, r.b, "UPDATE devices SET deleted_at='past'")
		for i, x := range importCommands {
			if !strings.Contains(x.item(1), `"aggregateType":"DEVICE"`) || x.kind == "UC512_OPEN_FOR_DURATION" {
				continue
			}
			old, fresh := 100+i, 200+i
			r.unchanged(x.kind, func() { r.send(dated(importOld, x.item(old)), dated(importNew, x.item(fresh))) })
			r.want(old, importRefused)
			r.want(fresh, importGone)
		}
	})
}

// --- Row 22: new work ---

// The same commands created 61 seconds after the confirmation reach their
// writers, and a second delivery has no second effect.
func TestImportNewWorkApplied(t *testing.T) {
	eachImportCommand(t, func(t *testing.T, r *importAgeRig, x importCommand, id int) {
		r.send(dated(importNew, x.item(id)))
		r.want(id, importAccepted(x.kind))
		answer := jwrDB(t, r.b, pendingAck(fmt.Sprint(id)))
		r.unchanged("the second delivery", func() { r.send(dated(importNew, x.item(id))) })
		r.check(pendingAck(fmt.Sprint(id)), answer)
	})
}

// A weekly "enable" is stored and programmed once, and an open sends one
// frame. One millisecond more than the margin is enough.
func TestImportNewWorkOnce(t *testing.T) {
	eachImportShape(t, false, func(t *testing.T, r *importAgeRig) {
		enable := dated(`"2026-01-01T12:01:00.001Z"`, importItem(1, "UPSERT_VALVE_SCHEDULE", blankSnake+importWeekly, importDevice))
		r.radio.take()
		r.send(enable, enable)
		r.want(1, "APPLIED")
		stockCalls(t, r.radio, []string{"get " + dispatchDevice, "flush " + dispatchDevice})
		r.check("SELECT group_concat(schedule_uuid||' '||enabled) FROM valve_schedules", blankSchedule+" 1")
		pushes := jwrDB(t, r.b, "SELECT count(*) FROM valve_schedule_pushes")
		r.restart()
		r.send(enable)
		stockCalls(t, r.radio, nil)
		r.check("SELECT count(*) FROM valve_schedule_pushes", pushes)

		open := dated(importNew, importItem(2, valveOpen, blankSnake+`,"duration_seconds":300`, importDevice))
		r.send(open, open)
		r.restart()
		r.send(open)
		if _, frames := r.radio.takeAll(); len(frames) != 1 {
			t.Error(frames)
		}
		r.check("SELECT count(*) FROM valve_actuation_expectations", "1")
	})
}

// On a card that was not imported nothing changes: old work still runs.
func TestImportGuardOffOnOrdinaryCard(t *testing.T) {
	eachImportShape(t, false, func(t *testing.T, r *importAgeRig) {
		if err := os.RemoveAll(imagePath("/data/osi-import")); err != nil {
			t.Fatal(err)
		}
		writeImportFile(t, "/proc/cmdline", "console=tty1 osi.import=10 rootwait\n")
		r.send(dated(importOld, importItem(1, "UPSERT_VALVE_SCHEDULE", blankSnake+importWeekly, importDevice)),
			dated("", importSchedule(2, "UPSERT_SCHEDULE", importAggregate("ZONE", jwrZoneA), blankZone, "")))
		r.want(1, "APPLIED")
		r.want(2, "APPLIED")
		// The kernel command line alone marks an imported card.
		writeImportFile(t, "/proc/cmdline", "console=tty1 osi.import=1 rootwait\n")
		r.send(dated(importNew, importItem(3, "UPSERT_VALVE_SCHEDULE", blankSnake+importWeekly, importDevice)))
		r.want(3, importRefused)
	})
}

// --- Row 23: confirmed.json ---

const importAgeTestManifest = `{"createdAt":"2026-01-01T10:00:00Z","installationUuid":null,"files":[{"path":"/data/db/farming.db","size":1}]}`

func importSum(content string) string {
	sum := sha256.Sum256([]byte(content))
	return hex.EncodeToString(sum[:])
}

// importBadConfirmations are files that must keep the rule on.
func importBadConfirmations() map[string]string {
	hash := strings.Repeat("a", 64)
	good := confirmationJSON(importConfirmedAt, "trusted", hash)
	edit := func(from, to string) string { return strings.Replace(good, from, to, 1) }
	return map[string]string{
		"empty": "", "cut off": good[:40], "not an object": "[" + good + "]", "null": "null", "text": `"trusted"`,
		"byte-order mark": "\ufeff" + good, "trailing data": good + "{}", "invalid UTF-8": edit(grantAdmin, "\xff"),
		"unknown key": edit(`{`, `{"note":"x",`), "duplicate key": edit(`{`, `{"clock":"trusted",`),
		"no confirmedAt":         edit(`"confirmedAt":"`+importConfirmedAt+`",`, ""),
		"null confirmedAt":       edit(`"`+importConfirmedAt+`"`, "null"),
		"number confirmedAt":     edit(`"`+importConfirmedAt+`"`, "1767268800000"),
		"no milliseconds":        edit(".000Z", "Z"),
		"microseconds":           edit(".000Z", ".000000Z"),
		"offset":                 edit(".000Z", ".000+00:00"),
		"no such day":            edit("01-01T", "02-30T"),
		"no clock":               edit(`"clock":"trusted",`, ""),
		"unknown clock":          edit(`"trusted"`, `"Trusted"`),
		"empty confirmedBy":      edit(grantAdmin, ""),
		"null confirmedBy":       edit(`"`+grantAdmin+`"`, "null"),
		"upper-case hash":        edit(hash, strings.Repeat("A", 64)),
		"short hash":             edit(hash, hash[1:]),
		"never_linked, no proof": edit("trusted", "never_linked"),
	}
}

func TestImportAgeConfirmationStrict(t *testing.T) {
	t.Setenv("OSI_EDGE_DATA_ROOT", t.TempDir())
	if _, err := readImportAgeConfirmation(); err == nil {
		t.Error("a missing file was read")
	}
	for name, content := range importBadConfirmations() {
		writeImportFile(t, "/data/osi-import/confirmed.json", content)
		if _, err := readImportAgeConfirmation(); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
	// Whitespace around the object and any key order are ordinary JSON.
	writeImportFile(t, "/data/osi-import/confirmed.json", " "+confirmationJSON(importConfirmedAt, "trusted", strings.Repeat("0", 64))+"\n")
	if c, err := readImportAgeConfirmation(); err != nil || c.neverLinked || valveISO(c.at) != importConfirmedAt {
		t.Error(c, err)
	}
	if err := os.Remove(imagePath("/data/osi-import/confirmed.json")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(imagePath("/data/osi-import/confirmed.json"), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := readImportAgeConfirmation(); err == nil {
		t.Error("a directory was read")
	}
}

// Without a valid confirmation there is no time to compare with, so every
// covered command is refused, however new. The commands that stop water work.
func TestImportUnreadableConfirmation(t *testing.T) {
	bad := importBadConfirmations()
	for name, content := range map[string]string{"missing": "", "damaged": bad["cut off"], "unknown key": bad["unknown key"]} {
		t.Run(name, func(t *testing.T) {
			broken := func(r *importAgeRig) {
				if name == "missing" {
					if err := os.Remove(imagePath("/data/osi-import/confirmed.json")); err != nil {
						t.Fatal(err)
					}
					return
				}
				r.confirm(content)
			}
			eachImportCommand(t, func(t *testing.T, r *importAgeRig, x importCommand, id int) {
				broken(r)
				r.unchanged(x.kind, func() { r.send(dated(importNew, x.item(id))) })
				r.want(id, importRefused)
				r.confirm("")
			})
			eachImportShape(t, false, func(t *testing.T, r *importAgeRig) {
				broken(r)
				importStopsWater(r)
			})
			eachImportShape(t, true, func(t *testing.T, r *importAgeRig) {
				broken(r)
				importPauses(r)
			})
		})
	}
}

// CLOSE, cancel and pause pass however old they are.
func TestImportStopsWaterAlways(t *testing.T) {
	eachImportShape(t, false, func(_ *testing.T, r *importAgeRig) { importStopsWater(r) })
	eachImportShape(t, true, func(_ *testing.T, r *importAgeRig) { importPauses(r) })
}

func importStopsWater(r *importAgeRig) {
	r.t.Helper()
	r.radio.take()
	r.send(dated(importOld, importItem(1, valveClose, blankSnake, importDevice)))
	r.want(1, "APPLIED")
	stockCalls(r.t, r.radio, []string{"enqueue 1 30"})
	historyRun(r.t, r.b, "DELETE FROM valve_actuation_expectations", strings.Replace(editPending, ",11,", ",1,", 1))
	r.send(dated(importOld, importItem(2, cancelValveActuation, blankSnake+`,"expectation_id":"pending"`, importDevice)))
	r.want(2, "APPLIED")
	r.check("SELECT reconciliation_state FROM valve_actuation_expectations", "CANCELLED")
}

func importPauses(r *importAgeRig) {
	r.t.Helper()
	r.send(dated(importOld, strings.Replace(pausePollItem, `"expected_policy_version":null,"appliedSyncVersion":0,`, `"expected_policy_version":null,`, 1)))
	r.want(87, "APPLIED")
	r.check("SELECT enabled FROM irrigation_policies", "0")
}

// The rule is off only for a farm proven never linked: the confirmation says
// so and the confirmed manifest has no installation.
func TestImportNeverLinked(t *testing.T) {
	linked := strings.Replace(importAgeTestManifest, "null", `"`+grantAdmin+`"`, 1)
	for _, x := range []struct {
		name, file, manifest, hash string
		off                        bool
	}{
		{"started", "manifest.started", importAgeTestManifest, importSum(importAgeTestManifest), true},
		{"not renamed", "manifest", importAgeTestManifest, importSum(importAgeTestManifest), true},
		{"linked farm", "manifest.started", linked, importSum(linked), false},
		{"no manifest", "", "", importSum(importAgeTestManifest), false},
		{"another manifest", "manifest.started", importAgeTestManifest, importSum(linked), false},
		{"no installationUuid", "manifest.started", `{"files":[]}`, importSum(`{"files":[]}`), false},
		{"duplicate key", "manifest.started", `{"installationUuid":"x",` + importAgeTestManifest[1:], importSum(`{"installationUuid":"x",` + importAgeTestManifest[1:]), false},
		{"nested duplicate key", "manifest.started", strings.Replace(importAgeTestManifest, `"size":1`, `"size":1,"size":1`, 1), importSum(strings.Replace(importAgeTestManifest, `"size":1`, `"size":1,"size":1`, 1)), false},
		{"trailing data", "manifest.started", importAgeTestManifest + "1", importSum(importAgeTestManifest + "1"), false},
	} {
		t.Run(x.name, func(t *testing.T) {
			eachImportShape(t, false, func(t *testing.T, r *importAgeRig) {
				if x.file != "" {
					writeImportFile(t, "/data/osi-import/"+x.file, x.manifest)
				}
				r.confirm(confirmationJSON(importConfirmedAt, "never_linked", x.hash))
				old, fresh := importRefused, importRefused
				if x.off {
					old, fresh = "APPLIED", "APPLIED"
				}
				r.send(dated(importOld, importItem(1, "UPSERT_VALVE_SCHEDULE", blankSnake+importWeekly, importDevice)),
					dated(importNew, importItem(2, "RESEND_VALVE_PLAN", blankSnake, importDevice)))
				r.want(1, old)
				r.want(2, fresh)
			})
		})
	}
}

// A check that cannot be made counts as imported; only "does not exist" on
// both sides does not.
func TestImportedCardFailsClosed(t *testing.T) {
	for _, x := range []struct {
		name  string
		setup func(root string) error
		want  bool
	}{
		{"nothing there", func(string) error { return nil }, false},
		{"other words", func(string) error {
			writeImportFile(t, "/proc/cmdline", "osi.import=10 xosi.import=1 osi.import osi.import=0")
			return nil
		}, false},
		{"word", func(string) error { writeImportFile(t, "/proc/cmdline", "a=b\tosi.import=1\n"); return nil }, true},
		{"folder", func(root string) error { return os.MkdirAll(root+"/data/osi-import", 0o700) }, true},
		{"dangling link", func(root string) error {
			if err := os.MkdirAll(root+"/data", 0o700); err != nil {
				return err
			}
			return os.Symlink("gone", root+"/data/osi-import")
		}, true},
		{"folder not checkable", func(root string) error { return os.WriteFile(root+"/data", nil, 0o600) }, true},
		{"command line not readable", func(root string) error { return os.MkdirAll(root+"/proc/cmdline", 0o700) }, true},
	} {
		t.Run(x.name, func(t *testing.T) {
			root := t.TempDir()
			t.Setenv("OSI_EDGE_DATA_ROOT", root)
			if err := x.setup(root); err != nil {
				t.Fatal(err)
			}
			if got := importedCard(); got != x.want {
				t.Error(got)
			}
			if got := readImportAgeCard(); got.imported != x.want || got.ageRuleOff || !got.confirmedAt.IsZero() {
				t.Error(got)
			}
		})
	}
}

// --- Rows 24 and 25: force sync ---

// localSchedule stores the card's own trigger-based schedule of zone A,
// disabled, as the farmer left it.
func (r *importAgeRig) localSchedule(version int) {
	r.t.Helper()
	historyRun(r.t, r.b, "DELETE FROM irrigation_schedules", fmt.Sprintf(`INSERT INTO irrigation_schedules(irrigation_zone_id,trigger_metric,threshold_kpa,duration_minutes,enabled,response_mode,sync_version)
 VALUES(1,'SWT_AVG',40,12,0,'fixed',%d)`, version))
}

// The cloud repeats a refused "enable" with a new ID and a new time after the
// farmer edited the schedule here. It stays refused, also in the poll that
// brought the original and after a restart.
func TestImportForceSyncCopyRefused(t *testing.T) {
	for _, together := range []bool{false, true} {
		t.Run(fmt.Sprintf("same poll %v", together), func(t *testing.T) {
			eachImportShape(t, false, func(t *testing.T, r *importAgeRig) {
				enable := func(id int, created string) string {
					return dated(created, importSchedule(id, "UPSERT_SCHEDULE", importAggregate("ZONE", jwrZoneA), blankZone, importVersion(8)))
				}
				r.localSchedule(5)
				if together {
					r.unchanged("the poll", func() { r.send(enable(1, importOld), enable(2, importNew)) })
				} else {
					r.unchanged("the original", func() { r.send(enable(1, importOld)) })
					r.localSchedule(6)
					r.unchanged("the copy", func() { r.send(enable(2, importNew)) })
				}
				r.want(1, importRefused)
				r.want(2, importRefused)
				r.localSchedule(6)
				r.restart()
				r.unchanged("the copy after a restart", func() { r.send(enable(3, importNew)) })
				r.want(3, importRefused)
				r.check(legacyRowSQL, `["SWT_AVG",40.0,12,0,"fixed",6]`)
			})
		})
	}
}

// One force sync can repeat a schedule change under another command type,
// aggregate type and spelling of the zone. Each answer repeats the aggregate
// fields exactly as they arrived.
func TestImportForceSyncAcrossKinds(t *testing.T) {
	compact := strings.ReplaceAll(importZone, "-", "")
	spellings := []string{importZone, compact, strings.ToUpper(importZone), strings.ToUpper(compact)}
	type form struct{ kind, aggregate string }
	zone, others := form{"UPSERT_SCHEDULE", "ZONE"}, []form{{"UPSERT_SCHEDULE", "SCHEDULE"}, {"UPDATE_SCHEDULE", "SCHEDULE"}}
	check := func(t *testing.T, refused, copied form, first, second string) {
		eachImportShape(t, false, func(t *testing.T, r *importAgeRig) {
			historyRun(t, r.b, "UPDATE irrigation_zones SET zone_uuid='"+importZone+"' WHERE id=1")
			r.localSchedule(5)
			r.send(dated(importOld, importSchedule(1, refused.kind, importAggregate(refused.aggregate, first), `"zoneUuid":"`+first+`"`, importVersion(8))))
			r.unchanged("the copy", func() {
				r.send(dated(importNew, importSchedule(2, copied.kind, importAggregate(copied.aggregate, second), `"zone_uuid":"`+second+`"`, importVersion(7))))
			})
			for id, want := range map[int]string{1: refused.aggregate + " " + first, 2: copied.aggregate + " " + second} {
				r.want(id, importRefused)
				for _, stored := range []string{"SELECT payload_json FROM command_ack_outbox", "SELECT result_detail FROM applied_commands"} {
					ack := jwoTestParse(t, jwrDB(t, r.b, stored+fmt.Sprintf(" WHERE command_id='%d'", id)))
					if got := ack.Get("aggregateType").MustString() + " " + ack.Get("aggregateKey").MustString(); got != want {
						t.Errorf("command %d answers %q, want %q", id, got, want)
					}
				}
			}
		})
	}
	for _, other := range others {
		for i, spelling := range spellings {
			t.Run(fmt.Sprintf("%s %s %d", other.kind, other.aggregate, i), func(t *testing.T) {
				check(t, zone, other, importZone, spelling)
				check(t, other, zone, spelling, importZone)
			})
		}
	}
}

// importZone has letters, so that its upper-case form differs.
const importZone = "abcdefab-cdef-4abc-8def-abcdefabcdef"

const importEnabled = "SELECT coalesce((SELECT enabled||' '||sync_version FROM irrigation_schedules WHERE irrigation_zone_id=%d),'none')"

// Only a version above every refused one of the zone passes, and it is
// applied once. Another zone is not affected.
func TestImportForceSyncVersions(t *testing.T) {
	eachImportShape(t, false, func(t *testing.T, r *importAgeRig) {
		change := func(id int, zone string, version int) string {
			return dated(importNew, importSchedule(id, "UPSERT_SCHEDULE", importAggregate("SCHEDULE", zone), `"zoneUuid":"`+zone+`"`, importVersion(version)))
		}
		r.localSchedule(5)
		for id, version := range map[int]int{1: 8, 2: 6} {
			r.send(strings.Replace(change(id, jwrZoneA, version), importNew, importOld, 1))
			r.check(fmt.Sprintf("SELECT json_extract(result_detail,'$.requestedSyncVersion') FROM applied_commands WHERE command_id='%d'", id), fmt.Sprint(version))
		}
		r.unchanged("versions up to the refused one", func() {
			r.send(change(3, jwrZoneA, 5), change(4, jwrZoneA, 6), change(5, jwrZoneA, 7), change(6, jwrZoneA, 8))
		})
		for id := 3; id <= 6; id++ {
			r.want(id, importRefused)
		}
		r.send(change(7, jwrZoneB, 3))
		r.want(7, "APPLIED")
		r.check(fmt.Sprintf(importEnabled, 2), "1 3")

		r.send(change(8, jwrZoneA, 9))
		r.want(8, "APPLIED")
		r.check(fmt.Sprintf(importEnabled, 1), "1 9")
		r.restart()
		r.unchanged("the second delivery", func() { r.send(change(8, jwrZoneA, 9)) })
		r.want(8, "APPLIED")

		// At the card's own version the writer decides, as on any card: the
		// same content is confirmed, another content is refused.
		r.unchanged("the card's own version", func() {
			r.send(change(9, jwrZoneA, 9), strings.Replace(change(10, jwrZoneA, 9), `"thresholdKpa":40`, `"thresholdKpa":55`, 1))
		})
		r.want(9, "APPLIED")
		r.want(10, "REJECTED_PERMANENT version_conflict")
	})
}

// A version or a zone that cannot be compared is refused, with or without an
// earlier refusal, and a version that is not a positive integer is not stored.
func TestImportForceSyncUnclear(t *testing.T) {
	eachImportShape(t, false, func(t *testing.T, r *importAgeRig) {
		id := 0
		refused := func(what, aggregate, zone, version string, stored string) {
			t.Helper()
			for _, kind := range []string{"UPSERT_SCHEDULE", "UPDATE_SCHEDULE"} {
				for _, created := range []string{importNew, importOld} {
					id++
					item := dated(created, importSchedule(id, kind, aggregate, zone, version))
					r.unchanged(what, func() { r.send(item) })
					r.want(id, importRefused)
					historyRun(t, r.b, "DELETE FROM command_ack_outbox")
					r.unchanged(what+", redelivered", func() { r.withoutImport(func() { r.send(item) }) })
					r.want(id, importRefused)
					r.check(fmt.Sprintf("SELECT coalesce(json_extract(result_detail,'$.requestedSyncVersion'),'none') FROM applied_commands WHERE command_id='%d'", id), stored)
				}
			}
		}
		here := importAggregate("SCHEDULE", jwrZoneA)
		for _, version := range []string{"", `"appliedSyncVersion":null`, `"appliedSyncVersion":0`, `"appliedSyncVersion":-1`, `"appliedSyncVersion":1.5`, `"appliedSyncVersion":"x"`} {
			refused("version "+version, here, blankZone, version, "none")
		}
		refused("no zone", `"aggregateType":"SCHEDULE","aggregateKey":null`, `"note":1`, importVersion(9), "9")
		refused("two zones", importAggregate("SCHEDULE", jwrZoneB), blankZone, importVersion(9), "9")
		refused("two zones in the payload", here, blankZone+`,"zone_uuid":"`+jwrZoneB+`"`, importVersion(9), "9")
		refused("a key that is no zone", importAggregate("SCHEDULE", "1"), blankZone, importVersion(9), "9")
		refused("a local zone that is not the key", here, `"zoneId":2`, importVersion(9), "9")
		refused("an unknown local zone", `"aggregateType":"SCHEDULE","aggregateKey":null`, `"zoneId":99`, importVersion(9), "9")
		r.check("SELECT count(*) FROM applied_commands WHERE result_detail LIKE '%SyncVersion\":0%' OR result_detail LIKE '%requested_sync_version%'", "0")
		r.check("SELECT count(*) FROM irrigation_schedules", "0")
	})
}

// Without an aggregate key the zone's own UUID is answered and stored, so a
// later copy still finds the refusal. A numeric zone is the local one.
func TestImportForceSyncZoneSources(t *testing.T) {
	const noKey = `"aggregateType":"SCHEDULE","aggregateKey":null`
	for name, zone := range map[string]string{"payload UUID": blankZone, "local number": `"zoneId":1`, "local number as text": `"zone_id":"1"`} {
		t.Run(name, func(t *testing.T) {
			eachImportShape(t, false, func(t *testing.T, r *importAgeRig) {
				r.send(dated(importOld, importSchedule(1, "UPDATE_SCHEDULE", noKey, zone, importVersion(8))),
					dated(importNew, importSchedule(2, "UPSERT_SCHEDULE", importAggregate("ZONE", jwrZoneA), blankZone, importVersion(8))),
					dated(importNew, importSchedule(3, "UPDATE_SCHEDULE", noKey, zone, importVersion(9))))
				r.want(1, importRefused)
				r.want(2, importRefused)
				r.want(3, "APPLIED")
				r.check("SELECT json_extract(payload_json,'$.aggregateKey') FROM command_ack_outbox WHERE command_id='1'", jwrZoneA)
			})
		})
	}
}

// --- Row 26: a known command ID ---

// Every kind that was applied keeps its answer when its ACK was lost, also
// with an old createdAt, after its device was removed and after a restart.
func TestImportKnownIDKeepsAnswer(t *testing.T) {
	eachImportCommand(t, func(t *testing.T, r *importAgeRig, x importCommand, id int) {
		r.send(dated(importNew, x.item(id)))
		answer := r.reply(id)
		if answer == "" || answer == importRefused {
			t.Fatal(answer)
		}
		historyRun(t, r.b, "UPDATE devices SET deleted_at='past' WHERE deveui='"+dispatchDevice+"'")
		for _, restarted := range []bool{false, true} {
			if restarted {
				r.restart()
			}
			for _, text := range []bool{false, true} {
				item := x.item(id)
				if text {
					item = strings.NewReplacer(fmt.Sprintf(`"commandId":%d,`, id), fmt.Sprintf(`"commandId":"%d",`, id),
						fmt.Sprintf(`"command_id":%d,`, id), fmt.Sprintf(`"command_id":"%d",`, id)).Replace(item)
				}
				historyRun(t, r.b, "DELETE FROM command_ack_outbox")
				r.unchanged("the redelivery", func() { r.send(dated(importOld, item)) })
				r.want(id, answer)
			}
		}
		historyRun(t, r.b, "UPDATE devices SET deleted_at=NULL WHERE deveui='"+dispatchDevice+"'")
	})
}

// A known effect under a new command ID gets the original answer too.
func TestImportKnownEffectKeepsAnswer(t *testing.T) {
	eachImportCommand(t, func(t *testing.T, r *importAgeRig, x importCommand, id int) {
		if importKey(id, x.kind) == "" {
			return
		}
		r.send(dated(importNew, x.item(id)))
		r.want(id, importAccepted(x.kind))
		historyRun(t, r.b, "UPDATE devices SET deleted_at='past' WHERE deveui='"+dispatchDevice+"'")
		again := strings.Replace(x.item(id), fmt.Sprintf(`"commandId":%d`, id), fmt.Sprintf(`"commandId":%d`, id+1), 1)
		r.unchanged("the repeated effect", func() { r.send(dated(importOld, again)) })
		r.want(id+1, importAccepted(x.kind))
		historyRun(t, r.b, "UPDATE devices SET deleted_at=NULL WHERE deveui='"+dispatchDevice+"'")
	})
}

// A schedule change that was applied keeps its answer although a later
// version of the zone was refused since.
func TestImportKnownForceSyncCopy(t *testing.T) {
	eachImportShape(t, false, func(t *testing.T, r *importAgeRig) {
		change := func(id, version int, created string) string {
			return dated(created, importSchedule(id, "UPSERT_SCHEDULE", importAggregate("ZONE", jwrZoneA), blankZone, importVersion(version)))
		}
		r.send(change(1, 7, importNew), change(2, 8, importOld), change(3, 8, importNew))
		for range 2 {
			historyRun(t, r.b, "DELETE FROM command_ack_outbox")
			r.unchanged("the redelivery", func() { r.send(change(1, 7, importOld), change(2, 8, importNew), change(3, 8, importNew)) })
			r.want(1, "APPLIED")
			r.want(2, importRefused)
			r.want(3, importRefused)
			r.restart()
		}
	})
}

// An opening whose outcome is still open is recovered from its own row, on an
// imported card exactly as on any other.
func TestImportOpenOwnerRecovered(t *testing.T) {
	for _, state := range []string{"IN_PROGRESS", "UNKNOWN"} {
		for _, minutes := range []int{2, 10} {
			t.Run(fmt.Sprintf("%s at 12:%02d", state, minutes), func(t *testing.T) {
				for _, shape := range importShapes {
					outcome := func(imported bool) string {
						r := newImportAgeRig(t, shape, false)
						if !imported {
							if err := os.RemoveAll(imagePath("/data/osi-import")); err != nil {
								t.Fatal(err)
							}
						}
						seedOwner(t, r.cycleRig)
						historyRun(t, r.b, "UPDATE applied_commands SET result='"+state+"' WHERE command_id='9'", "UPDATE devices SET deleted_at='past'")
						r.now = time.Date(2026, 1, 1, 12, minutes, 0, 0, time.UTC)
						r.send(dated(importOld, ownerPollRaw))
						r.restart()
						r.send(dated(importOld, ownerPollRaw))
						if calls := r.radio.take(); len(calls) != 0 {
							t.Error(calls)
						}
						return jwrDB(t, r.b, `SELECT (SELECT json_group_array(json_array(command_id,result,result_detail)) FROM applied_commands)
 ||(SELECT json_group_array(json_array(command_id,payload_json)) FROM command_ack_outbox)||(SELECT json_group_array(reconciliation_state) FROM valve_actuation_expectations)`)
					}
					ordinary, imported := outcome(false), outcome(true)
					if imported != ordinary || strings.Contains(imported, issuedBeforeImport) || strings.Contains(imported, deviceNotFound) {
						t.Errorf("%s: imported card %s, ordinary card %s", shape, imported, ordinary)
					}
				}
			})
		}
	}
}

// A row of the other kinds that is not finished belongs to its family, which
// does the same as on an ordinary card. No refusal is stored over it.
func TestImportUnfinishedRowLeftToFamily(t *testing.T) {
	eachImportCommand(t, func(t *testing.T, r *importAgeRig, x importCommand, id int) {
		if answeredByBound(x.kind) {
			return
		}
		historyRun(t, r.b, fmt.Sprintf(`INSERT INTO applied_commands(command_id,device_eui,command_type,applied_at,result,result_detail,originator)
 VALUES('%d','%s','%s','%s','IN_PROGRESS','{"commandId":%d,"result":"IN_PROGRESS"}','edge')`, id, dispatchDevice, x.kind, dispatchDate, id))
		outcome := func() string {
			var err error
			historyRun(t, r.b, "DELETE FROM command_ack_outbox")
			r.unchanged("the delivery", func() { err = r.dispatch(dated(importOld, x.item(id))) })
			return fmt.Sprint(err, r.reply(id), jwrDB(t, r.b, fmt.Sprintf("SELECT result||result_detail FROM applied_commands WHERE command_id='%d'", id)))
		}
		imported := outcome()
		r.withoutImport(func() {
			if ordinary := outcome(); imported != ordinary || strings.Contains(imported, issuedBeforeImport) {
				t.Errorf("imported card %s, ordinary card %s", imported, ordinary)
			}
		})
	})
}

// --- Row 27: a refusal whose ACK was lost ---

// A refusal is final: the same ID gets the same answer after a restart, with
// a new createdAt and when the rule no longer applies.
func TestImportRefusalRepeated(t *testing.T) {
	eachImportCommand(t, func(t *testing.T, r *importAgeRig, x importCommand, id int) {
		r.send(dated(importOld, x.item(id)))
		stored := fmt.Sprintf("SELECT json_remove(payload_json,'$.appliedAt','$.duplicate') FROM command_ack_outbox WHERE delivered_at IS NULL AND command_id='%d'", id)
		answer := jwrDB(t, r.b, stored)
		for _, created := range []string{importOld, importNew} {
			historyRun(t, r.b, "DELETE FROM command_ack_outbox")
			r.unchanged("the redelivery", func() { r.send(dated(created, x.item(id))) })
			r.check(stored, answer)
			r.want(id, importRefused)
			r.restart()
		}
		// Also when its writer would now ask for a retry: the zones and the
		// cloud's capabilities are gone.
		capabilities := jwrDB(t, r.b, "SELECT peer_capabilities_json FROM sync_link_state")
		historyRun(t, r.b, "UPDATE irrigation_zones SET deleted_at='past'", "UPDATE sync_link_state SET peer_capabilities_json='[]'")
		r.unchanged("the redelivery without a zone", func() { r.send(dated(importNew, x.item(id))) })
		r.want(id, importRefused)
		r.withoutImport(func() {
			r.unchanged("the redelivery without the rule", func() { r.send(dated(importNew, x.item(id))) })
			r.want(id, importRefused)
		})
		historyRun(t, r.b, "UPDATE irrigation_zones SET deleted_at=NULL", "UPDATE sync_link_state SET peer_capabilities_json='"+capabilities+"'")
	})
}

// An opening that is not addressed to this gateway, or whose envelope does
// not hold together, stays without an answer: neither check speaks for it.
func TestImportUnadmittedOpeningSilent(t *testing.T) {
	for name, edit := range map[string][2]string{
		"another gateway": {`"leasedToGateway":"` + jwrTestGateway, `"leasedToGateway":"0016C001F1000002`},
		"no lease":        {`"leasedToGateway":"` + jwrTestGateway + `"`, `"leasedToGateway":null`},
		"no event":        {`"eventUuid":"` + importEvent(1) + `"`, `"eventUuid":null`},
		"another key":     {`"effectKey":"` + importKey(1, valveOpen), `"effectKey":"` + importKey(2, valveOpen)},
	} {
		t.Run(name, func(t *testing.T) {
			eachImportShape(t, false, func(t *testing.T, r *importAgeRig) {
				good := importItem(1, valveOpen, blankSnake+`,"duration_seconds":300`, importDevice)
				bad := strings.Replace(good, edit[0], edit[1], 1)
				if bad == good {
					t.Fatal("fixture unchanged")
				}
				historyRun(t, r.b, "UPDATE devices SET deleted_at='past'")
				r.unchanged("the delivery", func() { r.send(dated(importOld, bad), dated(importNew, bad)) })
				r.check("SELECT (SELECT count(*) FROM applied_commands)||' '||(SELECT count(*) FROM command_ack_outbox)", "0 0")
				// The admitted delivery is refused, and a bad one still gets
				// nothing afterwards.
				r.send(dated(importOld, good))
				r.want(1, importRefused)
				historyRun(t, r.b, "DELETE FROM command_ack_outbox")
				r.send(dated(importOld, bad))
				r.want(1, "")
			})
		})
	}
}

// A command without a usable ID can neither be refused nor remembered.
func TestImportMalformedIDSilent(t *testing.T) {
	eachImportShape(t, false, func(t *testing.T, r *importAgeRig) {
		var items []string
		for _, id := range []string{"0", "-1", "1.5", "9007199254740992", `"x"`, `""`, "null", "true"} {
			for _, x := range importCommands {
				if x.policy {
					continue
				}
				items = append(items, dated(importOld, strings.Replace(x.item(1), `"commandId":1,`, `"commandId":`+id+`,`, 1)))
			}
		}
		r.unchanged("the deliveries", func() { r.send(items...) })
		r.check("SELECT (SELECT count(*) FROM applied_commands)||' '||(SELECT count(*) FROM command_ack_outbox)", "0 0")
	})
}

// --- Row 28: work that does not water ---

// Old names, a calibration, a device removal and a reboot are applied once
// the hold ends; they cannot open a valve.
func TestImportOtherOldWorkApplied(t *testing.T) {
	eachImportShape(t, false, func(t *testing.T, r *importAgeRig) {
		fired := make(chan struct{}, 2)
		r.b.systemReboot = func() { fired <- struct{}{} }
		r.send(dated(importOld, dispatchName(1, false, grantAdmin, "North")), dated(importOld, dispatchName(2, true, grantAdmin, "Valve one")),
			dated(importOld, wmMessage(3, wmSet, 0)), dated(importOld, unclaimItem(4, `{"device_eui":"`+membershipFree+`","gateway_device_eui":"`+jwrTestGateway+`"}`)),
			dated(importOld, `{"commandId":5,"commandType":"REBOOT","eventUuid":"e5","payload":{}}`))
		for id := 1; id <= 5; id++ {
			r.want(id, "APPLIED")
		}
		r.check("SELECT name FROM irrigation_zones WHERE id=1", "North")
		r.check("SELECT name FROM devices WHERE deveui='"+dispatchDevice+"'", "Valve one")
		r.check("SELECT count(*) FROM devices WHERE deveui='"+membershipFree+"' AND user_id IS NULL", "1")
		select {
		case <-fired:
		case <-time.After(30 * time.Second):
			t.Error("no reboot")
		}
	})
}

// --- Old work outside the age rule that changes a later watering ---

// Four uncovered kinds change what the 06:00 trigger check decides. Applied
// while every schedule is off, as the confirmation requires, an old one leads
// to no valve frame. The last tick is the control: with the trigger on, the
// same check sends the frame the command changed. That is why a person checks
// each zone before turning a schedule on.
func TestImportUncoveredOldCommandsNoWaterWhileTriggersOff(t *testing.T) {
	const (
		wetProbe = "A840410000000009"
		enabled  = `SELECT (SELECT count(*) FROM irrigation_schedules WHERE enabled<>0)||' '||(SELECT count(*) FROM valve_schedules WHERE enabled<>0)||' '||
 (SELECT count(*) FROM irrigation_policies WHERE enabled<>0)`
	)
	open := func(payload string) []string { return []string{respawnFrame(2, payload)} }
	recent := valveISO(time.Now().Add(-time.Minute))
	reading := func(id int, eui string, kpa int) string {
		return fmt.Sprintf("INSERT INTO device_data(id,deveui,recorded_at,swt_1) VALUES(%d,'%s','%s',%d)", id, eui, recent, kpa)
	}
	for _, x := range []struct {
		kind    string
		zone    int
		metric  string
		farm    []string
		command string
		effect  string // what the command stored, as 1
		before  []string
		after   []string
	}{
		{kind: "ASSIGN_DEVICE_TO_ZONE", zone: 2, metric: "SWT_AVG",
			farm:    []string{"UPDATE devices SET irrigation_zone_id=2 WHERE deveui='" + membershipFree + "'", reading(901, membershipFree, 80)},
			command: primaryMsg(1, "ASSIGN_DEVICE_TO_ZONE", dispatchDevice, `,"zoneId":2`),
			effect:  "SELECT irrigation_zone_id=2 FROM devices WHERE deveui='" + dispatchDevice + "'",
			after:   open("4114")},
		{kind: "REMOVE_DEVICE_FROM_ZONE", zone: 1, metric: "SWT_AVG",
			farm: []string{"UPDATE devices SET irrigation_zone_id=1 WHERE deveui='" + membershipFree + "'",
				"INSERT INTO devices(deveui,name,type_id,user_id,irrigation_zone_id,sync_version,created_at,updated_at) VALUES('" + wetProbe + "','Wet','KIWI_SENSOR',1,1,1,'2026-01-01','2026-01-01')",
				reading(901, membershipFree, 60), reading(902, wetProbe, 5)},
			command: primaryMsg(1, "REMOVE_DEVICE_FROM_ZONE", wetProbe, `,"zoneId":1`),
			effect:  "SELECT irrigation_zone_id IS NULL FROM devices WHERE deveui='" + wetProbe + "'",
			after:   open("4114")},
		{kind: "SET_CHAMELEON_CONFIG", zone: 1, metric: "SWT_AVG",
			farm: []string{"UPDATE devices SET chameleon_enabled=0 WHERE deveui='" + membershipSensor + "'", reading(901, membershipSensor, 80),
				"INSERT INTO chameleon_readings(id,deveui,recorded_at) VALUES(901,'" + membershipSensor + "','" + recent + "')",
				"INSERT OR REPLACE INTO chameleon_reading_links(chameleon_reading_id,device_data_id) VALUES(901,901)"},
			command: wmMessage(1, wmChameleon, 1),
			effect:  "SELECT chameleon_enabled FROM devices WHERE deveui='" + membershipSensor + "'",
			after:   open("4114")},
		{kind: "UPSERT_ZONE_CONFIG", zone: 1, metric: "DENDRO",
			farm: []string{"INSERT INTO zone_daily_recommendations(zone_id,date,zone_stress_summary,irrigation_action,computed_at) VALUES(1,'2026-01-01','none','decrease_20','" + recent + "')",
				"INSERT INTO zone_shared_environment(zone_uuid,summary_json,last_received_at) VALUES('" + jwrZoneA + `','{"water":{"action":{"code":"emergency_irrigate","source":"dendro"}}}','` + recent + "')"},
			command: `{"commandId":1,"commandType":"UPSERT_ZONE_CONFIG","appliedSyncVersion":9,"payload":{"zoneUuid":"` + jwrZoneA + `","syncVersion":9,"schedulingMode":"server_preferred"}}`,
			effect:  "SELECT scheduling_mode='server_preferred' FROM irrigation_zones WHERE id=1",
			before:  open("4110"), after: open("411e")},
	} {
		t.Run(x.kind, func(t *testing.T) {
			if ageRuleCovers(x.kind) {
				t.Fatal("covered by the age rule")
			}
			eachImportShape(t, false, func(t *testing.T, r *importAgeRig) {
				t.Setenv("CHIRPSTACK_APP_ACTUATORS", "synthetic-actuators")
				newClockRig(t)
				trigger := func(on int) {
					t.Helper()
					historyRun(t, r.b, fmt.Sprintf("UPDATE irrigation_schedules SET enabled=%d,last_triggered_at=NULL", on))
				}
				check := func(step string, want []string) {
					t.Helper()
					respawnTick(t, r.b, "daily-schedule-0600")
					r.radio.wantFrames(t, step, want...)
				}
				historyRun(t, r.b, fmt.Sprintf(`INSERT INTO irrigation_schedules(irrigation_zone_id,trigger_metric,threshold_kpa,duration_minutes,enabled) VALUES(%d,'%s',40,20,1)`, x.zone, x.metric))
				historyRun(t, r.b, x.farm...)
				check("trigger on, before the command", x.before)

				trigger(0)
				r.check(enabled, "0 0 0")
				r.send(dated(importOld, x.command))
				r.want(1, "APPLIED")
				r.check(x.effect, "1")
				r.check(enabled, "0 0 0")
				respawnTick(t, r.b, "daily-schedule-0600")
				if calls, frames := r.radio.takeAll(); len(calls) != 0 || len(frames) != 0 {
					t.Fatalf("triggers off: calls %q, frames %q", calls, frames)
				}

				trigger(1)
				check("control: trigger on again", x.after)
			})
		})
	}
}

// TestBlankCardUnknownDeviceAnswerPinned pins the exact stored applied_commands
// result_detail, effect_key, and command_ack_outbox payload_json for
// device_not_found across both a bound valve command and an unbound
// device-flags command (CTO/Fable F1).
func TestBlankCardUnknownDeviceAnswerPinned(t *testing.T) {
	effect := "irrigation:manual:" + dispatchDevice + ":cloud:" + ownerEvent
	for _, tc := range []struct {
		name      string
		item      string
		effectKey string
		detail    string
		outbox    string
	}{
		{
			name: "OPEN_FOR_DURATION",
			item: blankItem(blankLeased, "OPEN_FOR_DURATION", effect,
				`"deviceEui":"`+dispatchDevice+`","durationMinutes":5,"action":"OPEN"`),
			effectKey: effect,
			detail:    `{"commandId":9,"eventUuid":"` + ownerEvent + `","aggregateType":"DEVICE","aggregateKey":"` + dispatchDevice + `","commandType":"OPEN_FOR_DURATION","status":"NACKED","result":"REJECTED_PERMANENT","appliedAt":"2026-01-01T12:02:00.000Z","requestedSyncVersion":7,"appliedSyncVersion":7,"duplicate":false,"reason":"device_not_found","detail":"device_not_found"}`,
			outbox:    `{"commandId":9,"eventUuid":"` + ownerEvent + `","aggregateType":"DEVICE","aggregateKey":"` + dispatchDevice + `","commandType":"OPEN_FOR_DURATION","status":"NACKED","result":"REJECTED_PERMANENT","appliedAt":"2026-01-01T12:02:00.000Z","requestedSyncVersion":7,"appliedSyncVersion":7,"duplicate":false,"reason":"device_not_found","detail":"device_not_found"}`,
		},
		{
			name: "UPSERT_DEVICE_FLAGS",
			item: blankItem(blankLeased, "UPSERT_DEVICE_FLAGS", "",
				`"deviceEui":"`+dispatchDevice+`","dendroEnabled":true`),
			effectKey: "",
			detail:    `{"commandId":9,"eventUuid":"` + ownerEvent + `","aggregateType":"DEVICE","aggregateKey":"` + dispatchDevice + `","commandType":"UPSERT_DEVICE_FLAGS","status":"NACKED","result":"REJECTED_PERMANENT","appliedAt":"2026-01-01T12:02:00.000Z","requestedSyncVersion":7,"appliedSyncVersion":7,"duplicate":false,"reason":"device_not_found","detail":"device_not_found"}`,
			outbox:    `{"commandId":9,"eventUuid":"` + ownerEvent + `","aggregateType":"DEVICE","aggregateKey":"` + dispatchDevice + `","commandType":"UPSERT_DEVICE_FLAGS","status":"NACKED","result":"REJECTED_PERMANENT","appliedAt":"2026-01-01T12:02:00.000Z","requestedSyncVersion":7,"appliedSyncVersion":7,"duplicate":false,"reason":"device_not_found","detail":"device_not_found"}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newBlankCard(t, "0")
			c.deliver(tc.item)
			gotKey := jwrDB(t, c.b, "SELECT COALESCE(effect_key,'') FROM applied_commands WHERE command_id='9'")
			if gotKey != tc.effectKey {
				t.Fatalf("applied_commands.effect_key = %q, want %q", gotKey, tc.effectKey)
			}
			gotDetail := jwrDB(t, c.b, "SELECT result_detail FROM applied_commands WHERE command_id='9'")
			if gotDetail != tc.detail {
				t.Fatalf("applied_commands.result_detail:\ngot:  %s\nwant: %s", gotDetail, tc.detail)
			}
			gotOutbox := jwrDB(t, c.b, "SELECT payload_json FROM command_ack_outbox WHERE command_id='9'")
			if gotOutbox != tc.outbox {
				t.Fatalf("command_ack_outbox.payload_json:\ngot:  %s\nwant: %s", gotOutbox, tc.outbox)
			}
		})
	}
}
