package main

import (
	"context"
	"net/http"
	"strings"
	"time"

	"osi-edge/internal/jsdate"
	"osi-edge/internal/jsvalue"
)

// Protected by outboxDelivery.mu. The database owns all durable progress.
type historyProgress struct {
	radioServed bool
	next        int
	repairTurn  map[string]bool
	manifest    historyClock
}

type historyWork struct {
	radio          *radioCaptureStore
	target         refreshTarget
	clock          func() time.Time
	now            string
	source         durableSource
	phase, batchID string
	records        []historyRecord
	dirty          map[string][]jsvalue.Value
	emptyComplete  bool
	sent           []historySegment
	fence          historyClock
	patch          jsvalue.Value
}

type historyTransport struct{ http.RoundTripper }

func (t historyTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r.Header.Set("X-OSI-History-Protocol", "1")
	return t.RoundTripper.RoundTrip(r)
}

// One explicit turn. Never retain the database or writer locks across HTTP.
// A replacement lease, restart, rotation or relink invalidates the entire mark.
func (b *backend) runSyncHistory(ctx context.Context, tr http.RoundTripper, clock func() time.Time, prior jsvalue.Value, manifest bool) (result outboxResult, err error) {
	if tr == nil || commandPaused(prior) || diagnosticRestartPending() {
		return
	}
	d := &b.outboxDelivery
	gen := d.claim(clock(), false)
	if gen == 0 {
		return
	}
	defer d.release(gen, &result)
	w := historyWork{clock: clock, now: jsdate.ISOString(clock())}
	step := func(build bool, fn func(*farmConn) error) error {
		b.writes.RLock()
		defer b.writes.RUnlock()
		d.mu.Lock()
		defer d.mu.Unlock()
		if gen != d.generation || diagnosticRestartPending() {
			return nil
		}
		return w.radioStep(ctx, b, build, manifest, &d.history, fn)
	}
	path := "batches"
	var body []byte
	err = step(true, func(tx *farmConn) error {
		var e error
		if manifest {
			path = "manifests"
			body, e = w.manifestPage(ctx, tx, &d.history)
		} else {
			body, e = w.batch(ctx, tx, &d.history)
		}
		return e
	})
	if err != nil || len(body) == 0 {
		return
	}
	current, e := readRefreshTarget(ctx, b.db)
	d.mu.Lock()
	active := gen == d.generation
	d.mu.Unlock()
	if e != nil || !active || current != w.target || diagnosticRestartPending() {
		return result, e
	}
	if !radioCaptureEnabled() {
		if w.source.table == radioHistoryTable {
			return
		}
		for _, segment := range w.sent {
			if segment.Table == radioHistoryTable {
				return
			}
		}
	}
	url := strings.TrimSuffix(jsvalue.Trim(current.url), "/") + "/api/v1/sync/edge/history/" + path
	status, response := postSyncJSON(ctx, historyTransport{tr}, url, current.peer.token, body, false)
	w.now = jsdate.ISOString(clock())
	err = step(false, func(tx *farmConn) error {
		if manifest {
			return w.markManifest(ctx, tx, status, response)
		}
		return w.markBatch(ctx, tx, status, response)
	})
	if err == nil {
		result.patch = w.patch
	}
	return
}

func historyExecSQL(ctx context.Context, tx *farmConn, q string, args ...any) error {
	_, err := tx.ExecContext(ctx, q, args...)
	return err
}

func (w *historyWork) failure(key, message string, status int) {
	w.patch = jsvalue.Obj(jsvalue.Property(key, jsvalue.Obj(jsvalue.Property("at", jsvalue.Str(w.now)), jsvalue.Property("statusCode", jsvalue.Num(float64(status))), jsvalue.Property("message", jsvalue.Str(message)))))
}
