package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"osi-edge/internal/jsdate"
	"osi-edge/internal/jsvalue"
	"osi-edge/internal/syncoutbox"
)

// Only explicit callers can run a cycle. No trigger, background retry or
// transport is installed. The caller owns any follow-up and the state patch.
type outboxDelivery struct {
	mu          sync.Mutex
	generation  uint64
	until       time.Time
	follow      bool
	history     historyProgress
	commands    commandDiagnostics
	commandPeer dispatchPeer
}
type outboxResult struct {
	patch    jsvalue.Value
	followUp bool
}

func (d *outboxDelivery) claim(at time.Time, delivery bool) uint64 {
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.until.IsZero() && at.Before(d.until) {
		// Only a waiting delivery requests an outbox follow-up.
		if delivery {
			d.follow = true
		}
		return 0
	}
	d.generation++
	d.until = at.Add(120 * time.Second)
	return d.generation
}

func (d *outboxDelivery) release(generation uint64, refresh *outboxResult) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if generation == d.generation {
		// Delivery drains its own follow-up after successful marks.
		// Refresh hands pending delivery back to its caller on every exit.
		if refresh != nil {
			refresh.followUp, d.follow = d.follow, false
		}
		d.until = time.Time{}
	}
}

func postOutbox(ctx context.Context, transport http.RoundTripper, peer outboxPeer, conditional bool, body []byte) (int, jsvalue.Value) {
	target := strings.TrimSuffix(jsvalue.Trim(peer.server), "/") + "/api/v1/sync/edge/events"
	if conditional {
		target += "/conditional-irrigation-v1"
	}
	return postSyncJSON(ctx, transport, target, peer.token, body, true)
}

func postSyncJSON(ctx context.Context, transport http.RoundTripper, target, token string, body []byte, protocolV2 bool) (int, jsvalue.Value) {
	return syncJSONRequest(ctx, transport, http.MethodPost, target, token, body, protocolV2)
}

func syncJSONRequest(ctx context.Context, transport http.RoundTripper, method, target, token string, body []byte, protocolV2 bool) (int, jsvalue.Value) {
	code, value, _ := syncJSONExchange(ctx, transport, method, target, token, body, protocolV2)
	return code, value
}

var (
	errCloudURLInvalid   = errors.New("Invalid URL")
	errCloudURLParts     = errors.New("Cloud REST URL with user, query or fragment refused")
	errCloudProtocol     = errors.New("Unsupported cloud REST protocol")
	errCloudReplyClosed  = errors.New("Cloud REST IPv4 response closed before completion")
	errCloudReplyTooLong = errors.New("Cloud REST IPv4 response exceeds 1 MiB")
)

// cloudTimeoutError keeps the 0.9 text and still is a context.DeadlineExceeded.
type cloudTimeoutError string

func (e cloudTimeoutError) Error() string { return string(e) }
func (e cloudTimeoutError) Unwrap() error { return context.DeadlineExceeded }

// syncJSONExchange is syncJSONRequest with the reason a request got no HTTP
// answer (code 0), worded as osi-cloud-http words its rejection where it
// has one. An HTTP answer, a body that is not JSON included, has no error.
func syncJSONExchange(ctx context.Context, transport http.RoundTripper, method, target, token string, body []byte, protocolV2 bool) (int, jsvalue.Value, error) {
	var none jsvalue.Value
	timeout := chameleonLookupTimeout()
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	failed := func(err error) (int, jsvalue.Value, error) {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			err = cloudTimeoutError("Cloud REST IPv4 request timed out after " + strconv.FormatFloat(float64(timeout)/float64(time.Millisecond), 'f', -1, 64) + "ms")
		}
		return 0, none, err
	}
	req, err := http.NewRequestWithContext(ctx, method, target, bytes.NewReader(body))
	switch {
	case err != nil || req.URL.Hostname() == "":
		return 0, none, errCloudURLInvalid
	case req.URL.Scheme != "https" && req.URL.Scheme != "http":
		return 0, none, fmt.Errorf("%w: %s:", errCloudProtocol, req.URL.Scheme)
	case req.URL.User != nil || req.URL.RawQuery != "" || req.URL.Fragment != "":
		return 0, none, errCloudURLParts
	case !zoneEnvCloudEndpoint(req.URL):
		return 0, none, errCloudScheme
	}
	if method == http.MethodGet {
		req.Body = nil
		req.GetBody = nil
		req.URL.RawQuery = "limit=50"
	}
	req.Header.Set("Content-Type", "application/json")
	if protocolV2 {
		req.Header.Set("X-OSI-Sync-Protocol", "2")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	response, err := transport.RoundTrip(req)
	if err != nil {
		return failed(err)
	}
	if response == nil {
		return failed(errCloudReplyClosed)
	}
	if response.Body == nil {
		return response.StatusCode, none, nil
	}
	defer response.Body.Close()
	data, err := io.ReadAll(io.LimitReader(response.Body, (1<<20)+1))
	if err != nil {
		return failed(errCloudReplyClosed)
	}
	if len(data) > 1<<20 {
		return 0, none, errCloudReplyTooLong
	}
	value, err := jsvalue.Parse(data)
	if err != nil {
		return response.StatusCode, none, nil
	}
	return response.StatusCode, value, nil
}

