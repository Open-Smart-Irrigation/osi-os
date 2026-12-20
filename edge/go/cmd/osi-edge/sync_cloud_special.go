package main

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"log"
	"math"
	"os"
	"strings"
	"time"

	"osi-edge/internal/jsdate"
	"osi-edge/internal/jsvalue"
)

// Route Command output 4 (command-routing.js:270-273): CS Register (cloud
// cmd), cs-reg-cloud-fn, then Build Special Command ACK, cs-reg-cloud-ack-fn,
// then Queue REST Command ACK: REGISTER_DEVICE, SYNC_LINKED_AUTH and
// FORCE_EDGE_SYNC.
//
// Each writer checks the poll peer before its effect, inside the
// transaction that makes it.

// specialCommand is the merged command cs-reg-cloud-fn reads.
type specialCommand struct {
	cmd, params jsvalue.Value
	kind        string
	gateway     string
	cloudUserID float64
}

func newSpecialCommand(cmd jsvalue.Value, kind string) specialCommand {
	params := jsOr(cmd.Get("params"), cmd)
	// String(cmd.gatewayDeviceEui || cmd.gateway_device_eui ||
	// env.get('DEVICE_EUI') || 'UNKNOWN').trim().toUpperCase()
	gateway := jsOr(cmd.Get("gatewayDeviceEui"), cmd.Get("gateway_device_eui"), jsvalue.Str(os.Getenv("DEVICE_EUI")), jsvalue.Str("UNKNOWN"))
	return specialCommand{cmd: cmd, params: params, kind: kind, gateway: upperTrim(gateway.MustString()),
		// Number(params.cloudUserId || cmd.cloudUserId || cmd.userId || 0)
		cloudUserID: jsNumber(jsOr(params.Get("cloudUserId"), cmd.Get("cloudUserId"), cmd.Get("userId"), jsvalue.Num(0)))}
}

func positiveFinite(n float64) bool { return !math.IsNaN(n) && !math.IsInf(n, 0) && n > 0 }

func trimmedText(v jsvalue.Value) string { return jsvalue.Trim(v.MustString()) }

// ack is buildAck: msg.specialAck.
func (s specialCommand) ack(result string, extras ...jsvalue.Field) jsvalue.Value {
	cmd, p := s.cmd, jsvalue.Property
	key := cmd.Get("aggregateKey")
	if !key.Truthy() {
		switch s.kind {
		case "REGISTER_DEVICE":
			key = jsvalue.Str(upperTrim(jsOr(s.params.Get("devEui"), jsvalue.Str("")).MustString()))
		case "SYNC_LINKED_AUTH":
			key = jsvalue.Str(s.gateway + ":" + trimmedText(jsOr(cmd.Get("localUserUuid"), cmd.Get("local_user_uuid"), jsvalue.Str(""))))
		default:
			key = jsvalue.Str(s.gateway)
		}
	}
	// Number(cmd.appliedSyncVersion || cmd.offlineVerifierVersion ||
	// cmd.offline_verifier_version || 0) || null
	version := jsvalue.Nil()
	if n := jsNumber(jsOr(cmd.Get("appliedSyncVersion"), cmd.Get("offlineVerifierVersion"), cmd.Get("offline_verifier_version"), jsvalue.Num(0))); n != 0 && !math.IsNaN(n) {
		version = jsvalue.Num(n)
	}
	out := jsvalue.Obj(
		p("commandId", jsOrNull(cmd.Get("commandId"))),
		p("eventUuid", jsOrNull(cmd.Get("eventUuid"))),
		p("aggregateType", jsOrNull(cmd.Get("aggregateType"))),
		p("aggregateKey", key),
		p("result", jsvalue.Str(jsvalue.Upper(result))),
		p("commandType", jsvalue.Str(s.kind)),
		p("appliedSyncVersion", version))
	for _, f := range extras {
		out.Set(f)
	}
	return out
}

