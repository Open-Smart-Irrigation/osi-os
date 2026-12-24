package main

import (
	"context"
	"database/sql"
	"errors"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"osi-edge/internal/jsvalue"
)

// One explicitly invoked disposable worker owns its retry state across ticks.
// The support endpoint accepts submissions even from unlinked gateways.
type supportDelivery struct {
	transport     http.RoundTripper
	now           func() time.Time
	syncState     jsvalue.Value
	configuredURL string
	retries       map[string]supportRetry
}

type supportRetry struct {
	count       int
	lastAttempt time.Time
}

func (r supportRetry) blocked(now time.Time) bool {
	if r.count <= 0 {
		return false
	}
	wait := min(5*time.Minute<<min(r.count, 4), time.Hour)
	return now.Before(r.lastAttempt.Add(wait))
}

func (w supportDelivery) endpoint(ctx context.Context, b *backend) (string, error) {
	var url string
	err := b.db.QueryRowContext(ctx, `SELECT server_url FROM users WHERE server_url IS NOT NULL AND server_url <> ''
ORDER BY server_linked_at DESC,id DESC LIMIT 1`).Scan(&url)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	base := strings.TrimRight(jsvalue.Trim(url), "/")
	if base == "" {
		fallback := commandFirst(w.syncState.Get("server_url"), w.syncState.Get("serverUrl"), jsvalue.Str(w.configuredURL))
		base = strings.TrimRight(dispatchText(fallback), "/")
	}
	if base == "" {
		base = "https://server.opensmartirrigation.org"
	}
	return base + "/api/v1/support/edge/work-requests", nil
}

func (b *backend) runSupportDelivery(ctx context.Context, w supportDelivery) (err error) {
	if w.transport == nil || w.now == nil || w.retries == nil {
		return errors.New("missing support delivery adapter")
	}
	defer jsvalue.CatchConversion(&err)
	// Close the cursor before any HTTP call, including on a single-connection pool.
	rows, err := queryValues(ctx, b.db, `SELECT request_uuid,gateway_device_eui,status_secret_hash,contact_email
FROM improvement_requests WHERE local_status='QUEUED' ORDER BY created_at ASC LIMIT 20`)
	if err != nil {
		return err
	}
	endpoint, err := w.endpoint(ctx, b)
	if err != nil {
		return err
	}
	attempts := 0
	for _, row := range rows {
		if attempts >= 5 {
			break
		}
		id := dispatchText(row.Get("request_uuid"))
		retry := w.retries[id]
		if id == "" || retry.blocked(w.now()) {
			continue
		}
		attempts++
		if err := w.attempt(ctx, b, endpoint, id, row); err != nil {
			return err
		}
	}
	return nil
}

func (w supportDelivery) attempt(ctx context.Context, b *backend, endpoint, id string, row jsvalue.Value) error {
	var raw sql.NullString
	e := b.db.QueryRowContext(ctx, "SELECT payload_json FROM sync_outbox WHERE event_uuid='work-request-' || ? LIMIT 1", id).Scan(&raw)
	if e != nil && !errors.Is(e, sql.ErrNoRows) {
		return e
	}
	if raw.String == "" {
		w.retry(id)
		if w.retries[id].count < 5 {
			return nil
		}
		if err := w.reject(ctx, b, id, jsvalue.Str("missing_outbox_payload"), jsvalue.Str("Matching WORK_REQUEST_SUBMITTED payload was not found locally")); err != nil {
			return err
		}
		delete(w.retries, id)
		return nil
	}
	payload, parseErr := jsvalue.Parse([]byte(raw.String))
	// Never include a parser's input excerpt in the user-visible message.
	if parseErr != nil || payload.Kind != jsvalue.Object || payload.Get("status_secret").Kind != jsvalue.Undefined {
		if err := w.reject(ctx, b, id, jsvalue.Str("invalid_local_payload"), jsvalue.Str("Invalid local support payload")); err != nil {
			return err
		}
		delete(w.retries, id)
		return nil
	}
	for _, key := range []string{"gateway_device_eui", "status_secret_hash", "contact_email"} {
		payload.Set(jsvalue.Property(key, commandFirst(payload.Get(key), row.Get(key))))
	}
	body, err := jsvalue.Stringify(payload)
	if err != nil {
		return err
	}
	code, reply, err := syncJSONExchange(ctx, w.transport, http.MethodPost, endpoint, "", body, false)
	cause := ""
	if err != nil {
		cause = syncTransportErrorText(err)
	} else if err = w.response(ctx, b, id, code, reply); err != nil {
		cause = "answer not stored"
	}
	if err != nil {
		w.retry(id)
		// 0.9 warns, after storeRetry, when its request or its status write
		// throws. An HTTP answer that asks for a retry is silent. The text of
		// the error is not logged: it can hold the address or the answer.
		if !errors.Is(err, errSupportRetry) {
			log.Printf("Support delivery failed for %s: %s", id, cause)
		}
		return nil
	}
	delete(w.retries, id)
	return nil
}

func (w supportDelivery) retry(id string) {
	w.retries[id] = supportRetry{count: w.retries[id].count + 1, lastAttempt: w.now()}
}

func (w supportDelivery) update(ctx context.Context, b *backend, stmt string, args ...any) error {
	b.writes.RLock()
	defer b.writes.RUnlock()
	_, err := b.db.ExecContext(ctx, stmt, args...)
	return err
}

func (w supportDelivery) reject(ctx context.Context, b *backend, id string, reason, human jsvalue.Value) error {
	return w.update(ctx, b, `UPDATE improvement_requests SET local_status='REJECTED',cloud_status='REJECTED',
cloud_reason=?,cloud_human_message=?,updated_at=? WHERE request_uuid=?`,
		supportBounded(reason, 240).MustString(), rainTextArg(supportBounded(human, 1000).MustString()), w.now().UTC().Format(time.DateTime), id)
}

var errSupportRetry = errors.New("retry support delivery")

func (w supportDelivery) response(ctx context.Context, b *backend, id string, code int, body jsvalue.Value) (err error) {
	defer jsvalue.CatchConversion(&err)
	get := body.Get
	result := jsvalue.Lower(dispatchText(commandFirst(get("result"), get("status"))))
	human := commandFirst(get("human_message"), get("humanMessage"))
	switch {
	case (code == 200 || code == 202) && (result == "accepted" || result == "duplicate"):
		status := "SUBMITTED"
		if result == "duplicate" {
			status = "DUPLICATE"
		}
		// A WORK_REQUEST_STATUS command can arrive while the POST is in flight.
		return w.update(ctx, b, `UPDATE improvement_requests SET local_status='SUBMITTED',cloud_status=?,updated_at=?
WHERE request_uuid=? AND (cloud_status IS NULL OR cloud_status IN ('SUBMITTED','DUPLICATE'))`, status, w.now().UTC().Format(time.DateTime), id)
	case code == 429 || result == "rate_limited" || get("retryable").Bool:
		return errSupportRetry
	case result == "quarantined" || result == "invalid":
		return w.reject(ctx, b, id, commandFirst(get("reason"), jsvalue.Str(result)), human)
	case code >= 500 || code == 0 || code == 404 || code == 401 || code == 403 || code >= 300 && code < 400:
		return errSupportRetry
	default:
		return w.reject(ctx, b, id, jsvalue.Str("http_"+strconv.Itoa(code)), commandFirst(human, get("error"), get("detail")))
	}
}
