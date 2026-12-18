package main

import (
	"context"
	"crypto/sha1"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"osi-edge/internal/auth"
	"osi-edge/internal/httpbody"
	"osi-edge/internal/jsvalue"
)

func init() {
	registerWithCatch("GET", "/api/users", (*backend).adminUsersList, authCoercionCatch)
	registerWithCatch("POST", "/api/users", adminAccountHandler("create"), authCoercionCatch)
	registerWithCatch("POST", "/api/users/:uuid/password-reset", adminAccountHandler("password-reset"), authCoercionCatch)
	registerWithCatch("PUT", "/api/users/:uuid/role", adminAccountHandler("role"), authCoercionCatch)
	registerWithCatch("PUT", "/api/users/:uuid/disabled", adminAccountHandler("disabled"), authCoercionCatch)
}

func (b *backend) adminUsersList(w http.ResponseWriter, r *http.Request, _ params, _ httpbody.Body) {
	// The shared HTTP middleware runs the sign-in step before this flag check.
	if !scopedAccess() {
		adminUsersMessage(w, r, http.StatusNotFound, "Not found")
		return
	}
	session, failure := auth.VerifyBearer(r.Header.Get("Authorization"), time.Now().UnixMilli(), b.authSecret)
	if failure != nil {
		adminUsersMessage(w, r, failure.Status, failure.Message)
		return
	}

	ctx := r.Context()
	_, status, err := freshAdmin(ctx, b.db, session.UserID, session.Username.MustString())
	if err != nil {
		adminUsersListDBError(w, r, err)
		return
	}
	if status != 0 {
		adminUsersMessage(w, r, status, http.StatusText(status))
		return
	}

	// Express also dispatches HEAD, case variants and a trailing slash to the
	// router. The router uses a literal method and path check after auth.
	if r.Method != http.MethodGet || requestTargetPath(r) != "/api/users" {
		adminUsersMessage(w, r, http.StatusNotFound, "Not found")
		return
	}
	users, err := b.readAdminUsers(ctx)
	if err != nil {
		adminUsersListDBError(w, r, err)
		return
	}
	adminUsersRespond(w, r, http.StatusOK, jsvalue.Property("users", users))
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

func adminUsersListDBError(w http.ResponseWriter, r *http.Request, err error) {
	text := zoneDBMessage(err)
	status := http.StatusInternalServerError
	if strings.Contains(text, "SQLITE_CONSTRAINT") || strings.Contains(text, "UNIQUE constraint") {
		status = http.StatusConflict
	}
	adminUsersMessage(w, r, status, text)
}

var adminUsersCallbackCharacters = regexp.MustCompile(`[^\[\]A-Za-z0-9_$.]`)

func adminUsersMessage(w http.ResponseWriter, r *http.Request, status int, message string) {
	adminUsersRespond(w, r, status, jsvalue.Property("message", jsvalue.Str(message)))
}

// The pinned Node-RED HTTP Response node sends router objects with Express
// jsonp(). Match that formatter after routing and authorization.
func adminUsersRespond(w http.ResponseWriter, r *http.Request, status int, fields ...jsvalue.Field) {
	serialized, err := jsvalue.Stringify(jsvalue.Obj(fields...))
	if err != nil {
		panic(err)
	}
	body, mediaType := string(serialized), "application/json"
	callback := httpbody.ParseQuery(r.URL.RawQuery).Get("callback")
	if callback.Kind == jsvalue.Array && len(callback.List) != 0 {
		callback = callback.List[0]
	}
	if callback.Kind == jsvalue.String && len(callback.Text) != 0 {
		name := adminUsersCallbackCharacters.ReplaceAllString(callback.MustString(), "")
		body = strings.NewReplacer("\u2028", "\\u2028", "\u2029", "\\u2029").Replace(body)
		body = "/**/ typeof " + name + " === 'function' && " + name + "(" + body + ");"
		mediaType = "text/javascript"
	}

	sum := sha1.Sum([]byte(body))
	tag := fmt.Sprintf(`W/"%x-%s"`, len(body), base64.RawStdEncoding.EncodeToString(sum[:]))
	headers := w.Header()
	headers.Set("ETag", tag)
	headers.Set("X-Content-Type-Options", "nosniff")
	headers.Set("Access-Control-Allow-Origin", "*")
	headers.Set("Access-Control-Allow-Methods", "GET,POST,PUT,DELETE,OPTIONS")
	headers.Set("Access-Control-Allow-Headers", "Content-Type,Authorization")

	noneMatch := strings.Join(r.Header.Values("If-None-Match"), ",")
	cacheControl := strings.Join(r.Header.Values("Cache-Control"), ",")
	if r.Method == http.MethodGet && status == http.StatusOK && noneMatch != "" && r.Header.Get("If-Modified-Since") == "" &&
		!guiNoCache(cacheControl) && guiETagMatches(noneMatch, tag) {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	headers.Set("Content-Length", strconv.Itoa(len(body)))
	sendText(w, status, mediaType, body)
}

// The account router checks the current role even when /api/me has a cached scope.
func freshAdmin(ctx context.Context, db farmReadQueries, id float64, username string) (storedValue, int, error) {
	var uuid storedValue
	err := db.QueryRowContext(ctx, "SELECT user_uuid FROM users WHERE id=? AND username=? LIMIT 1", id, username).Scan(&uuid)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return uuid, 0, err
	}
	if !uuid.truthy() {
		return uuid, http.StatusUnauthorized, nil
	}
	scope, err := loadUserScope(ctx, db, uuid)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return uuid, 0, err
	}
	if err != nil || scope.disabled || !scope.roleValue.is("admin") {
		return uuid, http.StatusForbidden, nil
	}
	return uuid, 0, nil
}
