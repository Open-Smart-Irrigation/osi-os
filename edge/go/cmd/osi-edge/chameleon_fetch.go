package main

// The calibration-missing-query and calibration-batch-fetch nodes of the flows
// at 86d3e16c, with the request rules of their osi-cloud-http helper. The
// sync-pending-commands timer calls fetchPeerCalibrations with the gated
// cloud transport (account_production.go), which refuses the request while
// an account or identity change is pending. There is no default transport: a
// request leaves only through the one the caller passes. Request errors carry
// a fixed category and at most a status or the context's cause: never a URL, a
// token or a response body.

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"osi-edge/internal/jsvalue"
)

const (
	// datetime() compares whole seconds; a miss excludes its array only while
	// it is newer than 24 hours.
	chameleonMissingArrays = `SELECT DISTINCT upper(cr.array_id) AS array_id FROM chameleon_readings cr
		WHERE cr.array_id IS NOT NULL
		AND NOT EXISTS (SELECT 1 FROM chameleon_calibrations cc WHERE cc.array_id = upper(cr.array_id))
		AND NOT EXISTS (SELECT 1 FROM chameleon_calibration_misses cm WHERE cm.array_id = upper(cr.array_id)
			AND datetime(cm.last_tried) > datetime(?, '-24 hours'))`
	chameleonLookupPath = "/api/v1/sync/chameleon/calibrations/lookup"
	// The helper has no size limit; this is far above a gateway's arrays.
	chameleonLookupMaxBody = 1 << 20
)

var (
	errChameleonLookupUnlinked = errors.New("status=none reason=gateway_unlinked")
	errChameleonLookupEndpoint = errors.New("status=none reason=cloud_endpoint_scheme")
	errChameleonLookupRequest  = errors.New("status=none reason=request_failed")
	errChameleonLookupBody     = errors.New("status=none reason=invalid_response")
)

// fetchChameleonCalibrations asks the cloud for the arrays of stored
// diagnostics that have no local calibration and applies the answer. It does
// nothing without a transport, such an array, or a server URL and sync token.
// A failed request writes nothing. No connection or lock is held while the
// request runs.
func (b *backend) fetchChameleonCalibrations(ctx context.Context, transport http.RoundTripper, now func() time.Time) (err error) {
	return b.fetchCalibrations(ctx, transport, now, nil)
}

var errCalibrationPeerStale = errors.New("status=none reason=peer_changed")

// calibrationPeer is the current cloud peer for a calibration request: the
// linked account's stored server URL and sync token, exactly as the sync
// workers read them (readRefreshTarget). Unlike chameleonServer it never
// falls back on CLOUD_SERVER_URL, CLOUD_SYNC_TOKEN or SYNC_TOKEN. ok is false
// for an unlinked gateway, a pending account or identity change, or a peer
// that disagrees with the account row.
func calibrationPeer(ctx context.Context, db farmReadQueries) (target refreshTarget, ok bool, err error) {
	target, err = readRefreshTarget(ctx, db)
	if err != nil || target.peer.server == "" || target.peer.token == "" {
		return refreshTarget{}, false, err
	}
	return target, true, nil
}

// current reports errCalibrationPeerStale unless t is still the current
// peer. Called inside the write transaction, it fences a late answer.
func (t refreshTarget) current(ctx context.Context, db farmReadQueries) error {
	now, ok, err := calibrationPeer(ctx, db)
	if err != nil {
		return err
	}
	if !ok || now != t {
		return errCalibrationPeerStale
	}
	return nil
}

// fetchPeerCalibrations is fetchChameleonCalibrations bound to the current
// peer: the request goes to its server with its token, and the answer is
// applied only while that peer is still current.
func (b *backend) fetchPeerCalibrations(ctx context.Context, transport http.RoundTripper, now func() time.Time) error {
	target, ok, err := calibrationPeer(ctx, b.db)
	if err != nil {
		return fmt.Errorf("chameleon calibration lookup: %w", err)
	}
	if !ok {
		return nil
	}
	return b.fetchCalibrations(ctx, transport, now, &target)
}

func (b *backend) fetchCalibrations(ctx context.Context, transport http.RoundTripper, now func() time.Time, peer *refreshTarget) (err error) {
	if transport == nil {
		return nil
	}
	defer jsvalue.CatchConversion(&err)
	missing, err := queryZones(ctx, b.db, chameleonMissingArrays, rainISO(now().UnixMilli()))
	if err != nil {
		return fmt.Errorf("chameleon calibration lookup: %w", err)
	}
	if len(missing) == 0 {
		return nil
	}
	var server, token string
	if peer != nil {
		server, token = peer.url, peer.peer.token
	} else if server, token, err = b.chameleonServer(ctx); err != nil {
		return fmt.Errorf("chameleon calibration lookup: %w", err)
	}
	if server == "" || token == "" {
		return nil
	}
	arrayIDs := make([]jsvalue.Value, len(missing))
	for i, row := range missing {
		arrayIDs[i] = row.Get("array_id")
	}
	response, err := chameleonLookup(ctx, transport, server, token, arrayIDs)
	if err != nil {
		return fmt.Errorf("chameleon calibration lookup: %w", err)
	}
	return b.applyPeerCalibrations(ctx, response, now(), peer)
}

