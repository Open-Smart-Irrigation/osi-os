package main

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/eclipse/paho.mqtt.golang/packets"

	"osi-edge/internal/farmboot"
)

// crashT is a fixed registration time (ms); every test clock is relative to it.
const crashT = int64(1797770000000)

// crashLoopRoot is a private data root with its data directory, set as
// OSI_EDGE_DATA_ROOT. It returns the crash file inside it.
func crashLoopRoot(t *testing.T) (root, file string) {
	t.Helper()
	root = t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "data"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("OSI_EDGE_DATA_ROOT", root)
	return root, filepath.Join(root, "data", "node-red-crash-count")
}

func crashLoopState(count, at int64) string {
	return fmt.Sprintf(`{"count":%d,"lastCrashAt":%d,"startedAt":%d}`, count, at, at)
}

func crashLoopRead(t *testing.T, file string) string {
	t.Helper()
	data, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func crashLoopAbsent(t *testing.T, paths ...string) {
	t.Helper()
	for _, path := range paths {
		if _, err := os.Lstat(path); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("%s exists (%v)", path, err)
		}
	}
}

// TestCrashLoopRegisterStartup follows registerStartup on controlled clocks:
// the first start, history that is missing or corrupt, rapid restarts up to
// and past the threshold of 3, the 300 s window at 299999 and 300000 ms, and
// a clock that went back.
func TestCrashLoopRegisterStartup(t *testing.T) {
	type step struct {
		at      int64
		count   float64
		looping bool
	}
	for _, c := range []struct {
		name  string
		file  *string
		steps []step
	}{
		{"first start", nil, []step{{crashT, 0, false}}},
		{"corrupt history", ptr("{broken"), []step{{crashT, 0, false}}},
		{"empty history", ptr(""), []step{{crashT, 0, false}}},
		{"rapid restarts", nil, []step{
			{crashT, 0, false}, {crashT + 1000, 1, false}, {crashT + 2000, 2, false},
			{crashT + 3000, 3, true}, {crashT + 4000, 4, true}, {crashT + 4000 + crashWindowMS, 0, false},
		}},
		{"just inside the window", ptr(crashLoopState(2, crashT-299999)), []step{{crashT, 3, true}}},
		{"at the window", ptr(crashLoopState(2, crashT-300000)), []step{{crashT, 0, false}}},
		{"the same millisecond", ptr(crashLoopState(1, crashT)), []step{{crashT, 2, false}}},
		{"a clock that went back", ptr(crashLoopState(5, crashT+1)), []step{{crashT, 0, false}}},
		{"no last start", ptr(`{"count":5,"startedAt":1797770000000}`), []step{{crashT, 0, false}}},
	} {
		t.Run(c.name, func(t *testing.T) {
			_, file := crashLoopRoot(t)
			if c.file != nil {
				if err := os.WriteFile(file, []byte(*c.file), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			for i, s := range c.steps {
				count, looping, err := registerStartup(file, time.UnixMilli(s.at))
				if err != nil || count != s.count || looping != s.looping {
					t.Fatalf("step %d: registerStartup = %v, %v, %v, want %v, %v", i, count, looping, err, s.count, s.looping)
				}
				if got, want := crashLoopRead(t, file), crashLoopState(int64(s.count), s.at); got != want {
					t.Fatalf("step %d: file %s, want %s", i, got, want)
				}
				crashLoopAbsent(t, file+".tmp")
			}
		})
	}
}

func ptr(s string) *string { return &s }

// crashLoopArmed runs one armed registration at crashT under the current
// OSI_EDGE_DATA_ROOT, waits until its wake has fired, stops it and returns
// what it logged.
func crashLoopArmed(t *testing.T) string {
	t.Helper()
	var logged bytes.Buffer
	log.SetOutput(&logged)
	defer log.SetOutput(os.Stderr)
	wake, fired := make(chan time.Time, 1), make(chan struct{})
	wake <- time.Time{}
	r := crashLoopRegistration{wake: func() (<-chan time.Time, func()) { return wake, func() {} },
		now: func() time.Time { return time.UnixMilli(crashT) }, inTest: func() bool { close(fired); return true }}
	stop := r.arm(context.Background(), false)
	<-fired
	stop()
	return logged.String()
}

// TestCrashLoopAtomicReplacement: the new state is renamed over the file, so
// a reader of the old file sees the old state whole and no .tmp remains.
func TestCrashLoopAtomicReplacement(t *testing.T) {
	_, file := crashLoopRoot(t)
	old := crashLoopState(1, crashT-1000)
	if err := os.WriteFile(file, []byte(old), 0o644); err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat(file)
	if err != nil {
		t.Fatal(err)
	}
	held, err := os.Open(file)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	if _, _, err := registerStartup(file, time.UnixMilli(crashT)); err != nil {
		t.Fatal(err)
	}
	after, err := os.Stat(file)
	if err != nil {
		t.Fatal(err)
	}
	if os.SameFile(before, after) {
		t.Fatal("the file was rewritten in place, not replaced")
	}
	var kept bytes.Buffer
	if _, err := kept.ReadFrom(held); err != nil || kept.String() != old {
		t.Fatalf("the replaced file reads %q (%v), want the old state whole", kept.String(), err)
	}
	if got := crashLoopRead(t, file); got != crashLoopState(2, crashT) {
		t.Fatalf("file %s", got)
	}
	crashLoopAbsent(t, file+".tmp")
}

// TestCrashLoopWriteFailureNonfatal: a write that fails still returns the
// state, leaves what 0.9 leaves, and the armed registration only logs it.
func TestCrashLoopWriteFailureNonfatal(t *testing.T) {
	t.Run("no data directory", func(t *testing.T) {
		root := t.TempDir()
		file := filepath.Join(root, "data", "node-red-crash-count")
		count, looping, err := registerStartup(file, time.UnixMilli(crashT))
		if !errors.Is(err, fs.ErrNotExist) || count != 0 || looping {
			t.Fatalf("registerStartup = %v, %v, %v", count, looping, err)
		}
		crashLoopAbsent(t, filepath.Join(root, "data"))
	})
	t.Run("the file is a directory with an entry", func(t *testing.T) {
		_, file := crashLoopRoot(t)
		if err := os.MkdirAll(filepath.Join(file, "keep"), 0o755); err != nil {
			t.Fatal(err)
		}
		count, _, err := registerStartup(file, time.UnixMilli(crashT))
		if err == nil || count != 0 {
			t.Fatalf("registerStartup = %v, %v", count, err)
		}
		// As in 0.9: the .tmp was written, the rename failed, it stays.
		if got := crashLoopRead(t, file+".tmp"); got != crashLoopState(0, crashT) {
			t.Fatalf(".tmp %s", got)
		}
	})
	t.Run("the .tmp is a directory", func(t *testing.T) {
		_, file := crashLoopRoot(t)
		old := crashLoopState(2, crashT-1)
		if err := os.WriteFile(file, []byte(old), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(file+".tmp", 0o755); err != nil {
			t.Fatal(err)
		}
		count, looping, err := registerStartup(file, time.UnixMilli(crashT))
		if !errors.Is(err, syscall.EISDIR) || count != 3 || !looping {
			t.Fatalf("registerStartup = %v, %v, %v", count, looping, err)
		}
		if got := crashLoopRead(t, file); got != old {
			t.Fatalf("file %s, want it untouched", got)
		}
		// The armed registration logs the failure and returns.
		if logged := crashLoopArmed(t); !strings.Contains(logged, "crash-loop registration: ") || !strings.Contains(logged, "is a directory") {
			t.Fatalf("logged %q", logged)
		}
		if got := crashLoopRead(t, file); got != old {
			t.Fatalf("file %s after the armed registration", got)
		}
	})
}

// TestCrashLoopHeartbeatReadOnly: the heartbeat's reader never writes, and
// crash_looping holds while the last start is less than 300 s old.
func TestCrashLoopHeartbeatReadOnly(t *testing.T) {
	_, file := crashLoopRoot(t)
	if count, looping := crashState(time.UnixMilli(crashT)); count != 0 || looping {
		t.Fatalf("no file: %v, %v", count, looping)
	}
	crashLoopAbsent(t, file, file+".tmp")
	for i := int64(0); i < 4; i++ {
		if _, _, err := registerStartup(file, time.UnixMilli(crashT+i*1000)); err != nil {
			t.Fatal(err)
		}
	}
	last := crashT + 3000
	before, err := os.Stat(file)
	if err != nil {
		t.Fatal(err)
	}
	content := crashLoopRead(t, file)
	for _, c := range []struct {
		at      int64
		looping bool
	}{
		{last, true}, {last + 299999, true}, {last + 300000, false}, {last + 400000, false}, {last - 1, false},
	} {
		h := allNullHealth()
		crashFields(h, time.UnixMilli(c.at))
		if h["crash_count"].Num != 3 || h["crash_looping"].Bool != c.looping {
			t.Fatalf("at %+d ms: crash_count %v, crash_looping %v, want 3, %v", c.at-last, h["crash_count"].Num, h["crash_looping"].Bool, c.looping)
		}
	}
	after, err := os.Stat(file)
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(before, after) || !after.ModTime().Equal(before.ModTime()) || crashLoopRead(t, file) != content {
		t.Fatal("reading the crash state changed the file")
	}
	crashLoopAbsent(t, file+".tmp")
}

// TestCrashLoopOncePerProcess: each start registers once, when its wake
// fires; a stop before the wake, or a cancelled process, registers nothing.
func TestCrashLoopOncePerProcess(t *testing.T) {
	_, file := crashLoopRoot(t)
	at := time.UnixMilli(crashT)
	process := func() (fire func(), stop func(), stopped *int) {
		wake := make(chan time.Time, 1)
		n := 0
		r := crashLoopRegistration{wake: func() (<-chan time.Time, func()) { return wake, func() { n++ } },
			now: func() time.Time { return at }, inTest: func() bool { return true }}
		return func() { wake <- at }, r.arm(context.Background(), false), &n
	}
	// Each process registers when its wake fires; stop comes after.
	registered := func(want string) {
		t.Helper()
		for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(5 * time.Millisecond) {
			if data, err := os.ReadFile(file); err == nil && string(data) == want {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("no registration %s", want)
			}
		}
	}
	fire, stop, stopped := process()
	crashLoopAbsent(t, file)
	fire()
	registered(crashLoopState(0, crashT))
	stop()
	if got := crashLoopRead(t, file); got != crashLoopState(0, crashT) || *stopped != 1 {
		t.Fatalf("first process: %s, wake stopped %d times", got, *stopped)
	}
	at = at.Add(time.Second)
	fire, stop, _ = process()
	fire()
	registered(crashLoopState(1, crashT+1000))
	stop()
	at = at.Add(time.Second)
	_, stop, stopped = process()
	stop()
	if got := crashLoopRead(t, file); got != crashLoopState(1, crashT+1000) || *stopped != 1 {
		t.Fatalf("a stop before the wake registered: %s", got)
	}
	ctx, cancel := context.WithCancel(context.Background())
	r := crashLoopRegistration{wake: func() (<-chan time.Time, func()) { return make(chan time.Time), func() {} },
		now: func() time.Time { return at }, inTest: func() bool { return true }}
	stop = r.arm(ctx, false)
	cancel()
	stop()
	if got := crashLoopRead(t, file); got != crashLoopState(1, crashT+1000) {
		t.Fatalf("a cancelled process registered: %s", got)
	}

	// Production: one timer of 0.5 s.
	if crashLoopStartupDelay != 500*time.Millisecond {
		t.Fatalf("startup delay %v", crashLoopStartupDelay)
	}
	begin := time.Now()
	ch, stopTimer := productionCrashLoop.wake()
	defer stopTimer()
	<-ch
	if elapsed := time.Since(begin); elapsed < crashLoopStartupDelay {
		t.Fatalf("the production wake fired after %v", elapsed)
	}
	select {
	case <-ch:
		t.Fatal("the production wake fired twice")
	case <-time.After(600 * time.Millisecond):
	}
}

// crashLoopArms counts the arms of productionCrashLoop for one test and
// reports each on the returned channel. The wake is still the production
// 500 ms timer.
func crashLoopArms(t *testing.T) (*atomic.Int32, <-chan struct{}) {
	t.Helper()
	previous := productionCrashLoop
	t.Cleanup(func() { productionCrashLoop = previous })
	var arms atomic.Int32
	armed := make(chan struct{}, 16)
	productionCrashLoop.wake = func() (<-chan time.Time, func()) {
		arms.Add(1)
		armed <- struct{}{}
		return previous.wake()
	}
	return &arms, armed
}

// crashLoopBroker is a loopback stand-in of the local broker. Up, it answers
// CONNECT, SUBSCRIBE and PINGREQ. Down, it accepts and reads but never
// answers, so the client never subscribes and runActive's subscription wait
// runs to its end. It returns the broker URL.
func crashLoopBroker(t *testing.T, up bool) string {
	t.Helper()
	listener, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var open []net.Conn
	t.Cleanup(func() {
		listener.Close()
		mu.Lock()
		defer mu.Unlock()
		for _, conn := range open {
			conn.Close()
		}
	})
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			open = append(open, conn)
			mu.Unlock()
			go func() {
				defer conn.Close()
				for {
					packet, err := packets.ReadPacket(conn)
					if err != nil || !up {
						if err != nil {
							return
						}
						continue
					}
					var reply packets.ControlPacket
					switch p := packet.(type) {
					case *packets.ConnectPacket:
						reply = packets.NewControlPacket(packets.Connack)
					case *packets.SubscribePacket:
						suback := packets.NewControlPacket(packets.Suback).(*packets.SubackPacket)
						suback.MessageID, suback.ReturnCodes = p.MessageID, p.Qoss
						reply = suback
					case *packets.PingreqPacket:
						reply = packets.NewControlPacket(packets.Pingresp)
					}
					if reply != nil && reply.Write(conn) != nil {
						return
					}
				}
			}()
		}
	}()
	return "tcp://" + listener.Addr().String()
}

// crashLoopStart runs runActive on the current root and broker until the
// crash file changes from before while runActive still runs, and returns the
// new content. When cancel is set, it then cancels the start; otherwise it
// lets runActive end by itself. It returns what runActive ended with and
// how long the start took.
func crashLoopStart(t *testing.T, file string, cancel bool) (state string, err error, took time.Duration) {
	t.Helper()
	before := ""
	if data, err := os.ReadFile(file); err == nil {
		before = string(data)
	}
	ctx, stop := context.WithTimeout(context.Background(), 90*time.Second)
	defer stop()
	began := time.Now()
	stopped := make(chan error, 1)
	go func() { stopped <- runActive(ctx, func() error { return nil }) }()
	for deadline := began.Add(20 * time.Second); state == ""; time.Sleep(10 * time.Millisecond) {
		select {
		case err := <-stopped:
			t.Fatalf("runActive ended before it registered: %v", err)
		default:
		}
		if data, err := os.ReadFile(file); err == nil && string(data) != before {
			state = string(data)
		} else if time.Now().After(deadline) {
			stop()
			<-stopped
			t.Fatal("the start registered nothing")
		}
	}
	if cancel {
		// Past the registration, so a second arm would have fired by now.
		time.Sleep(1500 * time.Millisecond)
		stop()
	}
	err = <-stopped
	took = time.Since(began)
	if after := crashLoopRead(t, file); after != state {
		t.Fatalf("the start wrote again after its registration: %s, then %s", state, after)
	}
	crashLoopAbsent(t, file+".tmp")
	return state, err, took
}

func crashLoopCount(t *testing.T, state string) (count, at float64) {
	t.Helper()
	var parsed struct{ Count, LastCrashAt, StartedAt float64 }
	if err := json.Unmarshal([]byte(state), &parsed); err != nil {
		t.Fatal(err)
	}
	if parsed.StartedAt != parsed.LastCrashAt {
		t.Fatalf("startedAt and lastCrashAt differ: %s", state)
	}
	return parsed.Count, parsed.LastCrashAt
}

// crashLoopFixture is a farm boot fixture that serves HTTP on a loopback
// port and reads MQTT from broker. It returns the crash file of its root.
func crashLoopFixture(t *testing.T, broker string) string {
	t.Helper()
	farmBootInject(t)
	root, _ := farmBootFixture(t, false)
	t.Setenv("OSI_EDGE_HTTP_ADDR", "127.0.0.1:0")
	t.Setenv("OSI_EDGE_MQTT_URL", broker)
	return filepath.Join(root, "data", "node-red-crash-count")
}

// TestCrashLoopRunActive starts the real runtime on private roots and a
// loopback broker. The registration is armed once per process, after the
// farm boot and before the local MQTT wait, and fires 0.5 s later.
func TestCrashLoopRunActive(t *testing.T) {
	t.Run("broker up: once per start", func(t *testing.T) {
		arms, _ := crashLoopArms(t)
		file := crashLoopFixture(t, crashLoopBroker(t, true))
		var counts []float64
		for start := 1; start <= 2; start++ {
			state, err, _ := crashLoopStart(t, file, true)
			if err != nil {
				t.Fatalf("start %d did not stop cleanly: %v", start, err)
			}
			if got := arms.Load(); got != int32(start) {
				t.Fatalf("start %d: %d arms in all, want %d", start, got, start)
			}
			count, _ := crashLoopCount(t, state)
			counts = append(counts, count)
		}
		if !reflect.DeepEqual(counts, []float64{0, 1}) {
			t.Fatalf("counts %v, want 0 then 1", counts)
		}
	})
	t.Run("broker down: each start counts once before the MQTT timeout", func(t *testing.T) {
		arms, _ := crashLoopArms(t)
		down := crashLoopBroker(t, false)
		// Baseline: a fresh file and a start that subscribes.
		file := crashLoopFixture(t, crashLoopBroker(t, true))
		state, err, _ := crashLoopStart(t, file, true)
		if err != nil {
			t.Fatalf("baseline: %v", err)
		}
		count, first := crashLoopCount(t, state)
		counts := []float64{count}
		t.Setenv("OSI_EDGE_MQTT_URL", down)
		var last float64
		for start := 1; start <= 3; start++ {
			state, err, took := crashLoopStart(t, file, false)
			// Recording only: every start ends on the same MQTT timeout, at
			// count 3 as at count 1.
			if err == nil || err.Error() != "local MQTT: no subscription after 30 s" || took < 30*time.Second {
				t.Fatalf("start %d ended after %v with %v, want the 30 s MQTT timeout", start, took, err)
			}
			if got := arms.Load(); got != int32(start+1) {
				t.Fatalf("start %d: %d arms in all, want %d", start, got, start+1)
			}
			count, last = crashLoopCount(t, state)
			counts = append(counts, count)
		}
		if !reflect.DeepEqual(counts, []float64{0, 1, 2, 3}) {
			t.Fatalf("counts %v, want 0, 1, 2, 3", counts)
		}
		if last-first >= crashWindowMS {
			t.Fatalf("the four starts took %v ms, not within the window", last-first)
		}
		if count, looping := crashState(time.UnixMilli(int64(last))); count != 3 || !looping {
			t.Fatalf("heartbeat reads count %v, looping %v", count, looping)
		}
	})
	t.Run("cancelled before the wake: nothing written", func(t *testing.T) {
		arms, armed := crashLoopArms(t)
		file := crashLoopFixture(t, crashLoopBroker(t, false))
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		stopped := make(chan error, 1)
		go func() { stopped <- runActive(ctx, func() error { return nil }) }()
		select {
		case <-armed:
			cancel()
		case err := <-stopped:
			t.Fatalf("runActive ended before it armed: %v", err)
		case <-time.After(20 * time.Second):
			t.Fatal("never armed")
		}
		if err := <-stopped; err != nil {
			t.Fatalf("runActive = %v", err)
		}
		time.Sleep(time.Second)
		crashLoopAbsent(t, file, file+".tmp")
		if arms.Load() != 1 {
			t.Fatalf("%d arms", arms.Load())
		}
	})
	t.Run("a refused farm boot arms nothing", func(t *testing.T) {
		arms, _ := crashLoopArms(t)
		farmBootInject(t)
		root, _ := farmBootFixture(t, true)
		file := filepath.Join(root, "data", "node-red-crash-count")
		// The refusal comes 1 s in, past the 0.5 s a pre-boot arm would wait.
		inner := productionFarmBoot
		productionFarmBoot = func(ctx context.Context, path string) (farmBootInput, error) {
			time.Sleep(time.Second)
			return inner(ctx, path)
		}
		var oe *farmboot.OwnershipError
		if err := farmBootRun(t); !errors.As(err, &oe) {
			t.Fatalf("runActive = %v, want the farm boot refusal", err)
		}
		time.Sleep(time.Second)
		crashLoopAbsent(t, file, file+".tmp")
		if arms.Load() != 0 {
			t.Fatalf("%d arms before the farm boot succeeded", arms.Load())
		}
	})
}

// TestCrashLoopFileGuard: the registration reaches only a private root's own
// data directory, never /data from a test binary or test hooks, and never
// through a symbolic link, the .tmp included.
func TestCrashLoopFileGuard(t *testing.T) {
	for _, c := range []struct {
		hooks, inTest bool
		want, refusal string
	}{
		{false, true, "", "go test binary without an alternate data root"},
		{true, false, "", "test hooks without an alternate data root"},
		{true, true, "", "go test binary without an alternate data root"},
		{false, false, "/data/node-red-crash-count", ""}, // the device: path arithmetic only
	} {
		if file, refusal := crashLoopFile(c.hooks, c.inTest, ""); file != c.want || refusal != c.refusal {
			t.Fatalf("no root, hooks %v, test %v: %q, %q", c.hooks, c.inTest, file, refusal)
		}
	}
	link := func(t *testing.T, target, at string) {
		t.Helper()
		if err := os.Symlink(target, at); err != nil {
			t.Fatal(err)
		}
	}
	private := func(t *testing.T) string {
		t.Helper()
		root := t.TempDir()
		if err := os.Mkdir(filepath.Join(root, "data"), 0o755); err != nil {
			t.Fatal(err)
		}
		return root
	}
	t.Run("a private root", func(t *testing.T) {
		root := private(t)
		real, _ := filepath.EvalSymlinks(root)
		if file, refusal := crashLoopFile(true, true, root); refusal != "" || file != filepath.Join(real, "data", "node-red-crash-count") {
			t.Fatalf("%q, %q", file, refusal)
		}
		alias := filepath.Join(t.TempDir(), "alias")
		link(t, root, alias)
		if file, refusal := crashLoopFile(false, true, alias); refusal != "" || file != filepath.Join(real, "data", "node-red-crash-count") {
			t.Fatalf("a link to the root: %q, %q", file, refusal)
		}
	})
	t.Run("a relative root", func(t *testing.T) {
		base := t.TempDir()
		root := filepath.Join(base, "rel")
		if err := os.MkdirAll(filepath.Join(root, "data"), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Chdir(base)
		for _, rel := range []string{"rel", "./rel", "rel/../rel", "rel/data/..", ".", ".."} {
			if file, refusal := crashLoopFile(false, true, rel); file != "" || refusal != "alternate data root is not absolute: "+rel {
				t.Fatalf("root %q: %q, %q, want the relative-root refusal", rel, file, refusal)
			}
		}
		// The armed registration refuses and writes nothing, no .tmp either.
		t.Setenv("OSI_EDGE_DATA_ROOT", "rel")
		if logged := crashLoopArmed(t); !strings.Contains(logged, "crash-loop registration skipped: alternate data root is not absolute: rel") {
			t.Fatalf("logged %q", logged)
		}
		for dir, names := range map[string][]string{base: {"rel"}, root: {"data"}, filepath.Join(root, "data"): nil} {
			entries, err := os.ReadDir(dir)
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, e := range entries {
				got = append(got, e.Name())
			}
			if !reflect.DeepEqual(got, names) {
				t.Fatalf("%s holds %v, want %v", dir, got, names)
			}
		}
	})
	t.Run("relative roots that name the system root", func(t *testing.T) {
		for cwd, roots := range map[string][]string{"/": {".", "./", "tmp/.."}, "/tmp": {".."}} {
			t.Chdir(cwd)
			for _, rel := range roots {
				if file, refusal := crashLoopFile(true, true, rel); file != "" || refusal != "alternate data root is not absolute: "+rel {
					t.Fatalf("root %q from %s: %q, %q", rel, cwd, file, refusal)
				}
			}
		}
	})
	refused := func(t *testing.T, root, why string) {
		t.Helper()
		if file, refusal := crashLoopFile(false, true, root); file != "" || !strings.Contains(refusal, why) {
			t.Fatalf("root %s: %q, %q, want a refusal with %q", root, file, refusal, why)
		}
	}
	t.Run("the system root", func(t *testing.T) {
		refused(t, "/", "data")
		alias := filepath.Join(t.TempDir(), "slash")
		link(t, "/", alias)
		refused(t, alias, "data")
	})
	t.Run("no data directory", func(t *testing.T) { refused(t, t.TempDir(), "alternate data directory") })
	t.Run("a data directory elsewhere", func(t *testing.T) {
		root := t.TempDir()
		link(t, private(t), filepath.Join(root, "data"))
		refused(t, root, "resolves to")
	})
	t.Run("a data directory that names /data", func(t *testing.T) {
		root := t.TempDir()
		link(t, "/data", filepath.Join(root, "data"))
		refused(t, root, "data")
	})
	for _, name := range []string{"node-red-crash-count", "node-red-crash-count.tmp"} {
		t.Run("a link at "+name, func(t *testing.T) {
			root := private(t)
			outside := filepath.Join(t.TempDir(), "outside")
			if err := os.WriteFile(outside, []byte("outside"), 0o644); err != nil {
				t.Fatal(err)
			}
			link(t, outside, filepath.Join(root, "data", name))
			refused(t, root, "symbolic link")
			// The armed registration refuses and writes nothing.
			t.Setenv("OSI_EDGE_DATA_ROOT", root)
			if logged := crashLoopArmed(t); !strings.Contains(logged, "crash-loop registration skipped: ") || !strings.Contains(logged, "is a symbolic link") {
				t.Fatalf("logged %q", logged)
			}
			if got := crashLoopRead(t, outside); got != "outside" {
				t.Fatalf("the link target became %q", got)
			}
			other := "node-red-crash-count"
			if name == other {
				other += ".tmp"
			}
			crashLoopAbsent(t, filepath.Join(root, "data", other))
		})
	}
}

// crashLoopHelperBlob is the git blob of osi-health-helper/index.js at the
// pin (de8abaa0) and at this tree.
const crashLoopHelperBlob = "81167b8a5a005190cb0b72afbe614d56e1569e79"

type crashLoopCase struct {
	Name   string          `json:"name"`
	Data   *bool           `json:"data,omitempty"`
	File   any             `json:"file,omitempty"`
	TmpDir bool            `json:"tmpDir,omitempty"`
	Steps  []crashLoopStep `json:"steps"`
}

type crashLoopStep struct {
	Op  string `json:"op"`
	Now int64  `json:"now"`
}

type crashLoopPath struct {
	Kind    string `json:"kind"`
	Mode    int    `json:"mode,omitempty"`
	Content string `json:"content,omitempty"`
}

type crashLoopOutcome struct {
	Result struct {
		Count   float64 `json:"crash_count"`
		Looping bool    `json:"crash_looping"`
	} `json:"result"`
	File crashLoopPath `json:"file"`
	Tmp  crashLoopPath `json:"tmp"`
}

func crashLoopCases() []crashLoopCase {
	reg := func(at ...int64) []crashLoopStep {
		var steps []crashLoopStep
		for _, a := range at {
			steps = append(steps, crashLoopStep{"register", a})
		}
		return steps
	}
	read := func(at ...int64) []crashLoopStep {
		var steps []crashLoopStep
		for _, a := range at {
			steps = append(steps, crashLoopStep{"read", a})
		}
		return steps
	}
	no := false
	state := func(count string, last, started string) string {
		return `{"count":` + count + `,"lastCrashAt":` + last + `,"startedAt":` + started + `}`
	}
	ms := func(d int64) string { return fmt.Sprint(crashT + d) }
	cases := []crashLoopCase{
		{Name: "first", Steps: reg(crashT)},
		{Name: "rapid-restarts", Steps: append(reg(crashT, crashT+1000, crashT+2000, crashT+3000, crashT+4000),
			append(read(crashT+4000+299999, crashT+4000+300000), reg(crashT+4000+300000)...)...)},
		{Name: "window-299999", File: state("1", ms(-299999), ms(-299999)), Steps: reg(crashT)},
		{Name: "window-300000", File: state("1", ms(-300000), ms(-300000)), Steps: reg(crashT)},
		{Name: "same-ms", File: state("2", ms(0), ms(0)), Steps: reg(crashT)},
		{Name: "backward-clock", File: state("2", ms(1), ms(1)), Steps: reg(crashT)},
		{Name: "threshold-2-to-3", File: state("2", ms(-5), ms(-5)), Steps: reg(crashT)},
		{Name: "threshold-1-to-2", File: state("1", ms(-5), ms(-5)), Steps: reg(crashT)},
		{Name: "no-data-directory", Data: &no, Steps: reg(crashT, crashT+1)},
		{Name: "file-is-directory", File: map[string]bool{"dir": true, "nonEmpty": true}, Steps: reg(crashT)},
		{Name: "tmp-is-directory", File: state("2", ms(-1), ms(-1)), TmpDir: true, Steps: reg(crashT)},
		{Name: "read-absent", Steps: read(crashT)},
		{Name: "read-null-started", File: `{"count":3,"lastCrashAt":1}`, Steps: read(crashT)},
		{Name: "read-future-started", File: state("3", ms(1), ms(1)), Steps: read(crashT)},
		{Name: "read-below-threshold", File: state("2", ms(-1), ms(-1)), Steps: read(crashT)},
		// Number() throws on an object whose own toString is not callable,
		// and the helper's catch then drops the whole history. The other
		// fields are valid and inside the window, so a reader that drops only
		// the bad field shows a stale count, an increment or a loop.
		{Name: "throw-count", File: state(`{"toString":0}`, ms(-1000), ms(-1000)), Steps: append(read(crashT), append(reg(crashT), read(crashT)...)...)},
		{Name: "throw-last", File: state("3", `{"toString":0}`, ms(-1000)), Steps: append(read(crashT), append(reg(crashT), read(crashT)...)...)},
		{Name: "throw-started", File: state("3", ms(-1000), `{"toString":0}`), Steps: append(read(crashT), append(reg(crashT), read(crashT)...)...)},
		{Name: "throw-array-started", File: state("3", ms(-1000), `[{"toString":0}]`), Steps: append(read(crashT), append(reg(crashT), read(crashT)...)...)},
		{Name: "throw-both-methods", File: state("3", ms(-1000), `{"toString":0,"valueOf":0}`), Steps: append(read(crashT), append(reg(crashT), read(crashT)...)...)},
		// Controls that do not throw: an own valueOf that is not callable
		// falls through to toString ("[object Object]", NaN), per field.
		{Name: "valueof-only-started", File: state("3", ms(-1000), `{"valueOf":0}`), Steps: append(read(crashT), append(reg(crashT), read(crashT)...)...)},
		{Name: "valueof-only-count", File: state(`{"valueOf":0}`, ms(-1000), ms(-1000)), Steps: append(read(crashT), append(reg(crashT), read(crashT)...)...)},
	}
	for i, content := range []string{
		"", "{broken", "null", "0", "false", `""`, "[]", "5", `"abc"`, "{}", "[1]",
		state(`"2"`, ms(-1000), ms(-1000)), state("-1", ms(-1000), ms(-1000)), state("2.5", ms(-1000), ms(-1000)),
		state("1e308", ms(-1000), ms(-1000)), state("1e21", ms(-1000), ms(-1000)), state(`"0x10"`, ms(-1000), ms(-1000)),
		state("[2]", ms(-1000), ms(-1000)), state("true", ms(-1000), ms(-1000)), state(`" 3 "`, ms(-1000), ms(-1000)),
		state(`"Infinity"`, ms(-1000), ms(-1000)), state("1", `"`+ms(-1000)+`"`, ms(-1000)), state("4", "null", ms(-1000)),
		state("4", `"Infinity"`, ms(-1000)), state("4", "[]", "[]"), state("4", "true", "true"),
		`{"count":1,"count":2,"lastCrashAt":` + ms(-1) + `,"startedAt":` + ms(-1) + `}`,
		`{"count":9007199254740993,"lastCrashAt":` + ms(-1) + `}`, "\ufeff" + state("1", ms(-1), ms(-1)),
	} {
		cases = append(cases, crashLoopCase{Name: fmt.Sprintf("history-%02d", i), File: content, Steps: append(read(crashT), reg(crashT)...)})
	}
	return cases
}

// crashLoopGo runs one case through the Go functions in its own root.
func crashLoopGo(t *testing.T, scratch string, c crashLoopCase) []crashLoopOutcome {
	t.Helper()
	root := filepath.Join(scratch, c.Name)
	data := filepath.Join(root, "data")
	file := filepath.Join(data, "node-red-crash-count")
	dir := data
	if c.Data != nil && !*c.Data {
		dir = root
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	switch f := c.File.(type) {
	case string:
		// As the helper's writeFileSync: 0o666 under the same umask.
		if err := os.WriteFile(file, []byte(f), 0o666); err != nil {
			t.Fatal(err)
		}
	case map[string]bool:
		if err := os.Mkdir(file, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(file, "keep"), []byte("keep"), 0o666); err != nil {
			t.Fatal(err)
		}
	}
	if c.TmpDir {
		if err := os.Mkdir(file+".tmp", 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("OSI_EDGE_DATA_ROOT", root)
	var out []crashLoopOutcome
	for _, s := range c.Steps {
		var o crashLoopOutcome
		if s.Op == "register" {
			o.Result.Count, o.Result.Looping, _ = registerStartup(file, time.UnixMilli(s.Now))
		} else {
			o.Result.Count, o.Result.Looping = crashState(time.UnixMilli(s.Now))
		}
		o.File, o.Tmp = crashLoopPathState(t, file), crashLoopPathState(t, file+".tmp")
		out = append(out, o)
	}
	return out
}

func crashLoopPathState(t *testing.T, path string) crashLoopPath {
	t.Helper()
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return crashLoopPath{Kind: "absent"}
	}
	if err != nil {
		t.Fatal(err)
	}
	if info.IsDir() {
		return crashLoopPath{Kind: "dir"}
	}
	return crashLoopPath{Kind: "file", Mode: int(info.Mode().Perm()), Content: crashLoopRead(t, path)}
}

// TestCrashLoopPinnedHelperParity runs every case through the pinned
// osi-health-helper (registerStartup, readCrashState) and through Go, each in
// its own private directory at the same controlled times, and compares the
// decoded results and what each left on disk, byte for byte.
func TestCrashLoopPinnedHelperParity(t *testing.T) {
	ref := "../../../../../reference"
	if _, err := os.Stat(ref); errors.Is(err, fs.ErrNotExist) {
		ref = "../../../.."
	} else if err != nil {
		t.Fatal(err)
	}
	helper, err := filepath.Abs(filepath.Join(ref, "conf/full_raspberrypi_bcm27xx_bcm2709/files/usr/share/node-red/osi-health-helper/index.js"))
	if err != nil {
		t.Fatal(err)
	}
	source, err := os.ReadFile(helper)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha1.Sum(append([]byte(fmt.Sprintf("blob %d\x00", len(source))), source...))
	if hex.EncodeToString(sum[:]) != crashLoopHelperBlob {
		t.Fatalf("%s is not the pinned helper (blob %x)", helper, sum)
	}
	node := os.Getenv("OSI_ORACLE_NODE")
	if node == "" {
		node = "/usr/bin/node"
	}
	cases := crashLoopCases()
	input, err := json.Marshal(cases)
	if err != nil {
		t.Fatal(err)
	}
	jsScratch, goScratch := filepath.Join(t.TempDir(), "js"), filepath.Join(t.TempDir(), "go")
	if err := os.Mkdir(jsScratch, 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), node, "testdata/crash-loop-parity.cjs", helper, jsScratch)
	cmd.Env = []string{"TZ=UTC", "LANG=C.UTF-8"}
	cmd.Stdin = bytes.NewReader(input)
	var diagnostics bytes.Buffer
	cmd.Stderr = &diagnostics
	output, err := cmd.Output()
	if err != nil {
		t.Fatalf("pinned helper (%s): %v %s", node, err, diagnostics.String())
	}
	var js []struct {
		Name  string             `json:"name"`
		Steps []crashLoopOutcome `json:"steps"`
	}
	if err := json.Unmarshal(output, &js); err != nil {
		t.Fatal(err)
	}
	if len(js) != len(cases) {
		t.Fatalf("the helper answered %d cases of %d", len(js), len(cases))
	}
	steps := 0
	for i, c := range cases {
		if js[i].Name != c.Name {
			t.Fatalf("case %d is %s, want %s", i, js[i].Name, c.Name)
		}
		got := crashLoopGo(t, goScratch, c)
		if !reflect.DeepEqual(got, js[i].Steps) {
			t.Errorf("%s:\n go %+v\n js %+v", c.Name, got, js[i].Steps)
		}
		steps += len(got)
	}
	t.Logf("pinned helper blob %s under %s: %d cases, %d steps equal", crashLoopHelperBlob[:8], node, len(cases), steps)
}
