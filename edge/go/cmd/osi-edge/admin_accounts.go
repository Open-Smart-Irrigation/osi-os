package main

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"osi-edge/internal/auth"
	"osi-edge/internal/httpbody"
	"osi-edge/internal/jsvalue"
)

type adminAccountChange struct {
	action, target, now  string
	username, role, hash string
	disabled             bool
}

type adminRefusal struct {
	status  int
	message string
	code    string
}

func (e *adminRefusal) Error() string { return e.message }

func adminRefuse(status int, msg string) error {
	return &adminRefusal{status: status, message: msg}
}

func adminAccountFailure(w http.ResponseWriter, r *http.Request, err error, reset bool) {
	var refusal *adminRefusal
	var conversion *jsvalue.JSError
	switch {
	case errors.As(err, &refusal):
		if refusal.code != "" {
			adminUsersRespond(w, r, refusal.status, jsvalue.Property("code", jsvalue.Str(refusal.code)), jsvalue.Property("message", jsvalue.Str(refusal.message)))
			return
		}
		adminUsersMessage(w, r, refusal.status, refusal.message)
	case errors.As(err, &conversion):
		adminUsersMessage(w, r, 500, conversion.Message)
	case reset:
		adminUsersMessage(w, r, 500, "The password reset could not be completed. Reload the user list before trying again.")
	default:
		adminUsersListDBError(w, r, err)
	}
}

func adminAccountHandler(action string) handlerFunc {
	return func(b *backend, w http.ResponseWriter, r *http.Request, p params, body httpbody.Body) {
		if !scopedAccess() {
			adminUsersMessage(w, r, 404, "Not found")
			return
		}
		session, failure := auth.VerifyBearer(r.Header.Get("Authorization"), time.Now().UnixMilli(), b.authSecret)
		if failure != nil {
			adminUsersMessage(w, r, failure.Status, failure.Message)
			return
		}
		ctx := r.Context()
		name := session.Username.MustString()
		actor, denied, err := freshAdmin(ctx, b.db, session.UserID, name)
		if err != nil {
			adminUsersListDBError(w, r, err)
			return
		}
		if denied != 0 {
			adminUsersMessage(w, r, denied, http.StatusText(denied))
			return
		}

		// Express dispatches case variants and trailing slashes to the same node.
		// Its literal path checks happen only after checking the actor.
		path := requestTargetPath(r)
		if action == "create" && path != "/api/users" || action != "create" && (!strings.HasPrefix(path, "/api/users/") || !strings.HasSuffix(path, "/"+action)) {
			adminUsersMessage(w, r, 404, "Not found")
			return
		}
		change := adminAccountChange{action: action, target: jsvalue.Trim(p["uuid"]), now: timestamp()}
		reset := action == "password-reset"
		if err := change.prepare(ctx, b.db, body.Value); err != nil {
			adminAccountFailure(w, r, err, reset)
			return
		}

		// Hash outside the writer gate, then verify the same actor still holds
		// admin rights on the connection that will perform the update.
		err = b.db.withImmediateTx(ctx, func(tx *farmConn) error {
			current, status, err := freshAdmin(ctx, tx, session.UserID, name)
			if err != nil {
				return err
			}
			if !storedStrictEqual(actor, current) {
				return adminRefuse(401, "Unauthorized")
			}
			if status != 0 {
				return adminRefuse(status, http.StatusText(status))
			}
			return change.apply(ctx, tx)
		})
		if err != nil {
			// A failed rollback joins the original error. Do not report an ordinary
			// reset refusal if SQLite could not confirm rollback.
			if _, joined := err.(interface{ Unwrap() []error }); reset && joined {
				err = errors.New("password reset rollback failed")
			}
			adminAccountFailure(w, r, err, reset)
			return
		}
		if !reset {
			b.invalidateScope(storedOf(change.target))
		}
		change.respond(w, r)
	}
}

func (c *adminAccountChange) prepare(ctx context.Context, db farmReadQueries, body jsvalue.Value) error {
	if c.action == "disabled" {
		value := body.Get("disabled")
		if value.Kind != jsvalue.Boolean {
			return adminRefuse(400, "disabled must be boolean")
		}
		c.disabled = value.Bool
		return nil
	}
	var password jsvalue.Value
	var err error
	if c.action == "create" {
		name, err := body.Get("username").OrEmpty().CoerceTrimmedString()
		if err != nil {
			return err
		}
		c.username = name.MustString()
	}
	if c.action != "role" {
		value := body.Get("password")
		if c.action == "password-reset" && !value.Truthy() {
			value = body.Get("temporary_password")
		}
		password, err = value.OrEmpty().StringValue()
		if err != nil {
			return err
		}
	}
	if c.action == "create" || c.action == "role" {
		role := body.Get("role")
		if c.action == "create" && !role.Truthy() {
			role = jsvalue.Str("researcher")
		}
		text, err := role.OrEmpty().CoerceTrimmedString()
		if err != nil {
			return err
		}
		c.role = jsvalue.Lower(text.MustString())
		valid := c.role == "admin" || c.role == "researcher" || c.role == "viewer"
		if c.action == "role" {
			if !valid {
				return adminRefuse(400, "Invalid role")
			}
			return nil
		}
		if !valid || c.username == "" || len(password.Text) < 6 {
			return adminRefuse(400, "Valid username, password, and role are required")
		}
		id, err := uuid.NewRandom()
		if err != nil {
			return err
		}
		c.target = id.String()
	} else {
		if len(password.Text) < 6 {
			return adminRefuse(400, "Password must be at least 6 characters")
		}
		if err := c.requireLocal(ctx, db); err != nil {
			return err
		}
	}
	c.hash, err = auth.NewPasswordHash(password)
	return err
}