// payload is Build Special Command ACK (cs-reg-cloud-ack-fn).
func (s specialCommand) payload(ack jsvalue.Value) jsvalue.Value {
	cmd, p := s.cmd, jsvalue.Property
	nonNull := func(key string, fallback jsvalue.Value) jsvalue.Value {
		if v := ack.Get(key); v.Kind != jsvalue.Null && v.Kind != jsvalue.Undefined {
			return v
		}
		return fallback
	}
	state := ack.Get("state")
	if !state.Truthy() {
		state = jsvalue.Str("APPLIED")
	}
	result := jsOr(ack.Get("result"), jsvalue.Str("SUCCESS"))
	out := jsvalue.Obj(
		p("commandId", nonNull("commandId", jsOrNull(cmd.Get("commandId")))),
		p("eventUuid", nonNull("eventUuid", jsOrNull(cmd.Get("eventUuid")))),
		p("aggregateType", nonNull("aggregateType", jsOrNull(cmd.Get("aggregateType")))),
		p("aggregateKey", nonNull("aggregateKey", jsOrNull(cmd.Get("aggregateKey"), jsvalue.Str(upperTrim(jsOr(s.params.Get("devEui"), jsvalue.Str("")).MustString()))))),
		p("result", jsvalue.Str(jsvalue.Upper(result.MustString()))),
		p("state", state),
		p("commandType", jsvalue.Str(s.kind)),
		p("appliedSyncVersion", nonNull("appliedSyncVersion", jsOrNull(cmd.Get("appliedSyncVersion")))))
	if s.kind == "REGISTER_DEVICE" {
		eui := upperTrim(jsOr(ack.Get("deviceEui"), s.params.Get("devEui"), jsvalue.Str("")).MustString())
		out.Set(p("deviceEui", orNil(jsvalue.Str(eui))))
		provisioned := ack.Get("provisionedInChirpStack")
		out.Set(p("provisionedInChirpStack", jsvalue.Bool(provisioned.Kind == jsvalue.Boolean && provisioned.Bool)))
		if z := ack.Get("zoneAssignedId"); z.Kind != jsvalue.Undefined {
			if z.Kind == jsvalue.Null {
				out.Set(p("zoneAssignedId", jsvalue.Nil()))
			} else {
				out.Set(p("zoneAssignedId", jsvalue.Num(jsNumber(z))))
			}
		}
		if w := ack.Get("zoneWarning"); w.Kind != jsvalue.Undefined {
			if w.Truthy() {
				out.Set(p("zoneWarning", jsvalue.Str(w.MustString())))
			} else {
				out.Set(p("zoneWarning", jsvalue.Nil()))
			}
		}
	}
	for _, key := range []string{"localUserUuid", "localUsernameSnapshot"} {
		if v := ack.Get(key); v.Truthy() {
			out.Set(p(key, jsvalue.Str(v.MustString())))
		}
	}
	if v := ack.Get("cloudUserId"); v.Kind != jsvalue.Null && v.Kind != jsvalue.Undefined {
		out.Set(p("cloudUserId", jsvalue.Num(jsNumber(v))))
	}
	if v := ack.Get("authSyncOutcome"); v.Truthy() {
		out.Set(p("authSyncOutcome", jsvalue.Str(v.MustString())))
	}
	if v := ack.Get("forceSyncQueued"); v.Kind != jsvalue.Undefined {
		out.Set(p("forceSyncQueued", jsvalue.Bool(v.Truthy())))
	}
	for _, key := range []string{"error", "step", "grpcStatus", "code"} {
		if v := ack.Get(key); v.Truthy() {
			out.Set(p(key, jsvalue.Str(v.MustString())))
		}
	}
	if os.Getenv("OSI_SCOPED_ACCESS") == "1" {
		if v := ack.Get("verificationRequired"); v.Kind == jsvalue.Boolean && v.Bool {
			out.Set(p("verificationRequired", jsvalue.Bool(true)))
		}
	}
	return out
}

func failedSpecial(s specialCommand, message string, extras ...jsvalue.Field) jsvalue.Value {
	p := jsvalue.Property
	return s.ack("FAILED", append([]jsvalue.Field{p("error", jsvalue.Str(message)), p("state", jsvalue.Str("FAILED"))}, extras...)...)
}

