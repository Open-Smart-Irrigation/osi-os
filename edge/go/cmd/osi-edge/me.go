package main

import (
	"context"
	"database/sql"
	"errors"
	"log"
	"math"
	"net/http"
	"sync"
	"time"

	"osi-edge/internal/auth"
	"osi-edge/internal/httpbody"
	"osi-edge/internal/jsvalue"
)

func init() {
	register("GET", "/api/me", (*backend).me)
}

func (b *backend) me(w http.ResponseWriter, r *http.Request, _ params, _ httpbody.Body) {
	session, failure := auth.VerifyBearer(r.Header.Get("Authorization"), time.Now().UnixMilli(), b.authSecret)
	if failure != nil {
		if failure.Coercion {
			deviceAPICoercionFailure(w)
			return
		}
		title := "Unauthorized"
		if failure.Status == 500 {
			title = "device-api failed"
		}
		respond(w, failure.Status, jsvalue.Property("error", jsvalue.Str(title)), jsvalue.Property("message", jsvalue.Str(failure.Message)))
		return
	}
	id := session.UserID
	if id <= 0 || id > 9007199254740991 || math.Trunc(id) != id {
		message(w, 401, "Unauthorized")
		return
	}

	ctx := r.Context()
	var username string
	var uuid sql.NullString
	var disabled any
	err := b.db.QueryRowContext(ctx, "SELECT username, user_uuid, disabled_at FROM users WHERE id = ? AND username = ?",
		int64(id), session.Username.MustString()).Scan(&username, &uuid, &disabled)
	// api-me-fn: if (!user || user.disabled_at), JavaScript truthiness.
	if errors.Is(err, sql.ErrNoRows) || storedTruthy(disabled) {
		message(w, 403, "Forbidden")
		return
	}
	if err != nil {
		scopeError(w, err)
		return
	}
	scoped := scopedAccess()
	scope := userScope{role: jsvalue.Str("admin"), zones: jsvalue.Nil(), plots: jsvalue.Nil()}
	if scoped {
		scope, err = b.resolveScope(ctx, uuid.String)
		if err != nil {
			scopeError(w, err)
			return
		}
	}
	respond(w, 200,
		jsvalue.Property("username", jsvalue.Str(username)),
		jsvalue.Property("user_uuid", nullableText(uuid)),
		jsvalue.Property("role", scope.role),
		jsvalue.Property("zone_uuids", scope.zones),
		jsvalue.Property("plot_uuids", scope.plots),
		jsvalue.Property("features", jsvalue.Obj(jsvalue.Property("scoped_access", jsvalue.Bool(scoped)))),
	)
}

type userScope struct {
	role, zones, plots jsvalue.Value
	disabled           bool
	loadedAt           time.Time
}

type scopeCacheEntry struct {
	mu    sync.Mutex
	scope userScope
}

func (b *backend) resolveScope(ctx context.Context, uuid string) (userScope, error) {
	if uuid == "" {
		return userScope{}, errors.New("resolveScope called without user_uuid")
	}
	value, _ := b.scopes.LoadOrStore(uuid, &scopeCacheEntry{})
	entry := value.(*scopeCacheEntry)
	entry.mu.Lock()
	defer entry.mu.Unlock()
	if time.Since(entry.scope.loadedAt) < 30*time.Second {
		return entry.scope, nil
	}
	scope, err := b.loadScope(ctx, uuid)
	if err == nil {
		// An invalidated entry may still have a load running. It can only
		// update its detached value, so it cannot repopulate the cache.
		entry.scope = scope
	}
	return scope, err
}

func (b *backend) loadScope(ctx context.Context, uuid string) (userScope, error) {
	var id int64
	var role sql.NullString
	var disabled any
	if err := b.db.QueryRowContext(ctx, "SELECT id, role, disabled_at FROM users WHERE user_uuid = ?", uuid).
		Scan(&id, &role, &disabled); err != nil {
		return userScope{}, err
	}
	scope := userScope{role: nullableText(role), zones: jsvalue.Arr(), plots: jsvalue.Arr(), disabled: storedTruthy(disabled)}
	if !scope.disabled {
		var err error
		scope.zones, err = b.scopeIDs(ctx, `
			SELECT zone_uuid FROM irrigation_zones WHERE user_id = ? AND deleted_at IS NULL AND zone_uuid IS NOT NULL
			UNION ALL
			SELECT zone_uuid FROM user_zone_assignments WHERE user_uuid = ? AND deleted_at IS NULL`, id, uuid)
		if err != nil {
			return userScope{}, err
		}
		scope.plots, err = b.scopeIDs(ctx, `
			SELECT plot_uuid FROM journal_plots WHERE owner_user_uuid = ? AND deleted_at IS NULL
			UNION ALL
			SELECT plot_uuid FROM user_plot_assignments WHERE user_uuid = ? AND deleted_at IS NULL`, uuid, uuid)
		if err != nil {
			return userScope{}, err
		}
	}
	scope.loadedAt = time.Now()
	return scope, nil
}

func (b *backend) scopeIDs(ctx context.Context, query string, args ...any) (jsvalue.Value, error) {
	rows, err := b.db.QueryContext(ctx, query, args...)
	if err != nil {
		return jsvalue.Value{}, err
	}
	defer rows.Close()
	var ids []jsvalue.Value
	seen := make(map[sql.NullString]struct{})
	for rows.Next() {
		var id sql.NullString
		if err := rows.Scan(&id); err != nil {
			return jsvalue.Value{}, err
		}
		if _, exists := seen[id]; !exists {
			seen[id] = struct{}{}
			ids = append(ids, nullableText(id))
		}
	}
	return jsvalue.Arr(ids...), rows.Err()
}

func nullableText(s sql.NullString) jsvalue.Value {
	if !s.Valid {
		return jsvalue.Nil()
	}
	return jsvalue.Str(s.String)
}

func scopeError(w http.ResponseWriter, err error) {
	log.Printf("resolve scope: %v", err)
	message(w, 500, "unable to resolve scope")
}
