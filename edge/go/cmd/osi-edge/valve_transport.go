package main

import (
	"context"
	"crypto/tls"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"log"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	"github.com/chirpstack/chirpstack/api/go/v4/api"
	"github.com/google/uuid"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"

	"osi-edge/internal/jsvalue"
	"osi-edge/internal/procfence"
)

// radioFence admits every ChirpStack call through the process fence: after
// a fatal scheduler fault no new radio call starts (procfence). A call
// already sent completes.
func radioFence(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
	procfence.Admit()
	return invoker(ctx, method, req, reply, cc, opts...)
}

type valveRadio struct {
	api.DeviceServiceClient
	conn *grpc.ClientConn
	key  string
}

// chirpstackClientConfig runs the checks of the osi-chirpstack-helper
// ChirpStackClient constructor (index.js:283-286), in its order, and returns
// the error it throws: normalizeApiUrl (an empty trimmed URL, then a URL
// new URL() refuses) and createMetadata (an empty trimmed key, then a key
// grpc-js refuses as a metadata value: anything outside printable ASCII).
// Node-RED callers that build the client eagerly (cancel-ingress, the
// encoder) fail with this message before their first write.
func chirpstackClientConfig() (*url.URL, string, error) {
	raw := jsvalue.Trim(os.Getenv("CHIRPSTACK_API_URL"))
	if raw == "" {
		return nil, "", errors.New("CHIRPSTACK_API_URL is required")
	}
	address := raw
	if !strings.Contains(address, "://") {
		address = "http://" + address
	}
	endpoint, err := url.Parse(address)
	if err != nil {
		return nil, "", errors.New("Invalid URL")
	}
	// new URL() also refuses a special scheme without a host. Go's
	// url.Parse is the approximation; hostile URL shapes are not probed.
	switch endpoint.Scheme { // url.Parse lower-cases the scheme
	case "http", "https", "ws", "wss", "ftp":
		if endpoint.Hostname() == "" {
			return nil, "", errors.New("Invalid URL")
		}
	}
	key := jsvalue.Trim(os.Getenv("CHIRPSTACK_API_KEY"))
	if key == "" {
		return nil, "", errors.New("CHIRPSTACK_API_KEY is required")
	}
	if strings.ContainsFunc(key, func(r rune) bool { return r < 0x20 || r > 0x7e }) {
		return nil, "", errors.New("CHIRPSTACK_API_KEY contains characters not allowed in gRPC metadata")
	}
	return endpoint, key, nil
}

func chirpstackClientConfigError() error {
	_, _, err := chirpstackClientConfig()
	return err
}

// errValveTransportUnavailable is push.js lazyTransport's rejection when its
// factory cannot build the ChirpStack client: Error(
// 'chirpstack_transport_unavailable') with code 'transport_unavailable'.
var errValveTransportUnavailable = errors.New("chirpstack_transport_unavailable")

var lazyRadioWarned sync.Once

// openValveRadioLazy is the radio of a Node-RED path that builds its client
// through push.js lazyTransport (the valve API, the one-time and clock
// ticks, the decommission sweep): a client that cannot be built does not
// throw; every call rejects with errValveTransportUnavailable, so the writes
// before the first call still happen. Warned once per process, as
// lazyTransport warns once per runtime.
func openValveRadioLazy() (*valveRadio, error) {
	err := chirpstackClientConfigError()
	if err == nil {
		return openValveRadio()
	}
	lazyRadioWarned.Do(func() {
		log.Printf("[valve-control] ChirpStack client unavailable; STREGA writes fail closed and plan snapshots stay pending: %v", err)
	})
	refuse := func(context.Context, string, any, any, *grpc.ClientConn, grpc.UnaryInvoker, ...grpc.CallOption) error {
		return errValveTransportUnavailable
	}
	conn, err := grpc.NewClient("passthrough:///chirpstack-unavailable",
		grpc.WithTransportCredentials(insecure.NewCredentials()), grpc.WithChainUnaryInterceptor(radioFence, refuse))
	if err != nil {
		return nil, err
	}
	return &valveRadio{DeviceServiceClient: api.NewDeviceServiceClient(conn), conn: conn}, nil
}

func openValveRadio() (*valveRadio, error) {
	endpoint, key, err := chirpstackClientConfig()
	if err != nil {
		return nil, err
	}
	if endpoint.Hostname() == "" {
		// A non-special scheme with no host: the JS constructor accepts it
		// and the first call fails; Go refuses it here.
		return nil, errors.New("invalid CHIRPSTACK_API_URL")
	}
	port := endpoint.Port()
	creds := insecure.NewCredentials()
	if endpoint.Scheme == "https" {
		creds = credentials.NewTLS(&tls.Config{})
		if port == "" {
			port = "443"
		}
	} else if port == "" {
		port = "80"
	}
	conn, err := grpc.NewClient(net.JoinHostPort(endpoint.Hostname(), port), grpc.WithTransportCredentials(creds), grpc.WithDisableRetry(),
		grpc.WithUnaryInterceptor(radioFence))
	if err != nil {
		return nil, err
	}
	return &valveRadio{DeviceServiceClient: api.NewDeviceServiceClient(conn), conn: conn, key: key}, nil
}

func (radio *valveRadio) request(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+radio.key),
		time.Duration(valveRPCDeadlineMS()*float64(time.Millisecond)))
}

func valveRPCDeadlineMS() float64 {
	ms := jsvalue.Str(os.Getenv("OSI_CHIRPSTACK_GRPC_DEADLINE_MS")).MustNumber()
	if math.IsNaN(ms) || math.IsInf(ms, 0) || ms <= 0 {
		return 20000
	}
	return math.Min(ms, 120000)
}

type valveClockReceipt struct {
	bootID   string
	uptimeMS int64
}

