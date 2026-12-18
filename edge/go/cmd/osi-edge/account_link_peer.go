package main

import (
	"context"
	"database/sql"
	"errors"

	"github.com/google/uuid"
	"osi-edge/internal/jsvalue"
)

type accountPeer struct{ server, user, gateway, installation string }

func (c accountPeer) value() jsvalue.Value {
	p := jsvalue.Property
	return jsvalue.Obj(p("server_url", storedOf(c.server).orNull()), p("cloud_user_id", storedOf(c.user).orNull()), p("gateway_device_eui", storedOf(c.gateway).orNull()), p("installation_uuid", storedOf(c.installation).orNull()))
}

func accountPeerFrom(v jsvalue.Value) accountPeer {
	get := func(key, alias string) string {
		a := v.Get(key)
		if a.Kind == jsvalue.Undefined {
			a = v.Get(alias)
		}
		return a.OrEmpty().MustString()
	}
	return accountPeer{get("server_url", "serverUrl"), get("cloud_user_id", "cloudUserId"), jsvalue.Upper(get("gateway_device_eui", "gatewayDeviceEui")), get("installation_uuid", "installationUuid")}
}

// Installation history is local identity, durable even when authentication fails.
func (x *accountLinkAttempt) identity(ctx context.Context, tx *farmConn, at string) error {
	return x.target.ensureInstallation(ctx, tx, at, nil)
}

// Force sync adds structural predecessors after the stored list, before
// the last installation gateway. Account linking supplies no extra EUIs.
func (peer *accountPeer) ensureInstallation(ctx context.Context, tx *farmConn, at string, predecessors []jsvalue.Value) error {
	if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO installation_identity(singleton_id,installation_uuid,current_gateway_device_eui,previous_gateway_device_euis_json,recovery_state,created_at,updated_at) VALUES(1,?,?,'[]','ACTIVE',?,?)`, uuid.NewString(), peer.gateway, at, at); err != nil {
		return err
	}
	var current, raw string
	if err := tx.QueryRowContext(ctx, `SELECT installation_uuid,coalesce(current_gateway_device_eui,''),coalesce(nullif(previous_gateway_device_euis_json,''),'[]') FROM installation_identity WHERE singleton_id=1`).Scan(&peer.installation, &current, &raw); err != nil {
		return err
	}
	id, err := uuid.Parse(peer.installation)
	if err != nil || id.Version() != 4 || id.Variant() != uuid.RFC4122 || id.String() != peer.installation {
		return errors.New("Installation identity is invalid")
	}
	prev, err := jsvalue.Parse([]byte(raw))
	if err != nil {
		return errors.New("Installation gateway history is invalid")
	}
	if predecessors != nil && prev.Kind != jsvalue.Array {
		return errors.New("Installation gateway history is invalid")
	}
	prev.List = append(prev.List, predecessors...)
	history := jsvalue.Arr()
	seen := map[string]bool{peer.gateway: true}
	for _, v := range append(prev.List, jsvalue.Str(current)) {
		e := diagnosticEUI(v.OrEmpty().MustString())
		if e.Kind == jsvalue.String && !seen[e.MustString()] {
			seen[e.MustString()] = true
			history.List = append(history.List, e)
		}
	}
	encoded, err := jsvalue.Stringify(history)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE installation_identity SET current_gateway_device_eui=?,previous_gateway_device_euis_json=?,updated_at=? WHERE singleton_id=1`, peer.gateway, string(encoded), at)
	return err
}

func linkPeerRow(ctx context.Context, tx *farmConn) (c accountPeer, attempt, capContext string, err error) {
	err = tx.QueryRowContext(ctx, `SELECT coalesce(server_url,''),coalesce(cloud_user_id,''),upper(coalesce(gateway_device_eui,'')),coalesce(installation_uuid,''),coalesce(link_attempt_json,''),coalesce(peer_capabilities_context_json,'') FROM sync_link_state WHERE peer_node='cloud'`).Scan(&c.server, &c.user, &c.gateway, &c.installation, &attempt, &capContext)
	return
}

const resetLinkSupport = "peer_capabilities_json=NULL,peer_capabilities_context_json=NULL,peer_capabilities_request_id=NULL,"

