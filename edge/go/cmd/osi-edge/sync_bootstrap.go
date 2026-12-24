package main

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"os"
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

// Explicit offline invocation on a preconfigured installation only. It takes
// no delivery lease and leaves an outbox follow-up to the outbox. It shares
// the bootstrap generation with the timer: the newer run fences the older.
func (b *backend) runSyncBootstrap(ctx context.Context, tr http.RoundTripper, clock func() time.Time, prior jsvalue.Value) (result outboxResult, err error) {
	if tr == nil || prior.Get("gatewayMigrationPaused").Truthy() || prior.Get("gatewayMigrationInProgress").Truthy() || prior.Get("gatewayMigrationPendingBootstrap").Truthy() {
		return result, nil
	}
	return b.bootstrapCycle(ctx, tr, clock, prior, b.fences.start("sync-bootstrap"), readRefreshTarget)
}

// runTimerBootstrap is Build Cloud Bootstrap on its timer, without the
// delivery lease: a linked target first (an unlinked gateway writes
// nothing), then the stable identity and the gateway migration preflight,
// then the snapshot for the current peer. A paused or pending migration is
// retried here; only a successful bootstrap clears it.
func (b *backend) runTimerBootstrap(ctx context.Context, tr http.RoundTripper, clock func() time.Time, prior jsvalue.Value) (result outboxResult, err error) {
	if tr == nil {
		return result, nil
	}
	fence := b.fences.start("sync-bootstrap")
	linked, err := bootstrapLinked(ctx, b.db)
	if err != nil {
		return result, errors.New("bootstrap target lookup failed")
	}
	if !linked {
		return result, nil
	}
	prep, err := b.gatewayPreflight(ctx, prior, "bootstrap")
	if err != nil {
		var blocked *accountChangeError
		if errors.As(err, &blocked) {
			// The preflight put its gateway-identity lastError in the state.
			result.patch = prep.state
			return result, nil
		}
		result.patch = overlayPatch(prep.state, bootstrapFailure(clock(), 503, "Gateway migration failed"))
		return result, errors.New("bootstrap gateway migration failed")
	}
	result, err = b.bootstrapCycle(ctx, tr, clock, prep.state, fence, readBootstrapTarget)
	result.patch = overlayPatch(prep.state, result.patch)
	return result, err
}

// overlayPatch is the state after setSyncState(base) then setSyncState(patch).
func overlayPatch(base, patch jsvalue.Value) jsvalue.Value {
	if base.Kind != jsvalue.Object {
		return patch
	}
	out := jsvalue.Obj(append([]jsvalue.Field(nil), base.Fields...)...)
	if patch.Kind == jsvalue.Object {
		for _, field := range patch.Fields {
			out.Set(field)
		}
	}
	return out
}

// bootstrapLinked is getCloudSyncTarget with the link row: the newest linked
// server account and a linked cloud row for the same server. It reads no
// identity, so it holds for a gateway whose EUI has rolled over.
func bootstrapLinked(ctx context.Context, db farmReadQueries) (bool, error) {
	var account, link sql.NullString
	err := db.QueryRowContext(ctx, `SELECT (SELECT server_url FROM users WHERE server_url IS NOT NULL AND server_url<>''
 ORDER BY server_linked_at DESC,id DESC LIMIT 1),(SELECT server_url FROM sync_link_state WHERE peer_node='cloud' AND linked=1)`).Scan(&account, &link)
	if err != nil {
		return false, err
	}
	clean := func(s string) string { return strings.TrimSuffix(jsvalue.Trim(s), "/") }
	return account.Valid && link.Valid && clean(account.String) != "" && clean(account.String) == clean(link.String), nil
}

// readBootstrapTarget is the refresh target for bootstrap: the link row may
// still name the gateway's previous EUI, recorded in the installation
// history, while the installation and the stable identity name the current
// one. Everything else must agree exactly; the peer carries the current EUI.
// Such a target is marked rollover: Build Cloud Bootstrap captures that
// complete old link context and sends, but acceptPeerCapabilities finds its
// gateway differs from the installation's (identityMatches), so Mark
// Bootstrap Synced refuses even a successful answer as stale. Only a relink
// through the account link path ends it; the other cloud jobs keep the
// exact link (readOutboxPeer) meanwhile.
func readBootstrapTarget(ctx context.Context, db farmReadQueries) (refreshTarget, error) {
	var rollover bool
	target, err := readTarget(ctx, db, true, func(ctx context.Context, db farmReadQueries) (outboxPeer, error) {
		p, prior, err := readCloudPeer(ctx, db)
		rollover = prior
		return p, err
	})
	if target.peer.server != "" {
		target.rollover = rollover
	}
	return target, err
}

