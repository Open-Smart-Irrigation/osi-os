package main

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"osi-edge/internal/jsvalue"
)

type valveObservationClock struct {
	now     time.Time
	receipt valveClockReceipt
	marker  jsvalue.Value
	reason  string
}

// valveClockFilePaths are the files osi-irrigation-policy/clock.js reads and
// writes: the procfs boot id and uptime, the ntp hook's marker, and the
// primary and fallback rejection records.
type valveClockFilePaths struct {
	boot, uptime, marker, rejection, fallback string
}

// valveClockFiles names the clock files at call time, under the data root.
// Tests replace it.
var valveClockFiles = func() valveClockFilePaths {
	marker := imagePath("/var/run/osi-irrigation-clock.json")
	return valveClockFilePaths{
		boot:      "/proc/sys/kernel/random/boot_id",
		uptime:    "/proc/uptime",
		marker:    marker,
		rejection: imagePath("/var/run/osi-irrigation-clock-rejection.json"),
		fallback:  marker + ".rejected.json",
	}
}

// valveClockUnlink is fs.unlinkSync. It never removes a directory, as
// os.Remove would. Tests replace it to make a record undeletable.
var valveClockUnlink = syscall.Unlink

// valveClockState is clock.js's module state: one lock around each read,
// decide and write sequence, and the sticky failure per path pair
// (stickyFailures). The lock is a leaf: nothing under it touches SQLite.
var valveClockState struct {
	sync.Mutex
	sticky map[string]valveClockSticky
}

type valveClockSticky struct {
	cleanup bool
	record  jsvalue.Value
}

// valveClockRuntime is readRuntimeClock: a blank boot id is absent, an uptime
// outside the /proc/uptime form is absent, and an unreadable or non-JSON
// marker is null.
type valveClockRuntime struct {
	bootID   string
	uptimeMS int64
	uptimeOK bool
	marker   jsvalue.Value
}

func (r valveClockRuntime) receipt() valveClockReceipt {
	if r.bootID == "" || !r.uptimeOK {
		return valveClockReceipt{}
	}
	return valveClockReceipt{bootID: r.bootID, uptimeMS: r.uptimeMS}
}

// clock.js UPTIME_SECONDS: up to three decimals, converted digit for digit.
var valveUptimeSeconds = regexp.MustCompile(`^(\d+)(?:\.(\d{1,3}))?$`)

func valveUptimeMS(token string) (int64, bool) {
	match := valveUptimeSeconds.FindStringSubmatch(token)
	if match == nil {
		return 0, false
	}
	whole, err := strconv.ParseFloat(match[1], 64)
	if err != nil {
		return 0, false
	}
	fraction, _ := strconv.ParseFloat((match[2] + "000")[:3], 64)
	ms := whole*1000 + fraction
	if ms > 9007199254740991 || ms != math.Trunc(ms) {
		return 0, false
	}
	return int64(ms), true
}

func readValveProc(paths valveClockFilePaths) valveClockRuntime {
	runtime := valveClockRuntime{marker: jsvalue.Nil()}
	if boot, err := os.ReadFile(paths.boot); err == nil {
		runtime.bootID = jsvalue.Trim(string(boot))
	}
	if uptime, err := os.ReadFile(paths.uptime); err == nil {
		if fields := strings.Fields(jsvalue.Trim(string(uptime))); len(fields) > 0 {
			runtime.uptimeMS, runtime.uptimeOK = valveUptimeMS(fields[0])
		}
	}
	return runtime
}

func readValveReceipt() valveClockReceipt {
	return readValveProc(valveClockFiles()).receipt()
}

// checkValveObservationClock is runtimeClockStatus, read fresh at each point
// where 0.9 calls runtimeAttemptContext. A verdict is never carried from one
// read to the next. Test hooks report a trusted clock without touching the
// marker or the records.
func (b *backend) checkValveObservationClock() valveObservationClock {
	paths := valveClockFiles()
	if b.testHooks {
		return valveHookClock(paths)
	}
	valveClockState.Lock()
	defer valveClockState.Unlock()
	clock, runtime := readValveClock(paths)
	clock.reason = valveRuntimeReason(paths, runtime, clock.now)
	return clock
}

