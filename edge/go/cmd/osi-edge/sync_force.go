package main

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"math"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"osi-edge/internal/auth"
	"osi-edge/internal/httpbody"
	"osi-edge/internal/jsdate"
	"osi-edge/internal/jsvalue"
)

const forcePath = "/api/sync/force"

var forceRoutes = []route{{method: "POST", segments: split(forcePath), handler: (*backend).manualSync,
	catch: func(w http.ResponseWriter, _ *jsvalue.JSError) {
		respond(w, 500, jsvalue.Property("error", jsvalue.Str("Invalid sync data")))
	},
}}

// No production adapter or internal FORCE_EDGE_SYNC entry. The recorder
// receives normalized commands in cloud order, after the HTTP response.
type forceAdapter struct {
	mu        sync.Mutex
	state     jsvalue.Value
	transport http.RoundTripper
	record    func(jsvalue.Value)
}

// The account adapter is built complete, so its pointer is the whole
// account condition; forcePreflight still refuses one without io or now.
func (b *backend) forceEnabled() bool {
	return b.accountChanges != nil && b.forceSync != nil && b.forceSync.transport != nil && b.forceSync.record != nil
}

type forceCycle struct {
	*backend
	ctx        context.Context
	generation uint64
	caller     refreshTarget
	peer       outboxPeer
	capture    accountPeer
	nonce      string
	guarded    bool
	forcePreparation
	refresh, bootstrap, outbox, pending, lastError jsvalue.Value
	queue                                          []jsvalue.Value
}

func forceStage(success bool, counts ...string) jsvalue.Value {
	p := jsvalue.Property
	s := jsvalue.Obj(p("attempted", jsvalue.Bool(false)), p("succeeded", jsvalue.Bool(success)), p("statusCode", jsvalue.Nil()), p("error", jsvalue.Nil()))
	for _, k := range counts {
		s.Set(p(k, jsvalue.Num(0)))
	}
	return s
}