func (r valveClockReceipt) fields() []jsvalue.Field {
	if r.bootID == "" {
		return []jsvalue.Field{
			jsvalue.Property("boot_id", jsvalue.Nil()),
			jsvalue.Property("uptime_ms", jsvalue.Nil()),
		}
	}
	return []jsvalue.Field{
		jsvalue.Property("boot_id", jsvalue.Str(r.bootID)),
		jsvalue.Property("uptime_ms", jsvalue.Num(float64(r.uptimeMS))),
	}
}

type valveDispatchOptions struct {
	actor           string
	schedulerReason string
	scheduleID      string
	scheduleArg     any // the stored schedule_uuid the intent claim binds (a BLOB stays a BLOB)
	existingID      string
	fireAt          time.Time
	fireAtText      string
	// flow carries a calibration read the caller already made (the manual
	// route reads it before the encoder's checks, as write-strega-expectation).
	flow *valveFlow
	// cloud is set for a verified cloud delivery (sync_cloud_valve.go).
	cloud *cloudValveClaim
	// timed is the frame of a TIMED_ACTION OPEN (PUT .../strega/timed-action)
	// and its duration in seconds; nil for every other caller.
	timed *stregaTimedOpen
}

// cloudValveClaim carries what the 0.9 encoder takes from a cloud command:
// the ledger type and effect key of the IN_PROGRESS owner that
// executeValveAttempt writes for a command with an actor, the actuator_log
// zone that "Apply zone_id from lookup" reads from devices, and the claim,
// which runs inside the reservation transaction before the radio.
type cloudValveClaim struct {
	kind, effect string
	logZone      sql.NullInt64
	claim        func(context.Context, *farmTx) error
	// seconds is the open's authorized duration, ceil(duration_seconds/60)*60:
	// liveWriteExpectation leaves duration_seconds undefined for a cloud open,
	// so the encoder compares with duration_minutes*60 (live-authorize.js:498-503).
	seconds int
	// expires is the queue expiry the sender put on a timed open, undefined
	// without one, and clock the dispatcher's clock it is compared with. A
	// CLOSE never carries it: live-transport.js:293-296 builds that command
	// without the sender's expiry.
	expires jsvalue.Value
	clock   func() time.Time
}

// reserveExpiry is reserveValveCommandTx's check of the sender's expiry
// (dispatch.js:583-593): the instant as nowIso writes it, or "" without one.
// nowIso reads fewer forms than new Date and refuses the others; only that
// refusal is taken from valveEffectInstant, never its instant.
func (c *cloudValveClaim) reserveExpiry() (string, error) {
	if c == nil || !c.expires.Truthy() {
		return "", nil
	}
	at, ok := parseCommandExpiry(c.expires)
	if !ok || valveEffectInstant(c.expires).IsZero() {
		return "", valveCodedError{"invalid_timestamp", "now must be a valid timestamp"}
	}
	if c.elapsed(at) {
		return "", valveCodedError{"command_expired", "command expiry must be after now"}
	}
	return valveISO(at), nil
}

// elapsed compares in milliseconds, as 0.9 does: an expiry equal to now has
// passed.
func (c *cloudValveClaim) elapsed(at time.Time) bool {
	return at.UnixMilli() <= c.clock().UnixMilli()
}

// expired reports whether the expiry stored on this attempt has passed.
func (c *cloudValveClaim) expired(transport jsvalue.Value) bool {
	at, ok := explicitValveExpiry(transport)
	return ok && c != nil && c.elapsed(at)
}

// explicitValveExpiry is the queue expiry the sender put on the command, as
// the reservation stored it. One that cannot be read is the zero time, long
// past, and never counts as no expiry.
func explicitValveExpiry(transport jsvalue.Value) (time.Time, bool) {
	stored := nullish(transport.Get("effect_snapshot").Get("explicit_expiry_at"))
	if stored.Kind == jsvalue.Null {
		return time.Time{}, false
	}
	if at, ok := parseCommandExpiry(stored); ok {
		return at, true
	}
	return time.Time{}, true
}

// stregaTimedOpen is a TIMED_ACTION OPEN as write-strega-expectation hands
// it to executeValveAttempt: the encoder's own frame (0x21, 0x41 or 0x81 and
// the amount) and port, and duration_seconds (amount × unit), which the
// reservation stores as commanded_duration_seconds. The encoder records no acceptance for it: its
// action starts with neither OPEN nor CLOSE, so target_state stays, and the
// local command has no ledger row; the route writes its own actuator_log row.
type stregaTimedOpen struct {
	port    uint32
	frame   []byte
	seconds int
}

// errValveCommandMutated is the live encoder's refusal of a timed open whose
// frame no longer matches what was authorized (live-transport.js:297-308).
var errValveCommandMutated = valveCodedError{"command_mutated", "authorized STREGA command no longer matches the encoded frame"}

// timedOpenMutated is the encoder's command_mutated check and
// executeValveAttempt's classification (dispatch.js:1236-1243) for the two
// timed callers, the local TIMED_ACTION route and a cloud open: the frame
// that would be sent must be SELF_CLOSING_OPEN on FPort 2 and encode exactly
// the authorized seconds. 0.9 names a misclassified frame unsupported_effect;
// here every failure is command_mutated. Other callers are not checked.
func (o valveDispatchOptions) timedOpenMutated(minutes int) bool {
	port, frame, authorized := uint32(2), []byte{0x41, byte(minutes)}, 0
	switch {
	case o.timed != nil:
		port, frame, authorized = o.timed.port, o.timed.frame, o.timed.seconds
	case o.cloud != nil:
		authorized = o.cloud.seconds
	default:
		return false
	}
	class, encoded := actuatingValveEffect(float64(port), frame)
	return class != "SELF_CLOSING_OPEN" || port != 2 || encoded != authorized
}

// scheduleBind is the stored schedule_uuid the one-time intent claim binds
// (a BLOB stays a BLOB), or scheduleID when the caller has no stored value.
func (o valveDispatchOptions) scheduleBind() any {
	if o.scheduleArg != nil {
		return o.scheduleArg
	}
	return o.scheduleID
}

// valveFlow is the zone calibration write-strega-expectation reads for a
// timed open before the encoder runs.
type valveFlow struct {
	rate   sql.NullFloat64
	source sql.NullString
}

