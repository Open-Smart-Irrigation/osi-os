package main

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"strings"
	"time"

	"osi-edge/internal/auth"
	"osi-edge/internal/httpbody"
	"osi-edge/internal/jsvalue"
)

func init() {
	registerWithCatch("GET", "/api/users", (*backend).adminUsersList, authCoercionCatch)
}

func (b *backend) adminUsersList(w http.ResponseWriter, r *http.Request, _ params, _ httpbody.Body) {
	// The shared HTTP middleware runs the sign-in step before this flag check.
	if !scopedAccess() {
		message(w, http.StatusNotFound, "Not found")
		return
	}
	session, failure := auth.VerifyBearer(r.Header.Get("Authorization"), time.Now().UnixMilli(), b.authSecret)
	if failure != nil {
		message(w, failure.Status, failure.Message)
		return
	}

	ctx := r.Context()
	var uuid, actorRole storedValue
	err := b.db.QueryRowContext(ctx, "SELECT user_uuid, role FROM users WHERE id=? AND username=? LIMIT 1",
		session.UserID, session.Username.MustString()).Scan(&uuid, &actorRole)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		adminUsersListDBError(w, err)
		return
	}
	if !uuid.truthy() {
		message(w, http.StatusUnauthorized, "Unauthorized")
		return
	}

	// scoped-admin-account-router uses the role from scope.assertFreshRole,
	// which reloads the account and its current grants.
	scope, err := b.loadScope(ctx, uuid)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		adminUsersListDBError(w, err)
		return
	}
	if err != nil || scope.disabled || !scope.roleValue.is("admin") {
		message(w, http.StatusForbidden, "Forbidden")
		return
	}

	// Express also dispatches HEAD, case variants and a trailing slash to the
	// router. The router uses a literal method and path check after auth.
	if r.Method != http.MethodGet || requestTargetPath(r) != "/api/users" {
		message(w, http.StatusNotFound, "Not found")
		return
	}
	users, err := b.readAdminUsers(ctx)
	if err != nil {
		adminUsersListDBError(w, err)
		return
	}
	respond(w, http.StatusOK, jsvalue.Property("users", users))
}

func (b *backend) readAdminUsers(ctx context.Context) (jsvalue.Value, error) {
	rows, err := b.db.QueryContext(ctx, `
		SELECT username, user_uuid, role, disabled_at, created_at,
			CASE auth_mode WHEN 'local' THEN 'local' WHEN 'server' THEN 'server' ELSE 'unknown' END AS auth_mode
		FROM users ORDER BY username`)
	if err != nil {
		return jsvalue.Value{}, err
	}
	defer rows.Close()

	var users []jsvalue.Value
	for rows.Next() {
		var username, uuid, role, disabled, created, mode storedValue
		if err := rows.Scan(&username, &uuid, &role, &disabled, &created, &mode); err != nil {
			return jsvalue.Value{}, err
		}
		users = append(users, jsvalue.Obj(
			jsvalue.Property("username", username.json()),
			jsvalue.Property("user_uuid", uuid.json()),
			jsvalue.Property("role", role.json()),
			jsvalue.Property("disabled_at", disabled.json()),
			jsvalue.Property("created_at", created.json()),
			jsvalue.Property("auth_mode", mode.json()),
		))
	}
	return jsvalue.Arr(users...), rows.Err()
}

func adminUsersListDBError(w http.ResponseWriter, err error) {
	text := zoneDBMessage(err)
	status := http.StatusInternalServerError
	if strings.Contains(text, "SQLITE_CONSTRAINT") || strings.Contains(text, "UNIQUE constraint") {
		status = http.StatusConflict
	}
	message(w, status, text)
}
