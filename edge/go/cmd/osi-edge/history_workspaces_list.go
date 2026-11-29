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

func init() {
	registerWithCatch("GET", "/api/history/workspaces", (*backend).listHistoryWorkspaces, historyRouterCatch)
}

const historyWorkspacesPath = "/api/history/workspaces"

// historyRouterCatch is the History API Router's own catch: whatever is
// thrown inside reaches respond(statusCode || 500, { error: message }).
func historyRouterCatch(w http.ResponseWriter, err *jsvalue.JSError) {
	historyError(w, 500, err.Message)
}

func historyError(w http.ResponseWriter, status int, text string) {
	respond(w, status, jsvalue.Property("error", jsvalue.Str(text)))
}

// historyAuthFailure answers the inline verifyBearer's HR.httpError calls.
// A signed JSON null reads payload.userId outside the try, a TypeError.
func historyAuthFailure(w http.ResponseWriter, failure *auth.AuthError) {
	if signedNullPayload(failure) {
		historyError(w, 500, nullPayloadMessage)
		return
	}
	status := failure.Status
	if status == 0 {
		status = 500
	}
	historyError(w, status, failure.Message)
}

type historyProblem struct {
	status int
	text   string
}

// historyAccountProblem is scopeCheckForRoute for a workspace request: the
// token's id and username must still name one enabled account. The uuid is
// selected because the query selects it; the branch does not read it.
func (b *backend) historyAccountProblem(ctx context.Context, session auth.Session) *historyProblem {
	var disabled storedValue
	err := b.db.QueryRowContext(ctx, "SELECT user_uuid, disabled_at FROM users WHERE id = ? AND username = ?",
		session.UserID, session.Username.MustString()).Scan(new(storedValue), &disabled)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && disabled.truthy()) {
		return &historyProblem{403, "forbidden"}
	}
	if err != nil {
		return &historyProblem{500, zoneDBMessage(err)}
	}
	return nil
}

// listHistoryWorkspaces is the router's GET /api/history/workspaces branch.
func (b *backend) listHistoryWorkspaces(w http.ResponseWriter, r *http.Request, _ params, _ httpbody.Body) {
	session, failure := auth.VerifyBearer(r.Header.Get("Authorization"), time.Now().UnixMilli(), b.authSecret)
	if failure != nil {
		historyAuthFailure(w, failure)
		return
	}
	ctx := r.Context()
	if scopedAccess() {
		if problem := b.historyAccountProblem(ctx, session); problem != nil {
			historyError(w, problem.status, problem.text)
			return
		}
	}
	// Express matches the path case-insensitively and with an optional
	// trailing slash and answers HEAD on a GET route; the router compares
	// req.path and the method exactly, after the checks above.
	if r.Method != http.MethodGet || requestTargetPath(r) != historyWorkspacesPath {
		historyError(w, 404, "History endpoint not found")
		return
	}
	rows, err := b.db.QueryContext(ctx,
		"SELECT * FROM history_workspaces WHERE user_id = ? ORDER BY is_default DESC, updated_at DESC, id DESC",
		session.UserID)
	if err != nil {
		historyError(w, 500, zoneDBMessage(err))
		return
	}
	defer rows.Close()
	columns, err := rows.Columns()
	if err != nil {
		historyError(w, 500, zoneDBMessage(err))
		return
	}
	var workspaces []jsvalue.Value
	for rows.Next() {
		values := make([]historyColumn, len(columns))
		scans := make([]any, len(columns))
		for i := range columns {
			values[i].present = true
			scans[i] = &values[i].value
		}
		if err := rows.Scan(scans...); err != nil {
			historyError(w, 500, zoneDBMessage(err))
			return
		}
		row := make(historyWorkspaceRow, len(columns))
		for i, column := range columns {
			row[column] = values[i]
		}
		workspaces = append(workspaces, normalizeHistoryWorkspace(row))
	}
	if err := rows.Err(); err != nil {
		historyError(w, 500, zoneDBMessage(err))
		return
	}
	respond(w, 200,
		jsvalue.Property("generatedAt", jsvalue.Str(timestamp())),
		jsvalue.Property("workspaces", jsvalue.Arr(workspaces...)),
	)
}

// historyWorkspaceRow is one SELECT * row by column name, each value with
// its storage class as node-sqlite3 hands it over. A column the table lacks
// is absent, undefined to normalizeWorkspaceRow.
type historyWorkspaceRow map[string]historyColumn

type historyColumn struct {
	value   storedValue
	present bool
}

func (row historyWorkspaceRow) column(name string) historyColumn {
	if column, ok := row[name]; ok {
		return column
	}
	return historyColumn{}
}

// passthrough serializes in place; an absent column is undefined, which
// JSON.stringify omits.
func (column historyColumn) passthrough() jsvalue.Value {
	if !column.present {
		return jsvalue.Value{}
	}
	return column.value.json()
}

// zoneID is `row.zone_id === null || row.zone_id === undefined ? null : Number(row.zone_id)`.
func (column historyColumn) zoneID() jsvalue.Value {
	if !column.present || !column.value.notNull() {
		return jsvalue.Nil()
	}
	return jsvalue.Num(column.value.number())
}

// isDefault is boolValue(row.is_default, false): only 1, '1' and 'true' are true.
func (column historyColumn) isDefault() bool {
	if column.value.is("1") || column.value.is("true") {
		return true
	}
	switch raw := column.value.raw.(type) {
	case int64:
		return raw == 1
	case float64:
		return raw == 1
	}
	return false
}

// workspace is the JSON.parse(row.workspace_json) whose SyntaxError answers {}.
func (column historyColumn) workspace() jsvalue.Value {
	text := "undefined"
	if column.present {
		text = column.value.jsString()
	}
	parsed, err := jsvalue.Parse([]byte(text))
	if err != nil {
		return jsvalue.Obj()
	}
	return parsed
}

// normalizeHistoryWorkspace is HR.normalizeWorkspaceRow.
func normalizeHistoryWorkspace(row historyWorkspaceRow) jsvalue.Value {
	return jsvalue.Obj(
		jsvalue.Property("id", row.column("id").passthrough()),
		jsvalue.Property("userId", row.column("user_id").passthrough()),
		jsvalue.Property("ownerUserUuid", row.column("owner_user_uuid").value.orNull()),
		jsvalue.Property("zoneId", row.column("zone_id").zoneID()),
		jsvalue.Property("name", row.column("name").passthrough()),
		jsvalue.Property("isDefault", jsvalue.Bool(row.column("is_default").isDefault())),
		jsvalue.Property("workspace", row.column("workspace_json").workspace()),
		jsvalue.Property("createdAt", row.column("created_at").passthrough()),
		jsvalue.Property("updatedAt", row.column("updated_at").passthrough()),
	)
}