// checkMarkerClock is clockStatus(readRuntimeClock()), the SDI-12 archive's
// check: the marker alone, never a rejection record.
func (b *backend) checkMarkerClock() valveObservationClock {
	paths := valveClockFiles()
	if b.testHooks {
		return valveHookClock(paths)
	}
	clock, runtime := readValveClock(paths)
	clock.reason = valveMarkerReason(runtime, clock.now)
	return clock
}

func valveHookClock(paths valveClockFilePaths) valveObservationClock {
	return valveObservationClock{now: eventTraceNow(), receipt: readValveProc(paths).receipt(), reason: "trusted"}
}

// readValveClock takes the wall time, then reads procfs and the marker.
func readValveClock(paths valveClockFilePaths) (valveObservationClock, valveClockRuntime) {
	now := eventTraceNow()
	runtime := readValveProc(paths)
	if raw, err := os.ReadFile(paths.marker); err == nil {
		if marker, err := jsvalue.Parse(raw); err == nil {
			runtime.marker = marker
		}
	}
	return valveObservationClock{now: now, receipt: runtime.receipt(), marker: runtime.marker}, runtime
}

// valveMarkerReason is clockStatus without lower bounds.
func valveMarkerReason(runtime valveClockRuntime, now time.Time) string {
	marker := runtime.marker
	if marker.Kind != jsvalue.Object && marker.Kind != jsvalue.Array {
		return "clock_untrusted_missing_marker"
	}
	if id := marker.Get("boot_id"); runtime.bootID == "" || id.Kind != jsvalue.String || id.MustString() != runtime.bootID {
		return "clock_untrusted_boot"
	}
	epoch, uptime, stratum := marker.Get("epoch_ms"), marker.Get("uptime_ms"), marker.Get("stratum")
	if !valveInteger(epoch) || !valveInteger(uptime) || !valveInteger(stratum) || stratum.Num < 1 || stratum.Num > 15 {
		return "clock_untrusted_marker"
	}
	if !runtime.uptimeOK {
		return "clock_untrusted_runtime"
	}
	wallElapsed := float64(now.UnixMilli()) - epoch.Num
	uptimeElapsed := float64(runtime.uptimeMS) - uptime.Num
	if wallElapsed < 0 {
		return "clock_untrusted_backward"
	}
	if uptimeElapsed < 0 || math.Abs(wallElapsed-uptimeElapsed) > 5000 {
		return "clock_untrusted_jump"
	}
	return "trusted"
}

// valveInteger is Number.isInteger.
func valveInteger(v jsvalue.Value) bool {
	return v.Kind == jsvalue.Number && !math.IsInf(v.Num, 0) && math.Trunc(v.Num) == v.Num
}

// valveMarkerSignature is markerSignature: the raw marker values joined, so an
// invalid marker still has one. A non-object marker has none. A value whose
// conversion throws makes runtimeAttemptContext report the runtime reason.
func valveMarkerSignature(marker jsvalue.Value) (jsvalue.Value, bool, error) {
	if marker.Kind != jsvalue.Object && marker.Kind != jsvalue.Array {
		return jsvalue.Value{}, false, nil
	}
	var text []uint16
	for i, key := range []string{"boot_id", "epoch_ms", "uptime_ms", "stratum"} {
		if i > 0 {
			text = append(text, '|')
		}
		value := marker.Get(key)
		if value.Kind == jsvalue.Undefined || value.Kind == jsvalue.Null {
			continue
		}
		part, err := value.StringValue()
		if err != nil {
			return jsvalue.Value{}, false, err
		}
		text = append(text, part.Text...)
	}
	return jsvalue.Value{Kind: jsvalue.String, Text: text}, true, nil
}