func (b *backend) manualSync(w http.ResponseWriter, r *http.Request, _ params, _ httpbody.Body) {
	if !b.forceEnabled() || b.accountChanges.io == nil || b.accountChanges.now == nil {
		http.NotFound(w, r)
		return
	}
	p := jsvalue.Property
	reject := func(status int, text string) { respond(w, status, p("error", jsvalue.Str(text))) }
	ctx := r.Context()
	session, failure := auth.VerifyBearer(r.Header.Get("Authorization"), time.Now().UnixMilli(), recentActuationsSecret)
	if failure != nil {
		if scopedAccess() {
			message(w, failure.Status, failure.Message)
		} else if !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") {
			reject(401, "Missing bearer token")
		} else if failure.SignedPayload != nil {
			reject(401, "Invalid token payload")
		} else if failure.Message == "Invalid token" && strings.Count(r.Header.Get("Authorization"), ".") == 1 {
			reject(401, "Invalid token signature")
		} else {
			reject(failure.Status, failure.Message)
		}
		return
	}
	if scopedAccess() {
		if issue := b.gatewayLocationAdmin(ctx, session); issue != nil {
			message(w, issue.status, issue.message)
			return
		}
	}
	if !(session.UserID > 0) || math.IsInf(session.UserID, 0) {
		reject(401, "Missing linked user context for force sync")
		return
	}
	f := b.forceSync
	if !f.mu.TryLock() {
		reject(409, "Sync already in progress")
		return
	}
	defer f.mu.Unlock()
	now := b.accountChanges.now()
	x := forceCycle{backend: b, ctx: ctx, generation: b.outboxDelivery.claim(now, false)}
	if x.generation == 0 {
		reject(409, "Sync already in progress")
		return
	}
	defer b.outboxDelivery.release(x.generation, nil)
	err := b.db.QueryRowContext(ctx, `SELECT id,server_url,coalesce(server_sync_token,'') FROM users WHERE id=? AND auth_mode='server' AND server_url IS NOT NULL AND server_url<>''`, session.UserID).Scan(&x.caller.id, &x.caller.url, &x.caller.stored)
	if errors.Is(err, sql.ErrNoRows) {
		reject(400, "No linked OSI Server account found for manual sync")
		return
	}
	if err != nil {
		reject(500, "Account lookup failed")
		return
	}
	x.forcePreparation, err = b.forcePreflight(ctx, f.state)
	defer func() { f.state = x.state }()
	if err != nil {
		var guard *accountChangeError
		if errors.As(err, &guard) {
			reject(guard.status, guard.text)
		} else {
			reject(500, "Gateway migration failed")
		}
		return
	}
	x.peer = outboxPeer{server: strings.TrimSuffix(jsvalue.Trim(x.caller.url), "/"), token: jsvalue.Trim(cmp.Or(x.caller.stored, os.Getenv("CLOUD_SYNC_TOKEN"), os.Getenv("SYNC_TOKEN"))), gateway: x.identity.Get("currentEui").MustString(), installation: x.installation}
	if x.peer.server == "" || x.peer.token == "" {
		reject(400, "Missing OSI Server sync configuration")
		return
	}
	if err = x.transaction(x.beginPeer); err != nil {
		if errors.Is(err, errForceStale) {
			reject(409, "Peer capture context is stale")
		} else {
			reject(500, "Peer capture failed")
		}
		return
	}
	x.lastError = jsvalue.Nil()
	x.refresh = forceStage(false)
	x.refresh.Set(p("syncTokenExpiresAt", jsvalue.Nil()))
	x.bootstrap = forceStage(false, "applied", "skipped")
	x.outbox = forceStage(true, "beforeCount", "deliveredCount", "afterCount", "applied", "skipped", "selected", "duplicate", "retryable", "rejected", "protocolErrors", "pendingAfter")
	x.outbox.Set(p("rejectedByCode", jsvalue.Obj()))
	x.pending = forceStage(true, "fetchedCount", "queuedCount")
	x.pending.Set(p("appliesAfterResponse", jsvalue.Bool(false)))
	x.pending.Set(p("applyPhase", jsvalue.Str("NO_PENDING_COMMANDS")))
	stop, err := x.refreshAndBootstrap()
	if err != nil {
		reject(500, "Bootstrap build failed")
		return
	}
	stop = stop || x.state.Get("gatewayMigrationPendingBootstrap").Truthy()
	if err = x.deliver(stop); errors.Is(err, errForceStale) {
		x.fail(&x.outbox, "outbox", "Outbox response context is stale", 409)
		stop = true
	} else if err != nil {
		reject(500, "Outbox lookup failed")
		return
	}
	if !stop {
		x.poll()
	}
	status := 200
	if x.lastError.Truthy() {
		status = 207
	} else {
		x.state.Set(p("lastError", jsvalue.Nil()))
	}
	x.state.Set(p("updatedAt", x.stamp()))
	respond(w, status, p("success", jsvalue.Bool(status == 200)), p("forcedAt", jsvalue.Str(jsdate.ISOString(now))), p("gatewayIdentity", x.identity), p("refresh", x.refresh), p("bootstrap", x.bootstrap), p("outbox", x.outbox), p("pendingCommands", x.pending), p("lastError", x.lastError))
	for _, cmd := range x.queue {
		f.record(cmd)
	}
}

func (x *forceCycle) stamp() jsvalue.Value {
	return jsvalue.Str(jsdate.ISOString(x.accountChanges.now()))
}
func forceCode(code int) jsvalue.Value {
	if code == 0 {
		return jsvalue.Nil()
	}
	return jsvalue.Num(float64(code))
}
func forceAttempt(stage *jsvalue.Value, code int) {
	stage.Set(jsvalue.Property("attempted", jsvalue.Bool(true)))
	stage.Set(jsvalue.Property("statusCode", forceCode(code)))
}

// Cloud error bodies can contain secrets. Keep stage and status, but use
// the flow's fixed fallback messages for transport and peer failures.
func (x *forceCycle) fail(stage *jsvalue.Value, source, text string, code int) {
	p := jsvalue.Property
	if stage != nil {
		stage.Set(p("succeeded", jsvalue.Bool(false)))
		stage.Set(p("error", jsvalue.Str(text)))
	}
	x.lastError = jsvalue.Obj(p("source", jsvalue.Str(source)), p("message", jsvalue.Str(text)), p("statusCode", forceCode(code)))
	x.state.Set(p("lastError", jsvalue.Obj(append(x.lastError.Fields, p("at", x.stamp()))...)))
}

func forceToken(data jsvalue.Value) string {
	v := data.Get("token")
	if v.Kind != jsvalue.String {
		return ""
	}
	token := jsvalue.Trim(v.MustString())
	if strings.ContainsAny(token, "\r\n") {
		return ""
	}
	return token
}

func forceExpiry(data jsvalue.Value, token string) jsvalue.Value {
	n, e := data.Get("syncTokenExpiresAt").CoerceNumber()
	if e != nil || math.IsNaN(n) || math.IsInf(n, 0) || n == 0 {
		n = refreshClaimMillis(token, "exp")
	}
	if n == 0 {
		return jsvalue.Nil()
	}
	return jsvalue.Num(n)
}

