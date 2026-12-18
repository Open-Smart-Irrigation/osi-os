package main

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"osi-edge/internal/auth"
	"osi-edge/internal/httpbody"
	"osi-edge/internal/jsvalue"
)

func init() {
	register("GET", "/api/account-link/status", diagnosticRead(false))
	register("GET", "/api/sync/state", diagnosticRead(true))
}

// Both nodes verify a bearer even when scoped access is off. The scoped
// sync guard normalizes 403s, while the account node keeps the role detail.
func diagnosticRead(syncState bool) handlerFunc {
	return func(b *backend, w http.ResponseWriter, r *http.Request, _ params, _ httpbody.Body) {
		ctx := r.Context()
		now := time.Now()
		scoped := scopedAccess()
		session, failure := auth.VerifyBearer(r.Header.Get("Authorization"), now.UnixMilli(), recentActuationsSecret)
		if failure != nil {
			if syncState && !scoped {
				if failure.Status == 401 {
					message(w, 401, "Unauthorized")
				} else {
					syncReadFailure(w, failure.Message)
				}
			} else {
				message(w, failure.Status, failure.Message)
			}
			return
		}
		if scoped {
			if problem := b.gatewayLocationAdmin(ctx, session); problem != nil {
				text := problem.message
				if !syncState && problem.status == 403 {
					text = "insufficient role"
				}
				message(w, problem.status, text)
				return
			}
		}
		user, found, err := readDiagnosticUser(ctx, b.db, session, syncState)
		if err != nil {
			if syncState {
				syncReadFailure(w, zoneDBMessage(err))
			} else {
				message(w, 500, zoneDBMessage(err))
			}
			return
		}
		if !syncState {
			if !found {
				message(w, 401, "User not found")
				return
			}
			sendJSON(w, 200, user.linkStatus(scoped))
			return
		}
		state, err := b.db.syncDiagnosticState(ctx, now, user)
		if err != nil {
			syncReadFailure(w, zoneDBMessage(err))
			return
		}
		if a := b.accountChanges; a != nil && a.io != nil && a.restartPending() {
			identity := state.Get("gatewayIdentity")
			identity.Set(jsvalue.Property("restartPending", jsvalue.Bool(true)))
			state.Set(jsvalue.Property("gatewayIdentity", identity))
		}
		if j := b.cloudJobs; j != nil {
			j.diagnostics(&state) // the cloud timers' sync_state
		} else {
			b.outboxDelivery.addCommandDiagnostics(&state)
		}
		sendJSON(w, 200, state)
	}
}

func syncReadFailure(w http.ResponseWriter, detail string) {
	sendJSON(w, 500, jsvalue.Obj(jsvalue.Property("error", jsvalue.Str("Unable to read sync state")), jsvalue.Property("detail", jsvalue.Str(detail))))
}

// Select only response metadata. SQLite returns verifier presence as a bit.
// The account helper uses SQLite TRIM. The sync node uses JavaScript trim.
type diagnosticUser struct {
	name, linkedAt, serverURL, role, disabled, at, status, problem storedValue
	linked, gatewayLinked, hasAdmins, valid, repair                bool
	version                                                        float64
}

func readDiagnosticUser(ctx context.Context, db farmReadQueries, session auth.Session, syncState bool) (diagnosticUser, bool, error) {
	var u diagnosticUser
	var mode, present, version storedValue
	trim := " "
	if syncState {
		trim = " \t\n\v\f\r\u00a0\u1680\u2000\u2001\u2002\u2003\u2004\u2005\u2006\u2007\u2008\u2009\u200a\u2028\u2029\u202f\u205f\u3000\ufeff"
	}
	columns := `SELECT server_username,auth_mode,trim(coalesce(server_offline_verifier,''),?)!='',
 coalesce(server_offline_verifier_version,0),last_auth_sync_at,last_auth_sync_status,last_auth_sync_error`
	scan := []any{&u.name, &mode, &present, &version, &u.at, &u.status, &u.problem}
	var admins, linked storedValue
	if !syncState {
		columns += `,server_linked_at,server_url,role,disabled_at,
 (SELECT count(*) FROM users WHERE role='admin' AND disabled_at IS NULL),
 coalesce((SELECT max(linked) FROM sync_link_state WHERE peer_node='cloud'),0)`
		scan = append(scan, &u.linkedAt, &u.serverURL, &u.role, &u.disabled, &admins, &linked)
	}
	err := db.QueryRowContext(ctx, columns+" FROM users WHERE id=? AND username=? LIMIT 1", trim, session.UserID, session.Username.MustString()).Scan(scan...)
	if errors.Is(err, sql.ErrNoRows) {
		return u, false, nil
	}
	if err != nil {
		return u, false, err
	}
	for _, field := range []*storedValue{&u.problem, &u.status} {
		if err := protectDiagnosticError(ctx, db, field); err != nil {
			return u, false, err
		}
	}
	u.linked = mode.is("server")
	u.hasAdmins = admins.number() != 0
	u.gatewayLinked = linked.number() == 1
	u.version = version.number()
	if math.IsNaN(u.version) {
		u.version = 0
	}
	u.valid = u.linked && present.truthy() && u.version >= 1
	u.repair = u.linked && !u.valid
	if u.repair {
		u.status = storedOf("repair_required")
	}
	return u, true, nil
}

