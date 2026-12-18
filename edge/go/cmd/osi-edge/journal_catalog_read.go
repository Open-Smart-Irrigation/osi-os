package main

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"net/http"
	"os"
	"regexp"
	"strings"
	"time"

	"osi-edge/internal/auth"
	"osi-edge/internal/httpbody"
	"osi-edge/internal/jsvalue"
)

const journalCatalogPath = "/api/journal/catalog"

func init() {
	registerWithCatch("GET", "/api/journal/catalog", (*backend).getJournalCatalog, journalReadCatch)
}

type journalReadProblem struct {
	status        int
	code, message string
}

func (p *journalReadProblem) Error() string { return p.message }

var (
	journalUnauthorized = journalReadProblem{401, "unauthorized", "Unauthorized"}
	journalNoSecret     = journalReadProblem{503, "auth_unavailable", "Journal authentication is unavailable"}
	journalNoIdentity   = journalReadProblem{503, "gateway_identity_unavailable", "Gateway identity is not ready"}
	journalReadError    = journalReadProblem{500, "internal_error", "Journal request failed"}
)

type journalReadPrincipal struct {
	userID  float64
	actor   string
	owner   storedValue
	gateway string
}

func (b *backend) getJournalCatalog(w http.ResponseWriter, r *http.Request, _ params, _ httpbody.Body) {
	ctx := r.Context()
	principal, failure := b.journalPrincipal(ctx, r.Header.Get("Authorization"))
	if failure != nil {
		sendJournalProblem(w, *failure)
		return
	}
	if r.Method != http.MethodGet || requestTargetPath(r) != journalCatalogPath {
		sendJournalNotFound(w)
		return
	}

	query := httpbody.ParseQuery(r.URL.RawQuery)
	scoped := scopedAccess()
	if scoped {
		owner, failure := b.journalCatalogOwner(ctx, principal, query)
		if failure != nil {
			sendJournalProblem(w, *failure)
			return
		}
		principal.owner = owner
	}
	include := query.Get("include")
	body, err := b.readJournalCatalog(ctx, principal, include.Kind == jsvalue.String && include.MustString() == "definitions")
	if err != nil {
		sendJournalProblem(w, journalReadError)
		return
	}
	farmWide, err := b.journalFarmWideHint(ctx, principal.actor, scoped)
	if err != nil {
		sendJournalProblem(w, journalReadError)
		return
	}
	body.Set(jsvalue.Property("capture_permissions", jsvalue.Obj(jsvalue.Property("farm_wide", jsvalue.Bool(farmWide)))))
	sendJournalJSON(w, 200, body)
}

func (b *backend) journalPrincipal(ctx context.Context, header string) (journalReadPrincipal, *journalReadProblem) {
	id, name, problem := journalBearer(header)
	if problem != nil {
		return journalReadPrincipal{}, problem
	}
	return b.journalAccount(ctx, id, name)
}

// EB17 checks the bearer before consulting gateway identity or the database.
func journalBearer(header string) (float64, string, *journalReadProblem) {
	payload, failure := auth.VerifyBearerPayload(header, journalReadSecret)
	if failure != nil {
		if failure.Status == 500 {
			return 0, "", &journalNoSecret
		}
		return 0, "", &journalUnauthorized
	}
	id, idErr := payload.Get("userId").CoerceNumber()
	name, nameErr := payload.Get("username").OrEmpty().CoerceTrimmedString()
	exp, expErr := payload.Get("exp").OrEmpty().CoerceNumber()
	if idErr != nil || nameErr != nil || expErr != nil || math.IsInf(id, 0) || id <= 0 || math.Trunc(id) != id ||
		!name.Truthy() || len(name.Text) > 120 || math.IsInf(exp, 0) || !(exp > 0 && exp >= float64(time.Now().UnixMilli())) {
		return 0, "", &journalUnauthorized
	}

	return id, name.MustString(), nil
}

func (b *backend) journalAccount(ctx context.Context, id float64, name string) (journalReadPrincipal, *journalReadProblem) {
	gateway := journalGatewayIdentity()
	if gateway == "" {
		return journalReadPrincipal{}, &journalNoIdentity
	}
	var uuid storedValue
	var userID float64
	err := b.db.QueryRowContext(ctx, "SELECT id,user_uuid FROM users WHERE id=? AND username=? LIMIT 1",
		id, name).Scan(&userID, &uuid)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return journalReadPrincipal{}, &journalUnauthorized
	case err != nil:
		return journalReadPrincipal{}, &journalReadError
	case !uuid.truthy():
		return journalReadPrincipal{}, &journalUnauthorized
	}
	actor := uuid.jsString()
	return journalReadPrincipal{userID: userID, actor: actor, owner: storedOf(actor), gateway: gateway}, nil
}

func journalReadSecret() (string, error) {
	if configured := configuredAuthSecret(); configured != "" {
		return configured, nil
	}
	if _, existing := existingAuthSecret(authSecretPaths()); existing != "" {
		return existing, nil
	}
	return "", errors.New("Journal authentication is unavailable")
}

func journalGatewayIdentity() string {
	confidence := jsvalue.Lower(jsvalue.Trim(os.Getenv("DEVICE_EUI_CONFIDENCE")))
	if confidence != "authoritative" && confidence != "persisted" {
		return ""
	}
	eui := strings.Map(func(c rune) rune {
		switch {
		case c >= '0' && c <= '9', c >= 'A' && c <= 'F':
			return c
		case c >= 'a' && c <= 'f':
			return c - 'a' + 'A'
		default:
			return -1
		}
	}, os.Getenv("DEVICE_EUI"))
	if len(eui) != 16 || eui == "0101010101010101" || eui == "0000000000000000" || eui == "FFFFFFFFFFFFFFFF" {
		return ""
	}
	return eui
}

