package main

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"osi-edge/internal/jsdate"
	"osi-edge/internal/jsvalue"
)

func bootstrapFailure(at time.Time, code int, message string) jsvalue.Value {
	status := jsvalue.Nil()
	if code >= 0 {
		status = jsvalue.Num(float64(code))
	}
	return jsvalue.Obj(jsvalue.Property("lastError", jsvalue.Obj(
		jsvalue.Property("at", jsvalue.Str(jsdate.ISOString(at))), jsvalue.Property("source", jsvalue.Str("bootstrap")),
		jsvalue.Property("message", jsvalue.Str(message)), jsvalue.Property("statusCode", status))))
}

// Explicit offline invocation on a preconfigured installation only. As in
// refresh, a waiting delivery is returned to the caller on lease release.
func (b *backend) runSyncBootstrap(ctx context.Context, tr http.RoundTripper, clock func() time.Time, prior jsvalue.Value) (result outboxResult, err error) {
	if tr == nil || prior.Get("gatewayMigrationPaused").Truthy() || prior.Get("gatewayMigrationInProgress").Truthy() || prior.Get("gatewayMigrationPendingBootstrap").Truthy() {
		return result, nil
	}
	d := &b.outboxDelivery
	now := clock()
	gen := d.claim(now, false)
	if gen == 0 {
		return result, nil
	}
	defer d.release(gen, &result)
	var target refreshTarget
	var data []byte
	var guarded bool
	err = b.db.withReadSnapshot(ctx, func(db farmReadQueries) error {
		var e error
		target, e = readRefreshTarget(ctx, db)
		if e != nil || target.peer.server == "" {
			return e
		}
		guarded = d.conditional(target.peer)
		data, e = bootstrapSnapshot(ctx, db, target.peer, guarded, now)
		return e
	})
	if err != nil {
		result.patch = bootstrapFailure(clock(), -1, "Bootstrap build failed")
		return result, errors.New("bootstrap snapshot failed")
	}
	if len(data) == 0 {
		return result, nil
	}
	// Building a large history can outlive the lease or an account change.
	current, err := readRefreshTarget(ctx, b.db)
	if err != nil {
		return result, errors.New("bootstrap peer lookup failed")
	}
	d.mu.Lock()
	active := gen == d.generation
	d.mu.Unlock()
	if !active || current != target {
		return result, nil
	}
	endpoint := strings.TrimSuffix(jsvalue.Trim(target.url), "/") + "/api/v1/sync/edge/bootstrap"
	if guarded {
		endpoint += "/conditional-irrigation-v1"
	}
	code, payload := postSyncJSON(ctx, tr, endpoint, target.peer.token, data, false)
	b.writes.RLock()
	defer b.writes.RUnlock()
	d.mu.Lock()
	defer d.mu.Unlock()
	stamp := clock()
	stale := func() jsvalue.Value { return bootstrapFailure(stamp, 409, "Bootstrap response context is stale") }
	if gen != d.generation {
		result.patch = stale()
		return result, nil
	}
	success := payload.Get("success")
	accepted := code >= 200 && code < 300 && payload.Kind == jsvalue.Object && success.Kind == jsvalue.Boolean && success.Bool
	// Cursor and optional rotation form one unit. No installation, link or
	// outbox row is rewritten by bootstrap.
	err = b.db.withImmediateTx(ctx, func(tx *farmConn) error {
		current, e := readRefreshTarget(ctx, tx)
		if e != nil {
			return e
		}
		if current != target {
			result.patch = stale()
			return nil
		}
		if !accepted {
			message := "Bootstrap sync failed"
			if code == 0 {
				message = "Cloud REST IPv4 request failed"
			}
			result.patch = bootstrapFailure(stamp, code, message)
			return nil
		}
		if _, e = tx.ExecContext(ctx, `INSERT INTO sync_cursor(peer_node,last_full_backfill_at) VALUES('cloud',?)
 ON CONFLICT(peer_node) DO UPDATE SET last_full_backfill_at=excluded.last_full_backfill_at`, jsdate.ISOString(stamp)); e != nil {
			return e
		}
		if value := payload.Get("token"); value.Truthy() {
			if value.Kind != jsvalue.String || strings.ContainsAny(value.MustString(), "\r\n") {
				return errors.New("invalid bootstrap rotation")
			}
			if token := jsvalue.Trim(value.MustString()); token != "" {
				return storeSyncRotation(ctx, tx, target, token, payload.Get("syncTokenExpiresAt"))
			}
		}
		return nil
	})
	if err != nil {
		result.patch = bootstrapFailure(stamp, -1, "Bootstrap mark failed")
		return result, errors.New("bootstrap mark failed")
	}
	if result.patch.Kind != jsvalue.Undefined {
		if guarded && (code == 404 || code == 503) && result.patch.Get("lastError").Get("statusCode").Num == float64(code) {
			d.observed, d.supported = target.peer.contextKey(), false
		}
		return result, nil
	}
	d.observed, d.supported = target.peer.contextKey(), responseConditional(payload)
	iso := jsvalue.Str(jsdate.ISOString(stamp))
	result.patch = jsvalue.Obj(jsvalue.Property("lastBootstrapSuccessAt", iso), jsvalue.Property("updatedAt", iso), jsvalue.Property("gatewayMigrationInProgress", jsvalue.Bool(false)))
	if source := prior.Get("lastError").Get("source"); source.Kind == jsvalue.String && (source.MustString() == "bootstrap" || source.MustString() == "gateway-identity") {
		result.patch.Set(jsvalue.Property("lastError", jsvalue.Nil()))
	}
	return result, nil
}
