package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"strings"
	"syscall"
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
// A restart, rotation, relink or newer run of the same kind (batch or
// manifest) invalidates the entire mark; the other kind does not.
func (b *backend) runSyncHistory(ctx context.Context, tr http.RoundTripper, clock func() time.Time, prior jsvalue.Value, manifest bool) (result outboxResult, err error) {
	if tr == nil || commandPaused(prior) || diagnosticRestartPending() {
		return
	}
	d := &b.outboxDelivery
	job := "sync-history"
	if manifest {
		job = "sync-history-manifest"
	}
	fence := b.fences.start(job)
	w := historyWork{clock: clock, now: jsdate.ISOString(clock())}
	step := func(build bool, fn func(*farmConn) error) error {
		b.writes.RLock()
		defer b.writes.RUnlock()
		d.mu.Lock()
		defer d.mu.Unlock()
		if !fence.current() || diagnosticRestartPending() {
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
	if e != nil || current != w.target || !fence.current() || diagnosticRestartPending() {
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
	endpoint := strings.TrimSuffix(jsvalue.Trim(current.url), "/") + "/api/v1/sync/edge/history/" + path
	status, response, noAnswer := syncJSONExchange(ctx, historyTransport{tr}, http.MethodPost, endpoint, current.peer.token, body, false)
	if noAnswer != nil {
		log.Printf("History %s delivery failed: %s", path, syncTransportErrorText(noAnswer))
	}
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

// syncTransportErrorText names a transport error for the gateway log with one of a
// fixed set of texts. The text of an error can hold the URL, the token or what
// the peer sent, so it is never logged.
func syncTransportErrorText(err error) string {
	for _, known := range []error{
		errCloudURLInvalid, errCloudURLParts, errCloudProtocol, errCloudScheme, errCloudReplyClosed, errCloudReplyTooLong,
		errAccountPending, errGatewayUnlinked,
	} {
		if errors.Is(err, known) {
			return known.Error()
		}
	}
	var (
		lookup    *net.DNSError
		unknown   x509.UnknownAuthorityError
		hostname  x509.HostnameError
		invalid   x509.CertificateInvalidError
		untrusted *tls.CertificateVerificationError
		record    tls.RecordHeaderError
		timeout   net.Error
	)
	switch {
	case errors.As(err, &lookup):
		return "host name lookup failed"
	case errors.As(err, &unknown):
		return "certificate not signed by a trusted root"
	case errors.As(err, &hostname):
		return "certificate does not match the host name"
	case errors.As(err, &invalid) && invalid.Reason == x509.Expired:
		return "certificate expired or not yet valid"
	case errors.As(err, &invalid), errors.As(err, &untrusted):
		return "certificate invalid"
	case errors.As(err, &record):
		return "no TLS answer"
	case errors.Is(err, context.Canceled):
		return "request canceled"
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, os.ErrDeadlineExceeded), errors.Is(err, syscall.ETIMEDOUT),
		errors.As(err, &timeout) && timeout.Timeout():
		return "request timed out"
	case errors.Is(err, syscall.ECONNREFUSED):
		return "connection refused"
	case errors.Is(err, syscall.ECONNRESET), errors.Is(err, syscall.EPIPE):
		return "connection reset"
	case errors.Is(err, syscall.ENETUNREACH), errors.Is(err, syscall.EHOSTUNREACH):
		return "network unreachable"
	case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
		return "connection closed before an answer"
	}
	return "transport error"
}

func historyExecSQL(ctx context.Context, tx *farmConn, q string, args ...any) error {
	_, err := tx.ExecContext(ctx, q, args...)
	return err
}

func (w *historyWork) failure(key, message string, status int) {
	w.patch = jsvalue.Obj(jsvalue.Property(key, jsvalue.Obj(jsvalue.Property("at", jsvalue.Str(w.now)), jsvalue.Property("statusCode", jsvalue.Num(float64(status))), jsvalue.Property("message", jsvalue.Str(message)))))
}