// valveRuntimeReason is runtimeClockStatus (clock.js:118-178) in its order:
// sticky retry, both records, the record match, clockStatus, then clearing
// on a trusted clock or persisting a backward or jump rejection.
func valveRuntimeReason(paths valveClockFilePaths, runtime valveClockRuntime, now time.Time) string {
	const persistence = "clock_untrusted_persistence"
	signature, signed, err := valveMarkerSignature(runtime.marker)
	if err != nil {
		return "clock_untrusted_runtime"
	}
	matches := func(record jsvalue.Value) bool {
		return signed && runtime.bootID != "" && record.Get("boot_id").MustString() == runtime.bootID &&
			slices.Equal(record.Get("marker").Text, signature.Text)
	}
	key := paths.rejection + "|" + paths.fallback
	if sticky, ok := valveClockState.sticky[key]; ok {
		if !sticky.cleanup {
			persisted := valvePersistRejection(paths, sticky.record)
			if matches(sticky.record) {
				if persisted == "" {
					return persistence
				}
				records, err := valveReadRejections(paths)
				if err != nil || !slices.ContainsFunc(records, matches) {
					return persistence
				}
				delete(valveClockState.sticky, key)
				return "clock_untrusted_invalidated"
			}
			if persisted == "" || !valveClearRejections(paths) {
				return persistence
			}
		} else if _, err := valveReadRejections(paths); err != nil || !valveClearRejections(paths) {
			return persistence
		}
		delete(valveClockState.sticky, key)
	}
	records, err := valveReadRejections(paths)
	if err != nil {
		return persistence
	}
	if slices.ContainsFunc(records, matches) {
		return "clock_untrusted_invalidated"
	}
	reason := valveMarkerReason(runtime, now)
	switch reason {
	case "trusted":
		if len(records) > 0 && !valveClearRejections(paths) {
			valveClockStickyFailure(key, valveClockSticky{cleanup: true})
			return persistence
		}
	case "clock_untrusted_backward", "clock_untrusted_jump":
		record := jsvalue.Obj(jsvalue.Property("boot_id", jsvalue.Str(runtime.bootID)),
			jsvalue.Property("marker", signature), jsvalue.Property("reason", jsvalue.Str(reason)))
		switch valvePersistRejection(paths, record) {
		case "":
			valveClockStickyFailure(key, valveClockSticky{record: record})
			return persistence
		case "fallback":
			return persistence
		}
	}
	return reason
}

func valveClockStickyFailure(key string, sticky valveClockSticky) {
	if valveClockState.sticky == nil {
		valveClockState.sticky = make(map[string]valveClockSticky)
	}
	valveClockState.sticky[key] = sticky
}

// valveReadRejections is readDurableRejection: a missing file is no record,
// and any other read error or a malformed record fails the pair.
func valveReadRejections(paths valveClockFilePaths) ([]jsvalue.Value, error) {
	var records []jsvalue.Value
	for _, path := range []string{paths.rejection, paths.fallback} {
		raw, err := os.ReadFile(path)
		if errors.Is(err, syscall.ENOENT) {
			continue
		}
		if err != nil {
			return nil, err
		}
		record, err := jsvalue.Parse(raw)
		if err != nil {
			return nil, err
		}
		id, marker, reason := record.Get("boot_id"), record.Get("marker"), record.Get("reason")
		if record.Kind != jsvalue.Object || id.Kind != jsvalue.String || len(id.Text) == 0 ||
			marker.Kind != jsvalue.String || len(marker.Text) == 0 || reason.Kind != jsvalue.String ||
			(reason.MustString() != "clock_untrusted_backward" && reason.MustString() != "clock_untrusted_jump") {
			return nil, errors.New("malformed rejection")
		}
		records = append(records, record)
	}
	return records, nil
}

// valvePersistRejection is persistRejection: the primary first, then the
// fallback. It names the file written, or "" when both writes failed.
func valvePersistRejection(paths valveClockFilePaths, record jsvalue.Value) string {
	data := []byte(valveJSON(record) + "\n")
	if valveWriteRejection(paths.rejection, data) {
		return "primary"
	}
	if valveWriteRejection(paths.fallback, data) {
		return "fallback"
	}
	return ""
}

// valveWriteRejection is writeRejection: a 0600 temporary file in the same
// directory, renamed over the record.
func valveWriteRejection(path string, data []byte) bool {
	temporary := fmt.Sprintf("%s.tmp.%d", path, os.Getpid())
	err := os.MkdirAll(filepath.Dir(path), 0o777)
	if err == nil {
		err = os.WriteFile(temporary, data, 0o600)
	}
	if err == nil {
		err = os.Rename(temporary, path)
	}
	if err != nil {
		_ = valveClockUnlink(temporary) // best effort, as clock.js
		return false
	}
	return true
}

