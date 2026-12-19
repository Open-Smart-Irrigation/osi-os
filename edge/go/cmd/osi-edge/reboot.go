package main

import (
	"log"
	"os"
	"os/exec"
	"testing"
	"time"
)

// The one reboot executor of the Go backend. The cloud REBOOT command uses
// it now; POST /api/system/reboot (item 10) is to reuse it. Both wait
// rebootDelay first, as 0.9 does (command-routing.js:260-263 and
// sys-reboot-fn at de8abaa0).

// rebootBinary is BusyBox reboot on the OpenWrt image, run by absolute path
// with no shell.
const rebootBinary = "/sbin/reboot"

// rebootDelay is 0.9's setTimeout before cp.exec('reboot').
const rebootDelay = 3 * time.Second

// openwrtRelease exists on every OpenWrt image and nowhere else we run.
const openwrtRelease = "/etc/openwrt_release"

// rebootGuard says why a reboot must not run here, following the fan rule
// (runtimeFanRoot): never in a Go test binary, under OSI_EDGE_TEST_HOOKS
// (the harness), with an alternate OSI_EDGE_DATA_ROOT, or off OpenWrt.
type rebootGuard struct {
	testHooks bool
	inTest    func() bool
	getenv    func(string) string
	stat      func(string) (os.FileInfo, error)
}

func (g rebootGuard) refusal() string {
	switch {
	case g.inTest():
		return "go test binary"
	case g.testHooks:
		return "test hooks"
	case g.getenv("OSI_EDGE_DATA_ROOT") != "":
		return "alternate data root"
	}
	if _, err := g.stat(openwrtRelease); err != nil {
		return "not OpenWrt"
	}
	return ""
}

// deviceReboot is the production executor, or nil wherever a reboot must
// never run. Only runActive calls it.
func deviceReboot(testHooks bool) func() {
	return guardedReboot(rebootGuard{testHooks: testHooks, inTest: testing.Testing, getenv: os.Getenv, stat: os.Stat}, runRebootBinary)
}

// guardedReboot checks the guard when built and again when it fires.
func guardedReboot(g rebootGuard, run func() error) func() {
	if reason := g.refusal(); reason != "" {
		log.Printf("reboot executor disabled: %s", reason)
		return nil
	}
	return func() {
		if reason := g.refusal(); reason != "" {
			log.Printf("reboot refused when due: %s", reason)
			return
		}
		if err := run(); err != nil {
			log.Printf("reboot: %v", err)
		}
	}
}

func runRebootBinary() error {
	return exec.Command(rebootBinary).Run()
}

// scheduleReboot starts one delayed reboot per call, as each 0.9 REBOOT
// started its own setTimeout. cloudReboot calls it once per committed
// command ID: the commit refuses an ID the ledger already holds, so a
// redelivery, before or after a restart, never reaches it. It reports
// whether a reboot is scheduled; without an executor it schedules nothing.
func (b *backend) scheduleReboot() bool {
	if b.systemReboot == nil {
		return false
	}
	b.rebootsScheduled.Add(1)
	time.AfterFunc(rebootDelay, b.systemReboot)
	return true
}