// dispatchSpecial answers REGISTER_DEVICE, SYNC_LINKED_AUTH and
// FORCE_EDGE_SYNC.
func (b *backend) dispatchSpecial(ctx context.Context, peer dispatchPeer, cmd jsvalue.Value, kind string, clock func() time.Time) error {
	s := newSpecialCommand(cmd, kind)
	if kind == "FORCE_EDGE_SYNC" {
		return b.cloudForceSync(ctx, peer, s, clock)
	}
	var ack jsvalue.Value
	var err error
	if kind == "SYNC_LINKED_AUTH" {
		ack, err = b.cloudLinkedAuth(ctx, s, clock)
	} else {
		ack, err = b.cloudRegisterDevice(ctx, s, clock)
	}
	if err != nil {
		return err
	}
	return b.queueAndNotify(ctx, peer, commandAckMessage(peer.gateway, s.payload(ack)), clock)
}

// cloudForceSync is cs-reg-cloud-fn's FORCE_EDGE_SYNC branch (:54-66 at
// de8abaa0). Without a positive cloudUserId it answers FAILED and runs
// nothing. Otherwise it answers SUCCESS, state QUEUED_LOCAL_SYNC, whatever
// the sync then does, and starts the internal run only after that answer
// and its ledger row are committed, so a redelivery replays the answer and
// starts nothing. The run looks up cloudUserId as a local users.id, as 0.9
// does (sync-force-build:729): where the ids differ it finds no linked
// account and syncs nothing (0.9 defect, kept for 1.0).
func (b *backend) cloudForceSync(ctx context.Context, peer dispatchPeer, s specialCommand, clock func() time.Time) error {
	p := jsvalue.Property
	if !positiveFinite(s.cloudUserID) {
		return b.queueAndNotify(ctx, peer, commandAckMessage(peer.gateway, s.payload(failedSpecial(s, "Missing cloud user id for FORCE_EDGE_SYNC"))), clock)
	}
	ack := s.ack("SUCCESS", p("state", jsvalue.Str("QUEUED_LOCAL_SYNC")), p("forceSyncQueued", jsvalue.Bool(true)), p("cloudUserId", jsvalue.Num(s.cloudUserID)))
	if err := b.queueAndNotify(ctx, peer, commandAckMessage(peer.gateway, s.payload(ack)), clock); err != nil {
		return err
	}
	// The run belongs to the account that polled this command.
	fenced, _ := ctx.Value(commandFenceKey{}).(commandFence)
	b.startInternalForce(s.cloudUserID, fenced.fence)
	return nil
}

type linkedAuthUser struct {
	id                                int64
	username, uuid, cloudID, verifier storedValue
	serverUsername, version           storedValue
}

