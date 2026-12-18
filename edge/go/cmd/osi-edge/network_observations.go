package main

import (
	"context"
	"database/sql"
	"errors"
	"log"
	"math"
	"net/http"
	"os"
	"strings"
	"time"

	"osi-edge/internal/auth"
	"osi-edge/internal/httpbody"
	"osi-edge/internal/jsdate"
	"osi-edge/internal/jsvalue"
)

// GET /api/network/observations: network-api-handler with osi-network-api. It
// pages the passive radio rows of the devices the actor may see, for the
// active installation. It sends no radio command and makes no cloud call.

const networkObservationsPath = "/api/network/observations"

func init() {
	registerWithCatch("GET", networkObservationsPath, (*backend).getNetworkObservations, networkWriteCatch)
}

func (b *backend) getNetworkObservations(w http.ResponseWriter, r *http.Request, _ params, _ httpbody.Body) {
	ctx := r.Context()
	// Express dispatch is permissive, but the flow and the module compare the
	// original path exactly.
	exact := requestTargetPath(r) == networkObservationsPath
	// The flow takes its radio store handle before the module authenticates.
	var installation, gateway string
	radio := exact && radioCaptureEnabled()
	if radio {
		var err error
		if installation, gateway, err = b.networkObservationsStoreKey(ctx); err != nil {
			log.Printf("Network API failed: %v", err)
			networkWriteRespond(w, http.StatusServiceUnavailable, "network_api_unavailable")
			return
		}
	}
	session, ok := b.networkWriteSession(w, r)
	if !ok {
		return
	}
	if !exact || r.Method != http.MethodGet {
		networkWriteRespond(w, http.StatusNotFound, "network API route not found")
		return
	}

	query := httpbody.ParseQuery(r.URL.RawQuery)
	view, err := b.loadNetworkObservations(ctx, session, query)
	if err != nil {
		networkWriteFail(w, err)
		return
	}
	if len(view.devices) == 0 {
		view.send(w, nil, false, jsvalue.Nil())
		return
	}
	limit, err := networkObservationsNumber(query, "limit", 500)
	if err != nil {
		networkWriteFail(w, err)
		return
	}
	limit = math.Floor(math.Min(500, math.Max(1, limit)))
	if !radio {
		networkWriteRespond(w, http.StatusServiceUnavailable, "radio observations unavailable")
		return
	}
	offset, err := networkObservationsNumber(query, "offset", 0)
	if err != nil {
		networkWriteFail(w, err)
		return
	}
	offset = math.Floor(math.Min(100000, math.Max(0, offset)))

	statement := "SELECT * FROM radio_uplinks WHERE deveui IN (?" + strings.Repeat(",?", len(view.devices)-1) +
		") AND installation_uuid=? AND recorded_at >= ? AND recorded_at <= ? ORDER BY recorded_at DESC,id DESC LIMIT ? OFFSET ?"
	args := append(view.devices, view.installation.arg(), view.from, view.to, int(limit)+1, int(offset))
	rows, err := b.networkObservationsRows(ctx, installation, gateway, statement, args)
	if err != nil {
		networkWriteFail(w, err)
		return
	}
	truncated, next := len(rows) > int(limit), jsvalue.Nil()
	if truncated {
		rows, next = rows[:int(limit)], jsvalue.Num(offset+limit)
	}
	view.send(w, rows, truncated, next)
}

// networkObservationsStoreKey is the flow's check before it asks for the
// shared store: the installation is active and both identifiers are usable.
func (b *backend) networkObservationsStoreKey(ctx context.Context) (installation, gateway string, err error) {
	var stored, recovery storedValue
	err = b.db.QueryRowContext(ctx, "SELECT installation_uuid,recovery_state FROM installation_identity WHERE singleton_id=1").Scan(&stored, &recovery)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && !recovery.is("ACTIVE")) {
		return "", "", errors.New("radio installation recovery pending")
	}
	if err != nil {
		return "", "", err
	}
	installation = jsvalue.Lower(jsvalue.Trim(stored.orString("")))
	gateway = jsvalue.Upper(jsvalue.Trim(os.Getenv("DEVICE_EUI")))
	if !radioCaptureUUID4.MatchString(installation) {
		return "", "", errors.New("installation UUID required")
	}
	if !radioCaptureEUI.MatchString(gateway) {
		return "", "", errors.New("gateway EUI required")
	}
	return installation, gateway, nil
}

// networkObservationsView is what the module reads from farming.db and the
// request before it turns to radio.db.
type networkObservationsView struct {
	installation storedValue
	from, to     string
	devices      []any // visible DevEUIs, bound as asked for or as stored
}

func (v networkObservationsView) send(w http.ResponseWriter, rows []jsvalue.Value, truncated bool, next jsvalue.Value) {
	sendJSON(w, http.StatusOK, jsvalue.Obj(
		jsvalue.Property("rows", jsvalue.Arr(rows...)),
		jsvalue.Property("truncated", jsvalue.Bool(truncated)),
		jsvalue.Property("nextOffset", next),
		jsvalue.Property("from", jsvalue.Str(v.from)),
		jsvalue.Property("to", jsvalue.Str(v.to)),
	))
}