func (x *accountLinkAttempt) begin(ctx context.Context, tx *farmConn, at string) error {
	var localUUID string
	err := tx.QueryRowContext(ctx, "SELECT coalesce(user_uuid,'') FROM users WHERE id=? AND username=?", x.id, x.local).Scan(&localUUID)
	if errors.Is(err, sql.ErrNoRows) {
		return &accountChangeError{404, "", "Local user not found", false}
	}
	if err != nil {
		return err
	}
	if localUUID = jsvalue.Trim(localUUID); localUUID == "" {
		return &accountChangeError{500, "", "Local user identity is missing", false}
	}
	rows, err := tx.QueryContext(ctx, "SELECT deveui FROM devices WHERE user_id=?", x.id)
	if err != nil {
		return err
	}
	defer rows.Close()
	devices := jsvalue.Arr()
	for rows.Next() {
		var e string
		if err := rows.Scan(&e); err != nil {
			return err
		}
		if e = jsvalue.Upper(jsvalue.Trim(e)); e != "" {
			devices.List = append(devices.List, jsvalue.Str(e))
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "INSERT OR IGNORE INTO sync_link_state(peer_node,linked,updated_at) VALUES('cloud',0,?)", at); err != nil {
		return err
	}
	current, _, support, err := linkPeerRow(ctx, tx)
	if err != nil {
		return err
	}
	var n int
	if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM irrigation_policies WHERE deleted_at IS NULL").Scan(&n); err != nil {
		return err
	}
	x.guarded = n > 0
	route := "legacy"
	if x.guarded {
		route = "conditional"
	}
	x.nonce = uuid.NewString()
	p := jsvalue.Property
	snapshot := jsvalue.Obj(p("live", jsvalue.Bool(x.guarded)), p("live_policy_count", jsvalue.Num(float64(n))))
	attempt, err := jsvalue.Stringify(jsvalue.Obj(p("version", jsvalue.Num(1)), p("nonce", jsvalue.Str(x.nonce)), p("request_id", jsvalue.Nil()), p("route", jsvalue.Str(route)), p("context", x.target.value()), p("baseline_context", current.value()), p("policy_snapshot", snapshot), p("started_at", jsvalue.Str(at))))
	if err != nil {
		return err
	}
	reset := ""
	if support != "" {
		v, _ := jsvalue.Parse([]byte(support))
		proposed := x.target
		proposed.user = current.user
		if accountPeerFrom(v) != current || current != proposed {
			reset = resetLinkSupport
		}
	}
	if _, err := tx.ExecContext(ctx, "UPDATE sync_link_state SET "+reset+"link_attempt_json=?,updated_at=? WHERE peer_node='cloud'", string(attempt), at); err != nil {
		return err
	}
	caps, version := accountSyncCapabilities()
	x.payload, err = jsvalue.Stringify(jsvalue.Obj(p("action", x.body.Get("action")), p("username", x.body.Get("username")), p("email", x.body.Get("email").OrEmpty()), p("password", x.body.Get("password")), p("gatewayDeviceEui", jsvalue.Str(x.target.gateway)), p("installationUuid", jsvalue.Str(x.target.installation)), p("deviceEuis", devices), p("localUserUuid", jsvalue.Str(localUUID)), p("localUsernameSnapshot", jsvalue.Str(x.local)), p("edgeBuildVersion", storedOf(version).orNull()), p("syncCapabilities", caps)))
	return err
}

func (x *accountLinkAttempt) clear(ctx context.Context, db *farmDB, status int, at string) error {
	reset := ""
	if x.guarded && (status == 404 || status == 503) {
		reset = resetLinkSupport
	}
	_, err := db.ExecContext(ctx, "UPDATE sync_link_state SET "+reset+`link_attempt_json=NULL,updated_at=? WHERE peer_node='cloud' AND CASE WHEN json_valid(link_attempt_json) THEN json_extract(link_attempt_json,'$.nonce') END=?`, at, x.nonce)
	return err
}

