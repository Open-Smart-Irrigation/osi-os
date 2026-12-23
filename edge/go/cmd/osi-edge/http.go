package main

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"log"
	"math"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"osi-edge/internal/auth"
	"osi-edge/internal/cloudmqtt"
	"osi-edge/internal/httpbody"
	"osi-edge/internal/ingest"
	"osi-edge/internal/jsvalue"
)

type backend struct {
	// wireStockRoutes sets supportReads, rawCSVNow, todayLitersNow,
	// watermarkWrites and recoveryNow on the live backend.
	supportReads   *supportRuntime
	errorCounts    edgeErrorCounts // global.error_counts
	rawCSVNow      func() time.Time
	todayLitersNow func() time.Time // Clock in the gateway process location.
	// The Field testing tab is disabled in 0.9: only tests open its download.
	fieldTestCSV     bool
	chameleonRefresh *chameleonRefreshAdapter // Bound with the shared cloud transport.
	watermarkWrites  bool
	// Explicit outbox cycles share one lease per backend.
	outboxDelivery outboxDelivery
	// fences: per-job and account generations (sync_fences.go).
	fences         syncFences
	accountChanges *accountChanges
	// cloudJobs runs the eight cloud timers; set by runActive only.
	cloudJobs *cloudJobs
	forceSync *forceAdapter // Manual sync; set by wireCloud.
	// commandDispatch serializes dispatchPolled: the timer poll and a
	// manual sync can fetch the same command ID, and a ledgerless writer's
	// replay check and effect are not one transaction.
	commandDispatch sync.Mutex
	recoveryNow     func() time.Time

	guiDir    string
	db        *farmDB
	testHooks bool
	// importHeld: this card's import is not confirmed yet. runActive sets it
	// once, before anything starts (import_hold.go).
	importHeld bool
	ingest     *ingest.Service
	cloud      *cloudmqtt.Client
	writes     sync.RWMutex
	valves     valveWriters
	// Only disposable backends inject a recorder. Without one, the valve
	// settings and conditional policy routes use the ChirpStack queue under
	// the valve writer.
	recordValve         func(eui, action string, frames []planPush) error
	projections         *policyPublisher
	recordPolicy        func(policyIntent) jsvalue.Value
	policyQualification func(jsvalue.Value) jsvalue.Value
	fan                 fanControl
	// systemReboot is the guarded reboot action (reboot.go). runActive sets
	// it from deviceReboot, which leaves it nil under Go tests, test hooks,
	// an alternate data root and off OpenWrt; tests inject a double.
	// rebootsScheduled counts the delayed reboots started: one per
	// committed REBOOT command ID.
	systemReboot     func()
	rebootsScheduled atomic.Int64
	// healthSampling lets the sample tick read procfs and sysfs and store a
	// gateway health row; the zero value samples nothing. healthError is the
	// last failed write already logged.
	healthSampling bool
	healthError    string
	// radio owns radio.db, shared by the history lane and the observations GET.
	radio radioIngest
	// cloudDendro is Build Telemetry's cloud_dendro_prev_ flow state.
	cloudDendro lsn50CloudDendro
	// exportDir receives the nightly history CSV files; empty writes none.
	exportDir   string
	exportDaily sync.Mutex
	// cloudSequences tracks background cloud publish sequences, so the
	// test settle hook can attribute them to the step that started them.
	cloudSequences     sync.WaitGroup
	secrets            sync.Mutex
	scopes             sync.Map
	valveClockLastTick time.Time
	// Pre-write duplicate hints for ordered sensor ingest.
	dedup ingest.DedupGuard
	// forecastHTTP serves current weather, forecasts, the shared OSI Server
	// bundle and dendrometer provider weather; runActive sets it once
	// alongside weatherHTTP (forecast_transport.go).
	forecastHTTP http.RoundTripper
	// weatherHTTP is weather-provider-tick's transport and weatherGuard its
	// dial guard (nil on a device); runActive sets both (weather_transport.go).
	weatherHTTP  http.RoundTripper
	weatherGuard *weatherDialGuard
	// weatherState is osi-weather-provider's module state; only the running
	// weather-provider-tick touches it (weather_provider_tick.go).
	weatherState weatherProviderState
	// calendarClock replaces the clock of the calendar loop and of the
	// dendrometer run it delivers. Only tests set it.
	calendarClock loopClock
}

