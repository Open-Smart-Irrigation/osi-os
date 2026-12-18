package main

import (
	"context"
	"database/sql"
	"errors"
	"net/http"

	"osi-edge/internal/auth"
	"osi-edge/internal/jsvalue"
)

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

// historyAccountProblem is scopeCheckForRoute for a History API request: the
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
