package main

import (
	"database/sql"
	"errors"
	"net/http"
	"time"

	"osi-edge/internal/auth"
	"osi-edge/internal/httpbody"
	"osi-edge/internal/jsvalue"
)

func init() {
	register("GET", "/api/sdi12/probe-profiles", (*backend).listSDI12ProbeProfiles)
}

const sdi12ProfilesAuthError = "Unable to authorize SDI-12 profiles"

func (b *backend) listSDI12ProbeProfiles(w http.ResponseWriter, r *http.Request, _ params, _ httpbody.Body) {
	session, failure := auth.VerifyBearer(r.Header.Get("Authorization"), time.Now().UnixMilli(), b.authSecret)
	if failure != nil {
		// The flow's guard catches the claim access on a signed JSON null
		// along with other internal auth failures.
		if failure.Status == http.StatusUnauthorized && !signedNullPayload(failure) {
			message(w, http.StatusUnauthorized, failure.Message)
		} else {
			message(w, http.StatusInternalServerError, sdi12ProfilesAuthError)
		}
		return
	}

	if scopedAccess() {
		ctx := r.Context()
		var userUUID storedValue
		err := b.db.QueryRowContext(ctx,
			"SELECT user_uuid FROM users WHERE id = ? AND username = ? LIMIT 1",
			session.UserID, session.Username.MustString()).Scan(&userUUID)
		if errors.Is(err, sql.ErrNoRows) || (err == nil && !userUUID.truthy()) {
			message(w, http.StatusUnauthorized, "Unauthorized")
			return
		}
		if err != nil {
			message(w, http.StatusInternalServerError, sdi12ProfilesAuthError)
			return
		}
		if problem := b.assertEnabledAccount(ctx, userUUID); problem != nil {
			if problem.status == http.StatusForbidden {
				scopeRespond(w, problem)
			} else {
				message(w, http.StatusInternalServerError, sdi12ProfilesAuthError)
			}
			return
		}
	}

	catalog, available := sdi12PublicProbeProfilesJSON()
	if !available {
		message(w, http.StatusServiceUnavailable, "profile registry unavailable")
		return
	}
	profiles, err := jsvalue.Parse([]byte(catalog))
	if err != nil || profiles.Kind != jsvalue.Array || len(profiles.List) == 0 {
		message(w, http.StatusServiceUnavailable, "profile registry unavailable")
		return
	}
	respond(w, http.StatusOK, jsvalue.Property("profiles", profiles))
}