// loadNetworkObservations holds one farming.db connection for all its reads
// and releases it on return: the radio store needs the gate afterwards.
func (b *backend) loadNetworkObservations(ctx context.Context, session auth.Session, query jsvalue.Value) (view networkObservationsView, err error) {
	conn, err := b.db.Conn(ctx)
	if err != nil {
		return view, err
	}
	defer conn.Close()
	userUUID, role, err := networkWriteActor(ctx, conn, session)
	if err != nil {
		return view, err
	}
	installation, current, err := networkWriteInstallation(ctx, conn)
	if err != nil {
		return view, err
	}
	view.installation = installation
	if view.from, view.to, err = networkObservationsWindow(query, time.Now()); err != nil {
		return view, err
	}

	// Only a list counts as a request for named devices: one plain
	// deviceEuis=x is a string and leaves the selection implicit.
	var requested []any
	if list := query.Get("deviceEuis"); list.Kind == jsvalue.Array {
		for _, item := range list.List {
			text, err := item.OrEmpty().CoerceString()
			if err != nil {
				return view, err
			}
			eui := upperTrim(text)
			if !hex16.MatchString(eui) {
				return view, networkWriteRefuse(400, "invalid device EUI")
			}
			requested = append(requested, eui)
		}
	}
	devices := requested
	if len(requested) == 0 {
		if devices, err = networkObservationsDevices(ctx, conn); err != nil {
			return view, err
		}
	}
	for _, eui := range devices {
		_, _, err := networkDeviceAccess(ctx, conn, eui, userUUID, role, current)
		var refused *networkWriteProblem
		if len(requested) == 0 && errors.As(err, &refused) && (refused.status == 403 || refused.status == 404) {
			continue
		}
		if err != nil {
			return view, err
		}
		view.devices = append(view.devices, eui)
	}
	return view, nil
}

func networkObservationsDevices(ctx context.Context, conn *farmConn) ([]any, error) {
	rows, err := conn.QueryContext(ctx, "SELECT deveui FROM devices WHERE deleted_at IS NULL ORDER BY deveui")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var devices []any
	for rows.Next() {
		var eui storedValue
		if err := rows.Scan(&eui); err != nil {
			return nil, err
		}
		devices = append(devices, eui.arg())
	}
	return devices, rows.Err()
}

// networkObservationsNumber is Number(query[key] || fallback) || fallback.
func networkObservationsNumber(query jsvalue.Value, key string, fallback float64) (float64, error) {
	value := query.Get(key)
	if !value.Truthy() {
		return fallback, nil
	}
	n, err := value.CoerceNumber()
	if err != nil || n == 0 || math.IsNaN(n) {
		return fallback, err
	}
	return n, nil
}

// networkObservationsWindow is the module's from and to: the last 24 hours
// unless the query says otherwise, and never more than 30 days.
func networkObservationsWindow(query jsvalue.Value, now time.Time) (from, to string, err error) {
	hours, err := networkObservationsNumber(query, "hours", 24)
	if err != nil {
		return "", "", err
	}
	hours = math.Min(24*30, math.Max(1, hours))
	instant := func(key string, fallback float64) (int64, bool, error) {
		value := query.Get(key)
		if zoneEnvNullish(value) {
			at, ok := jsdate.FromMilliseconds(fallback)
			return at.UnixMilli(), ok, nil
		}
		at, ok, err := value.Date(nil)
		return at.UnixMilli(), ok, err
	}
	nowMs := float64(now.UnixMilli())
	start, startOK, err := instant("from", nowMs-hours*3600000)
	if err != nil {
		return "", "", err
	}
	end, endOK, err := instant("to", nowMs)
	if err != nil {
		return "", "", err
	}
	if !startOK || !endOK || start > end || end-start > 30*86400000 {
		return "", "", networkWriteRefuse(400, "invalid observation window")
	}
	return rainISO(start), rainISO(end), nil
}

// networkObservationsRows runs the page query on the capture's store. Like the
// store's all(), it opens or first creates radio.db and refuses a missing,
// unmarked or foreign file.
func (b *backend) networkObservationsRows(ctx context.Context, installation, gateway, statement string, args []any) (out []jsvalue.Value, err error) {
	// Creating the store writes farming.db.
	b.writes.RLock()
	defer b.writes.RUnlock()
	err = b.radio.use(b, installation, gateway, func(store *radioCaptureStore) error {
		// A client that goes away must not leave a half-created store, which
		// every later open would refuse.
		if err := store.initialize(context.WithoutCancel(ctx), b.db); err != nil {
			return err
		}
		rows, err := store.db.QueryContext(ctx, statement, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		out, err = rowsToValues(&farmRows{Rows: rows})
		return err
	})
	return out, err
}
