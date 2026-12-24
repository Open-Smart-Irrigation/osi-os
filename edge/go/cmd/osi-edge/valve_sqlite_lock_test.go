package main

import (
	"bytes"
	"net/http"
	"testing"
)

// A different SQLite connection owns the write lock. The same authenticated
// request must reach the radio exactly once when submitted after release.
func TestValveOpenWhileSQLiteLocked(t *testing.T) {
	r := newValveClockRig(t)
	ctx := t.Context()
	token := historySessionToken(t, 1, "farmer")
	open := func() int {
		return membershipCall(r.b, "POST", "/api/valve/"+dispatchDevice, token,
			`{"action":"OPEN_FOR_DURATION","duration_minutes":5}`).Code
	}
	other, err := openDB(r.b.db.path)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	conn, err := other.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	// Fail immediately on contention in this disposable database.
	if _, err := r.b.db.ExecContext(ctx, "PRAGMA busy_timeout=0"); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		t.Fatal(err)
	}
	if got := open(); got != http.StatusServiceUnavailable || r.radio.sent() != 0 {
		t.Fatalf("locked: HTTP %d, frames %d", got, r.radio.sent())
	}
	if _, err := conn.ExecContext(ctx, "ROLLBACK"); err != nil {
		t.Fatal(err)
	}
	if got := open(); got != http.StatusAccepted {
		t.Fatalf("released: HTTP %d", got)
	}
	r.radio.mu.Lock()
	defer r.radio.mu.Unlock()
	if len(r.radio.frames) != 1 || !bytes.Equal(r.radio.frames[0], []byte{2, 0x41, 5}) {
		t.Fatalf("released: frames %x", r.radio.frames)
	}
}