// bootstrapCycle builds, sends and marks one bootstrap for the peer that
// read returns, read again before the request and inside the mark
// transaction.
func (b *backend) bootstrapCycle(ctx context.Context, tr http.RoundTripper, clock func() time.Time, prior jsvalue.Value, fence jobFence, read func(context.Context, farmReadQueries) (refreshTarget, error)) (result outboxResult, err error) {
	now := clock()
	var target refreshTarget
	var request peerRequest
	var data []byte
	err = b.beginBootstrapRequest(ctx, fence, now, read, &target, &request)
	if err == nil && target.peer.server != "" {
		err = b.db.withReadSnapshot(ctx, func(db farmReadQueries) error {
			current, e := read(ctx, db)
			if e != nil || current != target {
				return e
			}
			data, e = bootstrapSnapshot(ctx, db, target.peer, request.guarded, now)
			return e
		})
	}
	if err != nil {
		result.patch = bootstrapFailure(clock(), -1, "Bootstrap build failed")
		return result, errors.New("bootstrap snapshot failed")
	}
	if len(data) == 0 {
		return result, nil
	}
	// Building a large history can outlive a newer bootstrap or an account
	// change.
	current, err := read(ctx, b.db)
	if err != nil {
		return result, errors.New("bootstrap peer lookup failed")
	}
	if !fence.current() || current != target {
		return result, nil
	}
	endpoint := strings.TrimSuffix(jsvalue.Trim(target.url), "/") + "/api/v1/sync/edge/bootstrap"
	if request.guarded {
		endpoint += "/conditional-irrigation-v1"
	}
	code, payload := postSyncJSON(ctx, tr, endpoint, target.peer.token, data, false)
	b.writes.RLock()
	defer b.writes.RUnlock()
	d := &b.outboxDelivery
	d.mu.Lock()
	defer d.mu.Unlock()
	stamp := clock()
	stale := func() jsvalue.Value { return bootstrapFailure(stamp, 409, "Bootstrap response context is stale") }
	if !fence.current() {
		result.patch = stale()
		return result, nil
	}
	success := payload.Get("success")
	accepted := code >= 200 && code < 300 && payload.Kind == jsvalue.Object && success.Kind == jsvalue.Boolean && success.Bool
	// The capability answer commits first, on its own. Cursor and optional
	// rotation form one unit. No installation or outbox row is rewritten.
	if accepted {
		ok, e := b.acceptPeerRequest(ctx, request, payload, stamp)
		if e != nil || !ok {
			result.patch = stale()
			return result, e
		}
	} else {
		b.invalidatePeerRequest(ctx, request, code, stamp)
	}
	err = b.db.withImmediateTx(ctx, func(tx *farmConn) error {
		current, e := read(ctx, tx)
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
		// acceptPeerCapabilities: the captured link context names another
		// gateway than the installation. No cursor, token or migration
		// change; the migration stays pending and paused.
		if target.rollover {
			result.patch = stale()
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
		return result, nil
	}
	iso := jsvalue.Str(jsdate.ISOString(stamp))
	result.patch = jsvalue.Obj(jsvalue.Property("lastBootstrapSuccessAt", iso), jsvalue.Property("updatedAt", iso), jsvalue.Property("gatewayMigrationInProgress", jsvalue.Bool(false)))
	bootstrapMigrationDone(&result.patch, prior, payload.Get("gatewayMigration"), iso)
	if source := prior.Get("lastError").Get("source"); source.Kind == jsvalue.String && (source.MustString() == "bootstrap" || source.MustString() == "gateway-identity") {
		result.patch.Set(jsvalue.Property("lastError", jsvalue.Nil()))
	}
	return result, nil
}

// beginBootstrapRequest reads the target and captures the request before the
// snapshot. An empty target, or a newer run or account change, captures
// nothing.
func (b *backend) beginBootstrapRequest(ctx context.Context, fence jobFence, at time.Time, read func(context.Context, farmReadQueries) (refreshTarget, error), target *refreshTarget, request *peerRequest) error {
	b.writes.RLock()
	defer b.writes.RUnlock()
	return b.db.withImmediateTx(ctx, func(tx *farmConn) (err error) {
		defer jsvalue.CatchConversion(&err)
		found, err := read(ctx, tx)
		if err != nil || found.peer.server == "" || !fence.current() {
			return err
		}
		*request, err = capturePeerRequest(ctx, tx, jsdate.ISOString(at))
		if err == nil {
			*target = found
		}
		return err
	})
}

// bootstrapMigrationDone is Mark Bootstrap Synced's migration patch: a
// bootstrap the cloud accepted ends a migrated or pending gateway migration.
func bootstrapMigrationDone(patch *jsvalue.Value, prior, m, at jsvalue.Value) {
	if m.Kind != jsvalue.Object {
		m = jsvalue.Obj()
	}
	if !m.Get("migrated").Truthy() && !prior.Get("gatewayMigrationPendingBootstrap").Truthy() {
		return
	}
	p := jsvalue.Property
	from := m.Get("previousGatewayDeviceEuis")
	if from.Kind != jsvalue.Array || len(from.List) == 0 {
		from = prior.Get("gatewayMigrationPreviousGatewayDeviceEuis")
		if from.Kind != jsvalue.Array {
			from = jsvalue.Arr()
		}
	}
	// String(a || b || c || '').trim().toUpperCase() || null
	to := jsvalue.Nil()
	for _, v := range []jsvalue.Value{m.Get("currentGatewayDeviceEui"), prior.Get("gatewayMigrationLastTo"), jsvalue.Str(os.Getenv("DEVICE_EUI"))} {
		if v.Truthy() {
			text, err := v.CoerceString()
			if s := jsvalue.Upper(jsvalue.Trim(text)); err == nil && s != "" {
				to = jsvalue.Str(s)
			}
			break
		}
	}
	patch.Set(p("gatewayMigrationPendingBootstrap", jsvalue.Bool(false)))
	patch.Set(p("gatewayMigrationPaused", jsvalue.Bool(false)))
	patch.Set(p("gatewayMigrationPreviousGatewayDeviceEuis", jsvalue.Arr()))
	patch.Set(p("gatewayMigrationLastTo", to))
	patch.Set(p("gatewayMigrationLastResult", jsvalue.Obj(p("status", jsvalue.Str("bootstrapped")), p("at", at),
		p("reason", jsvalue.Str("canonical_gateway_changed")), p("from", from), p("to", to))))
}
