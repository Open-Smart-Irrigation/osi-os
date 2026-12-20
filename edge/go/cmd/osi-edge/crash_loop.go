package main

import (
	"context"
	"log"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"osi-edge/internal/jsvalue"
)

// crash-loop-startup-inject is the 0.9 inject of the same id (OSI-Server
// Cloud Integration): once, 0.5 s after the flows start, into
// crash-loop-register-fn, which calls osiHealth.registerStartup() and shows
// the result as the node's status. Go registers once per process, 0.5 s
// after runActive has opened the farm database and built the backend, on the
// same file with the same rule, so the heartbeat (crashState, read only) and
// the soak check (scripts/pipeline/checks/errors.py) count Go starts as they
// counted Node-RED starts. As the 0.9 inject fires whatever MQTT does, the
// registration does not wait for the local MQTT subscription: a start that
// the 30 s subscription wait ends still counts once. That exit has no 0.9
// counterpart; Node-RED keeps running while MQTT reconnects. A start that
// the farm boot refuses writes nothing, and a start that ends within the
// 0.5 s writes nothing either.
//
// Not ported:
//   - node.status: count and LOOPING on the node, shown only in the editor,
//     which settings.js closes (httpAdminRoot: false).
//   - 0.9 has no other reaction to the count: no restart, respawn, fallback,
//     reboot or safe mode. procd's respawn belongs to the init script.
//
// Differences from the flow: a failed write is logged (0.9 swallows it),
// and the file guard below, which 0.9 does not have, refuses some test and
// harness roots.
const crashLoopStartupDelay = 500 * time.Millisecond

// crashLoopRegistration is the startup registration with its clock: wake
// fires once after crashLoopStartupDelay, now is the time it registers.
type crashLoopRegistration struct {
	wake   func() (<-chan time.Time, func())
	now    func() time.Time
	inTest func() bool
}

var productionCrashLoop = crashLoopRegistration{
	wake: func() (<-chan time.Time, func()) {
		timer := time.NewTimer(crashLoopStartupDelay)
		return timer.C, func() { timer.Stop() }
	},
	now:    time.Now,
	inTest: testing.Testing,
}

// arm sets up one registration. stop cancels it if it has not fired and
// waits for one that has, so nothing writes after runActive returns.
func (r crashLoopRegistration) arm(ctx context.Context, testHooks bool) (stop func()) {
	ctx, cancel := context.WithCancel(ctx)
	wake, stopWake := r.wake()
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer stopWake()
		select {
		case <-ctx.Done():
			return
		case <-wake:
		}
		file, refusal := crashLoopFile(testHooks, r.inTest(), os.Getenv("OSI_EDGE_DATA_ROOT"))
		if refusal != "" {
			log.Printf("crash-loop registration skipped: %s", refusal)
			return
		}
		if _, _, err := registerStartup(file, r.now()); err != nil {
			log.Printf("crash-loop registration: %v", err)
		}
	}()
	return func() {
		cancel()
		<-done
	}
}

// crashLoopFile is the file registerStartup writes, or why it must not be
// written. As for the fan root and the reboot executor, a Go test binary or
// test hooks without an alternate data root never reach the device's /data.
// An alternate root (tests and the harness) must be absolute; its data
// directory must resolve to the root's own data directory and not under
// /data, and neither the file nor its .tmp may be a symbolic link. Without
// a root, the device path, as 0.9 uses it.
func crashLoopFile(testHooks, inTest bool, root string) (file, refusal string) {
	switch {
	case root == "" && inTest:
		return "", "go test binary without an alternate data root"
	case root == "" && testHooks:
		return "", "test hooks without an alternate data root"
	case root == "":
		return crashFilePath, ""
	}
	if !filepath.IsAbs(root) {
		return "", "alternate data root is not absolute: " + root
	}
	realRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return "", "alternate data root: " + err.Error()
	}
	data, err := filepath.EvalSymlinks(filepath.Join(root, "data"))
	if err != nil {
		return "", "alternate data directory: " + err.Error()
	}
	if data != filepath.Join(realRoot, "data") || data == "/data" || strings.HasPrefix(data, "/data/") {
		return "", "the alternate data directory resolves to " + data
	}
	file = filepath.Join(data, filepath.Base(crashFilePath))
	for _, path := range []string{file, file + ".tmp"} {
		if info, err := os.Lstat(path); err == nil && info.Mode()&os.ModeSymlink != 0 {
			return "", path + " is a symbolic link"
		}
	}
	return file, ""
}

// registerStartup is osi-health-helper's registerStartup on file at now: a
// start less than 300 s after the last one counts one more, any other start
// (no history, the window passed, or a clock that went back) counts 0. The
// new state goes to file.tmp and is renamed over file. It reports the error
// of a failed write with the state it computed.
func registerStartup(file string, now time.Time) (count float64, looping bool, err error) {
	previous, lastCrashAt, _ := readCrashFile(file)
	at := float64(now.UnixMilli())
	if delta := at - lastCrashAt; !math.IsNaN(lastCrashAt) && delta >= 0 && delta < crashWindowMS {
		count = previous + 1
	}
	data, err := jsvalue.Stringify(jsvalue.Obj(
		jsvalue.Property("count", jsvalue.Num(count)),
		jsvalue.Property("lastCrashAt", jsvalue.Num(at)),
		jsvalue.Property("startedAt", jsvalue.Num(at)),
	))
	if err == nil {
		tmp := file + ".tmp"
		if err = os.WriteFile(tmp, data, 0o666); err == nil {
			err = os.Rename(tmp, file)
		}
	}
	return count, count >= crashLoopThreshold, err
}
