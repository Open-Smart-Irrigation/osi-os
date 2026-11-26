// Package procfence is the process-wide effect fence for a fatal scheduler
// fault. Node-RED's main thread is stuck in the timers pass once a throw
// escapes it, until its uncaughtException handler calls process.exit(1): no
// new JavaScript callback can start a database statement, a radio call or an
// MQTT publish, while a statement node-sqlite3 already handed to the libuv
// thread pool runs to completion. Close copies that: every effect entry
// point calls Admit before it starts, and after Close Admit never returns, so
// the caller blocks until the process exits. Work that passed Admit before
// Close completes.
package procfence

import "sync/atomic"

var closed atomic.Bool

// never is not closed: a fenced caller waits on it until the process exits.
var never = make(chan struct{})

// Close closes the fence. It is idempotent.
func Close() { closed.Store(true) }

// Closed reports whether the fence is closed.
func Closed() bool { return closed.Load() }

// Admit returns at once while the fence is open and never once it is
// closed.
func Admit() {
	if closed.Load() {
		<-never
	}
}
