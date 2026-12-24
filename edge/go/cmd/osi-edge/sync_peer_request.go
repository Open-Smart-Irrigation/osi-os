package main

import (
	"context"
	"database/sql"
	"errors"
	"log"
	"slices"
	"time"

	"github.com/google/uuid"
	"osi-edge/internal/jsdate"
	"osi-edge/internal/jsvalue"
)

// peerRequest is one captured cloud request: beginPeerRequest,
// acceptPeerCapabilities and invalidatePeerRequest of 0.9's
// osi-irrigation-policy/replication.js. The peer_capabilities_* columns of
// sync_link_state are the only store, so the route of the next request, the
// local policy guards and a restarted process all read the same answer.
//
// A newer capture replaces the request ID, which makes the answer to an older
// request stale. An empty nonce means nothing was captured (no link, or a
// link row without a complete context); such an answer changes no column.
type peerRequest struct {
	context accountPeer
	nonce   string
	// guarded: the stored answer allowed the conditional route when this
	// request began. Capturing alone never enables it.
	guarded bool
}

type peerRow struct {
	peer     outboxPeer
	identity bool // the installation names this gateway and installation
}

func (r peerRow) context() accountPeer {
	return accountPeer{r.peer.server, r.peer.user, r.peer.gateway, r.peer.installation}
}

// readPeerRow is peerRowTx for a linked peer; found is false without one.
func readPeerRow(ctx context.Context, tx *farmConn) (r peerRow, found bool, err error) {
	var p outboxPeer
	var gateway, installation string
	err = tx.QueryRowContext(ctx, `SELECT coalesce(s.server_url,''),coalesce(s.cloud_user_id,''),upper(coalesce(s.gateway_device_eui,'')),coalesce(s.installation_uuid,''),
 coalesce(s.peer_capabilities_request_id,''),coalesce(s.peer_capabilities_json,''),coalesce(s.peer_capabilities_context_json,''),
 upper(coalesce(i.current_gateway_device_eui,'')),coalesce(i.installation_uuid,'')
 FROM sync_link_state s LEFT JOIN installation_identity i ON i.singleton_id=1 WHERE s.peer_node='cloud' AND s.linked=1`).
		Scan(&p.server, &p.user, &p.gateway, &p.installation, &p.nonce, &p.capabilities, &p.captured, &gateway, &installation)
	if errors.Is(err, sql.ErrNoRows) {
		return peerRow{}, false, nil
	}
	return peerRow{p, gateway == p.gateway && installation == p.installation}, err == nil, err
}

// capturePeerRequest stores a new request ID with the link's context. Prior
// support survives only for the same context and the current installation.
func capturePeerRequest(ctx context.Context, tx *farmConn, stamp string) (r peerRequest, err error) {
	row, found, err := readPeerRow(ctx, tx)
	if err != nil || !found {
		return r, err
	}
	c := row.context()
	for _, v := range []string{c.server, c.user, c.gateway, c.installation} {
		if v == "" || jsvalue.Trim(v) != v {
			return r, nil
		}
	}
	if jsvalue.Lower(c.installation) != c.installation {
		return r, nil
	}
	prior, priorErr := jsvalue.Parse([]byte(row.peer.captured))
	caps, capsErr := jsvalue.Parse([]byte(row.peer.capabilities))
	preserve := row.identity && priorErr == nil && capsErr == nil && caps.Kind == jsvalue.Array && accountPeerFrom(prior) == c
	raw, err := jsvalue.Stringify(c.value())
	if err != nil {
		return r, err
	}
	nonce := uuid.NewString()
	if _, err = tx.ExecContext(ctx, `UPDATE sync_link_state SET peer_capabilities_json=CASE WHEN ? THEN peer_capabilities_json ELSE NULL END,peer_capabilities_context_json=?,peer_capabilities_request_id=?,updated_at=? WHERE peer_node='cloud'`, preserve, string(raw), nonce, stamp); err != nil {
		return r, err
	}
	return peerRequest{c, nonce, row.identity && row.peer.supportsConditional()}, nil
}

// peerCapabilities is responseCapabilities: the first truthy list of the
// answer, sorted without repeats. No list is the explicit answer [].
func peerCapabilities(payload jsvalue.Value) jsvalue.Value {
	caps := payload
	if payload.Kind != jsvalue.Array {
		caps = commandFirst(payload.Get("supportedSyncCapabilities"), payload.Get("supported_sync_capabilities"), payload.Get("capabilities"))
	}
	var names []string
	for _, v := range caps.List {
		names = append(names, v.MustString())
	}
	slices.Sort(names)
	list := jsvalue.Arr()
	for _, name := range slices.Compact(names) {
		list.List = append(list.List, jsvalue.Str(name))
	}
	return list
}

// accept stores the capabilities of a successful answer. It reports false,
// and writes nothing, when a newer request or another peer context has
// replaced this one: the caller then drops the whole answer as stale.
func (r peerRequest) accept(ctx context.Context, tx *farmConn, payload jsvalue.Value, stamp string) (ok bool, err error) {
	if r.nonce == "" {
		return true, nil
	}
	defer jsvalue.CatchConversion(&err)
	row, found, err := readPeerRow(ctx, tx)
	if err != nil || !found || !row.identity || row.peer.nonce != r.nonce || row.context() != r.context {
		return false, err
	}
	captured, parseErr := jsvalue.Parse([]byte(row.peer.captured))
	if parseErr != nil || accountPeerFrom(captured) != r.context {
		return false, nil
	}
	raw, err := jsvalue.Stringify(peerCapabilities(payload))
	if err != nil {
		return false, err
	}
	_, err = tx.ExecContext(ctx, "UPDATE sync_link_state SET peer_capabilities_json=?,updated_at=? WHERE peer_node='cloud' AND peer_capabilities_request_id=?", string(raw), stamp, r.nonce)
	return err == nil, err
}

// acceptPeerRequest commits the acceptance on its own, before any other mark
// of the answer, as 0.9 does.
func (b *backend) acceptPeerRequest(ctx context.Context, r peerRequest, payload jsvalue.Value, at time.Time) (ok bool, err error) {
	if r.nonce == "" {
		return true, nil
	}
	err = b.db.withImmediateTx(ctx, func(tx *farmConn) (e error) {
		ok, e = r.accept(ctx, tx, payload, jsdate.ISOString(at))
		return e
	})
	return ok && err == nil, err
}

// invalidatePeerRequest clears the stored support after a 404 or 503 on the
// conditional route, unless a newer request or another context replaced it.
// It is best effort: the caller still reports the refused request.
func (b *backend) invalidatePeerRequest(ctx context.Context, r peerRequest, code int, at time.Time) {
	if !r.guarded || r.nonce == "" || (code != 404 && code != 503) {
		return
	}
	c := r.context
	_, err := b.db.ExecContext(ctx, "UPDATE sync_link_state SET "+resetLinkSupport+`updated_at=? WHERE peer_node='cloud' AND peer_capabilities_request_id=?
 AND server_url=? AND cloud_user_id=? AND upper(gateway_device_eui)=? AND installation_uuid=?`, jsdate.ISOString(at), r.nonce, c.server, c.user, c.gateway, c.installation)
	if err != nil {
		log.Printf("conditional peer invalidation failed: %v", err)
	}
}
