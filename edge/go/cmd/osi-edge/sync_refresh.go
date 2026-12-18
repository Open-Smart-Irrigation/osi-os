package main

import (
	"context"
	"database/sql"
	"encoding/base64"
	"errors"
	"math"
	"net/http"
	"strings"
	"time"

	"osi-edge/internal/jsdate"
	"osi-edge/internal/jsvalue"
)

// These unsigned timestamps are scheduling hints only.
func refreshClaimMillis(token, key string) float64 {
	_, tail, ok := strings.Cut(token, ".")
	if !ok {
		return 0
	}
	segment, _, _ := strings.Cut(tail, ".")
	segment = strings.NewReplacer("-", "+", "_", "/").Replace(strings.TrimRight(segment, "="))
	raw, err := base64.RawStdEncoding.DecodeString(segment)
	if err != nil {
		return 0
	}
	obj, err := jsvalue.Parse(raw)
	if err != nil {
		return 0
	}
	n, err := obj.Get(key).CoerceNumber()
	if err != nil || !(n > 0) || math.IsInf(n*1000, 0) {
		return 0
	}
	return n * 1000
}

func refreshDue(token string, expiry float64, now time.Time) bool {
	if expiry == 0 {
		return true
	}
	window := float64((84 * time.Hour).Milliseconds())
	if issued := refreshClaimMillis(token, "iat"); issued > 0 && expiry > issued {
		window = (expiry - issued) / 2
	}
	return expiry-float64(now.UnixMilli()) <= window
}

type refreshTarget struct {
	peer                                           outboxPeer
	id                                             int64
	url, stored, linkedAt, uuid, cloudID, authMode string
	expiry                                         float64
	// rollover: bootstrap only, the link row names a previous EUI.
	rollover bool
}

// Require the server account to agree with the active outbox peer. Keep
// the raw URL and token for the compare-and-set, even with a trailing slash.
func readRefreshTarget(ctx context.Context, db farmReadQueries) (refreshTarget, error) {
	return readTarget(ctx, db, false, readOutboxPeer)
}

func readTarget(ctx context.Context, db farmReadQueries, bootstrap bool, readPeer func(context.Context, farmReadQueries) (outboxPeer, error)) (refreshTarget, error) {
	var r refreshTarget
	peer, err := readPeer(ctx, db)
	if err != nil || peer.token == "" {
		return r, err
	}
	err = db.QueryRowContext(ctx, `SELECT id,auth_mode,server_url,coalesce(server_sync_token,''),coalesce(server_linked_at,''),coalesce(user_uuid,''),coalesce(cloud_user_id,''),cast(coalesce(server_sync_token_expires_at,0) AS REAL)
 FROM users WHERE (? OR auth_mode='server') AND server_url IS NOT NULL AND server_url<>'' ORDER BY server_linked_at DESC,id DESC LIMIT 1`, bootstrap).Scan(&r.id, &r.authMode, &r.url, &r.stored, &r.linkedAt, &r.uuid, &r.cloudID, &r.expiry)
	if errors.Is(err, sql.ErrNoRows) {
		return refreshTarget{}, nil
	}
	if err != nil {
		return refreshTarget{}, err
	}
	clean := func(url string) string { return strings.TrimSuffix(jsvalue.Trim(url), "/") }
	if clean(r.url) != clean(peer.server) || jsvalue.Trim(r.stored) != peer.token || (r.cloudID != "" && r.cloudID != peer.user) {
		return refreshTarget{}, nil
	}
	r.peer = peer
	return r, nil
}

const refreshSource = "sync-token-refresh"

func refreshError(at time.Time, message string, code int) jsvalue.Value {
	status := jsvalue.Nil()
	if code != 0 {
		status = jsvalue.Num(float64(code))
	}
	return jsvalue.Obj(jsvalue.Property("lastError", jsvalue.Obj(
		jsvalue.Property("at", jsvalue.Str(jsdate.ISOString(at))),
		jsvalue.Property("source", jsvalue.Str(refreshSource)),
		jsvalue.Property("message", jsvalue.Str(message)),
		jsvalue.Property("statusCode", status))))
}

