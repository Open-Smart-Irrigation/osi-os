package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"osi-edge/internal/jsvalue"
)

// A test without a data root never reads or writes the host's /var/run
// clock files.
func init() {
	production := valveClockFiles
	valveClockFiles = func() valveClockFilePaths {
		paths := production()
		if os.Getenv("OSI_EDGE_DATA_ROOT") == "" {
			root := filepath.Join(os.TempDir(), "osi-edge-test-no-clock-root")
			paths.marker = filepath.Join(root, "osi-irrigation-clock.json")
			paths.rejection = filepath.Join(root, "osi-irrigation-clock-rejection.json")
			paths.fallback = paths.marker + ".rejected.json"
		}
		return paths
	}
}

// clockRig points the runtime clock at a temporary boot id, uptime, marker
// and record pair. before runs at the start of each clock read, numbered
// from 1, so a test can change the files between the reads of one dispatch
// or one uplink.
type clockRig struct {
	t      *testing.T
	paths  valveClockFilePaths
	uptime int64
	calls  atomic.Int32
	before func(call int32)
}

func newClockRig(t *testing.T) *clockRig {
	t.Helper()
	dir := t.TempDir()
	run := filepath.Join(dir, "run")
	r := &clockRig{t: t, paths: valveClockFilePaths{
		boot: filepath.Join(dir, "boot_id"), uptime: filepath.Join(dir, "uptime"),
		marker:    filepath.Join(run, "osi-irrigation-clock.json"),
		rejection: filepath.Join(run, "osi-irrigation-clock-rejection.json"),
	}}
	r.paths.fallback = r.paths.marker + ".rejected.json"
	saved := valveClockFiles
	valveClockFiles = func() valveClockFilePaths {
		call := r.calls.Add(1)
		if r.before != nil {
			r.before(call)
		}
		return r.paths
	}
	t.Cleanup(func() {
		valveClockFiles = saved
		r.restart()
	})
	r.write(r.paths.boot, "boot-a\n")
	r.setUptime(1_000_000)
	return r
}

func (r *clockRig) write(path, text string) {
	r.t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		r.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		r.t.Fatal(err)
	}
}

func (r *clockRig) setUptime(ms int64) {
	r.uptime = ms
	r.write(r.paths.uptime, fmt.Sprintf("%d.%03d 0.00\n", ms/1000, ms%1000))
}

// setMarker writes the ntp hook's marker and returns its signature.
func (r *clockRig) setMarker(epoch, uptime int64) string {
	r.write(r.paths.marker, fmt.Sprintf(`{"boot_id":"boot-a","epoch_ms":%d,"uptime_ms":%d,"stratum":2}`, epoch, uptime))
	return fmt.Sprintf("boot-a|%d|%d|2", epoch, uptime)
}

// trusted, jumped and backward place a marker 60 s of uptime ago with the
// wall clock in line, 540 s ahead, or 10 minutes behind.
func (r *clockRig) trusted() string {
	return r.setMarker(time.Now().UnixMilli()-60_000, r.uptime-60_000)
}
func (r *clockRig) jumped() string {
	return r.setMarker(time.Now().UnixMilli()-600_000, r.uptime-60_000)
}
func (r *clockRig) backward() string {
	return r.setMarker(time.Now().UnixMilli()+600_000, r.uptime-60_000)
}

// restart forgets the sticky failure, as a module reload does in 0.9.
func (r *clockRig) restart() {
	valveClockState.Lock()
	delete(valveClockState.sticky, r.paths.rejection+"|"+r.paths.fallback)
	valveClockState.Unlock()
}

func (r *clockRig) record(signature, reason string) string {
	return fmt.Sprintf(`{"boot_id":"boot-a","marker":%q,"reason":%q}`+"\n", signature, reason)
}

// files returns the primary and fallback record, "" for a missing file.
func (r *clockRig) files() (string, string) {
	r.t.Helper()
	read := func(path string) string {
		data, err := os.ReadFile(path)
		if errors.Is(err, os.ErrNotExist) {
			return ""
		}
		if err != nil {
			return "<unreadable>"
		}
		return string(data)
	}
	return read(r.paths.rejection), read(r.paths.fallback)
}

func (r *clockRig) expect(b *backend, want string) {
	r.t.Helper()
	if got := b.checkValveObservationClock().reason; got != want {
		r.t.Fatalf("runtime clock %s, want %s", got, want)
	}
}

