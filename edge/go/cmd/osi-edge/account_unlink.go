package main

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"time"

	"osi-edge/internal/auth"
	"osi-edge/internal/httpbody"
	"osi-edge/internal/jsdate"
	"osi-edge/internal/jsvalue"
)

const accountLinkPath = "/api/account-link"

var accountChangeRoutes = []route{
	{method: "POST", segments: split(accountLinkPath), handler: (*backend).linkAccount, catch: authCoercionCatch},
	{method: "DELETE", segments: split(accountLinkPath), handler: (*backend).unlinkAccount, catch: authCoercionCatch},
	{method: "OPTIONS", segments: split(accountLinkPath), handler: func(_ *backend, w http.ResponseWriter, _ *http.Request, _ params, _ httpbody.Body) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Methods", "GET,POST,DELETE,OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type,Authorization")
		w.WriteHeader(http.StatusNoContent)
	}},
}

func accountForbidden(w http.ResponseWriter) {
	respond(w, 403, jsvalue.Property("message", jsvalue.Str("Forbidden")), jsvalue.Property("code", jsvalue.Str("forbidden")))
}

func accountChangeFailure(w http.ResponseWriter, err error) {
	var failure *accountChangeError
	if !errors.As(err, &failure) {
		failure = &accountChangeError{500, "", err.Error(), false}
	}
	reason := jsvalue.Nil()
	if failure.reason != "" {
		reason = jsvalue.Str(failure.reason)
	}
	respond(w, failure.status, jsvalue.Property("message", jsvalue.Str(failure.text)), jsvalue.Property("reason", reason), jsvalue.Property("applied", jsvalue.Bool(failure.applied)))
}

func (b *backend) unlinkAccount(w http.ResponseWriter, r *http.Request, _ params, _ httpbody.Body) {
	a := b.accountChanges
	if a == nil || a.io == nil || a.now == nil || a.operationID == nil {
		http.NotFound(w, r)
		return
	}
	session, failure := auth.VerifyBearer(r.Header.Get("Authorization"), time.Now().UnixMilli(), recentActuationsSecret)
	if failure != nil {
		message(w, failure.Status, failure.Message)
		return
	}
	// Finish compensation even if the caller disconnects during the write.
	ctx := context.WithoutCancel(r.Context())
	scoped := scopedAccess()
	if scoped {
		if problem := b.gatewayLocationAdmin(ctx, session); problem != nil {
			if problem.status == 403 {
				accountForbidden(w)
			} else {
				message(w, problem.status, problem.message)
			}
			return
		}
	}
	if !a.active.CompareAndSwap(false, true) {
		accountChangeFailure(w, &accountChangeError{409, "link_in_progress", "Gateway account linking or disconnect is in progress", false})
		return
	}
	defer a.active.Store(false)
	a.ioMu.Lock()
	defer a.ioMu.Unlock()
	b.writes.RLock()
	defer b.writes.RUnlock()
	name := session.Username.MustString()
	prior, err := a.recover(ctx, b.db, false)
	if err != nil {
		accountChangeFailure(w, err)
		return
	}
	if prior != nil {
		if prior.kind != "disconnect" || prior.username != name {
			accountChangeFailure(w, accountQueued(true))
			return
		}
		respond(w, 200, jsvalue.Property("success", jsvalue.Bool(true)))
		return
	}
	if !scoped {
		user, found, err := readDiagnosticUser(ctx, b.db, session, false)
		if err != nil {
			accountChangeFailure(w, err)
			return
		}
		if !found || !user.canUnlink(false) {
			accountForbidden(w)
			return
		}
	}
	empty := sql.NullString{Valid: true}
	j := accountJournal{kind: "disconnect", username: name, after: accountMQTT{empty, empty, empty, empty}}
	err = a.change(ctx, b.db, j, func(tx *farmConn) error {
		return disconnectGateway(ctx, tx, session, jsdate.ISOString(a.now()))
	})
	if err != nil {
		accountChangeFailure(w, err)
		return
	}
	if committed, err := a.recover(ctx, b.db, false); err != nil || committed == nil {
		p := jsvalue.Property
		respond(w, 503, p("success", jsvalue.Bool(false)), p("applied", jsvalue.Bool(true)), p("reason", jsvalue.Str("account_restart_pending")), p("message", jsvalue.Str("Account change is applied; retry to publish the daemon restart request")))
		return
	}
	respond(w, 200, jsvalue.Property("success", jsvalue.Bool(true)))
}

// Unlink is local and gateway-wide. Preserve each local password, the
// installation identity, non-cloud peers and the sync event outbox.
func disconnectGateway(ctx context.Context, tx *farmConn, session auth.Session, at string) error {
	var exists bool
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM users WHERE id=? AND username=?)", session.UserID, session.Username.MustString()).Scan(&exists); err != nil {
		return err
	}
	if !exists {
		return errors.New("Local account no longer exists")
	}
	_, err := tx.ExecContext(ctx, `UPDATE users SET auth_mode='local',server_username=NULL,server_password_hash=NULL,
 server_offline_verifier=NULL,server_offline_verifier_version=0,server_linked_at=NULL,server_url=NULL,
 server_sync_token=NULL,server_sync_token_expires_at=NULL,cloud_user_id=NULL,last_auth_sync_at=NULL,
 last_auth_sync_status=NULL,last_auth_sync_error=NULL WHERE auth_mode<>'local' OR server_url IS NOT NULL
 OR server_sync_token IS NOT NULL OR server_username IS NOT NULL OR server_linked_at IS NOT NULL
 OR cloud_user_id IS NOT NULL OR server_offline_verifier IS NOT NULL`)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE sync_link_state SET linked=0,server_url=NULL,cloud_user_id=NULL,
 gateway_device_eui=NULL,peer_capabilities_json=NULL,peer_capabilities_context_json=NULL,
 peer_capabilities_request_id=NULL,link_attempt_json=NULL,updated_at=? WHERE peer_node='cloud'`, at)
	if err != nil {
		return err
	}
	if err := retireCommandAcks(ctx, tx, at, "dead_letter: account_unlinked"); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, "DELETE FROM sync_history_dirty_keys WHERE peer_node='cloud'")
	return err
}