// Explicit invocation only. As with delivery the caller owns the state
// patch. Never put the response body or a database error into that patch.
func (b *backend) runSyncTokenRefresh(ctx context.Context, tr http.RoundTripper, clock func() time.Time, prior jsvalue.Value) (result outboxResult, err error) {
	if tr == nil {
		return result, nil
	}
	now := clock()
	d := &b.outboxDelivery
	gen := d.claim(now, false)
	if gen == 0 {
		return result, nil
	}
	defer d.release(gen, &result)
	result.patch, err = b.refreshUnderLease(ctx, tr, clock, prior, now, gen)
	return result, err
}

func (b *backend) refreshUnderLease(ctx context.Context, tr http.RoundTripper, clock func() time.Time, prior jsvalue.Value, now time.Time, gen uint64) (jsvalue.Value, error) {
	var none jsvalue.Value
	d := &b.outboxDelivery
	var target refreshTarget
	err := b.db.withReadSnapshot(ctx, func(db farmReadQueries) error {
		var readErr error
		target, readErr = readRefreshTarget(ctx, db)
		return readErr
	})
	if err != nil {
		return refreshError(clock(), "Sync token refresh build failed", 0), errors.New("sync refresh lookup failed")
	}
	if target.peer.token == "" || !refreshDue(target.peer.token, target.expiry, now) {
		return none, nil
	}
	d.mu.Lock()
	active := d.generation == gen
	d.mu.Unlock()
	if !active || diagnosticRestartPending() {
		return none, nil
	}
	url := strings.TrimSuffix(jsvalue.Trim(target.url), "/") + "/auth/refresh-sync"
	code, body := postSyncJSON(ctx, tr, url, target.peer.token, []byte("{}"), false)
	b.writes.RLock()
	defer b.writes.RUnlock()
	d.mu.Lock()
	defer d.mu.Unlock()
	if gen != d.generation {
		return none, nil
	}
	var patch jsvalue.Value
	err = b.db.withImmediateTx(ctx, func(tx *farmConn) error {
		current, err := readRefreshTarget(ctx, tx)
		if err != nil || current != target {
			return err
		}
		if code != 0 && (code < 200 || code >= 300) {
			patch = refreshError(clock(), "Sync token refresh failed", code)
			return nil
		}
		value := body.Get("token")
		if !value.Truthy() {
			value = body.Get("syncToken")
		}
		var token string
		if value.Kind == jsvalue.String {
			token = jsvalue.Trim(value.MustString())
		}
		if code == 0 || token == "" || strings.ContainsAny(token, "\r\n") {
			patch = refreshError(clock(), "Sync token refresh returned no token", 0)
			return nil
		}

		if err := storeSyncRotation(ctx, tx, target, token, body.Get("syncTokenExpiresAt")); err != nil {
			return err
		}
		stamp := jsvalue.Str(jsdate.ISOString(clock()))
		patch = jsvalue.Obj(jsvalue.Property("lastSyncTokenRefreshAt", stamp), jsvalue.Property("updatedAt", stamp))
		if source := prior.Get("lastError").Get("source"); source.Kind == jsvalue.String && source.MustString() == refreshSource {
			patch.Fields = append(patch.Fields, jsvalue.Property("lastError", jsvalue.Nil()))
		}
		return nil
	})
	if err != nil {
		return refreshError(clock(), "Sync token refresh store failed", 0), errors.New("sync refresh persistence failed")
	}
	return patch, nil
}

func storeSyncRotation(ctx context.Context, tx *farmConn, target refreshTarget, token string, expiryValue jsvalue.Value) error {
	expiry, err := expiryValue.CoerceNumber()
	if err != nil || expiry == 0 || math.IsNaN(expiry) || math.IsInf(expiry, 0) {
		expiry = refreshClaimMillis(token, "exp")
	}
	var expires any
	if expiry != 0 {
		expires = expiry
	}
	result, err := tx.ExecContext(ctx, `UPDATE users SET server_sync_token=?,server_sync_token_expires_at=?
 WHERE id=? AND auth_mode=? AND server_url=? AND server_sync_token=?`, token, expires, target.id, target.authMode, target.url, target.stored)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil || n != 1 {
		return errors.New("refresh update did not match account")
	}
	return nil
}