// blockWrites puts a directory where writeRejection's temporary file goes,
// so the write fails for any user, root included.
func (r *clockRig) blockWrites(path string) func() {
	r.t.Helper()
	temporary := fmt.Sprintf("%s.tmp.%d", path, os.Getpid())
	if err := os.MkdirAll(temporary, 0o700); err != nil {
		r.t.Fatal(err)
	}
	return func() {
		if err := os.Remove(temporary); err != nil {
			r.t.Fatal(err)
		}
	}
}

// clock.test.js:260, :281, :296.
func TestValveClockUptimeReading(t *testing.T) {
	r := newClockRig(t)
	reading := func(text string) (int64, bool) {
		r.write(r.paths.uptime, text)
		runtime := readValveProc(r.paths)
		if runtime.bootID != "boot-a" {
			t.Fatalf("boot id %q", runtime.bootID)
		}
		return runtime.uptimeMS, runtime.uptimeOK
	}
	for text, want := range map[string]int64{"2.01 0.00\n": 2010, "1.12 3.40\n": 1120, "1.13 3.40\n": 1130,
		"55.0 0.0\n": 55000, "100.000 0.00\n": 100000, "0 0\n": 0, "7 0\n": 7000, "0.001 0\n": 1,
		"9007199254740.991 0\n": 9007199254740991} {
		if got, ok := reading(text); !ok || got != want {
			t.Errorf("%q: %d %v, want %d", text, got, ok, want)
		}
	}
	previous := int64(-1)
	for centiseconds := int64(0); centiseconds <= 20000; centiseconds++ {
		got, ok := valveUptimeMS(fmt.Sprintf("%d.%02d", centiseconds/100, centiseconds%100))
		if !ok || got != centiseconds*10 || got <= previous {
			t.Fatalf("%d centiseconds: %d %v", centiseconds, got, ok)
		}
		previous = got
	}
	for _, text := range []string{"", "\n", "abc 0", "NaN 0", "Infinity 0", "-2.00 0", "+1.00 0", "1e3 0", "0x10 0",
		"2.01abc 0", "2. 0", ".5 0", "2.0001 0", "9007199254740.992 0", strings.Repeat("9", 400) + " 0"} {
		if got, ok := reading(text); ok {
			t.Errorf("%q accepted as %d", text, got)
		}
	}
	if err := os.Remove(r.paths.uptime); err != nil {
		t.Fatal(err)
	}
	if runtime := readValveProc(r.paths); runtime.bootID != "boot-a" || runtime.uptimeOK || runtime.receipt().bootID != "" {
		t.Fatalf("missing uptime: %+v", runtime)
	}
	r.setUptime(2010)
	if err := os.Remove(r.paths.boot); err != nil {
		t.Fatal(err)
	}
	if runtime := readValveProc(r.paths); runtime.bootID != "" || !runtime.uptimeOK || runtime.uptimeMS != 2010 || runtime.receipt().bootID != "" {
		t.Fatalf("missing boot id: %+v", runtime)
	}
}

// clock.test.js:313: a marker written at 2.01 s and read in the same
// centisecond is trusted and leaves no record.
func TestValveClockMarkerSameCentisecond(t *testing.T) {
	r := newClockRig(t)
	r.setUptime(2010)
	r.setMarker(time.Now().UnixMilli(), 2010)
	r.expect(&backend{}, "trusted")
	if primary, fallback := r.files(); primary != "" || fallback != "" {
		t.Fatal(primary, fallback)
	}
}

