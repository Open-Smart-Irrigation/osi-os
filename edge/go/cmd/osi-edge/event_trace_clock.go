//go:build eventtrace

package main

import (
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
	"modernc.org/libc"
	sqlite "modernc.org/sqlite/lib"
)

var traceClockFile string

func init() {
	if eventTraceFile == nil {
		return
	}
	traceClockFile = os.Getenv("OSI_TRACE_CLOCK_FILE")
	if traceClockFile == "" {
		return
	}
	tls := libc.NewTLS()
	defer tls.Close()
	vfs := (*sqlite.Tsqlite3_vfs)(unsafe.Pointer(sqlite.Xsqlite3_vfs_find(tls, 0)))
	if vfs == nil || vfs.FiVersion < 2 || vfs.FxCurrentTimeInt64 == 0 {
		log.Fatal("event trace needs the pinned SQLite v2 clock callback")
	}
	// Use the same function-value representation as modernc's __ccgo_fp.
	// Install before any connection opens. SQLite uses this entry for 'now',
	// including inside triggers and statements from the unmodified product.
	var callback any = traceSQLiteNow
	vfs.FxCurrentTimeInt64 = (*[2]uintptr)(unsafe.Pointer(&callback))[1]
}

func traceSQLiteNow(_ *libc.TLS, _ uintptr, out uintptr) int32 {
	const epochJulianMillis = 210866760000000
	*(*int64)(unsafe.Pointer(out)) = eventTraceNow().UnixMilli() + epochJulianMillis
	return sqlite.SQLITE_OK
}

func eventTraceNow() time.Time {
	if traceClockFile == "" {
		return time.Now()
	}
	data, err := os.ReadFile(traceClockFile)
	if err != nil {
		log.Fatal(err)
	}
	wall, err := strconv.ParseInt(strings.TrimSpace(string(data)), 10, 64)
	if err != nil {
		log.Fatal("invalid event-trace clock: ", err)
	}
	return time.UnixMilli(wall).UTC()
}

func eventTraceSchedulerBoot() {
	if !traceScheduler() {
		return
	}
	eventTrace("scheduler-boot", eventTraceNow().Format(time.RFC3339Nano))
}

func traceScheduler() bool { return filepath.Base(traceClockFile) == "scheduler.clock" }

func traceHostMillis() int64 {
	var stamp unix.Timespec
	if err := unix.ClockGettime(unix.CLOCK_MONOTONIC, &stamp); err != nil {
		log.Fatal(err)
	}
	return stamp.Sec*1000 + stamp.Nsec/1e6
}
