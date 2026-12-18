package main

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"strings"

	"osi-edge/internal/auth"
	"osi-edge/internal/httpbody"
	"osi-edge/internal/jsvalue"
)

// The three PUTs of network-api-handler, over osi-network-api and
// osi-installation-location-helper. Each request authorizes and writes inside
// one immediate transaction. They store operator assertions; the seed's
// triggers queue them in sync_outbox. No radio command or cloud call is made.

func init() {
	registerWithCatch("PUT", "/api/devices/:deveui/installation-location", (*backend).putNetworkInstallationLocation, networkWriteCatch)
	registerWithCatch("PUT", "/api/devices/:deveui/radio-configuration", (*backend).putNetworkRadioConfiguration, networkWriteCatch)
	registerWithCatch("PUT", "/api/gateway/location", (*backend).putNetworkGatewayLocation, networkWriteCatch)
}

// networkWriteProblem is a refusal with the status the module gave it.
type networkWriteProblem struct {
	status int
	text   string
}

func (p *networkWriteProblem) Error() string { return p.text }

func networkWriteRefuse(status int, text string) error {
	return &networkWriteProblem{status, text}
}

// networkWriteMessage is the thrown error's message: a conversion's without
// its name, a SQLite error's as node-sqlite3 words it.
func networkWriteMessage(err error) string {
	var thrown *jsvalue.JSError
	if errors.As(err, &thrown) {
		return thrown.Message
	}
	return zoneDBMessage(err)
}

func networkWriteRespond(w http.ResponseWriter, status int, text string) {
	sendJSON(w, status, jsvalue.Obj(jsvalue.Property("error", jsvalue.Str(text))))
}

// networkWriteFail is handleRequest's catch: a refusal keeps its status, any
// other error is a 500.
func networkWriteFail(w http.ResponseWriter, err error) {
	status := http.StatusInternalServerError
	var problem *networkWriteProblem
	if errors.As(err, &problem) {
		status = problem.status
	}
	networkWriteRespond(w, status, networkWriteMessage(err))
}

func networkWriteCatch(w http.ResponseWriter, err *jsvalue.JSError) {
	networkWriteRespond(w, 500, err.Message)
}

func (b *backend) networkWriteSession(w http.ResponseWriter, r *http.Request) (auth.Session, bool) {
	session, failure := b.zoneBearer(r)
	if failure != nil {
		networkWriteRespond(w, failure.Status, failure.Message)
		return auth.Session{}, false
	}
	return session, true
}

// networkWriteActor is actor(): the token's enabled account. Outside scoped
// mode every account counts as admin.
func networkWriteActor(ctx context.Context, tx *farmConn, session auth.Session) (uuid, role storedValue, err error) {
	var disabled storedValue
	err = tx.QueryRowContext(ctx, "SELECT user_uuid, role, disabled_at FROM users WHERE id=? AND username=? LIMIT 1",
		session.UserID, session.Username.MustString()).Scan(&uuid, &role, &disabled)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && disabled.truthy()) {
		return uuid, role, networkWriteRefuse(403, "account disabled")
	}
	if !scopedAccess() {
		role = storedOf("admin")
	}
	return uuid, role, err
}

// networkWriteInstallation is activeInstallation().
func networkWriteInstallation(ctx context.Context, tx *farmConn) (installation, gateway storedValue, err error) {
	err = tx.QueryRowContext(ctx, "SELECT installation_uuid,current_gateway_device_eui FROM installation_identity WHERE singleton_id=1 AND recovery_state='ACTIVE'").
		Scan(&installation, &gateway)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && !gateway.truthy()) {
		return installation, gateway, networkWriteRefuse(503, "active installation unavailable")
	}
	return installation, gateway, err
}

// networkWriteAccess is what an authorized device write takes from the reads:
// gateway is the device's own, else the installation's current one.
type networkWriteAccess struct {
	actor, installation, gateway storedValue
}

// networkWriteDeviceAccess is authorize() with write set. It repeats the
// scope rule of the two GETs over the transaction, because their helpers read
// through the shared gate that the transaction holds.
func networkWriteDeviceAccess(ctx context.Context, tx *farmConn, session auth.Session, eui string) (networkWriteAccess, error) {
	var access networkWriteAccess
	userUUID, role, err := networkWriteActor(ctx, tx, session)
	if err != nil {
		return access, err
	}
	installation, current, err := networkWriteInstallation(ctx, tx)
	if err != nil {
		return access, err
	}
	gateway, role, err := networkDeviceAccess(ctx, tx, eui, userUUID, role, current)
	if err != nil {
		return access, err
	}
	if !scopeCanMutate(role) {
		return access, networkWriteRefuse(403, "insufficient role")
	}
	if !gateway.truthy() {
		gateway = current
	}
	return networkWriteAccess{actor: userUUID, installation: installation, gateway: gateway}, nil
}

