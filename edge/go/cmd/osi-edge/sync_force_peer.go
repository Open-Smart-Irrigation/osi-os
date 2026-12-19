package main

import (
	"database/sql"
	"errors"
	"slices"

	"github.com/google/uuid"
	"osi-edge/internal/jsvalue"
)

var errForceStale = errors.New("stale manual sync context")

// Match the other explicit cycles' lease order. No database handle or
// delivery mutex is held over the injected transport.
func (x *forceCycle) transaction(fn func(*farmConn) error) error {
	x.writes.RLock()
	defer x.writes.RUnlock()
	d := &x.outboxDelivery
	d.mu.Lock()
	defer d.mu.Unlock()
	// The lease generation fences a later delivery; the account generation
	// and the sync_state epoch fence a committed account change, which a
	// relink to the same peer leaves otherwise invisible here.
	if x.generation != d.generation || x.accountChanges.active.Load() || !x.fence.accountCurrent() || (x.cloudJobs != nil && !x.cloudJobs.inEpoch(x.epoch)) {
		return errForceStale
	}
	return x.db.withImmediateTx(x.ctx, fn)
}

func (x *forceCycle) current() bool { return x.transaction(x.checkPeer) == nil }

func (x *forceCycle) checkPeer(tx *farmConn) error {
	var ok bool
	err := tx.QueryRowContext(x.ctx, `SELECT EXISTS(SELECT 1 FROM users u JOIN installation_identity i ON i.singleton_id=1
 WHERE u.id=? AND u.auth_mode='server' AND u.server_url=? AND coalesce(u.server_sync_token,'')=?
 AND i.installation_uuid=? AND upper(i.current_gateway_device_eui)=?)`, x.caller.id, x.caller.url, x.caller.stored, x.peer.installation, x.peer.gateway).Scan(&ok)
	if err != nil {
		return err
	}
	if !ok {
		return errForceStale
	}
	if x.capture.server == "" {
		return nil
	}
	var raw string
	err = tx.QueryRowContext(x.ctx, `SELECT coalesce(peer_capabilities_context_json,'') FROM sync_link_state WHERE peer_node='cloud' AND linked=1 AND coalesce(peer_capabilities_request_id,'')=? AND server_url=? AND cloud_user_id=? AND upper(gateway_device_eui)=? AND installation_uuid=?`, x.nonce, x.capture.server, x.capture.user, x.capture.gateway, x.capture.installation).Scan(&raw)
	if err != nil {
		return errForceStale
	}
	if x.nonce == "" && raw == "" {
		return nil
	}
	v, e := jsvalue.Parse([]byte(raw))
	if e != nil || accountPeerFrom(v) != x.capture {
		return errForceStale
	}
	return nil
}

// Freeze route selection before capturing a fresh request ID. The authenticated
// response can enable a conditional route only on the next invocation.
func (x *forceCycle) beginPeer(tx *farmConn) error {
	if err := x.checkPeer(tx); err != nil {
		return err
	}
	var row outboxPeer
	err := tx.QueryRowContext(x.ctx, `SELECT coalesce(server_url,''),coalesce(cloud_user_id,''),upper(coalesce(gateway_device_eui,'')),coalesce(installation_uuid,''),coalesce(peer_capabilities_request_id,''),coalesce(peer_capabilities_json,''),coalesce(peer_capabilities_context_json,'') FROM sync_link_state WHERE peer_node='cloud' AND linked=1`).Scan(&row.server, &row.user, &row.gateway, &row.installation, &row.nonce, &row.capabilities, &row.captured)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if row.server == "" || row.user == "" || row.gateway == "" || row.installation == "" || jsvalue.Trim(row.server) != row.server || jsvalue.Trim(row.user) != row.user || jsvalue.Lower(jsvalue.Trim(row.installation)) != row.installation {
		return nil
	}
	x.capture = accountPeer{row.server, row.user, row.gateway, row.installation}
	identity := row.gateway == x.peer.gateway && row.installation == x.peer.installation
	x.guarded = identity && row.supportsConditional()
	prior, e := jsvalue.Parse([]byte(row.captured))
	caps, ce := jsvalue.Parse([]byte(row.capabilities))
	preserve := identity && e == nil && ce == nil && caps.Kind == jsvalue.Array && accountPeerFrom(prior) == x.capture
	raw, err := jsvalue.Stringify(x.capture.value())
	if err != nil {
		return err
	}
	x.nonce = uuid.NewString()
	_, err = tx.ExecContext(x.ctx, `UPDATE sync_link_state SET peer_capabilities_json=CASE WHEN ? THEN peer_capabilities_json ELSE NULL END,peer_capabilities_context_json=?,peer_capabilities_request_id=?,updated_at=? WHERE peer_node='cloud'`, preserve, string(raw), x.nonce, x.stamp().MustString())
	return err
}

func (x *forceCycle) accept(tx *farmConn, data jsvalue.Value, token string, expiry jsvalue.Value) (err error) {
	defer jsvalue.CatchConversion(&err)
	if err = x.checkPeer(tx); err != nil {
		return err
	}
	now := x.stamp().MustString()
	if x.nonce != "" {
		if x.capture.gateway != x.peer.gateway || x.capture.installation != x.peer.installation {
			return errForceStale
		}
		caps := commandFirst(data.Get("supportedSyncCapabilities"), data.Get("supported_sync_capabilities"), data.Get("capabilities"))
		var names []string
		for _, v := range caps.List {
			names = append(names, v.MustString())
		}
		slices.Sort(names)
		list := jsvalue.Arr()
		for _, name := range slices.Compact(names) {
			list.List = append(list.List, jsvalue.Str(name))
		}
		raw, e := jsvalue.Stringify(list)
		if e != nil {
			return e
		}
		if _, err = tx.ExecContext(x.ctx, "UPDATE sync_link_state SET peer_capabilities_json=?,updated_at=? WHERE peer_node='cloud' AND peer_capabilities_request_id=?", string(raw), now, x.nonce); err != nil {
			return err
		}
	}
	if _, err = tx.ExecContext(x.ctx, `INSERT INTO sync_cursor(peer_node,last_full_backfill_at) VALUES('cloud',?) ON CONFLICT(peer_node) DO UPDATE SET last_full_backfill_at=excluded.last_full_backfill_at`, now); err != nil {
		return err
	}
	if token != "" {
		var expires any
		if expiry.Truthy() {
			expires = expiry.Num
		}
		_, err = tx.ExecContext(x.ctx, "UPDATE users SET server_sync_token=?,server_sync_token_expires_at=? WHERE id=?", token, expires, x.caller.id)
	}
	return err
}

func (x *forceCycle) invalidate(code int) bool {
	if !x.guarded || (code != 404 && code != 503) {
		return false
	}
	// Best effort. Never invalidate a newer request or an account-link attempt.
	err := x.transaction(func(tx *farmConn) error {
		if e := x.checkPeer(tx); e != nil {
			return e
		}
		_, e := tx.ExecContext(x.ctx, "UPDATE sync_link_state SET "+resetLinkSupport+"updated_at=? WHERE peer_node='cloud' AND peer_capabilities_request_id=?", x.stamp().MustString(), x.nonce)
		return e
	})
	if err == nil {
		x.nonce = ""
	}
	return true
}
