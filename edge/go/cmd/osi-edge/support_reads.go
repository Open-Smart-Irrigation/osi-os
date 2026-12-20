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

const supportPath = "/api/improvement-requests"
const supportPreviewPath = supportPath + "/diagnostics-preview"

// The flow, global and build settings improvement-requests-api-router reads.
// wireStockRoutes builds the gateway's own; tests supply synthetic ones.
type supportRuntime struct {
	now                func() time.Time
	requestID          func() string
	entropy            func() [32]byte
	env, flow, globals jsvalue.Value
	// liveGlobals, when set, replaces globals at each read: the Node-RED
	// global context the snapshot reads (edge_health, error_counts).
	liveGlobals func() jsvalue.Value
}

func (rt *supportRuntime) global(key string) jsvalue.Value {
	if rt.liveGlobals != nil {
		return rt.liveGlobals().Get(key)
	}
	return rt.globals.Get(key)
}

var supportReadRoutes = []route{
	{method: "GET", segments: split(supportPath), handler: (*backend).supportHTTP, catch: supportCatch},
	{method: "GET", segments: split(supportPreviewPath), handler: (*backend).supportHTTP, catch: supportCatch},
}

func supportCatch(w http.ResponseWriter, _ *jsvalue.JSError) {
	supportError(w, 500, "Unexpected error")
}

func supportError(w http.ResponseWriter, status int, text string) {
	sendJSON(w, status, jsvalue.Obj(jsvalue.Property("error", jsvalue.Str(text))))
}

func (b *backend) supportHTTP(w http.ResponseWriter, r *http.Request, _ params, body httpbody.Body) {
	rt := b.supportReads
	filing := r.Method == "POST"
	if rt == nil || rt.now == nil || filing && !rt.canFile() {
		http.NotFound(w, r)
		return
	}
	h := w.Header()
	h.Set("Access-Control-Allow-Origin", "*")
	h.Set("Access-Control-Allow-Methods", "GET,POST,OPTIONS")
	h.Set("Access-Control-Allow-Headers", "Content-Type,Authorization")
	now := rt.now()
	session, failure := auth.VerifyBearer(r.Header.Get("Authorization"), now.UnixMilli(), recentActuationsSecret)
	if failure != nil {
		supportError(w, failure.Status, failure.Message)
		return
	}
	ctx := r.Context()
	path := requestTargetPath(r)
	if filing {
		b.writes.RLock()
		defer b.writes.RUnlock()
	}
	scoped := scopedAccess()
	if scoped && !filing && (path == supportPath || path == supportPreviewPath) {
		if problem := b.gatewayLocationAdmin(ctx, session); problem != nil {
			text := problem.message
			// assertAuthenticatedRole reports a role mismatch directly. The shared
			// sign-in gate has already refused disabled accounts.
			if problem.status == 403 {
				text = "insufficient role"
			}
			supportError(w, problem.status, text)
			return
		}
	}
	var id int64
	var uuid storedValue
	err := b.db.QueryRowContext(ctx, "SELECT id,user_uuid FROM users WHERE id=? AND username=? LIMIT 1", session.UserID, session.Username.MustString()).Scan(&id, &uuid)
	if errors.Is(err, sql.ErrNoRows) || err == nil && filing && scoped && !uuid.truthy() {
		supportError(w, 401, "User not found")
		return
	}
	if err != nil {
		supportError(w, 500, "authorization database read failed")
		return
	}
	if filing && path == supportPath {
		if scoped {
			if problem := b.assertEnabledAccount(ctx, uuid); problem != nil {
				if problem.status >= 500 {
					supportError(w, 500, "authorization database read failed")
				} else {
					supportError(w, problem.status, problem.message)
				}
				return
			}
		}
		b.fileSupport(w, r, body, id, now)
		return
	}
	var result jsvalue.Value
	switch path {
	case supportPath:
		result, err = b.supportList(ctx, id)
	case supportPreviewPath:
		result, err = rt.preview(ctx, b.db, now, httpbody.ParseQuery(r.URL.RawQuery))
	default:
		supportError(w, 404, "Improvement request endpoint not found")
		return
	}
	if err != nil {
		supportError(w, 500, "Unexpected error")
		return
	}
	sendJSON(w, 200, result)
}

func (b *backend) supportList(ctx context.Context, id int64) (jsvalue.Value, error) {
	rows, err := queryValues(ctx, b.db, `SELECT request_uuid,type,title,description,area,severity,local_status,cloud_status,
 cloud_reason,cloud_human_message,released_version,submitted_at,last_status_at,updated_at
 FROM improvement_requests WHERE user_id=? ORDER BY created_at DESC LIMIT 100`, id)
	if err != nil {
		return jsvalue.Value{}, err
	}
	p := jsvalue.Property
	for i, row := range rows {
		get := row.Get
		result := jsvalue.Obj(p("request_id", get("request_uuid")), p("request_uuid", get("request_uuid")),
			p("type", get("type")), p("title", get("title")), p("description_preview", supportText(get("description").OrEmpty(), 240, false)),
			p("area", get("area")), p("severity", get("severity")), p("local_status", commandFirst(get("local_status"), jsvalue.Str("QUEUED"))))
		for _, key := range []string{"cloud_status", "cloud_reason", "cloud_human_message", "released_version", "submitted_at", "last_status_at", "updated_at"} {
			result.Set(p(key, commandFirst(get(key))))
		}
		rows[i] = result
	}
	return jsvalue.Arr(rows...), nil
}