var valveQueueID = regexp.MustCompile(`(?i)^[0-9a-f]{8}-[0-9a-f]{4}-[1-5][0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

var valveDispatchEUI = regexp.MustCompile(`^[0-9A-F]{16}$`)
var errInvalidValveEUI = errors.New("invalid_device_eui")

// invalidValveEUIMessage is dispatch.js normalizeDevice's error message.
const invalidValveEUIMessage = "device_eui must be a 16-character hexadecimal EUI"

// normalizeValveDispatchEUI is osi-valve-control dispatch.js normalizeDevice:
// String(value).trim().toUpperCase() must be 16 hex digits. Every JS radio
// writer (executeValveAttempt, enqueueValveCommandWithRetry, withValveWriter,
// flushValveQueue) runs it before its first write.
func normalizeValveDispatchEUI(eui string) (string, bool) {
	eui = jsvalue.Upper(jsvalue.Trim(eui))
	return eui, valveDispatchEUI.MatchString(eui)
}

// refuseMissingActuators is the live-transport encoder's first check: with
// CHIRPSTACK_APP_ACTUATORS empty it answers 503 transport_unavailable before
// any dispatch write or radio call. It reports whether it answered.
func refuseMissingActuators(w http.ResponseWriter) bool {
	if jsvalue.Trim(os.Getenv("CHIRPSTACK_APP_ACTUATORS")) != "" {
		return false
	}
	respond(w, 503, jsvalue.Property("error", jsvalue.Str("transport_unavailable")),
		jsvalue.Property("message", jsvalue.Str("Missing CHIRPSTACK_APP_ACTUATORS; refusing STREGA downlink")))
	return true
}

// Dispatch owns the journal before sending and keeps the acceptance decision
// even when writing the radio receipt fails. The caller holds this valve's
// writer across the whole operation. The reservation and attempt commit
// before the enqueue RPC, which borrows no SQLite connection.
func (b *backend) dispatchValve(ctx context.Context, valve valveDevice, commandID, action string, minutes int, options valveDispatchOptions) (phase, queueID string, err error) {
	var flowRate sql.NullFloat64
	var flowSource sql.NullString
	if action == valveOpen && options.scheduleID == "" {
		// write-strega-expectation reads the calibration before the encoder
		// checks the key and the conditional hold.
		flow := options.flow
		if flow == nil {
			if flow, err = b.valveFlowRate(ctx, valve); err != nil {
				return "write_failed", "", err
			}
		}
		flowRate, flowSource = flow.rate, flow.source
	}
	if options.scheduleID == "" {
		// The encoder (live-transport.js) builds the ChirpStack client
		// before executeValveAttempt, so a constructor throw comes before
		// normalizeDevice's hex check and the conditional hold, with phase
		// 'UNKNOWN' (the error has no code). A one-time open builds it
		// lazily at its first transport call instead.
		if err := chirpstackClientConfigError(); err != nil {
			return "UNKNOWN", "", err
		}
	}
	if action == valveOpen && options.timedOpenMutated(minutes) {
		return "command_mutated", "", errValveCommandMutated
	}
	eui, valid := normalizeValveDispatchEUI(valve.eui)
	if !valid {
		return "invalid_device_eui", "", errInvalidValveEUI
	}
	valve.eui = eui
	// executeValveAttempt's firstContext: the runtime clock read before the
	// reservation. It decides only the CLOSE variant and its receipt.
	var first valveObservationClock
	if action == valveOpen || action == valveClose {
		first = b.checkValveObservationClock()
	}
	expectationID := commandID
	port, frame := uint32(2), []byte{0x41, byte(minutes)}
	switch action {
	case valveClose:
		expectationID = uuid.NewString()
		port, frame = 1, []byte{0x30}
	case valveTimedClose:
		frame[0] = 0x40
	case valveOpen:
		var busy bool
		var err error
		if options.timed != nil {
			port, frame = options.timed.port, options.timed.frame
			// executeValveAttempt reads the device's observation in its
			// reservation, under the writer this caller holds; the local
			// timed open passes no state of its own (dispatch.js:1270-1273).
			// The read and the hold share one BEGIN IMMEDIATE, as there.
			err = b.db.withImmediateTx(ctx, func(tx *farmConn) error {
				e := tx.QueryRowContext(ctx, "SELECT current_state, updated_at FROM devices WHERE UPPER(deveui)=UPPER(?)",
					valve.eui).Scan(&valve.state, &valve.updated)
				if e != nil && !errors.Is(e, sql.ErrNoRows) {
					return e
				}
				busy, e = conditionalHoldOn(ctx, tx, valve, commandID, eventTraceNow())
				return e
			})
		} else {
			busy, err = b.conditionalValveHold(ctx, valve, commandID, eventTraceNow())
		}
		if err != nil {
			return "write_failed", "", err
		}
		if busy {
			return "valve_busy", "", nil
		}
	default:
		return "unsupported_command", "", nil
	}
	// The encoder's client was validated above; a one-time open uses
	// runOnceTickLazy's lazy client, whose failure surfaces at the enqueue.
	radio, err := openValveRadioLazy()
	if err != nil {
		return "UNKNOWN", "", err
	}
	defer radio.conn.Close()

	if action == valveTimedClose {
		var replayed bool
		phase, queueID, replayed, err = b.dispatchValveOpaque(ctx, radio, valve.eui, commandID, float64(port), frame, nil)
		// The encoder records an acceptance only for a frame it sent.
		if phase == "ACCEPTED" && !replayed {
			err = errors.Join(err, b.recordValveAcceptance(ctx, valve, commandID, action, minutes, "", nil))
		}
		return phase, queueID, err
	}

	now := eventTraceNow()
	anchor := now
	commandedAt := valveISO(now)
	var trigger any
	if options.scheduleID != "" {
		// The expectation preserves a restored schedule's wire spelling.
		// Effect and duration arithmetic use its parsed instant.
		anchor, commandedAt, trigger = options.fireAt, options.fireAtText, "one_time"
		expectationID = uuid.NewString()
	}
	duration := time.Duration(minutes) * time.Minute
	if options.timed != nil {
		duration = time.Duration(options.timed.seconds) * time.Second
	}
	seconds := int(duration / time.Second)
	var volume any
	volumeSource := "unknown"
	if flowRate.Valid {
		// write-strega-expectation: (seconds / 60) * flowRateLpm.
		volume = float64(seconds) / 60 * flowRate.Float64
		volumeSource = "estimated_duration_flow_rate"
	}
	snapshot := valveEffectSnapshot(valve.eui, port, frame, anchor, duration)
	if action == valveClose && first.reason != "trusted" && first.receipt.bootID != "" {
		// A permanent CLOSE under an untrusted clock carries no wall horizon.
		snapshot = valveUnboundedCloseSnapshot(valve.eui, first.receipt)
	}
	transport := jsvalue.Obj(jsvalue.Property("effect_snapshot", snapshot))
	tx, err := b.db.BeginTx(ctx, nil)
	if err != nil {
		return "write_failed", "", err
	}
	defer tx.Rollback()
	if options.cloud != nil {
		if err := options.cloud.claim(ctx, tx); err != nil {
			return "write_failed", "", err
		}
		expires, err := options.cloud.reserveExpiry()
		if err != nil {
			return "write_failed", "", err
		}
		if expires != "" {
			transport = expiringValveTransport(snapshot, expires)
		}
	}
	if options.scheduleID != "" {
		result, err := tx.ExecContext(ctx, `UPDATE valve_once_dispatch_intents SET state='ATTEMPTED',
			attempted_at=COALESCE(attempted_at, ?), updated_at=datetime('now') WHERE schedule_uuid=? AND state IN ('PENDING','UNKNOWN')`,
			valveISO(now), options.scheduleBind())
		if err != nil {
			return "write_failed", "", err
		}
		if count, err := result.RowsAffected(); err != nil || count != 1 {
			return "write_failed", "", errors.Join(err, errors.New("one-time intent was not claimed"))
		}
	}
	if options.existingID != "" {
		expectationID = options.existingID
		var raw sql.NullString
		err = tx.QueryRowContext(ctx, "SELECT transport_json FROM valve_actuation_expectations WHERE expectation_id=? AND command_id=? AND device_eui=?",
			expectationID, commandID, valve.eui).Scan(&raw)
		if err != nil {
			return "write_failed", "", err
		}
		transport, err = valveStoredJSON(raw.String)
		if err != nil || transport.Get("phase").Truthy() || transport.Get("attempted_at").Truthy() ||
			transport.Get("attempt_receipt").Truthy() || !valveOnceSnapshotMatches(transport, valve.eui, minutes) {
			return "write_failed", "", errors.Join(err, errors.New("one-time reservation no longer matches the frame"))
		}
	} else {
		if err := eventTraceGate(ctx, "reservation", valve.eui); err != nil {
			return "write_failed", "", err
		}
		// reserveValveCommandTx stores the command's effect key, else NULL:
		// only a cloud delivery carries one (command-ingress.js).
		var effectKey any
		if options.cloud != nil && options.cloud.effect != "" {
			effectKey = options.cloud.effect
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO valve_actuation_expectations(
		expectation_id, device_eui, zone_id, command_id, effect_key, commanded_at,
		commanded_duration_seconds, expected_close_at, flow_rate_lpm, flow_rate_source,
		estimated_gross_liters, volume_source, created_at, transport_json, trigger)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			expectationID, valve.eui, zoneDouble(valve.zone), commandID, effectKey, commandedAt,
			seconds, valveISO(anchor.Add(duration)), flowRate, flowSource,
			volume, volumeSource, valveISO(now), valveJSON(transport), trigger)
		if err != nil {
			return "write_failed", "", err
		}
	}
	if options.actor != "" && action == valveOpen {
		if options.cloud != nil {
			err = recordCloudValveIntent(ctx, tx, valve.eui, commandID, options.cloud, options.actor, now)
		} else {
			err = recordScopedValveIntent(ctx, tx, valve.eui, commandID, options.actor, now)
		}
		if err != nil {
			return "write_failed", "", err
		}
	}
	if err := tx.Commit(); err != nil {
		return "write_failed", "", err
	}
	// finalContext: 0.9 reads the clock again after the snapshot commit. Only
	// the rejection records depend on this read.
	b.checkValveObservationClock()

	if err := b.claimValveAttempt(ctx, expectationID, &transport, action != valveClose, options.cloud); err != nil {
		return "write_failed", "", err
	}
	attemptedAt := transport.Get("attempted_at").MustString()
	var enqueueErr error
	if options.cloud.expired(transport) {
		// osi-chirpstack-helper attachExpiry, the last check before the RPC.
		phase, enqueueErr = "enqueue_failed_before_acceptance", errors.New("Command expired")
		transport.Set(jsvalue.Property("failure_code", jsvalue.Str(phase)))
		transport.Set(jsvalue.Property("failed_at", jsvalue.Str(valveISO(eventTraceNow()))))
		transport.Set(jsvalue.Property("phase", jsvalue.Str(phase)))
	} else {
		phase, queueID, enqueueErr = radio.enqueueValveFrame(ctx, valve.eui, port, frame, &transport)
	}
	_, err = b.db.ExecContext(ctx, "UPDATE valve_actuation_expectations SET transport_json=? WHERE expectation_id=?",
		valveJSON(transport), expectationID)
	if phase == "ACCEPTED" && err != nil {
		b.retryValveAcceptance(ctx, valve.eui, expectationID, commandID, attemptedAt, queueID, transport.Get("accepted_at"))
	}
	if options.actor != "" && action == valveOpen {
		err = errors.Join(err, b.settleScopedValveIntent(ctx, commandID, phase, enqueueErr))
	}
	if phase == "ACCEPTED" && options.scheduleID == "" && options.timed == nil {
		if options.schedulerReason != "" {
			err = errors.Join(err, b.recordDailyValveAcceptance(ctx, valve, minutes, options.schedulerReason))
		} else {
			err = errors.Join(err, b.recordValveAcceptance(ctx, valve, commandID, action, minutes, options.actor, options.cloud))
		}
	}
	return phase, queueID, errors.Join(err, enqueueErr)
}

// ExpiresAt is set only from the expiry the sender put on the command
// (explicit_expiry_at; dispatch.js:1159-1174). Every other frame omits it: the
// calculated 31-minute cutoff is observation evidence and never a radio queue
// expiry of the gateway's own.
func (radio *valveRadio) enqueueValveFrame(ctx context.Context, eui string, port uint32, frame []byte, transport *jsvalue.Value) (phase, queueID string, err error) {
	callCtx, stop := radio.request(ctx)
	defer stop()
	item := &api.DeviceQueueItem{DevEui: eui, FPort: port, Data: frame}
	if at, ok := explicitValveExpiry(*transport); ok {
		item.ExpiresAt = timestamppb.New(at)
	}
	reply, err := radio.Enqueue(callCtx, &api.EnqueueDeviceQueueItemRequest{QueueItem: item})
	eventTrace("enqueue-continuation", eui)
	at := jsvalue.Str(valveISO(eventTraceNow()))
	queueID = reply.GetId()
	switch {
	case err == nil && valveQueueID.MatchString(jsvalue.Trim(queueID)):
		phase = "ACCEPTED"
		transport.Set(jsvalue.Property("queue_id", jsvalue.Str(queueID)))
		transport.Set(jsvalue.Property("accepted_at", at))
	case status.Code(err) == codes.InvalidArgument || status.Code(err) == codes.Unauthenticated:
		phase, queueID = "enqueue_rejected", ""
		transport.Set(jsvalue.Property("failure_code", jsvalue.Str(phase)))
		transport.Set(jsvalue.Property("failed_at", at))
	default:
		phase, queueID = "UNKNOWN", ""
		if err == nil {
			err = errors.New("enqueue returned an invalid queue id")
		}
		// osi-chirpstack-helper keeps error.details of a gRPC failure.
		err = valveRPCError{message: valveRPCMessage(err), cause: err}
		transport.Set(jsvalue.Property("error", jsvalue.Str(err.Error())))
		transport.Set(jsvalue.Property("unknown_at", at))
	}
	transport.Set(jsvalue.Property("phase", jsvalue.Str(phase)))
	return phase, queueID, err
}

// valveRPCError carries the gRPC details text as its message and keeps the
// status error reachable for status.Code.
type valveRPCError struct {
	message string
	cause   error
}

func (e valveRPCError) Error() string { return e.message }
func (e valveRPCError) Unwrap() error { return e.cause }

// valveAttemptAt marks an attempt without a receipt or a trusted stamp, as
// claimOwnerAttemptTx does for an owner without an effect snapshot.
func valveAttemptAt(transport *jsvalue.Value, at time.Time) {
	stamp := jsvalue.Str(valveISO(at))
	transport.Set(jsvalue.Property("phase", jsvalue.Str("ATTEMPTED")))
	transport.Set(jsvalue.Property("intent_at", stamp))
	transport.Set(jsvalue.Property("attempted_at", stamp))
	transport.Set(jsvalue.Property("enqueue_timeout_ms", jsvalue.Num(valveRPCDeadlineMS())))
}

// claimValveAttempt is claimOwnerAttemptTx for an owner with an effect
// snapshot. Its clock read (claimContext) comes before the claim transaction:
// its receipt becomes attempt_receipt, and only a trusted verdict stamps
// attempt_trusted_at. With mayOpen its commit is on disk before it returns.
// An open whose sender's expiry has passed is refused and keeps its
// reservation without a phase (dispatch.js:1059-1061).
func (b *backend) claimValveAttempt(ctx context.Context, id string, transport *jsvalue.Value, mayOpen bool, cloud *cloudValveClaim) error {
	clock := b.checkValveObservationClock()
	tx, err := b.db.beginValveClaim(ctx, mayOpen)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if cloud.expired(*transport) {
		return valveCodedError{"command_expired", "immutable queue cutoff has elapsed"}
	}
	now := clock.now
	transport.Set(jsvalue.Property("phase", jsvalue.Str("INTENT")))
	transport.Set(jsvalue.Property("intent_at", jsvalue.Str(valveISO(now))))
	_, err = tx.ExecContext(ctx, "UPDATE valve_actuation_expectations SET transport_json=? WHERE expectation_id=?",
		valveJSON(*transport), id)
	if err != nil {
		return err
	}
	valveAttemptAt(transport, now)
	if clock.receipt.bootID != "" {
		transport.Set(jsvalue.Property("attempt_receipt", jsvalue.Obj(clock.receipt.fields()...)))
	}
	if clock.reason == "trusted" {
		transport.Set(jsvalue.Property("attempt_trusted_at", jsvalue.Str(valveISO(now))))
	}
	_, err = tx.ExecContext(ctx, "UPDATE valve_actuation_expectations SET transport_json=? WHERE expectation_id=?",
		valveJSON(*transport), id)
	if err != nil {
		return err
	}
	return tx.Commit()
}

func (b *backend) retryValveAcceptance(ctx context.Context, eui, id, commandID, attemptedAt, queueID string, at jsvalue.Value) {
	ctx = context.WithoutCancel(ctx)
	go func() {
		defer func() {
			if p := recover(); p != nil {
				log.Printf("valve acceptance recovery %s panic: %v\n%s", id, p, debug.Stack())
			}
		}()
		delay, permanentFailures := time.Second, 0
		for attempt := 0; attempt < 150; attempt++ {
			time.Sleep(delay)
			eventTrace("acceptance-retry-wake", eui)
			err := b.recoverValveAcceptance(ctx, eui, id, commandID, attemptedAt, queueID, at)
			if err == nil || errors.Is(err, sql.ErrConnDone) {
				return
			}
			if sqliteErr, ok := err.(interface{ Code() int }); !ok || sqliteErr.Code()&0xff != 5 {
				permanentFailures++
				log.Printf("valve acceptance recovery %s: %v", id, err)
				if permanentFailures == 5 {
					break
				}
			}
			delay = min(delay*2, 30*time.Second)
		}
		log.Printf("valve acceptance recovery required for %s queue %s", id, queueID)
	}()
}

func (b *backend) recoverValveAcceptance(ctx context.Context, eui, id, commandID, attemptedAt, queueID string, at jsvalue.Value) error {
	b.writes.RLock()
	defer b.writes.RUnlock()
	unlock, err := b.valves.lock(ctx, eui, "acceptance-retry")
	if err != nil {
		return err
	}
	defer unlock()
	tx, err := b.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var raw sql.NullString
	err = tx.QueryRowContext(ctx, `SELECT transport_json FROM valve_actuation_expectations
		WHERE expectation_id=? AND UPPER(device_eui)=? AND command_id=? AND reconciliation_state<>'CANCELLED'
		AND observed_open_at IS NULL AND observed_close_at IS NULL`, id, eui, commandID).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	transport, err := valveStoredJSON(raw.String)
	if err != nil {
		return err
	}
	storedID := transport.Get("queue_id").OrEmpty().MustString()
	if transport.Get("attempted_at").MustString() != attemptedAt || transport.Get("invalidated_by_flush").Truthy() ||
		storedID != "" && storedID != queueID {
		return nil
	}
	if transport.Get("phase").MustString() == "ATTEMPTED" {
		transport.Set(jsvalue.Property("phase", jsvalue.Str("ACCEPTED")))
		transport.Set(jsvalue.Property("queue_id", jsvalue.Str(queueID)))
		transport.Set(jsvalue.Property("accepted_at", at))
		_, err = tx.ExecContext(ctx, "UPDATE valve_actuation_expectations SET transport_json=? WHERE expectation_id=?",
			valveJSON(transport), id)
		if err != nil {
			return err
		}
	} else if transport.Get("phase").MustString() != "ACCEPTED" || storedID != queueID {
		return nil
	}
	_, err = tx.ExecContext(ctx, `UPDATE irrigation_occurrences SET state='SENT', queue_id=?, sent_at=?, updated_at=?
		WHERE command_id=? AND device_eui=? AND state='ATTEMPTED'`, queueID, at.MustString(), at.MustString(), commandID, eui)
	if err != nil {
		return err
	}
	return tx.Commit()
}

// live-authorize loadZoneIrrigationCalibration treats only this message as
// "no calibration"; every other read error is rethrown.
var missingCalibrationTable = regexp.MustCompile(`(?i)no such table:\s*zone_irrigation_calibration\b`)

// valveFlowRate is write-strega-expectation's calibration read. A read error
// other than the missing table is a valvePreEncoderError.
func (b *backend) valveFlowRate(ctx context.Context, valve valveDevice) (*valveFlow, error) {
	var rate sql.NullFloat64
	var source sql.NullString
	if valve.zone.Valid {
		err := b.db.QueryRowContext(ctx, `SELECT measured_flow_rate_lpm, measurement_method
			FROM zone_irrigation_calibration WHERE zone_id=?`, zoneDouble(valve.zone)).Scan(&rate, &source)
		if err != nil && !errors.Is(err, sql.ErrNoRows) && !missingCalibrationTable.MatchString(zoneDBMessage(err)) {
			return nil, valvePreEncoderError{err}
		}
		if rate.Valid && rate.Float64 > 0 {
			if source.String == "" {
				source = sql.NullString{String: "calibrated", Valid: true}
			}
			return &valveFlow{rate, source}, nil
		}
	}
	return &valveFlow{source: sql.NullString{String: "none", Valid: true}}, nil
}

func valveEffectSnapshot(eui string, port uint32, frame []byte, anchor time.Time, duration time.Duration) jsvalue.Value {
	cutoff := jsvalue.Str(valveISO(anchor.Add(31 * time.Minute)))
	end := jsvalue.Str(valveISO(anchor.Add(31*time.Minute + duration)))
	provenance := jsvalue.Obj(jsvalue.Property("source", jsvalue.Str("local_encoder")))
	class, seconds := "CLOSE_ONLY", jsvalue.Nil()
	if duration > 0 {
		provenance.Set(jsvalue.Property("encoder", jsvalue.Str("strega-v1")))
		class, seconds = "SELF_CLOSING_OPEN", jsvalue.Num(duration.Seconds())
	}
	return jsvalue.Obj(
		jsvalue.Property("version", jsvalue.Num(1)),
		jsvalue.Property("fPort", jsvalue.Num(float64(port))),
		jsvalue.Property("data", jsvalue.Str(base64.StdEncoding.EncodeToString(frame))),
		jsvalue.Property("bytes_hex", jsvalue.Str(jsvalue.Upper(hex.EncodeToString(frame)))),
		jsvalue.Property("confirmed", jsvalue.Bool(false)),
		jsvalue.Property("encrypted", jsvalue.Bool(false)),
		jsvalue.Property("provenance", provenance),
		jsvalue.Property("encoded_duration_seconds", seconds),
		jsvalue.Property("effect_class", jsvalue.Str(class)),
		jsvalue.Property("snapshot_version", jsvalue.Num(1)),
		jsvalue.Property("anchor_at", jsvalue.Str(valveISO(anchor))),
		jsvalue.Property("device_eui", jsvalue.Str(eui)),
		jsvalue.Property("interval_minutes", jsvalue.Num(10)),
		jsvalue.Property("interval_source", jsvalue.Str("documented_default")),
		jsvalue.Property("allowance_minutes", jsvalue.Num(31)),
		jsvalue.Property("latest_physical_start_at", cutoff),
		jsvalue.Property("calculated_queue_expires_at", cutoff),
		jsvalue.Property("explicit_expiry_at", jsvalue.Nil()),
		jsvalue.Property("queue_expires_at", cutoff),
		jsvalue.Property("future_effect_end", end),
		jsvalue.Property("exclusion_end_at", end),
		jsvalue.Property("minimum_gap_minutes", jsvalue.Num(0)),
		jsvalue.Property("qualification", jsvalue.Obj(
			jsvalue.Property("qualified", jsvalue.Bool(false)),
			jsvalue.Property("identity", jsvalue.Nil()),
			jsvalue.Property("margin_seconds", jsvalue.Nil()),
			jsvalue.Property("reason", jsvalue.Str("qualification_unavailable")),
		)),
		jsvalue.Property("qualification_context", jsvalue.Obj(
			jsvalue.Property("device_eui", jsvalue.Str(eui)),
			jsvalue.Property("identity", jsvalue.Nil()),
		)),
		jsvalue.Property("reservation_end_at", end),
		jsvalue.Property("expires_at", cutoff),
	)
}

// expiringValveTransport is the transport of an open whose sender set an
// expiry (dispatch.js:614,634; effects.js:153-171). The queue cutoff is the
// earlier of the calculated one and the expiry. The physical horizons stay: a
// valve that fetched the frame before the expiry can still start and run.
func expiringValveTransport(snapshot jsvalue.Value, expires string) jsvalue.Value {
	explicit := jsvalue.Str(expires)
	snapshot.Set(jsvalue.Property("explicit_expiry_at", explicit))
	if valveEffectInstant(explicit).Before(valveEffectInstant(snapshot.Get("calculated_queue_expires_at"))) {
		snapshot.Set(jsvalue.Property("queue_expires_at", explicit))
		snapshot.Set(jsvalue.Property("expires_at", explicit))
	}
	return jsvalue.Obj(jsvalue.Property("explicit_expiry_at", explicit), jsvalue.Property("effect_snapshot", snapshot))
}

// valveUnboundedCloseSnapshot is effects.js buildUnboundedSafeCloseSnapshot
// for the encoder's permanent CLOSE, in its key order: transport_json is
// compared as text.
func valveUnboundedCloseSnapshot(eui string, receipt valveClockReceipt) jsvalue.Value {
	p, null := jsvalue.Property, jsvalue.Nil()
	return jsvalue.Obj(
		p("version", jsvalue.Num(1)),
		p("snapshot_version", jsvalue.Num(1)),
		p("timing_contract", jsvalue.Str("UNBOUNDED_SAFE_CLOSE_V1")),
		p("effect_class", jsvalue.Str("CLOSE_ONLY")),
		p("fPort", jsvalue.Num(1)),
		p("data", jsvalue.Str("MA==")),
		p("bytes_hex", jsvalue.Str("30")),
		p("confirmed", jsvalue.Bool(false)),
		p("encrypted", jsvalue.Bool(false)),
		p("provenance", jsvalue.Obj(p("source", jsvalue.Str("local_encoder")))),
		p("encoded_duration_seconds", jsvalue.Num(0)),
		p("device_eui", jsvalue.Str(eui)),
		p("finite_release", jsvalue.Bool(false)),
		p("interval_minutes", null),
		p("interval_source", jsvalue.Str("not_applicable")),
		p("allowance_minutes", null),
		p("anchor_at", null),
		p("latest_physical_start_at", null),
		p("calculated_queue_expires_at", null),
		p("explicit_expiry_at", null),
		p("queue_expires_at", null),
		p("future_effect_end", null),
		p("exclusion_end_at", null),
		p("reservation_end_at", null),
		p("expires_at", null),
		p("minimum_gap_minutes", jsvalue.Num(0)),
		p("qualification", jsvalue.Obj(
			p("qualified", jsvalue.Bool(false)),
			p("identity", null),
			p("margin_seconds", null),
			p("reason", jsvalue.Str("clock_untrusted_safe_close")),
		)),
		p("qualification_context", jsvalue.Obj(p("device_eui", jsvalue.Str(eui)), p("identity", null))),
		p("reservation_receipt", jsvalue.Obj(receipt.fields()...)),
	)
}

// A cloud command logs reason osi_server_command under the devices zone, and
// its ledger row comes from the queued ACK (Queue REST Command ACK), not here.
func (b *backend) recordValveAcceptance(ctx context.Context, valve valveDevice, commandID, action string, minutes int, actor string, cloud *cloudValveClaim) error {
	target := "OPEN"
	var loggedMinutes any = minutes
	if action == valveClose {
		target, loggedMinutes = "CLOSED", nil
	}
	if action == valveTimedClose {
		target = "CLOSED"
	}
	_, targetErr := b.db.ExecContext(ctx, "UPDATE devices SET target_state=? WHERE UPPER(deveui)=?", target, valve.eui)

	// The live encoder labels manual opens and closes as interval ACKs.
	const commandType = "SET_STREGA_INTERVAL"
	at := valveISO(eventTraceNow())
	detail := jsvalue.Obj(
		jsvalue.Property("commandId", jsvalue.Str(commandID)),
		jsvalue.Property("eventUuid", jsvalue.Nil()),
		jsvalue.Property("aggregateType", jsvalue.Nil()),
		jsvalue.Property("aggregateKey", jsvalue.Nil()),
		jsvalue.Property("commandType", jsvalue.Str(commandType)),
		jsvalue.Property("status", jsvalue.Str("ACKED")),
		jsvalue.Property("result", jsvalue.Str("APPLIED")),
		jsvalue.Property("appliedAt", jsvalue.Str(at)),
		jsvalue.Property("requestedSyncVersion", jsvalue.Nil()),
		jsvalue.Property("appliedSyncVersion", jsvalue.Nil()),
		jsvalue.Property("duplicate", jsvalue.Bool(false)),
		jsvalue.Property("reason", jsvalue.Nil()),
		jsvalue.Property("detail", jsvalue.Nil()),
	)
	reason, zone := "manual_gui", valve.zone
	if cloud != nil {
		reason, zone = "osi_server_command", cloud.logZone
	}
	auditErr := eventTraceGate(ctx, "audit", "manual")
	if auditErr == nil {
		_, auditErr = b.db.ExecContext(ctx, `INSERT INTO actuator_log(deveui, action, duration_minutes, reason, created_at, irrigation_zone_id)
			VALUES (?, ?, ?, ?, ?, ?)`, valve.eui, action, loggedMinutes, reason, at, actuatorLogZone(zone))
		if auditErr == nil {
			eventTrace("actuator-log-result", "committed")
		}
	}
	var ledgerErr error
	if cloud == nil && (actor == "" || action != valveOpen) {
		_, ledgerErr = b.db.ExecContext(ctx, `INSERT INTO applied_commands
			(command_id, device_eui, command_type, applied_at, result, result_detail, originator)
			VALUES (?, ?, ?, ?, 'APPLIED', ?, 'edge') ON CONFLICT(command_id) DO NOTHING`,
			commandID, valve.eui, commandType, at, valveJSON(detail))
	}
	if auditErr != nil {
		auditErr = valveAuditError{auditErr}
	}
	return errors.Join(targetErr, auditErr, ledgerErr)
}

// valveAuditError marks a failed actuator_log insert. In the flows the status
// message and the second command_ack ("Build Status + ACK") run only after the
// sqlite node "DB: insert actuator_log" succeeded, so the caller publishes
// them only without this error.
type valveAuditError struct{ err error }

func (e valveAuditError) Error() string { return e.err.Error() }
func (e valveAuditError) Unwrap() error { return e.err }

// valvePreEncoderError marks a failure the flows raise in
// write-strega-expectation, before the encoder runs executeValveAttempt (the
// calibration read). Its catch answers HTTP 503 with error.code and the
// message, and an HTTP request gets no command_ack.
type valvePreEncoderError struct{ err error }

func (e valvePreEncoderError) Error() string { return e.err.Error() }
func (e valvePreEncoderError) Unwrap() error { return e.err }

func recordScopedValveIntent(ctx context.Context, tx *farmTx, eui, id, actor string, now time.Time) error {
	detail := jsvalue.Obj(
		jsvalue.Property("commandId", jsvalue.Str(id)),
		jsvalue.Property("commandType", jsvalue.Str(valveOpen)),
		jsvalue.Property("status", jsvalue.Str("PENDING")),
		jsvalue.Property("result", jsvalue.Str("IN_PROGRESS")),
		jsvalue.Property("duplicate", jsvalue.Bool(false)),
		jsvalue.Property("reason", jsvalue.Str("transport_pending")),
	)
	_, err := tx.ExecContext(ctx, `INSERT INTO applied_commands(command_id,device_eui,command_type,applied_at,result,result_detail,originator)
		VALUES (?,?,?,?,'IN_PROGRESS',?,?) ON CONFLICT(command_id) DO UPDATE SET originator=excluded.originator`,
		id, eui, valveOpen, valveISO(now), valveJSON(detail), actor)
	return err
}

// recordCloudValveIntent is executeValveAttempt's ledger owner for a cloud
// open that carries an actor: the delivery's type and effect key, IN_PROGRESS
// until the encoder settles it.
func recordCloudValveIntent(ctx context.Context, tx *farmTx, eui, id string, cloud *cloudValveClaim, actor string, now time.Time) error {
	detail := jsvalue.Obj(
		jsvalue.Property("commandId", jsvalue.Str(id)),
		jsvalue.Property("commandType", jsvalue.Str(cloud.kind)),
		jsvalue.Property("status", jsvalue.Str("PENDING")),
		jsvalue.Property("result", jsvalue.Str("IN_PROGRESS")),
		jsvalue.Property("duplicate", jsvalue.Bool(false)),
		jsvalue.Property("reason", jsvalue.Str("transport_pending")),
	)
	var effect any
	if cloud.effect != "" {
		effect = cloud.effect
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO applied_commands(command_id,device_eui,command_type,effect_key,applied_at,result,result_detail,originator)
		VALUES (?,?,?,?,?,'IN_PROGRESS',?,?) ON CONFLICT(command_id) DO UPDATE SET originator=excluded.originator`,
		id, eui, cloud.kind, effect, valveISO(now), valveJSON(detail), actor)
	return err
}