// F1, F2, F7, F8 and the projection clock (F11, stock-write cadence).
func TestValveClockRejectionRecord(t *testing.T) {
	for _, c := range []struct {
		reason string
		move   func(*clockRig) string
	}{{"clock_untrusted_jump", (*clockRig).jumped}, {"clock_untrusted_backward", (*clockRig).backward}} {
		t.Run(c.reason, func(t *testing.T) {
			r := newClockRig(t)
			b := &backend{}
			signature := c.move(r)
			r.expect(b, c.reason)
			if primary, fallback := r.files(); primary != r.record(signature, c.reason) || fallback != "" {
				t.Fatalf("records %q %q", primary, fallback)
			}
			r.expect(b, "clock_untrusted_invalidated")
			if c.reason == "clock_untrusted_jump" {
				// The wall clock back in line under the same marker: still rejected.
				r.setUptime(r.uptime + 540_000)
				r.expect(b, "clock_untrusted_invalidated")
			}
			// A restart reads the durable record (F7).
			r.restart()
			r.expect(&backend{}, "clock_untrusted_invalidated")
			// A fresh marker clears both records.
			r.trusted()
			r.expect(b, "trusted")
			if primary, fallback := r.files(); primary != "" || fallback != "" {
				t.Fatalf("records left %q %q", primary, fallback)
			}
		})
	}
	t.Run("reboot", func(t *testing.T) {
		r := newClockRig(t)
		signature := r.trusted()
		r.write(r.paths.rejection, r.record(signature, "clock_untrusted_jump"))
		r.write(r.paths.boot, "boot-b\n")
		r.write(r.paths.marker, strings.Replace(mustRead(t, r.paths.marker), "boot-a", "boot-b", 1))
		r.expect(&backend{}, "trusted")
		if primary, _ := r.files(); primary != "" {
			t.Fatal("another boot's record was kept")
		}
	})
	t.Run("projection", func(t *testing.T) {
		r := newClockRig(t)
		publish := stockPolicyPublisher(&backend{})
		r.jumped()
		for _, want := range []string{`{"trusted":false,"reason":"clock_untrusted_jump"}`,
			`{"trusted":false,"reason":"clock_untrusted_invalidated"}`} {
			if got := valveJSON(publish.clock()); got != want {
				t.Fatal(got)
			}
		}
		r.trusted()
		if got := valveJSON(publish.clock()); got != `{"trusted":true,"reason":"trusted"}` {
			t.Fatal(got)
		}
	})
}

