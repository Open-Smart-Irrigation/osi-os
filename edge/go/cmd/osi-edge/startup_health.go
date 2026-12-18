package main

// The farm database start-up check (osi-db-helper/startup.js at 86d3e16c):
// quick_check(1) and the core table count, read-only, once per process beside
// the runtime. GET /api/system/stats answers from the cached result and never
// starts a check. It detects only: no file is moved, restored or repaired.
// The Node driver fields have no counterpart here and stay null.

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"strings"
	"sync"
	"time"

	"modernc.org/sqlite"
)

const (
	startupCheckTimeout = 10 * time.Minute
	// A check that did not complete gets one more attempt after this delay.
	startupRetryDelay = 15 * time.Minute
)

// startupCheck runs one attempt and answers a status of the start-up state.
type startupCheck func(context.Context) (status, detail string)

// runStartupCheck is the check runActive starts; tests replace it.
var runStartupCheck = checkFarmDB

type startupResult struct {
	status, detail string
	// checkTime is meaningful once an attempt has finished.
	checkTime time.Duration
	finished  bool
	attempts  int
	retryIn   time.Duration // zero unless a retry is waiting
}

type startupHealth struct {
	timeout time.Duration
	mu      sync.Mutex
	result  startupResult
	cancel  context.CancelFunc
	done    chan struct{}
}

// startStartupHealth starts the check on its own goroutine and returns at
// once; the status reads "checking" until the first attempt answers. The
// caller must call stop before it gives up ownership of the database.
func startStartupHealth(parent context.Context, check startupCheck, timeout, retry time.Duration) *startupHealth {
	ctx, cancel := context.WithCancel(parent)
	h := &startupHealth{
		timeout: timeout,
		result:  startupResult{status: "checking", attempts: 1},
		cancel:  cancel,
		done:    make(chan struct{}),
	}
	go h.run(ctx, check, retry)
	return h
}

// stop cancels a running attempt or a waiting retry and joins the worker. It
// may be called more than once and from more than one goroutine.
func (h *startupHealth) stop() {
	h.cancel()
	<-h.done
}

func (h *startupHealth) snapshot() startupResult {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.result
}

func (h *startupHealth) update(change func(*startupResult)) {
	h.mu.Lock()
	defer h.mu.Unlock()
	change(&h.result)
}

func (h *startupHealth) run(ctx context.Context, check startupCheck, retry time.Duration) {
	defer close(h.done)
	defer func() {
		if p := recover(); p != nil {
			log.Printf("farm database start-up check panic: %v", p)
			h.update(func(r *startupResult) {
				r.status, r.detail, r.retryIn = "not_checked", "check failed", 0
			})
		}
	}()
	for attempt := 1; ; attempt++ {
		h.update(func(r *startupResult) { r.status, r.attempts, r.retryIn = "checking", attempt, 0 })
		started := time.Now()
		attemptCtx, cancel := context.WithTimeout(ctx, h.timeout)
		status, detail := check(attemptCtx)
		expired := errors.Is(attemptCtx.Err(), context.DeadlineExceeded)
		cancel()
		if ctx.Err() != nil {
			return // stopping: an interrupted attempt says nothing about the file
		}
		if expired {
			status, detail = "not_checked_timeout", fmt.Sprintf("check exceeded %d ms", h.timeout.Milliseconds())
		}
		again := attempt == 1 && strings.HasPrefix(status, "not_checked")
		h.update(func(r *startupResult) {
			r.status, r.detail = status, detail
			r.checkTime, r.finished = time.Since(started), true
			if again {
				r.retryIn = retry
			}
		})
		if status != "healthy" {
			reportStartupFault(status, detail)
		}
		if !again {
			return
		}
		timer := time.NewTimer(retry)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

func reportStartupFault(status, detail string) {
	message := "farm database start-up check: " + status
	if detail != "" {
		message += " (" + detail + ")"
	}
	message += "; reported only, no file was moved or repaired"
	switch status {
	case "damaged", "missing_core_tables", "missing", "unreadable":
		message += "; see docs/operations/damaged-farm-database.md (osi-os repository)"
	}
	log.Print(message)
}

// checkFarmDB reads one snapshot of the farm database, WAL included, on its
// own read-only connection. It does not take the shared connection's gate.
func checkFarmDB(ctx context.Context, db *farmDB) (status, detail string) {
	if _, err := os.Stat(db.path); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return "missing", "file is missing"
		}
		var pathErr *fs.PathError
		if errors.As(err, &pathErr) {
			err = pathErr.Err // the answer carries no path
		}
		return "unreadable", startupDetail(err.Error())
	}
	if err := ctx.Err(); err != nil {
		return "not_checked", startupDetail(err.Error())
	}
	var finding string
	var tables int
	// The transaction is not bound to ctx: database/sql would roll a cancelled
	// one back on its own goroutine, which stop would not join. Only the full
	// scan uses ctx. Its cancellation must not also close the count cursor.
	snapshotCtx := context.WithoutCancel(ctx)
	err := db.withReadSnapshot(snapshotCtx, func(q farmReadQueries) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		// Keep the count cursor open through quick_check. SQLite clears a
		// pending interrupt when the first statement starts stepping on an
		// idle connection. With this cursor active an interrupt just before
		// the scan starts still cancels it.
		rows, err := q.QueryContext(snapshotCtx, "SELECT count(*) FROM sqlite_master"+
			" WHERE type='table' AND name IN ('users','devices','irrigation_zones')")
		if err != nil {
			return err
		}
		defer rows.Close()
		if !rows.Next() {
			if err := rows.Err(); err != nil {
				return err
			}
			return errors.New("no core table count")
		}
		if err := rows.Scan(&tables); err != nil {
			return err
		}
		if err := q.QueryRowContext(ctx, "PRAGMA quick_check(1)").Scan(&finding); err != nil {
			return err
		}
		finding = quickCheckFinding(finding)
		return rows.Close()
	})
	switch {
	case finding != "" && finding != "ok":
		return "damaged", startupDetail(finding)
	case err != nil:
		return classifyStartupError(err)
	case finding != "ok":
		return "not_checked", "no quick_check answer"
	case tables != 3:
		return "missing_core_tables", fmt.Sprintf("core tables present: %d", tables)
	}
	return "healthy", ""
}

// quickCheckFinding is the first line of a quick_check row that is not the
// "*** in database ..." heading.
func quickCheckFinding(row string) string {
	for _, line := range strings.Split(strings.TrimSpace(row), "\n") {
		if line = strings.TrimSuffix(line, "\r"); !strings.HasPrefix(line, "*** in database ") {
			return line
		}
	}
	return ""
}

func classifyStartupError(err error) (status, detail string) {
	// An interrupted statement can answer no row and no error.
	if errors.Is(err, sql.ErrNoRows) {
		return "not_checked", "no quick_check answer"
	}
	status = "not_checked"
	var sqliteErr *sqlite.Error
	if errors.As(err, &sqliteErr) {
		switch sqliteErr.Code() & 0xff {
		case 11, 26: // CORRUPT, NOTADB
			status = "damaged"
		case 3, 10, 14, 23: // PERM, IOERR, CANTOPEN, AUTH
			status = "unreadable"
		}
	}
	return status, startupDetail(err.Error())
}

func startupDetail(text string) string {
	if runes := []rune(text); len(runes) > 200 {
		return string(runes[:200])
	}
	return text
}
