package main

import (
	"bytes"
	"context"
	"errors"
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
	mu         sync.Mutex
	generation uint64
	until      time.Time
	follow     bool
	// Keep capability observations local to this backend. No link writes.
	observed    outboxPeer
	supported   bool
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

func (p outboxPeer) contextKey() outboxPeer {
	p.token = ""
	return p
}

// Called under the delivery lock after rechecking the request peer.
func (d *outboxDelivery) observeCapabilities(peer outboxPeer, payload jsvalue.Value) {
	if !peer.legacyLink {
		d.observed, d.supported = peer.contextKey(), responseConditional(payload)
	}
}

func (d *outboxDelivery) conditional(peer outboxPeer) bool {
	if peer.legacyLink {
		return false
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.observed == peer.contextKey() {
		return d.supported
	}
	return peer.supportsConditional()
}

func responseConditional(payload jsvalue.Value) bool {
	if payload.Kind == jsvalue.Array {
		return outboxConditional(payload)
	}
	for _, key := range []string{"supportedSyncCapabilities", "supported_sync_capabilities", "capabilities"} {
		if v := payload.Get(key); v.Truthy() {
			return outboxConditional(v)
		}
	}
	return false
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
	errCloudReplyClosed  = errors.New("Cloud REST IPv4 response closed before completion")
	errCloudReplyTooLong = errors.New("Cloud REST IPv4 response exceeds 1 MiB")
)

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
			err = errors.New("Cloud REST IPv4 request timed out after " + strconv.FormatFloat(float64(timeout)/float64(time.Millisecond), 'f', -1, 64) + "ms")
		}
		return 0, none, err
	}
	req, err := http.NewRequestWithContext(ctx, method, target, bytes.NewReader(body))
	switch {
	case err != nil || req.URL.Hostname() == "":
		return 0, none, errCloudURLInvalid
	case req.URL.Scheme != "https" && req.URL.Scheme != "http":
		return 0, none, errors.New("Unsupported cloud REST protocol: " + req.URL.Scheme + ":")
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
	conditional := d.conditional(peer)
	body, ids, err := buildOutboxBatch(ctx, b.db, peer, conditional, at)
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
	code, response := postOutbox(ctx, transport, peer, conditional, body)
	plan, err := syncoutbox.Classify(jsvalue.Num(float64(code)), ids, response, true)
	if err != nil || plan.Phase == syncoutbox.NoEffect {
		return result, err
	}

	b.writes.RLock()
	defer b.writes.RUnlock()
	d.mu.Lock()
	defer d.mu.Unlock()
	// A lease replacement or an account change fences the old response even
	// for the same peer.
	if generation != d.generation || !fence.accountCurrent() {
		result.patch = plan.Complete(syncoutbox.PeerStale, prior, clock(), nil)
		return result, nil
	}
	conn, err := b.db.Conn(ctx)
	if err != nil {
		return result, err
	}
	defer conn.Close()
	current, err = readOutboxPeer(ctx, conn)
	if err != nil {
		return result, err
	}
	if current != peer {
		result.patch = plan.Complete(syncoutbox.PeerStale, prior, clock(), nil)
		return result, nil
	}
	if plan.Phase == syncoutbox.HTTPFailure {
		if conditional && (code == 404 || code == 503) {
			d.observed, d.supported = peer.contextKey(), false
		}
		result.patch = plan.Complete(syncoutbox.AwaitingMarks, prior, clock(), nil)
		return result, nil
	}
	d.observeCapabilities(peer, response)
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