func (b *backend) chameleonServer(ctx context.Context) (server, token string, err error) {
	users, err := queryZones(ctx, b.db,
		"SELECT server_url, server_sync_token FROM users WHERE auth_mode = ? AND server_sync_token IS NOT NULL LIMIT 1", "server")
	if err != nil {
		return "", "", err
	}
	var user jsvalue.Value
	if len(users) > 0 {
		user = users[0]
	}
	// The URL and the token each fall back on their own.
	stored := func(column string) string {
		if value := user.Get(column); value.Truthy() {
			return value.MustString()
		}
		return ""
	}
	server = cmp.Or(stored("server_url"), os.Getenv("CLOUD_SERVER_URL"))
	token = cmp.Or(stored("server_sync_token"), os.Getenv("CLOUD_SYNC_TOKEN"), os.Getenv("SYNC_TOKEN"))
	return server, token, nil
}

// chameleonLookupTimeout is OSI_CLOUD_REST_TIMEOUT_MS, 30 s when it is not a
// number or is zero, and at least the helper's 1 s.
func chameleonLookupTimeout() time.Duration {
	ms := jsvalue.Str(cmp.Or(os.Getenv("OSI_CLOUD_REST_TIMEOUT_MS"), "30000")).MustNumber()
	if ms == 0 || math.IsNaN(ms) {
		ms = 30000
	}
	ms = min(max(ms, 1000), math.MaxInt32)
	return time.Duration(ms * float64(time.Millisecond))
}

// chameleonLookup posts the array ids and returns the decoded 2xx answer. A
// body that is not JSON is an undefined value: it names no array.
func chameleonLookup(ctx context.Context, transport http.RoundTripper, server, token string, arrayIDs []jsvalue.Value) (jsvalue.Value, error) {
	none := jsvalue.Value{}
	body, err := jsvalue.Stringify(jsvalue.Obj(jsvalue.Property("array_ids", jsvalue.Arr(arrayIDs...))))
	if err != nil {
		return none, errChameleonLookupRequest
	}
	status, value, err := chameleonRequest(ctx, transport, http.MethodPost, server, chameleonLookupPath, token, bytes.NewReader(body))
	if err == nil && (status < 200 || status >= 300) {
		return none, fmt.Errorf("status=%d reason=http_error", status)
	}
	return value, err
}

// The manual GET distinguishes a missing calibration from other upstream
// failures. The batch POST treats every non-2xx status as an error.
func chameleonRequest(ctx context.Context, transport http.RoundTripper, method, server, path, token string, body io.Reader) (int, jsvalue.Value, error) {
	none := jsvalue.Value{}
	target := jsvalue.Trim(strings.TrimSuffix(server, "/") + path)
	endpoint, err := url.Parse(target)
	if err != nil || endpoint.Scheme != "http" && endpoint.Scheme != "https" {
		return 0, none, errChameleonLookupRequest
	}
	// The token leaves only for a linked gateway and an allowed endpoint.
	if jsvalue.Trim(os.Getenv("DEVICE_MQTT_PASSWORD")) == "" {
		return 0, none, errChameleonLookupUnlinked
	}
	if !zoneEnvCloudEndpoint(endpoint) {
		return 0, none, errChameleonLookupEndpoint
	}
	ctx, cancel := context.WithTimeout(ctx, chameleonLookupTimeout())
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, method, target, body)
	if err != nil {
		return 0, none, errChameleonLookupRequest
	}
	request.Header.Set("Authorization", "Bearer "+token)
	if method == http.MethodPost {
		request.Header.Set("Content-Type", "application/json")
	}
	failed := func() error {
		if cause := ctx.Err(); cause != nil {
			return fmt.Errorf("%w: %w", errChameleonLookupRequest, cause)
		}
		return errChameleonLookupRequest
	}
	// RoundTrip follows no redirect; a 3xx is a failure like any other status.
	response, err := transport.RoundTrip(request)
	if err != nil || response == nil || response.Body == nil {
		return 0, none, failed()
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return response.StatusCode, none, nil
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, chameleonLookupMaxBody+1))
	if err != nil {
		return 0, none, failed()
	}
	if len(data) > chameleonLookupMaxBody {
		return 0, none, errChameleonLookupBody
	}
	value, err := jsvalue.Parse(data)
	if err != nil {
		return response.StatusCode, none, nil
	}
	return response.StatusCode, value, nil
}