var journalUUIDPattern = regexp.MustCompile(`(?i)^[0-9a-f]{8}-?[0-9a-f]{4}-?[0-9a-f]{4}-?[0-9a-f]{4}-?[0-9a-f]{12}$`)

func (b *backend) journalCatalogOwner(ctx context.Context, principal journalReadPrincipal, query jsvalue.Value) (storedValue, *journalReadProblem) {
	filter := query.Get("plot_uuid")
	field := "plot_uuid"
	if journalFilterEmpty(filter) {
		filter = query.Get("zone_uuid")
		field = "zone_uuid"
	}
	if journalFilterEmpty(filter) {
		scope, err := b.resolveScopeWithInvalidationRetry(ctx, b.db, storedOf(principal.actor))
		if err != nil {
			return storedValue{}, journalScopeFailure(err)
		}
		if scope.disabled {
			return storedValue{}, &journalReadProblem{403, "forbidden", "Account is disabled"}
		}
		return principal.owner, nil
	}
	if filter.Kind != jsvalue.String {
		return storedValue{}, &journalReadProblem{400, "invalid_uuid", field + " must be a UUID"}
	}
	uuid, ok := canonicalJournalUUID(filter.MustString())
	if !ok {
		return storedValue{}, &journalReadProblem{400, "invalid_uuid", field + " must be a UUID"}
	}
	scope, err := b.loadScope(ctx, storedOf(principal.actor))
	if err != nil {
		return storedValue{}, journalScopeFailure(err)
	}
	if scope.disabled {
		return storedValue{}, &journalReadProblem{403, "internal_error", "account disabled"}
	}

	var owner storedValue
	var absent string
	if field == "plot_uuid" {
		allowed := false
		for _, plot := range scope.plots.List {
			if plot.Kind == jsvalue.String && plot.MustString() == uuid {
				allowed = true
				break
			}
		}
		if !allowed {
			return storedValue{}, &journalReadProblem{404, "internal_error", "plot not found"}
		}
		absent = "Plot was not found"
		err = b.db.QueryRowContext(ctx, "SELECT p.owner_user_uuid FROM journal_plots AS p JOIN users AS u ON u.user_uuid=p.owner_user_uuid "+
			"WHERE p.plot_uuid=? AND p.gateway_device_eui=? AND p.deleted_at IS NULL LIMIT 1", uuid, principal.gateway).Scan(&owner)
	} else {
		key, _ := storedOf(uuid).key()
		if !scope.zoneKeys[key] {
			return storedValue{}, &journalReadProblem{404, "internal_error", "zone not found"}
		}
		absent = "Zone was not found"
		err = b.db.QueryRowContext(ctx, "SELECT u.user_uuid FROM irrigation_zones AS z JOIN users AS u ON u.id=z.user_id "+
			"WHERE z.zone_uuid=? AND z.deleted_at IS NULL LIMIT 1", uuid).Scan(&owner)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return storedValue{}, &journalReadProblem{404, "not_found", absent}
	}
	if err != nil {
		return storedValue{}, &journalReadError
	}
	return owner, nil
}

func journalFilterEmpty(value jsvalue.Value) bool {
	return value.Kind == jsvalue.Null || value.Kind == jsvalue.Undefined || value.Kind == jsvalue.String && len(value.Text) == 0
}

func journalScopeFailure(err error) *journalReadProblem {
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return &journalReadProblem{403, "internal_error", "unknown user"}
	case errors.Is(err, errScopeChangedDuringRead):
		return &journalReadProblem{503, "internal_error", "scope changed during read"}
	default:
		return &journalReadError
	}
}

func (b *backend) journalFarmWideHint(ctx context.Context, actor string, scoped bool) (bool, error) {
	if !scoped {
		return true, nil
	}
	var role, disabled storedValue
	err := b.db.QueryRowContext(ctx, "SELECT role,disabled_at FROM users WHERE user_uuid=? LIMIT 1", actor).Scan(&role, &disabled)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return false, nil
	case err != nil:
		return false, err
	case disabled.notNull():
		return false, nil
	case role.is("admin"):
		return true, nil
	case !role.is("researcher"):
		return false, nil
	}
	var owner storedValue
	err = b.db.QueryRowContext(ctx, "SELECT user_uuid,disabled_at FROM users WHERE server_url IS NOT NULL AND server_url <> '' "+
		"ORDER BY server_linked_at DESC, id DESC LIMIT 1").Scan(&owner, &disabled)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return owner.truthy() && !disabled.notNull() && owner.jsString() == actor, nil
}

func journalReadCatch(w http.ResponseWriter, _ *jsvalue.JSError) {
	sendJournalProblem(w, journalReadError)
}

func sendJournalNotFound(w http.ResponseWriter) {
	sendJournalJSON(w, 404, jsvalue.Obj(
		jsvalue.Property("error", jsvalue.Str("not_found")),
		jsvalue.Property("message", jsvalue.Str("Journal endpoint was not found")),
	))
}

func sendJournalProblem(w http.ResponseWriter, p journalReadProblem) {
	body := jsvalue.Obj(jsvalue.Property("error", jsvalue.Str(p.code)),
		jsvalue.Property("message", jsvalue.Str(p.message)))
	if p.status != 500 {
		body.Set(jsvalue.Property("details", jsvalue.Nil()))
	}
	sendJournalJSON(w, p.status, body)
}

func sendJournalJSON(w http.ResponseWriter, status int, body jsvalue.Value) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.Header().Set("Access-Control-Allow-Methods", "GET,POST,PUT,OPTIONS")
	w.Header().Set("Access-Control-Allow-Headers", "Content-Type,Authorization")
	sendJSON(w, status, body)
}