// valveClearRejections is clearDurableRejection: a missing file is cleared.
func valveClearRejections(paths valveClockFilePaths) bool {
	cleared := func(path string) bool {
		err := valveClockUnlink(path)
		return err == nil || errors.Is(err, syscall.ENOENT)
	}
	return cleared(paths.rejection) && cleared(paths.fallback)
}

func (clock valveObservationClock) trusted(at time.Time) bool {
	return clock.reason == "trusted" && !at.IsZero() && !at.After(clock.now)
}

func (clock valveObservationClock) proof() jsvalue.Value {
	if clock.receipt.bootID == "" {
		return jsvalue.Nil()
	}
	return jsvalue.Obj(append([]jsvalue.Field{jsvalue.Property("checked_at", jsvalue.Str(valveISO(clock.now)))}, clock.receipt.fields()...)...)
}

func observeValveCloseEvidence(ctx context.Context, tx planWriter, eui string, report valveReport, clock valveObservationClock) error {
	if clock.receipt.bootID == "" {
		return nil
	}
	rows, err := queryZones(ctx, tx, `SELECT expectation_id,commanded_at,transport_json FROM valve_actuation_expectations
		WHERE UPPER(device_eui)=? ORDER BY rowid`, eui)
	if err != nil {
		return err
	}
	p := jsvalue.Property
	evidence := jsvalue.Obj(p("observed_state", jsvalue.Str("CLOSED")), p("observed_at", jsvalue.Str(report.recordedAt)),
		p("receipt", jsvalue.Obj(clock.receipt.fields()...)), p("event_identity", report.identity))
	for _, row := range rows {
		transport, err := valveStoredJSON(row.Get("transport_json").OrEmpty().MustString())
		if err != nil {
			return err
		}
		if !valveCloseEvidenceFits(row, transport, report.at, clock) {
			continue
		}
		if previous := valveInstant(transport.Get("closed_observation").Get("observed_at").OrEmpty().MustString()); !previous.IsZero() && !report.at.After(previous) {
			continue
		}
		transport.Set(p("closed_observation", evidence))
		if _, err := tx.ExecContext(ctx, `UPDATE valve_actuation_expectations
			SET observed_close_at=?,reconciliation_state='OBSERVED_CLOSED',transport_json=? WHERE expectation_id=?`,
			report.recordedAt, valveJSON(transport), row.Get("expectation_id").MustString()); err != nil {
			return err
		}
	}
	return nil
}

func valveCloseEvidenceFits(row, transport jsvalue.Value, reported time.Time, clock valveObservationClock) bool {
	snapshot := transport.Get("effect_snapshot")
	if snapshot.Get("effect_class").MustString() != "CLOSE_ONLY" {
		return false
	}
	prior := transport.Get("attempt_receipt")
	if prior.Truthy() && (prior.Get("boot_id").MustString() != clock.receipt.bootID ||
		float64(clock.receipt.uptimeMS) < prior.Get("uptime_ms").MustNumber()) {
		return false
	}
	trustedAt := transport.Get("attempt_trusted_at")
	if snapshot.Get("timing_contract").MustString() == "UNBOUNDED_SAFE_CLOSE_V1" {
		if !prior.Truthy() {
			return false
		}
		if !trustedAt.Truthy() {
			epoch, uptime := clock.marker.Get("epoch_ms"), clock.marker.Get("uptime_ms")
			return clock.marker.Get("boot_id").MustString() == clock.receipt.bootID &&
				valveWhole(epoch, -9007199254740991, 9007199254740991) && valveWhole(uptime, 0, 9007199254740991) &&
				uptime.Num >= prior.Get("uptime_ms").MustNumber() && reported.UnixMilli() >= int64(epoch.Num)
		}
	} else if !trustedAt.Truthy() && !transport.Get("attempted_at").Truthy() && !prior.Truthy() {
		return false
	}
	at := zoneFallback(trustedAt, zoneFallback(transport.Get("attempted_at"), row.Get("commanded_at")))
	attempted := valveInstant(at.MustString())
	return !attempted.IsZero() && !reported.Before(attempted)
}
