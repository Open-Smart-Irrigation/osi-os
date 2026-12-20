package main

import (
	"context"
	"errors"
	"log"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"time"

	"osi-edge/internal/auth"
	"osi-edge/internal/httpbody"
	"osi-edge/internal/jsdate"
	"osi-edge/internal/jsvalue"
)

// runActive supplies both adapters (wireCloud), tests their fakes. There is
// no default client, daemon publisher or filesystem fallback.
type accountLinkIO struct {
	transport    http.RoundTripper
	allowPrivate bool
	preflight    func() error
}

type accountLinkAttempt struct {
	local   string
	id      float64
	body    jsvalue.Value
	target  accountPeer
	nonce   string
	guarded bool
	payload []byte
}

func linkServer(raw string, private bool) (string, string) {
	u, err := url.Parse(jsvalue.Trim(raw))
	if err != nil || u.Scheme == "" {
		return "", "serverUrl must be a valid URL"
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return "", "serverUrl must use http or https"
	}
	host := jsvalue.Lower(u.Hostname())
	if host == "" {
		return "", "serverUrl must be a valid URL"
	}
	if !private {
		if u.Scheme != "https" {
			return "", "serverUrl must use https"
		}
		ip, _ := netip.ParseAddr(host)
		if host == "localhost" || strings.HasSuffix(host, ".localhost") || ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.Is4() && ip.As4()[0] == 0 {
			return "", "serverUrl cannot target loopback or private networks"
		}
	}
	u.Host = jsvalue.Lower(u.Host)
	if u.Port() == "443" && u.Scheme == "https" || u.Port() == "80" && u.Scheme == "http" {
		u.Host = strings.TrimSuffix(u.Host, ":"+u.Port())
	}
	return u.Scheme + "://" + u.Host + strings.TrimRight(u.EscapedPath(), "/"), ""
}

func (b *backend) linkAccount(w http.ResponseWriter, r *http.Request, _ params, body httpbody.Body) {
	a := b.accountChanges
	if a == nil || a.io == nil || a.now == nil || a.operationID == nil || a.link == nil || a.link.transport == nil || a.link.preflight == nil {
		http.NotFound(w, r)
		return
	}
	session, failure := auth.VerifyBearer(r.Header.Get("Authorization"), time.Now().UnixMilli(), recentActuationsSecret)
	if failure != nil {
		message(w, failure.Status, failure.Message)
		return
	}
	ctx := context.WithoutCancel(r.Context())
	if scopedAccess() {
		if problem := b.gatewayLocationAdmin(ctx, session); problem != nil {
			if problem.status == 403 {
				message(w, 403, "Forbidden")
			} else {
				message(w, problem.status, problem.message)
			}
			return
		}
	}
	v := body.Value
	for _, k := range []string{"serverUrl", "action", "username", "password"} {
		if !v.Get(k).Truthy() {
			message(w, 400, "Missing required fields")
			return
		}
	}
	if v.Get("action").Kind == jsvalue.String && v.Get("action").MustString() == "register" && !v.Get("email").Truthy() {
		message(w, 400, "Email required for registration")
		return
	}
	server, problem := linkServer(v.Get("serverUrl").MustString(), a.link.allowPrivate)
	if problem != "" {
		message(w, 400, problem)
		return
	}
	gateway := diagnosticGateway()
	eui := gateway.Get("currentEui").OrEmpty().MustString()
	if eui == "" {
		message(w, 503, "Gateway identity is not configured yet")
		return
	}
	if conf := gateway.Get("confidence").OrEmpty().MustString(); conf == "" || conf == "provisional" {
		message(w, 503, "Gateway identity is not ready yet. Wait for ChirpStack gateway detection before linking.")
		return
	}
	x := accountLinkAttempt{local: session.Username.MustString(), id: session.UserID, body: v, target: accountPeer{server: server, gateway: eui}}
	if !a.active.CompareAndSwap(false, true) {
		accountChangeFailure(w, &accountChangeError{409, "link_in_progress", "Gateway account linking or disconnect is in progress", false})
		return
	}
	defer a.active.Store(false)
	prior, err := b.prepareAccountLink(ctx, &x)
	if err != nil {
		linkStageError(w, err, false)
		return
	}
	if prior != nil {
		reply := prior.link.reply
		reply.Set(jsvalue.Property("restartRecovered", jsvalue.Bool(true)))
		sendJSON(w, 200, reply)
		return
	}
	// The mutation slot remains claimed, but neither SQLite nor the I/O
	// mutex is held while waiting for the injected peer.
	status := 0
	defer func() {
		b.writes.RLock()
		defer b.writes.RUnlock()
		if err := x.clear(ctx, b.db, status, jsdate.ISOString(a.now())); err != nil {
			log.Print("Account-link attempt cleanup failed")
		}
	}()
	path := "/auth/local-sync"
	if x.guarded {
		path += "/conditional-irrigation-v1"
	}
	status, data := postSyncJSON(r.Context(), a.link.transport, server+path, "", x.payload, false)
	a.ioMu.Lock()
	defer a.ioMu.Unlock()
	b.writes.RLock()
	defer b.writes.RUnlock()
	if a.io.restartQueued() || diagnosticRestartPending() {
		linkRefusal(w, 503, "Account-link operation failed", "identity_restart_pending")
		return
	}
	receipt := x.response(w, status, data)
	if receipt == nil {
		return
	}
	if err = b.db.withImmediateTx(ctx, func(tx *farmConn) error { return x.validate(ctx, tx, receipt) }); err != nil {
		var issue *accountChangeError
		if !errors.As(err, &issue) {
			issue = &accountChangeError{409, "stale_link_attempt", "Unable to validate account-link response", false}
		}
		linkRefusal(w, issue.status, issue.text, issue.reason)
		return
	}
	j := accountJournal{kind: "link", username: x.local, after: receipt.config, link: &receipt.accountLinkReceipt}
	err = a.change(ctx, b.db, j, func(tx *farmConn) error { return x.commit(ctx, tx, receipt, jsdate.ISOString(a.now())) })
	if err != nil {
		linkStageError(w, err, true)
		return
	}
	if committed, err := a.recover(ctx, b.db, false); err != nil || committed == nil || committed.kind != "link" {
		p := jsvalue.Property
		respond(w, 503, p("success", jsvalue.Bool(false)), p("applied", jsvalue.Bool(true)), p("reason", jsvalue.Str("account_restart_pending")), p("message", jsvalue.Str("Account change is applied; retry to publish the daemon restart request")))
		return
	}
	sendJSON(w, 200, receipt.reply)
}