func (c adminAccountChange) requireLocal(ctx context.Context, db farmReadQueries) error {
	var mode storedValue
	err := db.QueryRowContext(ctx, "SELECT auth_mode FROM users WHERE user_uuid=? LIMIT 1", c.target).Scan(&mode)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return adminRefuse(404, "User not found")
	case err != nil:
		return err
	case mode.is("local"):
		return nil
	case mode.is("server"):
		return &adminRefusal{409, "This account uses linked sign-in. Its password cannot be reset on this gateway. Ask the linked-identity administrator for the approved recovery process.", "linked_account_password_reset_unsupported"}
	default:
		return adminRefuse(500, "The account sign-in type is not recognized. The password was not changed.")
	}
}

// The scope helper counts only enabled administrators. Self-demotion and
// self-disable are permitted when another enabled administrator remains.
const otherAdminGuard = "(SELECT COUNT(*) FROM users WHERE role='admin' AND disabled_at IS NULL) > 1"

func (c adminAccountChange) apply(ctx context.Context, tx *farmConn) error {
	var result sql.Result
	var err error
	var conflict string
	switch c.action {
	case "create":
		_, err = tx.ExecContext(ctx, `INSERT INTO users
 (username,password_hash,created_at,updated_at,user_uuid,role,edge_originated,sync_version)
 VALUES(?,?,?,?,?,?,1,1)`, c.username, c.hash, c.now, c.now, c.target, c.role)
		return err
	case "password-reset":
		if err := c.requireLocal(ctx, tx); err != nil {
			return err
		}
		result, err = tx.ExecContext(ctx, `UPDATE users SET password_hash=?,updated_at=?,sync_version=sync_version+1
 WHERE user_uuid=? AND auth_mode='local'`, c.hash, timestamp(), c.target) // write time, as the reference (#876)
	case "role":
		conflict = "Cannot remove the last enabled admin"
		result, err = tx.ExecContext(ctx, `UPDATE users SET role=?,updated_at=?,sync_version=sync_version+1 WHERE user_uuid=?
 AND (role!='admin' OR ?='admin' OR disabled_at IS NOT NULL OR `+otherAdminGuard+")", c.role, c.now, c.target, c.role)
	case "disabled":
		conflict = "Cannot disable the last enabled admin"
		if c.disabled {
			result, err = tx.ExecContext(ctx, `UPDATE users SET updated_at=?,sync_version=sync_version+1,disabled_at=strftime('%Y-%m-%dT%H:%M:%fZ','now')
 WHERE user_uuid=? AND disabled_at IS NULL AND (role!='admin' OR `+otherAdminGuard+")", c.now, c.target)
		} else {
			result, err = tx.ExecContext(ctx, "UPDATE users SET disabled_at=NULL,updated_at=?,sync_version=sync_version+1 WHERE user_uuid=?", c.now, c.target)
		}
	default:
		return errors.New("unknown account operation")
	}
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil || n == 1 {
		return err
	}
	if c.action == "password-reset" {
		if n == 0 {
			if err := c.requireLocal(ctx, tx); err != nil {
				return err
			}
		}
		return errors.New("unexpected password reset count")
	}
	var found int
	err = tx.QueryRowContext(ctx, "SELECT 1 FROM users WHERE user_uuid=?", c.target).Scan(&found)
	if errors.Is(err, sql.ErrNoRows) {
		return adminRefuse(404, "User not found")
	}
	if err != nil {
		return err
	}
	return adminRefuse(409, conflict)
}

func (c adminAccountChange) respond(w http.ResponseWriter, r *http.Request) {
	id := jsvalue.Property("user_uuid", jsvalue.Str(c.target))
	success := jsvalue.Property("success", jsvalue.Bool(true))
	switch c.action {
	case "create":
		adminUsersRespond(w, r, 201, jsvalue.Property("username", jsvalue.Str(c.username)), id,
			jsvalue.Property("role", jsvalue.Str(c.role)), jsvalue.Property("disabled_at", jsvalue.Nil()),
			jsvalue.Property("created_at", jsvalue.Str(c.now)), jsvalue.Property("auth_mode", jsvalue.Str("local")))
	case "role":
		adminUsersRespond(w, r, 200, success, id, jsvalue.Property("role", jsvalue.Str(c.role)))
	case "disabled":
		adminUsersRespond(w, r, 200, success, id, jsvalue.Property("disabled", jsvalue.Bool(c.disabled)))
	case "password-reset":
		adminUsersRespond(w, r, 200, success)
	}
}