func (b *backend) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if b.testHooks {
		if id := r.Header.Get("X-OSI-Trace-Stimulus"); id != "" {
			eventTrace("http-entry", id)
		}
	}
	var matched *route
	defer func() {
		if problem := recover(); problem != nil {
			if problem == http.ErrAbortHandler {
				panic(problem)
			}
			if exception, ok := problem.(*jsvalue.JSError); ok && matched != nil {
				log.Printf("HTTP %s conversion: %s", r.Method, exception.Name)
				matched.catch(w, exception)
				return
			}
			log.Printf("HTTP handler panic (%T)", problem)
			sendText(w, 500, "text/plain", "Internal Server Error")
		}
	}()
	if b.testHooks {
		if r.Method == "GET" && r.URL.Path == "/__test/ready" {
			sendJSON(w, 200, jsvalue.Obj(jsvalue.Property("ok", jsvalue.Bool(true)),
				jsvalue.Property("nonce", jsvalue.Str(os.Getenv("OSI_EDGE_TEST_NONCE")))))
			return
		}
		if r.Method == "POST" && r.URL.Path == "/__test/settle" {
			var deadLetters uint64
			if b.ingest != nil {
				b.ingest.Settle()
				deadLetters = b.ingest.DeadLetters()
			}
			b.cloudSequences.Wait()
			b.writes.Lock()
			b.writes.Unlock()
			sendJSON(w, 200, jsvalue.Obj(jsvalue.Property("ok", jsvalue.Bool(true)),
				jsvalue.Property("strega_report_dead_letters_total", jsvalue.Num(float64(deadLetters)))))
			return
		}
		if r.Method == "POST" && strings.HasPrefix(r.URL.Path, "/__test/timer/") {
			name, _ := url.PathUnescape(strings.TrimPrefix(r.URL.Path, "/__test/timer/"))
			eventTrace("timer-control", name)
			if err := b.tick(r.Context(), name); err != nil {
				sendJSON(w, 500, jsvalue.Obj(jsvalue.Property("error", jsvalue.Str(err.Error()))))
				return
			}
			sendJSON(w, 200, jsvalue.Obj(jsvalue.Property("ok", jsvalue.Bool(true))))
			return
		}
	}

	// Before the GUI, the routes, the sign-in gate and the body.
	if b.importHeld && !importHoldAllows(r) {
		importRefuse(w, http.StatusConflict, "import_held")
		return
	}

	if b.serveGUI(w, r) {
		return
	}

	rt, p, allow, malformed := lookup(r.Method, requestTargetPath(r))
	// The existing GET route already contributes GET,HEAD to Allow.
	if b.watermarkWrites && rt == nil && malformed == "" && allow != "" && (r.Method == "PUT" || r.Method == "DELETE" || r.Method == "OPTIONS") {
		write, args, methods, _ := lookupIn(watermarkWriteRoutes, r.Method, requestTargetPath(r))
		if write != nil {
			rt, p, allow = write, args, ""
		} else if methods != "" && r.Method == "OPTIONS" {
			allow += "," + methods
		}
	}
	// OPTIONS consults the gated tables too, for the methods in Allow.
	options := r.Method == "OPTIONS"
	if rt == nil && allow == "" && malformed == "" && (r.Method == "GET" || options) && b.supportReads != nil {
		rt, p, allow, malformed = lookupIn(supportReadRoutes, r.Method, requestTargetPath(r))
	}
	// The read table may already have contributed GET,HEAD for this path.
	if rt == nil && malformed == "" && (r.Method == "POST" && allow == "" || options) && b.supportReads != nil {
		var methods string
		rt, p, methods, malformed = lookupIn(supportFileRoutes, r.Method, requestTargetPath(r))
		if allow != "" && methods != "" {
			allow += ","
		}
		allow += methods
	}
	if rt == nil && allow == "" && malformed == "" && r.Method == "GET" && b.rawCSVNow != nil {
		rt, p, allow, malformed = lookupIn(rawCSVRoutes, r.Method, requestTargetPath(r))
	}
	if rt == nil && allow == "" && malformed == "" && r.Method == "GET" && b.fieldTestCSV && b.rawCSVNow != nil {
		rt, p, allow, malformed = lookupIn(fieldTestCSVRoutes, r.Method, requestTargetPath(r))
	}
	if rt == nil && allow == "" && malformed == "" && (r.Method == "GET" || options) && b.todayLitersNow != nil {
		rt, p, allow, malformed = lookupIn(todayLitersRoutes, r.Method, requestTargetPath(r))
	}
	if rt == nil && allow == "" && malformed == "" && (r.Method == "POST" || options) && b.chameleonRefresh != nil {
		rt, p, allow, malformed = lookupIn(chameleonRefreshRoutes, r.Method, requestTargetPath(r))
	}
	// The account adapter is built complete (runActive, and the test rigs);
	// each handler still answers 404 to one without its operations.
	if rt == nil && allow == "" && malformed == "" && b.accountChanges != nil {
		rt, p, allow, malformed = lookupIn(accountChangeRoutes, r.Method, requestTargetPath(r))
	}
	if rt == nil && allow == "" && malformed == "" && (r.Method == "POST" || options) && b.forceEnabled() {
		rt, p, allow, malformed = lookupIn(forceRoutes, r.Method, requestTargetPath(r))
	}
	if rt == nil && allow == "" && malformed == "" && b.recoveryNow != nil {
		rt, p, allow, malformed = lookupIn(recoveryRoutes, r.Method, requestTargetPath(r))
	}
	if malformed != "" {
		http.Error(w, "Bad Request", http.StatusBadRequest)
		return
	}
	matched = rt
	if allow != "" && r.Method == "OPTIONS" && rt == nil {
		w.Header().Set("Allow", allow)
		sendText(w, 200, "text/html", allow)
		return
	}
	if rt == nil {
		// Express's final handler answers a path no route matched, as
		// serveGUI does under /gui. A route's own 404 is unchanged.
		guiHTML(w, r, http.StatusNotFound, "Error", "Cannot "+r.Method+" "+requestTargetPath(r))
		return
	}
	switch b.signInGate(r) {
	case http.StatusUnauthorized:
		sendJSON(w, http.StatusUnauthorized, jsvalue.Obj(jsvalue.Property("message", jsvalue.Str("Unauthorized"))))
		return
	case http.StatusForbidden:
		sendJSON(w, http.StatusForbidden, jsvalue.Obj(
			jsvalue.Property("code", jsvalue.Str("password_change_required")),
			jsvalue.Property("message", jsvalue.Str("Set a new password to continue.")),
		))
		return
	case http.StatusServiceUnavailable:
		sendJSON(w, http.StatusServiceUnavailable, jsvalue.Obj(
			jsvalue.Property("code", jsvalue.Str("account_check_unavailable")),
			jsvalue.Property("message", jsvalue.Str("The account could not be checked. Try again.")),
		))
		return
	}
	body, err := httpbody.Parse(r)
	if err != nil {
		log.Print("request body rejected")
		sendText(w, 500, "text/plain", "Internal Server Error")
		return
	}
	rt.handler(b, w, r, p, body)
}