func linkStageError(w http.ResponseWriter, err error, final bool) {
	var issue *accountChangeError
	if !errors.As(err, &issue) {
		issue = &accountChangeError{500, "", err.Error(), false}
	}
	if issue.reason == "" && (issue.status == 404 || issue.text == "Local user identity is missing") {
		message(w, issue.status, issue.text)
		return
	}
	title := "Unable to read local account state"
	if final {
		title = "Unable to complete linked account state"
	}
	p := jsvalue.Property
	result := jsvalue.Obj(p("message", jsvalue.Str(title)), p("detail", jsvalue.Str(issue.text)), p("reason", storedOf(issue.reason).orNull()))
	if final {
		result.Set(p("applied", jsvalue.Bool(issue.applied)))
	}
	sendJSON(w, issue.status, result)
}

func (b *backend) prepareAccountLink(ctx context.Context, x *accountLinkAttempt) (*accountJournal, error) {
	a := b.accountChanges
	a.ioMu.Lock()
	defer a.ioMu.Unlock()
	b.writes.RLock()
	defer b.writes.RUnlock()
	prior, err := a.recover(ctx, b.db, false)
	if err != nil {
		return nil, err
	}
	if prior != nil {
		if prior.kind != "link" || prior.username != x.local || prior.link.peer.server != x.target.server || prior.link.requested != x.body.Get("username").MustString() {
			return nil, accountQueued(true)
		}
		return prior, nil
	}
	if a.io.restartQueued() || diagnosticRestartPending() {
		return nil, accountQueued(false)
	}
	if _, err := a.io.readConfig(); err != nil || a.link.preflight() != nil {
		return nil, errors.New("Account-link configuration preflight failed")
	}
	now := jsdate.ISOString(a.now())
	if err := b.db.withImmediateTx(ctx, func(tx *farmConn) error { return x.identity(ctx, tx, now) }); err != nil {
		return nil, err
	}
	return nil, b.db.withImmediateTx(ctx, func(tx *farmConn) error { return x.begin(ctx, tx, now) })
}
