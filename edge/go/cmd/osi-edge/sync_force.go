package main

import (
	"bytes"
	"cmp"
	"context"
	"database/sql"
	"errors"
	"log"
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

// forceAdapter is Run Force Sync (sync-force-build) for POST
// /api/sync/force and for a cloud FORCE_EDGE_SYNC. wireCloud installs it
// with the shared gated cloud transport; a disposable backend has none.
type forceAdapter struct {
	// mu admits one run at a time: a second manual request answers 409, a
	// second internal run is skipped and logged.
	mu sync.Mutex
	// state is sync_state for a backend without cloudJobs (tests only).
	state     jsvalue.Value
	transport http.RoundTripper
	// record, when set, receives the queued commands in cloud order instead
	// of the dispatcher (tests only).
	record func(jsvalue.Value)
	// life bounds the work after the response: the queued commands and an
	// internal run. runActive sets the process context.
	life context.Context
	// internal counts the internal runs in flight.
	internal sync.WaitGroup
}

// locked runs a run under mu, which the caller has taken with TryLock,
// and releases it on every exit, a panic included.
func (f *forceAdapter) locked(run func() (*forceCycle, *forceRefusal)) (*forceCycle, *forceRefusal) {
	defer f.mu.Unlock()
	return run()
}

func (f *forceAdapter) lifetime() context.Context {
	if f.life != nil {
		return f.life
	}
	return context.Background()
}

// The account adapter is built complete, so its pointer is the whole
// account condition; the handlers still refuse an adapter without io, now
// or a transport.
func (b *backend) forceEnabled() bool {
	return b.accountChanges != nil && b.forceSync != nil
}

type forceCycle struct {
	*backend
	ctx        context.Context
	generation uint64
	// fence and epoch are the account generation and the sync_state epoch
	// at the start of the run; the queued commands and the state patch
	// need both unchanged.
	fence    jobFence
	epoch    uint64
	forcedAt time.Time
	status   int
	caller   refreshTarget
	peer     outboxPeer
	capture  accountPeer
	nonce    string
	guarded  bool
	forcePreparation
	refresh, bootstrap, outbox, pending, lastError jsvalue.Value
	// queue holds the merged commands in cloud order, sources the raw
	// cloud objects the bound validator reads.
	queue, sources []jsvalue.Value
}

// forceRefusal is a run that stopped before its summary: the manual route
// answers it, an internal run logs it.
type forceRefusal struct {
	status int
	text   string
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
	if !b.forceEnabled() || b.forceSync.transport == nil || b.accountChanges.io == nil || b.accountChanges.now == nil {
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
		} else {
			// Legacy: verifyBearer throws before Run Force Sync's try, so
			// sync-force-auth-http-catch hands the error to Auth Error
			// Response (auth-catch-http500), which answers its status with
			// one fixed message.
			message(w, failure.Status, "Authentication request failed")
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
	// The run follows the request: a client that disconnects cancels it
	// (known difference; 0.9 finishes the run).
	x, refused := f.locked(func() (*forceCycle, *forceRefusal) { return b.runForce(ctx, session.UserID, jobFence{}) })
	if refused != nil {
		reject(refused.status, refused.text)
		return
	}
	// The summary ends the response before the queued commands run, as
	// sync-force-response answers before output 2: an exact Content-Length
	// and a flush, so the client has the whole body while this handler
	// still waits for the dispatcher.
	respondComplete(w, x.status, x.summary()...)
	if flusher, ok := w.(http.Flusher); ok {
		flusher.Flush()
	}
	// After the response, as Run Force Sync's second output. The commands
	// no longer depend on the request. A panic is logged here: the
	// response is complete and must not get a second one.
	defer func() {
		if p := recover(); p != nil {
			log.Printf("manual sync dispatch: %v", p)
		}
	}()
	b.dispatchForced(x)
}

// runForce is Run Force Sync after its authentication: one claim of the
// outbox lease, the caller's linked account, the migration preflight, then
// refresh, bootstrap, outbox and the pending-command poll. The caller holds
// forceSync.mu. A run that reaches the poll returns its summary and queue.
// An internal run passes the fence of the poll that delivered its command:
// the run belongs to that account, and an account change since refuses it.
func (b *backend) runForce(ctx context.Context, userID float64, origin jobFence) (*forceCycle, *forceRefusal) {
	p := jsvalue.Property
	refuse := func(status int, text string) (*forceCycle, *forceRefusal) {
		return nil, &forceRefusal{status, text}
	}
	f := b.forceSync
	now := b.accountChanges.now()
	fence := b.fences.start("sync-force")
	if origin.f != nil {
		fence.account = origin.account
	}
	if !fence.accountCurrent() {
		return refuse(409, "Peer capture context is stale")
	}
	x := &forceCycle{backend: b, ctx: ctx, forcedAt: now, fence: fence, generation: b.outboxDelivery.claim(now, false)}
	if x.generation == 0 {
		return refuse(409, "Sync already in progress")
	}
	defer b.outboxDelivery.release(x.generation, nil)
	err := b.db.QueryRowContext(ctx, `SELECT id,server_url,coalesce(server_sync_token,'') FROM users WHERE id=? AND auth_mode='server' AND server_url IS NOT NULL AND server_url<>''`, userID).Scan(&x.caller.id, &x.caller.url, &x.caller.stored)
	if errors.Is(err, sql.ErrNoRows) {
		return refuse(400, "No linked OSI Server account found for manual sync")
	}
	if err != nil {
		return refuse(500, "Account lookup failed")
	}
	prior := f.state
	if j := b.cloudJobs; j != nil {
		prior, x.epoch = j.begin()
	}
	x.forcePreparation, err = b.forcePreflight(ctx, prior)
	defer x.saveState(prior)
	if err != nil {
		var guard *accountChangeError
		if errors.As(err, &guard) {
			return refuse(guard.status, guard.text)
		}
		return refuse(500, "Gateway migration failed")
	}
	x.peer = outboxPeer{server: strings.TrimSuffix(jsvalue.Trim(x.caller.url), "/"), token: jsvalue.Trim(cmp.Or(x.caller.stored, os.Getenv("CLOUD_SYNC_TOKEN"), os.Getenv("SYNC_TOKEN"))), gateway: x.identity.Get("currentEui").MustString(), installation: x.installation}
	if x.peer.server == "" || x.peer.token == "" {
		return refuse(400, "Missing OSI Server sync configuration")
	}
	if err = x.transaction(x.beginPeer); err != nil {
		if errors.Is(err, errForceStale) {
			return refuse(409, "Peer capture context is stale")
		}
		return refuse(500, "Peer capture failed")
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
		return refuse(500, "Bootstrap build failed")
	}
	stop = stop || x.state.Get("gatewayMigrationPendingBootstrap").Truthy()
	if err = x.deliver(stop); errors.Is(err, errForceStale) {
		x.fail(&x.outbox, "outbox", "Outbox response context is stale", 409)
		stop = true
	} else if err != nil {
		return refuse(500, "Outbox lookup failed")
	}
	if !stop {
		x.poll()
	}
	x.status = 200
	if x.lastError.Truthy() {
		x.status = 207
	} else {
		x.state.Set(p("lastError", jsvalue.Nil()))
	}
	x.state.Set(p("updatedAt", x.stamp()))
	return x, nil
}

func (x *forceCycle) summary() []jsvalue.Field {
	p := jsvalue.Property
	return []jsvalue.Field{p("success", jsvalue.Bool(x.status == 200)), p("forcedAt", jsvalue.Str(jsdate.ISOString(x.forcedAt))), p("gatewayIdentity", x.identity), p("refresh", x.refresh), p("bootstrap", x.bootstrap), p("outbox", x.outbox), p("pendingCommands", x.pending), p("lastError", x.lastError)}
}

// saveState is setSyncState for the run. With the cloud timers it merges
// only the keys the run changed, in the epoch the run began, so it never
// restores a value another job wrote meanwhile and a relink drops it.
func (x *forceCycle) saveState(prior jsvalue.Value) {
	j := x.cloudJobs
	if j == nil {
		x.forceSync.state = x.state
		return
	}
	patch := jsvalue.Obj()
	for _, field := range x.state.Fields {
		before := prior.Get(jsvalue.Value{Kind: jsvalue.String, Text: field.Key}.MustString())
		if before.Kind != jsvalue.Undefined {
			was, e1 := jsvalue.Stringify(before)
			now, e2 := jsvalue.Stringify(field.Value)
			if e1 == nil && e2 == nil && bytes.Equal(was, now) {
				continue
			}
		}
		patch.Set(field)
	}
	j.mergeAt(x.epoch, patch)
}

// dispatchForced is Run Force Sync's second output, Reject Indefinite Open
// and the rest of the pending-command chain: the queued commands go to the
// item 5 dispatcher as one verified poll, after the response. The caller
// must still be the verified poll peer (the same user row, server,
// gateway and installation) with no account change since the run began
// (fence and sync_state epoch). Otherwise the commands stay leased in the
// cloud and the timer poll delivers them once the lease ends.
func (b *backend) dispatchForced(x *forceCycle) {
	f := b.forceSync
	if len(x.queue) == 0 {
		return
	}
	if f.record != nil {
		for _, cmd := range x.queue {
			f.record(cmd)
		}
		return
	}
	ctx := f.lifetime()
	b.writes.RLock()
	target, err := readRefreshTarget(ctx, b.db)
	b.writes.RUnlock()
	if err != nil || target.peer.token == "" || target.id != x.caller.id || target.url != x.caller.url ||
		target.peer.gateway != x.peer.gateway || target.peer.installation != x.peer.installation ||
		!x.fence.accountCurrent() || (b.cloudJobs != nil && !b.cloudJobs.inEpoch(x.epoch)) {
		log.Printf("manual sync: account changed, %d queued command(s) left pending", len(x.queue))
		return
	}
	var clock func() time.Time
	if j := b.cloudJobs; j != nil && j.clock != nil {
		clock = j.clock
	} else {
		clock = b.accountChanges.now
	}
	poll := commandPollResult{peer: dispatchPeerOf(target), normal: x.queue, sources: x.sources, fence: x.fence}
	if err := b.dispatchPolled(ctx, poll, clock); err != nil {
		log.Printf("manual sync: %v", err)
	}
}

// startInternalForce is cs-reg-cloud-fn's second output for FORCE_EDGE_SYNC
// (:59-66 at de8abaa0): Run Force Sync without the request's bearer and
// admin checks, for cloudUserId used as a local users.id (:608-613, :729),
// in its own goroutine. The caller starts it only after the answer's
// ledger row is committed. A run already in progress, a busy outbox lease
// or a refusal is logged, as 0.9 only warns.
func (b *backend) startInternalForce(userID float64, origin jobFence) {
	f := b.forceSync
	if !b.forceEnabled() || b.forceSync.transport == nil || b.accountChanges.io == nil || b.accountChanges.now == nil {
		log.Print("internal force sync: no manual sync on this backend")
		return
	}
	f.internal.Add(1)
	go func() {
		defer f.internal.Done()
		defer func() {
			if p := recover(); p != nil {
				log.Printf("internal force sync: %v", p)
			}
		}()
		if !f.mu.TryLock() {
			log.Print("internal force sync skipped: sync already in progress")
			return
		}
		x, refused := f.locked(func() (*forceCycle, *forceRefusal) { return b.runForce(f.lifetime(), userID, origin) })
		if refused != nil {
			log.Printf("internal force sync: %d %s", refused.status, refused.text)
			return
		}
		b.dispatchForced(x)
	}()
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