func (x *accountLinkAttempt) validate(ctx context.Context, tx *farmConn, r *accountLinkResponse) error {
	stale := func(reason string) error {
		return &accountChangeError{409, reason, "Account-link response is stale or no longer matches the gateway", false}
	}
	current, raw, _, err := linkPeerRow(ctx, tx)
	if errors.Is(err, sql.ErrNoRows) {
		return stale("stale_link_attempt")
	}
	if err != nil {
		return err
	}
	a, err := jsvalue.Parse([]byte(raw))
	if err != nil || a.Get("nonce").OrEmpty().MustString() != x.nonce || a.Get("request_id").Kind != jsvalue.Null || a.Get("route").MustString() != map[bool]string{true: "conditional", false: "legacy"}[x.guarded] {
		return stale("stale_link_attempt")
	}
	var active bool
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM installation_identity WHERE singleton_id=1 AND upper(current_gateway_device_eui)=? AND installation_uuid=?)", x.target.gateway, x.target.installation).Scan(&active); err != nil {
		return err
	}
	if !active || current != accountPeerFrom(a.Get("baseline_context")) || accountPeerFrom(a.Get("context")) != x.target {
		return stale("stale_peer_context")
	}
	if x.guarded && !r.conditional {
		return &accountChangeError{503, "conditional_capability_missing", "Server does not support conditional irrigation replication", false}
	}
	return nil
}

func (r *accountLinkReceipt) matches(ctx context.Context, tx *farmConn, local string) (bool, error) {
	var ok bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM users u JOIN sync_link_state s ON s.peer_node='cloud' AND s.linked=1
 WHERE u.username=? AND u.auth_mode='server' AND u.server_sync_token=? AND u.server_url=? AND cast(u.cloud_user_id AS TEXT)=?
 AND s.server_url=u.server_url AND s.cloud_user_id=? AND s.gateway_device_eui=? AND s.installation_uuid=?)`, local, r.token, r.peer.server, r.peer.user, r.peer.user, r.peer.gateway, r.peer.installation).Scan(&ok)
	return ok, err
}

func (x *accountLinkAttempt) commit(ctx context.Context, tx *farmConn, r *accountLinkResponse, at string) error {
	c := r.peer
	result, err := tx.ExecContext(ctx, `UPDATE users SET server_username=?,server_offline_verifier=?,server_offline_verifier_version=?,server_password_hash=NULL,server_linked_at=?,auth_mode='server',server_url=?,server_sync_token=?,server_sync_token_expires_at=?,cloud_user_id=?,last_auth_sync_at=?,last_auth_sync_status='up_to_date',last_auth_sync_error=NULL WHERE id=? AND username=?`, r.username, r.verifier, r.version, at, c.server, r.token, r.expiry, c.user, at, x.id, x.local)
	if err != nil {
		return err
	}
	if count, err := result.RowsAffected(); err != nil || count != 1 {
		return errors.New("Local linked account no longer exists")
	}
	if err := x.validate(ctx, tx, r); err != nil {
		return err
	}
	// The validated cloud row still describes the old owner. Credentials
	// and the link timestamp can rotate without changing that owner.
	var sameOwner bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sync_link_state
 WHERE peer_node='cloud' AND linked=1 AND server_url=? AND cloud_user_id=?
 AND upper(gateway_device_eui)=? AND installation_uuid=?)`, c.server, c.user, c.gateway, c.installation).Scan(&sameOwner); err != nil {
		return err
	}
	if !sameOwner {
		if err := retireCommandAcks(ctx, tx, at, "dead_letter: account_owner_changed"); err != nil {
			return err
		}
	}
	var caps, peer, request any
	if len(r.caps.List) > 0 {
		raw, err := jsvalue.Stringify(r.caps)
		if err != nil {
			return err
		}
		encoded, err := jsvalue.Stringify(c.value())
		if err != nil {
			return err
		}
		caps, peer, request = string(raw), string(encoded), x.nonce
	}
	if _, err := tx.ExecContext(ctx, `UPDATE sync_link_state SET linked=1,server_url=?,cloud_user_id=?,gateway_device_eui=?,installation_uuid=?,peer_capabilities_json=?,peer_capabilities_context_json=?,peer_capabilities_request_id=?,link_attempt_json=NULL,updated_at=? WHERE peer_node='cloud'`, c.server, c.user, c.gateway, c.installation, caps, peer, request, at); err != nil {
		return err
	}
	for _, table := range []string{"devices", "irrigation_zones"} {
		if _, err := tx.ExecContext(ctx, "UPDATE "+table+" SET gateway_device_eui=? WHERE gateway_device_eui IS NULL OR trim(gateway_device_eui)=''", c.gateway); err != nil {
			return err
		}
	}
	_, err = tx.ExecContext(ctx, `UPDATE irrigation_events SET event_uuid='irrig-'||?||'-'||printf('%015d',id) WHERE (event_uuid IS NULL OR event_uuid='') AND irrigation_zone_id IN (SELECT id FROM irrigation_zones WHERE gateway_device_eui=?)`, c.gateway, c.gateway)
	return err
}