// settleScopedValveFault is the encoder's ledger update for a scoped open
// whose local write failed inside the encoder after the reservation committed
// the IN_PROGRESS row: result UNKNOWN, transportPhase the error code and error
// its message. Without a row (the reservation rolled back) nothing changes.
func (b *backend) settleScopedValveFault(ctx context.Context, id, phase, message string) {
	err := b.settleScopedValveIntent(ctx, id, phase, errors.New(message))
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		log.Printf("STREGA command %s scoped ledger settle: %v", id, err)
	}
}

func (b *backend) settleScopedValveIntent(ctx context.Context, id, phase string, problem error) error {
	var encoded sql.NullString
	err := b.db.QueryRowContext(ctx, "SELECT result_detail FROM applied_commands WHERE command_id=?", id).Scan(&encoded)
	if err != nil {
		return err
	}
	detail, err := valveStoredJSON(encoded.String)
	if err != nil {
		return err
	}
	result, state := "UNKNOWN", "UNKNOWN"
	switch phase {
	case "ACCEPTED":
		result, state = "APPLIED", "ACKED"
	case "enqueue_rejected", "enqueue_failed_before_acceptance":
		result, state = "REJECTED_PERMANENT", "NACKED"
	}
	problemValue := jsvalue.Nil()
	var lastError any
	if problem != nil {
		problemValue, lastError = jsvalue.Str(problem.Error()), problem.Error()
	}
	detail.Set(jsvalue.Property("result", jsvalue.Str(result)))
	detail.Set(jsvalue.Property("status", jsvalue.Str(state)))
	detail.Set(jsvalue.Property("transportPhase", jsvalue.Str(phase)))
	detail.Set(jsvalue.Property("error", problemValue))
	_, err = b.db.ExecContext(ctx, "UPDATE applied_commands SET result=?, result_detail=?, last_error=? WHERE command_id=?",
		result, valveJSON(detail), lastError, id)
	return err
}