// signInGate is settings.js signInStepGate: the status that refuses the request,
// or 0 to pass it to the route. A token signed by this gateway must be unexpired,
// carry a numeric iat, name an enabled account and have been issued at or after
// users.updated_at (session_freshness.go), and one that carries
// mustChangePassword reaches only GET /api/me and POST /auth/login. The
// signature is checked before the account is read, nothing is cached and no
// secret is written.
func (b *backend) signInGate(r *http.Request) int {
	route := r.Method + " " + strings.TrimRight(r.URL.Path, "/")
	if r.Method == http.MethodOptions || route == "POST /auth/login" {
		return 0
	}
	// These read no account; the password step still applies to them.
	public := route == "POST /auth/register" || (r.Method == http.MethodGet && r.URL.Path == systemFeaturesPath)

	// Some route verifiers ignore segments after the second, so the gate does too.
	// Trim the Latin-1 token before splitting and compare the signature part
	// without another trim, as settings.js signedByThisGateway does.
	header := jsvalue.Latin1(r.Header.Get("Authorization"))
	token, hasBearer := strings.CutPrefix(header, "Bearer ")
	if !hasBearer {
		return 0
	}
	body, rest, hasDot := strings.Cut(jsvalue.Trim(token), ".")
	signature, _, _ := strings.Cut(rest, ".")
	if !hasDot || body == "" || signature == "" {
		return 0
	}
	var fault error
	payload, failure := auth.VerifyTokenParts(body, signature, func() (string, error) {
		secret := configuredAuthSecret()
		if secret == "" {
			_, secret, fault = readAuthSecret(authSecretPaths())
		}
		if secret == "" {
			return "", errors.New("authentication secret is unavailable")
		}
		return secret, nil
	})
	// A signed null or non-JSON payload is signed and has no claims.
	if failure != nil && failure.SignedPayload == nil {
		// An unreadable secret might be the one a route accepts.
		if fault != nil && !public {
			log.Printf("[osi-sign-in] ERROR account check failed: %v", fault)
			return http.StatusServiceUnavailable
		}
		// The endpoint owns ordinary bearer admission and its error envelope.
		return 0
	}

	step := route != "GET /api/me" && payload.Get("mustChangePassword").Bool
	id, exp := payload.Get("userId"), payload.Get("exp")
	now := float64(time.Now().UnixMilli())
	if step {
		name := payload.Get("username")
		if id.Kind != jsvalue.Number || id.Num <= 0 || id.Num > 1<<53-1 || math.Trunc(id.Num) != id.Num ||
			name.Kind != jsvalue.String || !name.TrimmedString().Truthy() ||
			exp.Kind != jsvalue.Number || !(exp.Num > now) || math.IsInf(exp.Num, 0) {
			return http.StatusUnauthorized
		}
	}
	if !public {
		// Number(claims.userId) and Number(claims.exp || 0), as the reference;
		// claims.iat must be a finite number above 0, as it is.
		userID, idErr := id.CoerceNumber()
		expiresAt, expErr := exp.OrEmpty().CoerceNumber()
		iat := payload.Get("iat")
		if idErr != nil || expErr != nil || (expiresAt != 0 && now > expiresAt) ||
			!(userID > 0 && userID <= 1<<53-1 && math.Trunc(userID) == userID) ||
			iat.Kind != jsvalue.Number || !(iat.Num > 0) || math.IsInf(iat.Num, 0) {
			return http.StatusUnauthorized
		}
		active, err := b.accountActive(r.Context(), int64(userID), iat.Num)
		if err != nil {
			log.Printf("[osi-sign-in] ERROR account check failed: %v", err)
			return http.StatusServiceUnavailable
		}
		if !active {
			return http.StatusUnauthorized
		}
	}
	if step {
		return http.StatusForbidden
	}
	return 0
}