// networkDeviceAccess is authorize()'s device rule: the device exists, belongs
// to this gateway or to none and, in scoped mode, is inside the actor's scope.
// It returns the device's stored gateway and the role that then applies.
func networkDeviceAccess(ctx context.Context, tx *farmConn, eui any, userUUID, role, current storedValue) (gateway, granted storedValue, err error) {
	err = tx.QueryRowContext(ctx, "SELECT gateway_device_eui FROM devices WHERE deveui=? AND deleted_at IS NULL", eui).Scan(&gateway)
	if errors.Is(err, sql.ErrNoRows) {
		return gateway, role, networkWriteRefuse(404, "device not found")
	}
	if err != nil {
		return gateway, role, err
	}
	if assigned := jsvalue.Upper(gateway.orString("")); assigned != "" && assigned != jsvalue.Upper(current.jsString()) {
		return gateway, role, networkWriteRefuse(403, "device belongs to another gateway")
	}
	if !scopedAccess() {
		return gateway, role, nil
	}
	var typeID, zoneUUID storedValue
	err = tx.QueryRowContext(ctx, `
		SELECT d.type_id, iz.zone_uuid
		  FROM devices d LEFT JOIN irrigation_zones iz
		    ON iz.id = d.irrigation_zone_id AND iz.deleted_at IS NULL
		 WHERE d.deveui = ? AND d.deleted_at IS NULL`, eui).Scan(&typeID, &zoneUUID)
	if errors.Is(err, sql.ErrNoRows) {
		return gateway, role, networkWriteRefuse(403, "forbidden")
	}
	if err != nil {
		return gateway, role, err
	}
	scope, err := loadUserScope(ctx, tx, userUUID)
	if errors.Is(err, sql.ErrNoRows) {
		return gateway, role, networkWriteRefuse(403, "unknown user")
	}
	if err != nil {
		return gateway, role, err
	}
	if scope.disabled {
		return gateway, role, networkWriteRefuse(403, "account disabled")
	}
	if !typeID.is("SENSECAP_S2120") && !typeID.is("AQUASCOPE_LORAIN") &&
		(!zoneUUID.truthy() || !scopeKeyHas(scope.zoneKeys, zoneUUID)) {
		return gateway, role, networkWriteRefuse(403, "forbidden")
	}
	if scope.roleValue.truthy() {
		role = scope.roleValue
	}
	return gateway, role, nil
}

func (b *backend) putNetworkInstallationLocation(w http.ResponseWriter, r *http.Request, p params, body httpbody.Body) {
	b.putNetworkRevision(w, r, p, body, networkLocationRevision)
}

func (b *backend) putNetworkRadioConfiguration(w http.ResponseWriter, r *http.Request, p params, body httpbody.Body) {
	b.putNetworkRevision(w, r, p, body, networkRadioRevision)
}

func (b *backend) putNetworkRevision(w http.ResponseWriter, r *http.Request, p params, body httpbody.Body, kind networkRevisionKind) {
	session, ok := b.networkWriteSession(w, r)
	if !ok {
		return
	}
	// Express dispatch is permissive, but the module matches the original path
	// case-sensitively and without a trailing slash.
	rest, prefix := strings.CutPrefix(requestTargetPath(r), "/api/devices/")
	_, suffix, separator := strings.Cut(rest, "/")
	if !prefix || !separator || suffix != kind.route {
		networkWriteRespond(w, 404, "network API route not found")
		return
	}
	eui := upperTrim(p["deveui"])
	if !hex16.MatchString(eui) {
		networkWriteRespond(w, 400, "invalid device EUI")
		return
	}

	ctx := r.Context()
	var saved jsvalue.Value
	var replayed, saving bool
	err := b.db.withImmediateTx(ctx, func(tx *farmConn) error {
		access, err := networkWriteDeviceAccess(ctx, tx, session, eui)
		if err != nil {
			return err
		}
		saving = true
		saved, replayed, err = networkWriteRevision(ctx, tx, kind, eui, access, body.Value)
		return err
	})
	switch {
	case err != nil && saving:
		// Everything saveLocation or saveRadioConfiguration throws, the commit
		// included, is a conflict or a bad request.
		text := networkWriteMessage(err)
		status := http.StatusBadRequest
		if networkWriteConflict.MatchString(text) {
			status = http.StatusConflict
		}
		networkWriteRespond(w, status, text)
	case err != nil:
		networkWriteFail(w, err)
	case replayed:
		sendJSON(w, http.StatusOK, saved)
	default:
		sendJSON(w, http.StatusCreated, saved)
	}
}
