package main

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"time"

	"osi-edge/internal/auth"
	"osi-edge/internal/httpbody"
	"osi-edge/internal/jsvalue"
)

// PUT /api/devices/:deveui/{temp,dendro,rain-gauge,flow-meter,reference-tree}:
// the flag nodes and dendro-ref-tree-fn behind scoped-device-config-guard.
// None of them sends a downlink.

func init() {
	for _, flag := range deviceSensorFlags {
		register("PUT", "/api/devices/:deveui"+flag.suffix,
			func(b *backend, w http.ResponseWriter, r *http.Request, p params, body httpbody.Body) {
				b.putDeviceSensorFlag(w, r, p, body, flag)
			})
	}
	register("PUT", "/api/devices/:deveui/reference-tree", (*backend).putDeviceSensorReferenceTree)
	// dendro-cors-fn answers 204 with the headers zoneEnvOptions sends.
	register("OPTIONS", "/api/devices/:deveui/reference-tree", (*backend).zoneEnvOptions)
}

// deviceSensorFlag is one of the four routes that set a devices flag from
// body.enabled. The column name is also the response key.
type deviceSensorFlag struct{ suffix, column string }

var deviceSensorFlags = []deviceSensorFlag{
	{"/temp", "temp_enabled"},
	{"/dendro", "dendro_enabled"},
	{"/rain-gauge", "rain_gauge_enabled"},
	{"/flow-meter", "flow_meter_enabled"},
}

// deviceSensorGuard is scoped-device-config-guard. Its path comparison is
// case-sensitive and runs with scoped access off too. It compares the raw path
// with the decoded DevEUI, so no percent-encoded DevEUI (a NUL included)
// reaches a node. It has answered the request when it returns false.
func (b *backend) deviceSensorGuard(w http.ResponseWriter, r *http.Request, p params, suffix string) bool {
	return b.deviceConfigGuard(w, r, p, suffix, b.assertFreshDeviceAccess)
}

// deviceConfigGuard is the guard with the route's device access rule.
func (b *backend) deviceConfigGuard(w http.ResponseWriter, r *http.Request, p params, suffix string, access deviceAccessCheck) bool {
	if requestTargetPath(r) != "/api/devices/"+p["deveui"]+suffix {
		message(w, 404, "Device config route not found")
		return false
	}
	if !scopedAccess() {
		return true
	}
	problem := b.deviceSensorScope(r, upperTrim(p["deveui"]), access)
	if problem == nil {
		return true
	}
	text := problem.message
	switch problem.status {
	case 404:
		text = "Device not found"
	case 403:
		text = "Forbidden"
	}
	message(w, problem.status, text)
	return false
}

// deviceSensorScope is the guard's scoped branch, in its order: token,
// account, fresh role, write role, then device access.
func (b *backend) deviceSensorScope(r *http.Request, deveui string, access deviceAccessCheck) *scopeProblem {
	session, failure := auth.VerifyBearer(r.Header.Get("Authorization"), time.Now().UnixMilli(), b.authSecret)
	if failure != nil {
		return &scopeProblem{failure.Status, failure.Message}
	}
	ctx := r.Context()
	var uuid, role storedValue
	err := b.db.QueryRowContext(ctx, "SELECT user_uuid, role FROM users WHERE id = ? AND username = ? LIMIT 1",
		session.UserID, session.Username.MustString()).Scan(&uuid, &role)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && !uuid.truthy()) {
		return &scopeProblem{401, "Unauthorized"}
	}
	if err != nil {
		return &scopeProblem{500, zoneDBMessage(err)}
	}
	user, problem := b.assertFreshRole(ctx, uuid, role)
	if problem != nil {
		return problem
	}
	if !scopeCanMutate(user.role) {
		return &scopeProblem{403, "insufficient role"}
	}
	_, problem = access(ctx, uuid, deveui)
	return problem
}

// deviceSensorSession is the verifyBearer copy inside the flag and
// dendrometer nodes, which runs in both modes and answers a refusal through
// device-api-catch.
func (b *backend) deviceSensorSession(w http.ResponseWriter, r *http.Request) (auth.Session, bool) {
	session, failure := auth.VerifyBearer(r.Header.Get("Authorization"), time.Now().UnixMilli(), b.authSecret)
	if failure != nil {
		zoneLegacyAuthFailure(w, failure)
		return auth.Session{}, false
	}
	return session, true
}