func (b *backend) runOutboxCycle(ctx context.Context, transport http.RoundTripper, clock func() time.Time, prior jsvalue.Value, migrationPaused bool) (outboxResult, error) {
	var result outboxResult
	if transport == nil || migrationPaused {
		return result, nil
	}
	d := &b.outboxDelivery
	at := clock()
	generation := d.claim(at, true)
	if generation == 0 {
		return result, nil
	}
	defer d.release(generation, nil)
	// The outbox keeps its lease generation and adds the account one.
	fence := b.fences.start("sync-outbox-flush")
	peer, err := readOutboxPeer(ctx, b.db)
	if err != nil || peer.server == "" {
		return result, err
	}
	// The request is captured on every cycle, also when no event is due, so
	// that a peer which gains or loses support converges.
	request, ok, err := b.beginOutboxRequest(ctx, peer, fence, at)
	if err != nil || !ok {
		return result, err
	}
	body, ids, err := buildOutboxBatch(ctx, b.db, peer, request.guarded, at)
	if err != nil || len(body) == 0 {
		return result, err
	}
	// Build can wait on another writer. Recheck before sending. Neither a
	// database connection nor the write gate crosses the transport boundary.
	current, err := readOutboxPeer(ctx, b.db)
	if err != nil || current != peer {
		return result, err
	}
	d.mu.Lock()
	active := generation == d.generation && fence.accountCurrent()
	d.mu.Unlock()
	if !active {
		return result, nil
	}
	code, response := postOutbox(ctx, transport, peer, request.guarded, body)
	plan, err := syncoutbox.Classify(jsvalue.Num(float64(code)), ids, response, true)
	if err != nil || plan.Phase == syncoutbox.NoEffect {
		return result, err
	}

	b.writes.RLock()
	defer b.writes.RUnlock()
	d.mu.Lock()
	defer d.mu.Unlock()
	if plan.Phase == syncoutbox.HTTPFailure {
		// Bound to its request ID and context only, as in 0.9.
		b.invalidatePeerRequest(ctx, request, code, clock())
	}
	// A lease replacement or an account change fences the old response even
	// for the same peer.
	if generation != d.generation || !fence.accountCurrent() {
		result.patch = plan.Complete(syncoutbox.PeerStale, prior, clock(), nil)
		return result, nil
	}
	current, err = readOutboxPeer(ctx, b.db)
	if err != nil {
		return result, err
	}
	if current != peer {
		result.patch = plan.Complete(syncoutbox.PeerStale, prior, clock(), nil)
		return result, nil
	}
	if plan.Phase == syncoutbox.HTTPFailure {
		result.patch = plan.Complete(syncoutbox.AwaitingMarks, prior, clock(), nil)
		return result, nil
	}
	accepted, err := b.acceptPeerRequest(ctx, request, response, clock())
	if err != nil || !accepted {
		result.patch = plan.Complete(syncoutbox.PeerStale, prior, clock(), nil)
		return result, err
	}
	conn, err := b.db.Conn(ctx)
	if err != nil {
		return result, err
	}
	defer conn.Close()
	stamp := clock()
	if err := markOutbox(ctx, conn, plan, stamp); err != nil {
		result.patch = plan.Complete(syncoutbox.MarkFailed, prior, clock(), err)
		return result, err
	}
	result.patch = plan.Complete(syncoutbox.MarksSucceeded, prior, stamp, nil)
	d.until = time.Time{}
	result.followUp, d.follow = d.follow, false
	return result, nil
}

// beginOutboxRequest captures one flush request for peer. ok is false when the
// peer or the account changed since it was read.
func (b *backend) beginOutboxRequest(ctx context.Context, peer outboxPeer, fence jobFence, at time.Time) (r peerRequest, ok bool, err error) {
	b.writes.RLock()
	defer b.writes.RUnlock()
	err = b.db.withImmediateTx(ctx, func(tx *farmConn) (e error) {
		defer jsvalue.CatchConversion(&e)
		current, e := readOutboxPeer(ctx, tx)
		if e != nil || current != peer || !fence.accountCurrent() {
			return e
		}
		r, e = capturePeerRequest(ctx, tx, jsdate.ISOString(at))
		ok = e == nil
		return e
	})
	return r, ok, err
}

// The reference commits each group independently. A later failure leaves
// earlier dispositions intact. Retrying selects only remaining pending rows.
func markOutbox(ctx context.Context, conn *farmConn, plan syncoutbox.Plan, at time.Time) error {
	stamp := jsdate.ISOString(at)
	group := func(set string, ids []jsvalue.Value) error {
		if len(ids) == 0 {
			return nil
		}
		args := []any{stamp}
		for _, id := range ids {
			args = append(args, id.MustString())
		}
		_, err := conn.ExecContext(ctx, "UPDATE sync_outbox SET "+set+" WHERE event_uuid IN ("+journalPlaceholders(len(ids))+") AND delivered_at IS NULL AND rejected_at IS NULL", args...)
		return err
	}
	if err := group("delivered_at=?", plan.Delivered); err != nil {
		return err
	}
	for _, r := range plan.Rejected {
		_, err := conn.ExecContext(ctx, `UPDATE sync_outbox SET rejected_at=?,rejection_reason=?,rejection_code=?,rejection_class=?
 WHERE event_uuid=? AND delivered_at IS NULL AND rejected_at IS NULL`, stamp, r.Reason.MustString(), r.Code, r.Class, r.ID.MustString())
		if err != nil {
			return err
		}
	}
	return group("retry_count=retry_count+1,last_retryable_failure_at=?", plan.Retryable)
}