// accountActive reports whether the account exists, is not disabled and,
// where users.updated_at can be read, issued the token at or after it
// (settings.js accountActive).
func (b *backend) accountActive(ctx context.Context, id int64, issuedAt float64) (bool, error) {
	if b.db == nil {
		return false, errors.New("account database unavailable")
	}
	var disabled, updated any
	hasUpdatedAt := true
	err := b.db.QueryRowContext(ctx, "SELECT disabled_at, updated_at FROM users WHERE id = ?", id).Scan(&disabled, &updated)
	// A users table from before migration 0044 has no disabled_at column, and
	// so no disabled account.
	if err != nil && missingDisabledAt.MatchString(err.Error()) {
		disabled = nil
		err = b.db.QueryRowContext(ctx, "SELECT updated_at FROM users WHERE id = ?", id).Scan(&updated)
		if err != nil && missingUpdatedAt.MatchString(err.Error()) {
			var present int
			hasUpdatedAt = false
			err = b.db.QueryRowContext(ctx, "SELECT 1 FROM users WHERE id = ?", id).Scan(&present)
		}
	}
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	// !row.disabled_at, JavaScript truthiness.
	if storedTruthy(disabled) {
		return false, nil
	}
	if !hasUpdatedAt {
		return true, nil
	}
	return sessionFresh(id, issuedAt, updated, time.Now()), nil
}