// Diagnostics may contain free-form upstream errors. Suppress credential
// assignments, authorization headers and URLs containing embedded secrets.
var diagnosticCredential = regexp.MustCompile(`(?i)(?:\b(?:bearer|basic)\s+|(?:authorization|password|passwd|secret|token|verifier|api[_-]?key)["']?\s*[:=]|://[^/\s]+@|\$2[aby]\$[0-9]{2}\$)`)

func diagnosticText(v jsvalue.Value) jsvalue.Value {
	if v.Kind == jsvalue.String && diagnosticCredential.MatchString(v.MustString()) {
		return jsvalue.Str("[redacted]")
	}
	return v
}

func diagnosticURL(v storedValue) jsvalue.Value {
	raw := v.orString("")
	if raw == "" {
		return jsvalue.Nil()
	}
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Opaque != "" {
		return jsvalue.Nil()
	}
	if parsed.User == nil && !strings.ContainsAny(raw, "?#") {
		return diagnosticText(jsvalue.Str(raw))
	}
	parsed.User = nil
	parsed.RawQuery = ""
	parsed.ForceQuery = false
	parsed.Fragment = ""
	return diagnosticText(jsvalue.Str(parsed.String()))
}

func (u diagnosticUser) canUnlink(scoped bool) bool {
	return !u.disabled.truthy() && (u.role.is("admin") || (!scoped && !u.hasAdmins && u.linked && jsvalue.Trim(u.serverURL.orString("")) != "" && !u.role.is("viewer")))
}

func (u diagnosticUser) linkStatus(scoped bool) jsvalue.Value {
	version := u.version
	if !u.linked {
		version = 0
	}
	return jsvalue.Obj(
		jsvalue.Property("linked", jsvalue.Bool(u.linked)),
		jsvalue.Property("serverUsername", u.name.orNull()),
		jsvalue.Property("linkedAt", u.linkedAt.orNull()),
		jsvalue.Property("serverUrl", diagnosticURL(u.serverURL)),
		jsvalue.Property("linkedAuthPackageValid", jsvalue.Bool(u.valid)),
		jsvalue.Property("linkedAuthRepairRequired", jsvalue.Bool(u.repair)),
		jsvalue.Property("linkedAuthSyncStatus", diagnosticText(u.status.orNull())),
		jsvalue.Property("offlineVerifierVersion", jsvalue.Num(version)),
		jsvalue.Property("lastAuthSyncAt", u.at.orNull()),
		jsvalue.Property("lastAuthSyncError", diagnosticText(u.problem.orNull())),
		jsvalue.Property("gatewayLinked", jsvalue.Bool(u.gatewayLinked)),
		jsvalue.Property("canUnlink", jsvalue.Bool(u.canUnlink(scoped))))
}

func (u diagnosticUser) syncAuth() jsvalue.Value {
	return jsvalue.Obj(
		jsvalue.Property("linked", jsvalue.Bool(u.linked)),
		jsvalue.Property("serverUsername", u.name.orNull()),
		jsvalue.Property("offlineVerifierVersion", jsvalue.Num(u.version)),
		jsvalue.Property("packageValid", jsvalue.Bool(u.valid)),
		jsvalue.Property("repairRequired", jsvalue.Bool(u.repair)),
		jsvalue.Property("syncStatus", diagnosticText(u.status.orNull())),
		jsvalue.Property("lastAuthSyncAt", u.at.orNull()),
		jsvalue.Property("lastAuthSyncError", diagnosticText(u.problem.orNull())))
}

// An upstream failure may echo an opaque credential without a label. Keep the
// comparison in SQLite so the handler never loads the stored credential.
func protectDiagnosticError(ctx context.Context, db farmReadQueries, v *storedValue) error {
	if !v.truthy() {
		return nil
	}
	text, ok := v.text()
	if !ok || diagnosticCredential.MatchString(text) {
		*v = storedOf("[redacted]")
		return nil
	}
	var sensitive int
	err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM users WHERE
 instr(?1,nullif(server_sync_token,''))>0 OR instr(?1,nullif(server_offline_verifier,''))>0
 OR instr(?1,nullif(password_hash,''))>0 OR instr(?1,nullif(server_password_hash,''))>0)`, text).Scan(&sensitive)
	if sensitive != 0 {
		*v = storedOf("[redacted]")
	}
	return err
}
