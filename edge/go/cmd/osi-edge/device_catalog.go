package main

import (
	"database/sql"
	_ "embed"
	"errors"
	"net/http"
	"time"

	"osi-edge/internal/auth"
	"osi-edge/internal/httpbody"
	"osi-edge/internal/jsvalue"
)

// Ordered id/name objects from catalog-response in the bcm2712 flows.json
// at 7f6fd15b9257faf396e1a50ef006e90b20a284d3. The route has no channel fields.
//
//go:embed device_catalog_data.json
var deviceCatalogData []byte

var deviceCatalog = func() jsvalue.Value {
	value, err := jsvalue.Parse(deviceCatalogData)
	if err != nil {
		panic(err)
	}
	if value.Kind != jsvalue.Array || len(value.List) == 0 {
		panic("device catalog must be a nonempty JSON array")
	}
	return value
}()

func init() {
	register("GET", "/api/catalog", (*backend).getDeviceCatalog)
}

func (b *backend) getDeviceCatalog(w http.ResponseWriter, r *http.Request, _ params, _ httpbody.Body) {
	if scopedAccess() {
		session, failure := auth.VerifyBearer(r.Header.Get("Authorization"), time.Now().UnixMilli(), b.authSecret)
		if failure != nil {
			message(w, failure.Status, failure.Message)
			return
		}

		ctx := r.Context()
		var uuid storedValue
		err := b.db.QueryRowContext(ctx, "SELECT user_uuid FROM users WHERE id = ? AND username = ? LIMIT 1",
			session.UserID, session.Username.MustString()).Scan(&uuid)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			message(w, http.StatusInternalServerError, zoneDBMessage(err))
			return
		}
		if errors.Is(err, sql.ErrNoRows) || !uuid.truthy() {
			message(w, http.StatusUnauthorized, "Unauthorized")
			return
		}
		if problem := b.assertEnabledAccount(ctx, uuid); problem != nil {
			scopeRespond(w, problem)
			return
		}
	}
	respondValue(w, http.StatusOK, deviceCatalog)
}