func scopedAccess() bool { return os.Getenv("OSI_SCOPED_ACCESS") == "1" }

func sendText(w http.ResponseWriter, status int, mediaType, text string) {
	w.Header().Set("Content-Type", mediaType+"; charset=utf-8")
	w.WriteHeader(status)
	io.WriteString(w, text)
}

func sendJSON(w http.ResponseWriter, status int, value jsvalue.Value) {
	body, err := jsvalue.Stringify(value)
	if err != nil {
		panic(err)
	}
	sendText(w, status, "application/json", string(body))
}

func respond(w http.ResponseWriter, status int, fields ...jsvalue.Field) {
	allowAnyOrigin(w)
	sendJSON(w, status, jsvalue.Obj(fields...))
}

func allowAnyOrigin(w http.ResponseWriter) {
	headers := w.Header()
	headers.Set("Access-Control-Allow-Origin", "*")
	headers.Set("Access-Control-Allow-Methods", "GET,POST,PUT,DELETE,OPTIONS")
	headers.Set("Access-Control-Allow-Headers", "Content-Type,Authorization")
}

// respondComplete is respond with the body's exact Content-Length, so a
// handler that flushes it and goes on working has already ended the
// response (no chunked body waiting for the handler to return).
func respondComplete(w http.ResponseWriter, status int, fields ...jsvalue.Field) {
	body, err := jsvalue.Stringify(jsvalue.Obj(fields...))
	if err != nil {
		panic(err)
	}
	allowAnyOrigin(w)
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	sendText(w, status, "application/json", string(body))
}

func message(w http.ResponseWriter, status int, text string) {
	respond(w, status, jsvalue.Property("message", jsvalue.Str(text)))
}

func databaseError(w http.ResponseWriter, text string, err error) {
	respond(w, 500,
		jsvalue.Property("message", jsvalue.Str(text)),
		jsvalue.Property("detail", jsvalue.Str(err.Error())),
	)
}

// Responses from the flow catch nodes and the route-local promise catches.
func deviceCoercionCatch(w http.ResponseWriter, err *jsvalue.JSError) {
	respond(w, 500, jsvalue.Property("error", jsvalue.Str("device-api failed")),
		jsvalue.Property("message", jsvalue.Str(err.Name+": "+err.Message)))
}

func authCoercionCatch(w http.ResponseWriter, _ *jsvalue.JSError) {
	message(w, 500, "Authentication request failed")
}

func settingsCoercionCatch(w http.ResponseWriter, err *jsvalue.JSError) {
	problem := settingsError{status: 500, message: err.Message}
	settingsRespond(w, problem.status, problem.fields()...)
}

func configCoercionCatch(w http.ResponseWriter, err *jsvalue.JSError) {
	configResponseError(w, 500, err.Message, true)
}

func valveAPICoercionCatch(w http.ResponseWriter, err *jsvalue.JSError) {
	replyScheduleError(w, err)
}

func cancelCoercionCatch(w http.ResponseWriter, err *jsvalue.JSError) {
	sendJSON(w, 500, jsvalue.Obj(jsvalue.Property("message", jsvalue.Str(err.Message))))
}