func mustRead(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// F3 (clock.test.js:56, :179): the primary cannot be written, the fallback
// is, and the read is a persistence failure until a fresh marker.
func TestValveClockFallbackRecord(t *testing.T) {
	r := newClockRig(t)
	b := &backend{}
	unblock := r.blockWrites(r.paths.rejection)
	defer unblock()
	signature := r.jumped()
	r.expect(b, "clock_untrusted_persistence")
	if primary, fallback := r.files(); primary != "" || fallback != r.record(signature, "clock_untrusted_jump") {
		t.Fatalf("records %q %q", primary, fallback)
	}
	r.restart()
	r.expect(b, "clock_untrusted_invalidated")
	r.trusted()
	r.expect(b, "trusted")
	if primary, fallback := r.files(); primary != "" || fallback != "" {
		t.Fatal(primary, fallback)
	}
}

// F4 (clock.test.js:80, :205, :227): neither record can be written. The
// rejection stays in memory and is written once storage recovers.
func TestValveClockStickyRecord(t *testing.T) {
	block := func(r *clockRig) func() {
		a, b := r.blockWrites(r.paths.rejection), r.blockWrites(r.paths.fallback)
		return func() { a(); b() }
	}
	t.Run("same marker", func(t *testing.T) {
		r := newClockRig(t)
		b := &backend{}
		unblock := block(r)
		signature := r.jumped()
		r.expect(b, "clock_untrusted_persistence")
		r.setUptime(r.uptime + 540_000)
		r.expect(b, "clock_untrusted_persistence")
		if primary, fallback := r.files(); primary != "" || fallback != "" {
			t.Fatal(primary, fallback)
		}
		unblock()
		r.expect(b, "clock_untrusted_invalidated")
		if primary, _ := r.files(); primary != r.record(signature, "clock_untrusted_jump") {
			t.Fatal(primary)
		}
		r.restart()
		r.expect(b, "clock_untrusted_invalidated")
		r.trusted()
		r.expect(b, "trusted")
	})
	t.Run("fresh marker", func(t *testing.T) {
		r := newClockRig(t)
		b := &backend{}
		unblock := block(r)
		r.jumped()
		r.expect(b, "clock_untrusted_persistence")
		r.trusted()
		r.expect(b, "clock_untrusted_persistence") // still unwritable
		unblock()
		r.expect(b, "trusted")
		if primary, fallback := r.files(); primary != "" || fallback != "" {
			t.Fatal(primary, fallback)
		}
		r.expect(b, "trusted")
	})
}

// F5 (clock.test.js:130): a stale record that cannot be deleted under a
// trusted clock is a persistence failure until it can be.
func TestValveClockCleanupRetry(t *testing.T) {
	r := newClockRig(t)
	b := &backend{}
	r.write(r.paths.rejection, r.record("boot-a|1|1|2", "clock_untrusted_jump"))
	r.trusted()
	denied := atomic.Bool{}
	denied.Store(true)
	saved := valveClockUnlink
	valveClockUnlink = func(path string) error {
		if denied.Load() {
			return syscall.EACCES
		}
		return saved(path)
	}
	defer func() { valveClockUnlink = saved }()
	r.expect(b, "clock_untrusted_persistence")
	r.expect(b, "clock_untrusted_persistence")
	denied.Store(false)
	r.expect(b, "trusted")
	if primary, _ := r.files(); primary != "" {
		t.Fatal(primary)
	}
	r.restart()
	r.expect(b, "trusted")
}

// F6 (clock.test.js:159) and the reason-only rows of the parity note §9.
func TestValveClockReasonOnly(t *testing.T) {
	matching := func(r *clockRig) string { return r.record(r.trusted(), "clock_untrusted_jump") }
	for _, c := range []struct {
		name, want string
		arrange    func(*clockRig)
	}{
		{"malformed record", "clock_untrusted_persistence", func(r *clockRig) {
			r.write(r.paths.fallback, matching(r))
			r.write(r.paths.rejection, "{broken")
		}},
		{"unreadable record", "clock_untrusted_persistence", func(r *clockRig) {
			r.write(r.paths.fallback, matching(r))
			if err := os.MkdirAll(r.paths.rejection, 0o700); err != nil {
				t.Fatal(err)
			}
		}},
		{"record without a reason", "clock_untrusted_persistence", func(r *clockRig) {
			r.write(r.paths.rejection, `{"boot_id":"boot-a","marker":"x"}`)
		}},
		{"array record", "clock_untrusted_persistence", func(r *clockRig) {
			r.write(r.paths.rejection, `[]`)
		}},
		{"missing marker and a malformed record", "clock_untrusted_persistence", func(r *clockRig) {
			r.write(r.paths.rejection, "{broken")
		}},
		{"foreign marker and a malformed record", "clock_untrusted_persistence", func(r *clockRig) {
			r.write(r.paths.marker, `{"boot_id":"boot-z","epoch_ms":1,"uptime_ms":1,"stratum":2}`)
			r.write(r.paths.rejection, "{broken")
		}},
		{"invalid marker whose signature has a record", "clock_untrusted_invalidated", func(r *clockRig) {
			r.write(r.paths.marker, `{"boot_id":"boot-a","epoch_ms":5,"uptime_ms":6,"stratum":0}`)
			r.write(r.paths.rejection, r.record("boot-a|5|6|0", "clock_untrusted_backward"))
		}},
		{"invalid marker", "clock_untrusted_marker", func(r *clockRig) {
			r.write(r.paths.marker, `{"boot_id":"boot-a","epoch_ms":5,"uptime_ms":6,"stratum":0}`)
		}},
		{"malformed uptime", "clock_untrusted_runtime", func(r *clockRig) {
			r.trusted()
			r.write(r.paths.uptime, "1e3 0\n")
		}},
		{"missing uptime", "clock_untrusted_runtime", func(r *clockRig) {
			r.trusted()
			if err := os.Remove(r.paths.uptime); err != nil {
				t.Fatal(err)
			}
		}},
		{"missing boot id", "clock_untrusted_boot", func(r *clockRig) {
			r.trusted()
			if err := os.Remove(r.paths.boot); err != nil {
				t.Fatal(err)
			}
		}},
		{"array marker", "clock_untrusted_boot", func(r *clockRig) {
			r.write(r.paths.marker, `[1,2]`)
		}},
		{"null marker", "clock_untrusted_missing_marker", func(r *clockRig) {
			r.write(r.paths.marker, `null`)
		}},
		{"marker above 2^53", "clock_untrusted_backward", func(r *clockRig) {
			r.write(r.paths.marker, `{"boot_id":"boot-a","epoch_ms":1152921504606846976,"uptime_ms":1,"stratum":2}`)
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newClockRig(t)
			c.arrange(r)
			primary, fallback := r.files()
			r.expect(&backend{}, c.want)
			if c.want != "clock_untrusted_backward" {
				if afterPrimary, afterFallback := r.files(); afterPrimary != primary || afterFallback != fallback {
					t.Fatalf("records changed: %q %q", afterPrimary, afterFallback)
				}
			}
		})
	}
	// 0.9 joins the parsed double, so 2^60 is written as JavaScript prints it.
	t.Run("signature of a whole number above 2^53", func(t *testing.T) {
		r := newClockRig(t)
		r.write(r.paths.marker, `{"boot_id":"boot-a","epoch_ms":1152921504606846976,"uptime_ms":1,"stratum":2}`)
		r.expect(&backend{}, "clock_untrusted_backward")
		if primary, _ := r.files(); primary != r.record("boot-a|1152921504606847000|1|2", "clock_untrusted_backward") {
			t.Fatal(primary)
		}
	})
}

// F12: parallel readers during a jump write one well-formed record and see
// one jump, then the rejection.
func TestValveClockConcurrentJump(t *testing.T) {
	r := newClockRig(t)
	signature := r.jumped()
	b := &backend{}
	reasons := make(chan string, 16)
	var wg sync.WaitGroup
	for range 16 {
		wg.Go(func() { reasons <- b.checkValveObservationClock().reason })
	}
	wg.Wait()
	close(reasons)
	counts := map[string]int{}
	for reason := range reasons {
		counts[reason]++
	}
	if counts["clock_untrusted_jump"] != 1 || counts["clock_untrusted_invalidated"] != 15 {
		t.Fatal(counts)
	}
	if primary, fallback := r.files(); primary != r.record(signature, "clock_untrusted_jump") || fallback != "" {
		t.Fatal(primary, fallback)
	}
	entries, err := os.ReadDir(filepath.Dir(r.paths.rejection))
	if err != nil || len(entries) != 2 {
		t.Fatal(entries, err) // the marker and the record; no temporary file
	}
}

// Test hooks keep the trusted bypass and never touch the marker or a record.
func TestValveClockTestHooks(t *testing.T) {
	r := newClockRig(t)
	r.jumped()
	r.write(r.paths.fallback, "{broken")
	b := &backend{testHooks: true}
	for range 2 {
		if clock := b.checkValveObservationClock(); clock.reason != "trusted" || clock.receipt.bootID != "boot-a" ||
			clock.receipt.uptimeMS != r.uptime || clock.marker.Kind != jsvalue.Undefined {
			t.Fatalf("%+v", clock)
		}
		if clock := b.checkMarkerClock(); clock.reason != "trusted" {
			t.Fatal(clock.reason)
		}
	}
	if primary, fallback := r.files(); primary != "" || fallback != "{broken" {
		t.Fatal(primary, fallback)
	}
}

// F9: both SDI-12 callers check the marker alone, as osi-sdi12-archive does;
// a record for the current marker neither stops them nor is cleared.
func TestValveClockSDI12MarkerOnly(t *testing.T) {
	arrange := func(t *testing.T) *clockRig {
		r := newClockRig(t)
		r.write(r.paths.rejection, r.record(r.trusted(), "clock_untrusted_jump"))
		if got := (&backend{}).checkMarkerClock().reason; got != "trusted" {
			t.Fatal(got)
		}
		r.expect(&backend{}, "clock_untrusted_invalidated")
		return r
	}
	t.Run("archive", func(t *testing.T) {
		rig := sdi12NewRig(t)
		rig.b.testHooks = false
		r := arrange(t)
		rig.mustSend(sdi12TestFrame(1, sdi12TestRaw))
		rig.counts(1, 1, 0)
		if primary, _ := r.files(); primary == "" {
			t.Fatal("the archive cleared the record")
		}
	})
	t.Run("maintain", func(t *testing.T) {
		rig, _ := sdi12RetentionRig(t)
		rig.b.testHooks = false
		r := arrange(t)
		saved := sdi12RetentionFreeBytes
		t.Cleanup(func() { sdi12RetentionFreeBytes = saved })
		sdi12RetentionFreeBytes = func(string) (int64, error) { return sdi12MinFreeBytes, nil }
		if result, err := rig.b.sdi12Maintain(t.Context()); err != nil || result.reason != "idle" {
			t.Fatalf("%+v %v", result, err)
		}
		if primary, _ := r.files(); primary == "" {
			t.Fatal("maintain cleared the record")
		}
	})
}