// cloudLinkedAuth is cs-reg-cloud-fn's SYNC_LINKED_AUTH branch. The lookup
// and the write share one immediate transaction that first checks the
// poll peer; a changed peer returns errCommandPeerChanged and no answer.
func (b *backend) cloudLinkedAuth(ctx context.Context, s specialCommand, clock func() time.Time) (jsvalue.Value, error) {
	cmd, p := s.cmd, jsvalue.Property
	verifier := trimmedText(jsOr(cmd.Get("offlineVerifier"), cmd.Get("offline_verifier"), jsvalue.Str("")))
	incoming := jsNumber(jsOr(cmd.Get("offlineVerifierVersion"), cmd.Get("offline_verifier_version"), cmd.Get("appliedSyncVersion"), jsvalue.Num(0)))
	localUUID := trimmedText(jsOr(cmd.Get("localUserUuid"), cmd.Get("local_user_uuid"), jsvalue.Str("")))
	snapshot := trimmedText(jsOr(cmd.Get("localUsernameSnapshot"), cmd.Get("local_username_snapshot"), jsvalue.Str("")))
	serverUsername := trimmedText(jsOr(cmd.Get("serverUsername"), cmd.Get("server_username"), jsvalue.Str("")))
	outcome := func(v string) jsvalue.Field { return p("authSyncOutcome", jsvalue.Str(v)) }
	if verifier == "" || math.IsNaN(incoming) || math.IsInf(incoming, 0) || incoming <= 0 || serverUsername == "" {
		return failedSpecial(s, "SYNC_LINKED_AUTH payload is incomplete", outcome("FAILED_VALIDATION")), nil
	}
	cloudID := jsvalue.Nil()
	if positiveFinite(s.cloudUserID) {
		cloudID = jsvalue.Num(s.cloudUserID)
	}
	now := jsdate.ISOString(clock())
	var ack jsvalue.Value
	b.writes.RLock()
	defer b.writes.RUnlock()
	err := b.db.withImmediateTx(ctx, func(tx *farmConn) error {
		if err := checkCommandPeer(ctx, tx); err != nil {
			return err
		}
		const columns = `SELECT id,username,user_uuid,cloud_user_id,server_username,server_offline_verifier,COALESCE(server_offline_verifier_version,0) FROM users WHERE `
		var rows *farmRows
		var err error
		if localUUID != "" {
			rows, err = tx.QueryContext(ctx, columns+`user_uuid = ? LIMIT 2`, localUUID)
		} else {
			var clauses []string
			var args []any
			if positiveFinite(s.cloudUserID) {
				clauses, args = append(clauses, "cloud_user_id = ?"), append(args, s.cloudUserID)
			}
			clauses, args = append(clauses, "server_username = ?"), append(args, serverUsername)
			where := clauses[0]
			if len(clauses) == 2 {
				where += " OR " + clauses[1]
			}
			rows, err = tx.QueryContext(ctx, columns+where+` ORDER BY CASE WHEN server_username = ? THEN 0 ELSE 1 END, id ASC LIMIT 2`, append(args, serverUsername)...)
		}
		if err != nil {
			return err
		}
		var found []linkedAuthUser
		for rows.Next() {
			var u linkedAuthUser
			var username, uuid, cloud, server, stored, version any
			if err := rows.Scan(&u.id, &username, &uuid, &cloud, &server, &stored, &version); err != nil {
				rows.Close()
				return err
			}
			u.username, u.uuid, u.cloudID, u.serverUsername, u.verifier, u.version = storedOf(username), storedOf(uuid), storedOf(cloud), storedOf(server), storedOf(stored), storedOf(version)
			found = append(found, u)
		}
		if err := rows.Close(); err != nil {
			return err
		}
		target := []jsvalue.Field{p("localUserUuid", orNil(jsvalue.Str(localUUID))), p("cloudUserId", cloudID)}
		switch {
		case len(found) == 0:
			ack = failedSpecial(s, "Linked local user not found for SYNC_LINKED_AUTH", append(target, outcome("TARGET_NOT_FOUND"))...)
			return nil
		case len(found) > 1:
			ack = failedSpecial(s, "SYNC_LINKED_AUTH target is ambiguous on the gateway", append(target, outcome("TARGET_AMBIGUOUS"))...)
			return nil
		}
		u := found[0]
		current := 0.0
		if u.version.truthy() {
			if n := u.version.number(); !math.IsNaN(n) {
				current = n
			}
		}
		effective := cloudID
		if effective.Kind == jsvalue.Null && u.cloudID.notNull() {
			if n := u.cloudID.number(); positiveFinite(n) {
				effective = jsvalue.Num(n)
			}
		}
		var effectiveArg any
		if effective.Kind == jsvalue.Number {
			effectiveArg = effective.Num
		}
		userUUID := jsvalue.Str(jsvalue.Trim(cmp.Or(u.uuid.orString(""), localUUID)))
		success := func(state string, extra ...jsvalue.Field) {
			ack = s.ack("SUCCESS", append([]jsvalue.Field{p("state", jsvalue.Str(state)), p("localUserUuid", orNil(userUUID))}, extra...)...)
		}
		mark := func(status string) error {
			_, err := tx.ExecContext(ctx, `UPDATE users SET last_auth_sync_at = ?, last_auth_sync_status = ?, last_auth_sync_error = NULL WHERE id = ?`, now, status, float64(u.id))
			return err
		}
		if incoming < current {
			success("STALE_IGNORED", p("cloudUserId", effective), outcome("STALE_IGNORED"))
			return mark("stale_ignored")
		}
		if incoming == current && u.verifier.orString("") == verifier {
			success("ALREADY_APPLIED", p("cloudUserId", effective), outcome("ALREADY_APPLIED"))
			return mark("already_applied")
		}
		if _, err := tx.ExecContext(ctx, `UPDATE users SET server_username = ?, server_password_hash = NULL, server_offline_verifier = ?, server_offline_verifier_version = ?, server_linked_at = COALESCE(server_linked_at, ?), auth_mode = ?, cloud_user_id = ?, last_auth_sync_at = ?, last_auth_sync_status = ?, last_auth_sync_error = NULL WHERE id = ?`,
			serverUsername, verifier, incoming, now, "server", effectiveArg, now, "up_to_date", float64(u.id)); err != nil {
			return err
		}
		snapshotValue := jsvalue.Str(cmp.Or(snapshot, jsvalue.Trim(u.username.orString(""))))
		result := "APPLIED"
		if current == incoming {
			result = "VERIFIER_REFRESHED"
		}
		success("APPLIED", p("localUsernameSnapshot", orNil(snapshotValue)), p("cloudUserId", effective), outcome(result))
		return nil
	})
	if errors.Is(err, errCommandPeerChanged) {
		return jsvalue.Value{}, err
	}
	if err != nil {
		// catch (error): FAILED with the error message, FAILED_UPDATE.
		return failedSpecial(s, err.Error(), p("authSyncOutcome", jsvalue.Str("FAILED_UPDATE"))), nil
	}
	return ack, nil
}

