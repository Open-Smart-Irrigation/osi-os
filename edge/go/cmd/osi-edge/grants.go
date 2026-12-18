package main

import (
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"net/http"
	"os"
	"strings"
	"time"

	"osi-edge/internal/auth"
	"osi-edge/internal/httpbody"
	"osi-edge/internal/jsvalue"
)

func init() {
	for _, kind := range []string{"zone", "plot"} {
		path := "/api/grants/" + kind
		registerWithCatch("POST", path, grantHandler(kind), authCoercionCatch)
		registerWithCatch("DELETE", path+"/:assignmentUuid", grantHandler(kind), authCoercionCatch)
	}
}

// Only the two registered kinds supply SQL identifiers. The existing assignment
// triggers own event creation, including the scoped_access_emit switch.
func grantHandler(kind string) handlerFunc {
	path := "/api/grants/" + kind
	table, column := "user_"+kind+"_assignments", kind+"_uuid"
	resources := "irrigation_zones"
	if kind == "plot" {
		resources = "journal_plots"
	}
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
		var target storedValue
		var fields []jsvalue.Field
		var status int
		var message string
		err := b.db.withImmediateTx(ctx, func(tx *farmConn) error {
			actor, denied, err := freshAdmin(ctx, tx, session.UserID, session.Username.MustString())
			if err != nil {
				return err
			}
			if denied != 0 {
				status, message = denied, http.StatusText(denied)
				return nil
			}
			raw := requestTargetPath(r)
			now := timestamp()
			switch {
			case r.Method == "POST" && raw == path:
				u, err := body.Value.Get("user_uuid").OrEmpty().CoerceTrimmedString()
				if err != nil {
					return err
				}
				v, err := body.Value.Get(column).OrEmpty().CoerceTrimmedString()
				if err != nil {
					return err
				}
				user, resource := u.MustString(), v.MustString()
				if user == "" || resource == "" {
					status, message = 400, column+" and user_uuid are required"
					return nil
				}
				var found int
				err = tx.QueryRowContext(ctx, "SELECT 1 FROM users WHERE user_uuid=? "+
					"AND EXISTS (SELECT 1 FROM "+resources+" WHERE "+column+"=? AND deleted_at IS NULL) LIMIT 1", user, resource).Scan(&found)
				if errors.Is(err, sql.ErrNoRows) {
					status, message = 404, "User or resource not found"
					return nil
				}
				if err != nil {
					return err
				}
				var bytes [16]byte
				if _, err = rand.Read(bytes[:]); err != nil {
					return err
				}
				id := hex.EncodeToString(bytes[:])
				gateway := os.Getenv("DEVICE_EUI")
				if gateway == "" {
					gateway = "UNKNOWN"
				}
				_, err = tx.ExecContext(ctx, "INSERT INTO "+table+" (assignment_uuid,user_uuid,"+column+",assigned_by_user_uuid,gateway_device_eui,sync_version,created_at,updated_at) "+
					"VALUES(?,?,?,?,?,1,?,?)",
					id, user, resource, actor.arg(), jsvalue.Upper(jsvalue.Trim(gateway)), now, now)
				if err != nil {
					return err
				}
				target = storedOf(user)
				status = 201
				fields = []jsvalue.Field{
					jsvalue.Property("assignment_uuid", jsvalue.Str(id)),
					jsvalue.Property("user_uuid", jsvalue.Str(user)),
					jsvalue.Property(column, jsvalue.Str(resource))}
			case r.Method == "DELETE" && strings.HasPrefix(raw, path+"/") && !strings.HasSuffix(raw, "/"):
				id := jsvalue.Trim(p["assignmentUuid"])
				err = tx.QueryRowContext(ctx, "SELECT user_uuid FROM "+table+" WHERE assignment_uuid=? AND deleted_at IS NULL LIMIT 1", id).Scan(&target)
				if errors.Is(err, sql.ErrNoRows) {
					status, message = 404, "Grant not found"
					return nil
				}
				if err != nil {
					return err
				}
				_, err = tx.ExecContext(ctx, "UPDATE "+table+" SET deleted_at=?,updated_at=?,sync_version=sync_version+1 WHERE assignment_uuid=? AND deleted_at IS NULL", now, now, id)
				if err != nil {
					return err
				}
				status = 200
				fields = []jsvalue.Field{
					jsvalue.Property("success", jsvalue.Bool(true)),
					jsvalue.Property("assignment_uuid", jsvalue.Str(id))}
			default:
				status, message = 404, "Not found"
			}
			return nil
		})
		if err != nil {
			var conversion *jsvalue.JSError
			if errors.As(err, &conversion) {
				adminUsersMessage(w, r, 500, conversion.Message)
				return
			}
			adminUsersListDBError(w, r, err)
			return
		}
		if message != "" {
			adminUsersMessage(w, r, status, message)
			return
		}
		b.invalidateScope(target)
		adminUsersRespond(w, r, status, fields...)
	}
}