func (b *backend) putDeviceSensorFlag(w http.ResponseWriter, r *http.Request, p params, body httpbody.Body, flag deviceSensorFlag) {
	if !b.deviceSensorGuard(w, r, p, flag.suffix) {
		return
	}
	session, ok := b.deviceSensorSession(w, r)
	if !ok {
		return
	}
	deveui := upperTrim(p["deveui"])
	if deveui == "" {
		message(w, 400, "Missing deveui")
		return
	}
	// body.enabled === true || body.enabled === 1; everything else turns off.
	enabled := 0
	if v := body.Value.Get("enabled"); v.Kind == jsvalue.Boolean && v.Bool || v.Kind == jsvalue.Number && v.Num == 1 {
		enabled = 1
	}
	where, args := "deveui=?", []any{enabled, deveui}
	// Scoped access drops the owner filter: the guard has checked the device.
	// A soft-deleted device is not filtered out, as in the flow.
	if !scopedAccess() {
		owner, ownerArgs := sqliteNumberText(session.UserID)
		where += " AND user_id=" + owner
		args = append(args, ownerArgs...)
	}
	var stored storedValue
	ctx := r.Context()
	err := b.db.withImmediateTx(ctx, func(conn *farmConn) error {
		return conn.QueryRowContext(ctx, "UPDATE devices SET "+flag.column+
			"=?, updated_at=strftime('%Y-%m-%dT%H:%M:%fZ','now'), sync_version=COALESCE(sync_version,0)+1 WHERE "+
			where+" RETURNING "+flag.column, args...).Scan(&stored)
	})
	switch {
	case errors.Is(err, sql.ErrNoRows):
		message(w, 404, "Device not found")
	case err != nil:
		deviceAPISQLFailure(w, err)
	default:
		respond(w, 200, jsvalue.Property(flag.column, stored.json()))
	}
}

// deviceSensorTreeRespond is dendro-ref-tree-fn's answer: its response node
// adds no headers of its own.
func deviceSensorTreeRespond(w http.ResponseWriter, status int, fields ...jsvalue.Field) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	sendJSON(w, status, jsvalue.Obj(fields...))
}

func deviceSensorTreeError(w http.ResponseWriter, status int, text string) {
	deviceSensorTreeRespond(w, status, jsvalue.Property("error", jsvalue.Str(text)))
}

func (b *backend) putDeviceSensorReferenceTree(w http.ResponseWriter, r *http.Request, p params, body httpbody.Body) {
	if !b.deviceSensorGuard(w, r, p, "/reference-tree") {
		return
	}
	session, failure := auth.VerifyBearer(r.Header.Get("Authorization"), time.Now().UnixMilli(), b.authSecret)
	if failure != nil {
		// A null payload throws inside the node's own try.
		status, text := failure.Status, failure.Message
		if signedNullPayload(failure) {
			status = 500
		}
		if status >= 500 {
			text = "Internal error"
		}
		deviceSensorTreeError(w, status, text)
		return
	}
	// This node does not trim the DevEUI.
	deveui := jsvalue.Upper(p["deveui"])
	reference := 0
	if body.Value.Get("is_reference_tree").Truthy() {
		reference = 1
	}
	where, args := "deveui = ?", []any{deveui}
	if !scopedAccess() {
		where, args = where+" AND user_id = ?", append(args, session.UserID)
	}
	err := b.setDeviceSensorReferenceTree(r.Context(), reference, where, args)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		deviceSensorTreeError(w, 404, "Device not found")
	case err != nil:
		deviceSensorTreeError(w, 500, zoneDBMessage(err))
	default:
		deviceSensorTreeRespond(w, 200, jsvalue.Property("success", jsvalue.Bool(true)),
			jsvalue.Property("deveui", jsvalue.Str(deveui)),
			jsvalue.Property("is_reference_tree", jsvalue.Num(float64(reference))))
	}
}

// setDeviceSensorReferenceTree is the node's select and update. It answers
// sql.ErrNoRows when the predicate matches no device. The node leaves
// updated_at alone.
func (b *backend) setDeviceSensorReferenceTree(ctx context.Context, reference int, where string, args []any) error {
	return b.db.withImmediateTx(ctx, func(conn *farmConn) error {
		if err := conn.QueryRowContext(ctx, "SELECT deveui FROM devices WHERE "+where, args...).Scan(new(storedValue)); err != nil {
			return err
		}
		result, err := conn.ExecContext(ctx,
			"UPDATE devices SET is_reference_tree = ?, sync_version = COALESCE(sync_version, 0) + 1 WHERE "+where,
			append([]any{reference}, args...)...)
		if err != nil {
			return err
		}
		changed, err := result.RowsAffected()
		if err == nil && changed == 0 {
			err = sql.ErrNoRows
		}
		return err
	})
}