// cloudRegisterDevice is cs-reg-cloud-fn's REGISTER_DEVICE branch on the
// local claim primitives: ensureDeviceProvisioned, then applyClaimWith with
// the command's fence. The poll peer is checked before ChirpStack is
// touched, and again inside the claim transaction; a change there deletes a
// device this command created, as a failed save does, and answers nothing.
//
// 0.9 also hands a cloud registration to the SDI-12 post-registration hook
// (sdi12-cloudreg-hook-link-out to sdi12-post-reg-hook-fn "Start SDI12
// Identification"). At de8abaa0 that node only returns null: discovery waits
// for the first uplink of an unconfigured Sentek probe, which sdi12FirstJoin
// starts. Go needs no call here.
func (b *backend) cloudRegisterDevice(ctx context.Context, s specialCommand, clock func() time.Time) (jsvalue.Value, error) {
	params, cmd, p := s.params, s.cmd, jsvalue.Property
	str := func(v string) jsvalue.Value { return jsvalue.Str(v) }
	eui := upperTrim(jsOr(params.Get("devEui"), str("")).MustString())
	name := cmp.Or(eui, "Device")
	typeID := jsvalue.Trim(jsOr(params.Get("deviceType"), str("KIWI_SENSOR")).MustString())
	appKey := upperTrim(jsOr(params.Get("appKey"), str("")).MustString())
	now := jsdate.ISOString(clock())
	scoped := os.Getenv("OSI_SCOPED_ACCESS") == "1"
	validate := func(message string) jsvalue.Value {
		return failedSpecial(s, message, p("step", str("validate")))
	}
	claimFailed := func(message, code string) jsvalue.Value {
		return failedSpecial(s, message, p("step", str("claim")), p("code", str(code)))
	}
	failure := func(problem *provisioningError) jsvalue.Value {
		message := "ChirpStack provisioning failed during " + problem.step + ": " + problem.message()
		if problem.step == "db" {
			message = "Local device save failed: " + problem.message()
		}
		return failedSpecial(s, message, p("step", str(problem.step)), p("grpcStatus", orNil(str(problem.grpcStatus))))
	}

	if raw := params.Get("name"); raw.Kind != jsvalue.Null && raw.Kind != jsvalue.Undefined {
		if normalized, problem := normalizeEntityName(raw); problem != nil {
			log.Printf("CS Register (cloud cmd) rejected the requested name for %s (%s); using the DevEUI as the label", eui, problem.code)
		} else {
			name = normalized
		}
	}
	applicationID, profileID := deviceApplicationID(typeID), deviceProfileID(typeID)
	switch {
	case eui == "":
		return validate("Missing devEui in REGISTER_DEVICE command"), nil
	case applicationID == "" || profileID == "":
		return validate("Unsupported device type or missing ChirpStack application/profile mapping"), nil
	case !hex32(appKey):
		return validate("Missing or invalid AppKey in REGISTER_DEVICE command"), nil
	}

	claimant := trimmedText(jsOr(params.Get("userUuid"), params.Get("user_uuid"), cmd.Get("userUuid"), cmd.Get("user_uuid"), str("")))
	var userID sql.NullFloat64
	var err error
	if claimant != "" {
		err = b.db.QueryRowContext(ctx, "SELECT id FROM users WHERE user_uuid = ? LIMIT 1", claimant).Scan(&userID)
	}
	if !userID.Valid && positiveFinite(s.cloudUserID) && (err == nil || errors.Is(err, sql.ErrNoRows)) {
		err = b.db.QueryRowContext(ctx, "SELECT id FROM users WHERE cloud_user_id = ? LIMIT 1", s.cloudUserID).Scan(&userID)
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return failure(&provisioningError{err: err, step: "chirpstack"}), nil
	}
	if !userID.Valid || math.IsNaN(userID.Float64) || math.IsInf(userID.Float64, 0) {
		return claimFailed("REGISTER_DEVICE principal is not mapped to a local user", "UNKNOWN_PRINCIPAL"), nil
	}
	owner := userID.Float64

	rows, err := queryValues(ctx, b.db, "SELECT id, user_id, type_id, irrigation_zone_id, deleted_at, gateway_device_eui, sync_version, name FROM devices WHERE deveui = ? LIMIT 1", eui)
	if err != nil {
		return failure(&provisioningError{err: err, step: "chirpstack"}), nil
	}
	var existing jsvalue.Value
	ownedBefore := false
	if len(rows) > 0 {
		existing = rows[0]
		if stored := jsOrText(existing.Get("type_id")); stored != "" && stored != typeID {
			return claimFailed("DevEUI "+eui+" is already registered with type "+stored, "TYPE_CONFLICT"), nil
		}
		if u := existing.Get("user_id"); u.Kind != jsvalue.Null && u.Kind != jsvalue.Undefined {
			ownedBefore = true
			if jsNumber(u) != owner {
				return claimFailed("DevEUI "+eui+" is already claimed on this gateway", "ALREADY_CLAIMED"), nil
			}
		}
	}

	var zoneID *float64
	zoneWarning := jsvalue.Nil()
	if requested := trimmedText(jsOr(params.Get("zoneUuid"), params.Get("zone_uuid"), str(""))); scoped && requested != "" {
		var id sql.NullFloat64
		err := b.db.QueryRowContext(ctx, "SELECT id FROM irrigation_zones WHERE zone_uuid = ? AND deleted_at IS NULL LIMIT 1", requested).Scan(&id)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return failure(&provisioningError{err: err, step: "chirpstack"}), nil
		}
		if id.Valid && !math.IsNaN(id.Float64) {
			zoneID = &id.Float64
		} else {
			zoneWarning = str("Unknown or deleted zoneUuid " + requested + "; device registered unassigned")
			log.Printf("CS Register (cloud cmd): %s", zoneWarning.MustString())
		}
	}

	generation := "GEN1"
	if typeID == "STREGA_VALVE" {
		var stored sql.NullString
		err := b.db.QueryRowContext(ctx, "SELECT strega_generation FROM valve_settings WHERE device_eui = ?", eui).Scan(&stored)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			log.Printf("[devices] %s valve_settings generation lookup failed: %v", eui, err)
		} else if upperTrim(stored.String) == "GEN2" {
			generation = "GEN2"
		}
		if existing.Kind == jsvalue.Object {
			existing.Set(p("strega_generation", str(generation)))
		}
		if generation == "GEN2" {
			if gen2 := jsvalue.Trim(os.Getenv("CHIRPSTACK_PROFILE_STREGA_GEN2")); gen2 != "" {
				profileID = gen2
			} else {
				log.Printf("[devices] CHIRPSTACK_PROFILE_STREGA_GEN2 unset; registering %s on the Gen1 profile", eui)
			}
		}
	}

	quote := func(v string) string { return "'" + strings.ReplaceAll(v, "'", "''") + "'" }
	var args []any
	spell := func(n float64) string {
		text, more := sqliteNumberText(n)
		args = append(args, more...)
		return text
	}
	var statement string
	if existing.Kind == jsvalue.Object && scoped {
		next := 0.0
		if v := existing.Get("sync_version"); v.Truthy() {
			next = jsNumber(v)
		}
		gateway := upperTrim(jsOr(existing.Get("gateway_device_eui"), str(s.gateway)).MustString())
		statement = "UPDATE devices SET user_id = " + spell(owner) + ", name = " + quote(name) + ", gateway_device_eui = " + quote(gateway) +
			", chirpstack_app_id = " + quote(applicationID) + ", sync_version = " + spell(next+1) + ", claimed_at = COALESCE(claimed_at, '" + now + "')" +
			", deleted_at = NULL, updated_at = '" + now + "' WHERE deveui = " + quote(eui)
	} else {
		state := "NULL"
		if typeID == "STREGA_VALVE" {
			state = "'CLOSED'"
		}
		statement = "INSERT OR IGNORE INTO devices (deveui,name,type_id,user_id,current_state,target_state,gateway_device_eui,chirpstack_app_id,sync_version,deleted_at,created_at,updated_at,claimed_at) VALUES (" +
			quote(eui) + "," + quote(name) + ",'" + typeID + "'," + spell(owner) + "," + state + "," + state + "," + quote(s.gateway) + "," + quote(applicationID) +
			",1,NULL,'" + now + "','" + now + "','" + now + "')"
	}
	registrationName := name
	if existing.Kind == jsvalue.Object && !scoped {
		if stored := existing.Get("name"); stored.Kind != jsvalue.Null && stored.Kind != jsvalue.Undefined {
			registrationName = stored.MustString()
		}
	}
	joinEUI := ""
	if typeID == "AQUASCOPE_LORAIN" {
		joinEUI = "4943485448592021"
	}
	input := claimInput{userID: int64(owner), deveui: eui, name: registrationName, typeID: typeID, appkey: appKey, stregaGeneration: generation, existing: existing}

	if err := b.db.withReadSnapshot(ctx, func(q farmReadQueries) error { return b.commandEffectAllowed(ctx, q) }); err != nil {
		return jsvalue.Value{}, err
	}
	radio, err := openValveRadio()
	if err != nil {
		return failure(&provisioningError{err: err, step: "chirpstack"}), nil
	}
	defer radio.conn.Close()
	provisioned, problem := radio.ensureDeviceProvisioned(ctx, input, profileID, applicationID, joinEUI)
	if problem != nil {
		return failure(problem), nil
	}
	b.writes.RLock()
	err = b.applyClaimWith(ctx, input, statement, args, generation, now, claimOptions{
		assignZone: zoneID,
		ownedAfter: scoped || existing.Kind != jsvalue.Object,
		fence:      func(ctx context.Context, tx *farmTx) error { return checkCommandPeer(ctx, tx) },
		userUUID:   claimant,
	})
	b.writes.RUnlock()
	if err != nil {
		if provisioned.deviceCreated {
			radio.deleteDeviceBestEffort(context.WithoutCancel(ctx), eui)
		}
		if errors.Is(err, errCommandPeerChanged) {
			return jsvalue.Value{}, err
		}
		return failure(&provisioningError{err: err, step: "db"}), nil
	}
	state := "APPLIED"
	if scoped && ownedBefore {
		state = "ALREADY_REGISTERED"
	}
	extras := []jsvalue.Field{p("state", str(state)), p("deviceEui", str(eui)), p("provisionedInChirpStack", jsvalue.Bool(true))}
	if scoped {
		zone := jsvalue.Nil()
		if zoneID != nil {
			zone = jsvalue.Num(*zoneID)
		}
		extras = append(extras, p("zoneAssignedId", zone), p("zoneWarning", zoneWarning))
	}
	return s.ack("SUCCESS", extras...), nil
}