func (x *forceCycle) refreshAndBootstrap() (bool, error) {
	p := jsvalue.Property
	tr := x.forceSync.transport
	code, data := postSyncJSON(x.ctx, tr, x.peer.server+"/auth/refresh-sync", x.peer.token, []byte("{}"), false)
	forceAttempt(&x.refresh, code)
	rotated := forceToken(data)
	if code >= 200 && code < 300 && rotated != "" {
		x.peer.token = rotated
		x.refresh.Set(p("succeeded", jsvalue.Bool(true)))
		x.refresh.Set(p("syncTokenExpiresAt", forceExpiry(data, rotated)))
		x.state.Set(p("lastSyncTokenRefreshAt", x.stamp()))
	} else {
		rotated = ""
		x.fail(&x.refresh, "sync-token-refresh", "Sync token refresh failed", code)
	}
	var body []byte
	err := x.db.withReadSnapshot(x.ctx, func(db farmReadQueries) error {
		var e error
		body, e = buildBootstrapSnapshot(x.ctx, db, x.peer, x.guarded, x.accountChanges.now(), true)
		return e
	})
	if err != nil {
		return true, err
	}
	target := x.peer.server + "/api/v1/sync/edge/bootstrap"
	if x.guarded {
		target += "/conditional-irrigation-v1"
	}
	if !x.current() {
		x.fail(&x.bootstrap, "bootstrap", "Bootstrap response context is stale", 409)
		return true, nil
	}
	code, data = postSyncJSON(x.ctx, tr, target, x.peer.token, body, false)
	forceAttempt(&x.bootstrap, code)
	if code < 200 || code >= 300 {
		x.fail(&x.bootstrap, "bootstrap", "Bootstrap sync failed", code)
		return x.invalidate(code), nil
	}
	token := forceToken(data)
	expiry := forceExpiry(data, token)
	if token == "" {
		token = rotated
		if !expiry.Truthy() {
			expiry = x.refresh.Get("syncTokenExpiresAt")
		}
	}
	err = x.transaction(func(tx *farmConn) error { return x.accept(tx, data, token, expiry) })
	if err != nil {
		if errors.Is(err, errForceStale) {
			x.fail(&x.bootstrap, "bootstrap", "Bootstrap response context is stale", 409)
		} else {
			x.fail(&x.bootstrap, "bootstrap", "Bootstrap persistence failed", 0)
		}
		return true, nil
	}
	if token != "" {
		x.peer.token = token
		x.caller.stored = token
	}
	x.bootstrap.Set(p("succeeded", jsvalue.Bool(true)))
	for _, k := range []string{"applied", "skipped"} {
		n, _ := data.Get(k).CoerceNumber()
		if math.IsNaN(n) {
			n = 0
		}
		x.bootstrap.Set(p(k, jsvalue.Num(n)))
	}
	x.completeMigration(data.Get("gatewayMigration"))
	return false, nil
}

func (x *forceCycle) completeMigration(m jsvalue.Value) {
	p := jsvalue.Property
	now := x.stamp()
	x.state.Set(p("lastBootstrapSuccessAt", now))
	x.state.Set(p("gatewayMigrationInProgress", jsvalue.Bool(false)))
	if !m.Get("migrated").Truthy() && !x.state.Get("gatewayMigrationPendingBootstrap").Truthy() {
		return
	}
	from := m.Get("previousGatewayDeviceEuis")
	if len(from.List) == 0 {
		from = x.identity.Get("previousGatewayDeviceEuis")
	}
	to := x.identity.Get("currentEui")
	if dest := m.Get("currentGatewayDeviceEui"); dest.Kind == jsvalue.String && dest.Truthy() {
		to = storedOf(upperTrim(dest.MustString())).orNull()
	}
	x.state.Set(p("gatewayMigrationPendingBootstrap", jsvalue.Bool(false)))
	x.state.Set(p("gatewayMigrationPaused", jsvalue.Bool(false)))
	x.state.Set(p("gatewayMigrationPreviousGatewayDeviceEuis", jsvalue.Arr()))
	x.state.Set(p("gatewayMigrationLastTo", to))
	x.state.Set(p("gatewayMigrationLastResult", jsvalue.Obj(p("status", jsvalue.Str("bootstrapped")), p("at", now), p("reason", jsvalue.Str("canonical_gateway_changed")), p("from", from), p("to", to))))
}
