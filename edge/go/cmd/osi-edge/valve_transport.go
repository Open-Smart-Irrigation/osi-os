package main

import (
	"context"
	"crypto/tls"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"net"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/chirpstack/chirpstack/api/go/v4/api"
	"github.com/google/uuid"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"osi-edge/internal/jsvalue"
)

type valveRadio struct {
	api.DeviceServiceClient
	conn *grpc.ClientConn
	key  string
}

func openValveRadio() (*valveRadio, error) {
	address := strings.TrimSpace(os.Getenv("CHIRPSTACK_API_URL"))
	if !strings.Contains(address, "://") {
		address = "http://" + address
	}
	endpoint, err := url.Parse(address)
	if err != nil || endpoint.Hostname() == "" {
		return nil, errors.New("invalid CHIRPSTACK_API_URL")
	}
	key := strings.TrimSpace(os.Getenv("CHIRPSTACK_API_KEY"))
	if key == "" || strings.ContainsFunc(key, func(r rune) bool { return r < 0x20 || r > 0x7e }) {
		return nil, errors.New("missing or invalid CHIRPSTACK_API_KEY")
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
	conn, err := grpc.NewClient(net.JoinHostPort(endpoint.Hostname(), port), grpc.WithTransportCredentials(creds), grpc.WithDisableRetry())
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
	ms := jsvalue.Str(os.Getenv("OSI_CHIRPSTACK_GRPC_DEADLINE_MS")).ToNumber()
	if math.IsNaN(ms) || math.IsInf(ms, 0) || ms <= 0 {
		return 20000
	}
	return math.Min(ms, 120000)
}

type valveClockReceipt struct {
	bootID   string
	uptimeMS int64
}

func readValveReceipt() valveClockReceipt {
	boot, bootErr := os.ReadFile("/proc/sys/kernel/random/boot_id")
	uptime, uptimeErr := os.ReadFile("/proc/uptime")
	fields := strings.Fields(string(uptime))
	bootID := strings.TrimSpace(string(boot))
	if bootErr != nil || uptimeErr != nil || bootID == "" || len(fields) == 0 {
		return valveClockReceipt{}
	}
	seconds, err := strconv.ParseFloat(fields[0], 64)
	if err != nil || seconds < 0 {
		return valveClockReceipt{}
	}
	return valveClockReceipt{bootID: bootID, uptimeMS: int64(seconds*1000 + 0.5)}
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

func (b *backend) dispatchValve(ctx context.Context, valve valveDevice, commandID, action string, minutes int) (phase, queueID string, err error) {
	var flowRate sql.NullFloat64
	var flowSource sql.NullString
	expectationID := commandID
	port, frame := uint32(2), []byte{0x41, byte(minutes)}
	if action == valveClose {
		expectationID = uuid.NewString()
		port, frame = 1, []byte{0x30}
	} else if action == valveOpen {
		var busy bool
		err = b.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM irrigation_occurrences o
			WHERE UPPER(o.device_eui)=? AND o.command_id IS NOT NULL
			AND o.state IN ('RESERVED','ATTEMPTED','SENT','UNKNOWN')
			AND NOT EXISTS (SELECT 1 FROM valve_actuation_expectations e
				WHERE e.command_id=o.command_id AND e.observed_close_at IS NOT NULL))`, valve.eui).Scan(&busy)
		if err != nil {
			return "write_failed", "", err
		}
		if busy {
			return "valve_busy", "", nil
		}
		flowRate, flowSource, err = b.valveFlowRate(ctx, valve)
		if err != nil {
			return "write_failed", "", err
		}
	} else {
		return "unsupported_command", "", nil
	}
	radio, err := openValveRadio()
	if err != nil {
		return "UNKNOWN", "", err
	}
	defer radio.conn.Close()

	commandedAt := time.Now()
	duration := time.Duration(minutes) * time.Minute
	var volume any
	volumeSource := "unknown"
	if flowRate.Valid {
		volume = flowRate.Float64 * float64(minutes)
		volumeSource = "estimated_duration_flow_rate"
	}
	transport := jsvalue.Obj(jsvalue.Property("effect_snapshot", valveEffectSnapshot(valve.eui, port, frame, commandedAt, duration)))
	_, err = b.db.ExecContext(ctx, `INSERT INTO valve_actuation_expectations(
		expectation_id, device_eui, zone_id, command_id, commanded_at,
		commanded_duration_seconds, expected_close_at, flow_rate_lpm, flow_rate_source,
		estimated_gross_liters, volume_source, created_at, transport_json)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		expectationID, valve.eui, valve.zone, commandID, valveISO(commandedAt),
		minutes*60, valveISO(commandedAt.Add(duration)), flowRate, flowSource,
		volume, volumeSource, valveISO(commandedAt), valveJSON(transport))
	if err != nil {
		return "write_failed", "", err
	}

	if err := b.claimValveAttempt(ctx, expectationID, &transport); err != nil {
		return "write_failed", "", err
	}

	// Ordinary commands deliberately omit ExpiresAt. The calculated cutoff
	// in effect_snapshot is still retained for observation and recovery.
	callCtx, stop := radio.request(ctx)
	reply, enqueueErr := radio.Enqueue(callCtx, &api.EnqueueDeviceQueueItemRequest{
		QueueItem: &api.DeviceQueueItem{DevEui: valve.eui, FPort: port, Data: frame},
	})
	stop()
	queueID = reply.GetId()
	at := jsvalue.Str(valveISO(time.Now()))
	switch {
	case enqueueErr == nil && strings.TrimSpace(queueID) != "":
		phase = "ACCEPTED"
		transport.Set(jsvalue.Property("queue_id", jsvalue.Str(queueID)))
		transport.Set(jsvalue.Property("accepted_at", at))
	case status.Code(enqueueErr) == codes.InvalidArgument || status.Code(enqueueErr) == codes.Unauthenticated:
		phase = "enqueue_rejected"
		transport.Set(jsvalue.Property("failure_code", jsvalue.Str(phase)))
		transport.Set(jsvalue.Property("failed_at", at))
	default:
		phase = "UNKNOWN"
		if enqueueErr == nil {
			enqueueErr = errors.New("enqueue returned no queue id")
		}
		transport.Set(jsvalue.Property("error", jsvalue.Str(enqueueErr.Error())))
		transport.Set(jsvalue.Property("unknown_at", at))
	}
	transport.Set(jsvalue.Property("phase", jsvalue.Str(phase)))
	_, err = b.db.ExecContext(ctx, "UPDATE valve_actuation_expectations SET transport_json=? WHERE expectation_id=?",
		valveJSON(transport), expectationID)
	if err != nil || phase != "ACCEPTED" {
		return phase, queueID, errors.Join(err, enqueueErr)
	}
	return phase, queueID, b.recordValveAcceptance(ctx, valve, commandID, action, minutes)
}

// INTENT and ATTEMPTED become durable in one transaction before the RPC.
// An interrupted or inconclusive send leaves an owner and never queues again here.
func (b *backend) claimValveAttempt(ctx context.Context, id string, transport *jsvalue.Value) error {
	tx, err := b.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	at := jsvalue.Str(valveISO(time.Now()))
	transport.Set(jsvalue.Property("phase", jsvalue.Str("INTENT")))
	transport.Set(jsvalue.Property("intent_at", at))
	_, err = tx.ExecContext(ctx, "UPDATE valve_actuation_expectations SET transport_json=? WHERE expectation_id=?",
		valveJSON(*transport), id)
	if err != nil {
		return err
	}
	transport.Set(jsvalue.Property("phase", jsvalue.Str("ATTEMPTED")))
	transport.Set(jsvalue.Property("attempted_at", at))
	transport.Set(jsvalue.Property("enqueue_timeout_ms", jsvalue.Num(valveRPCDeadlineMS())))
	receipt := readValveReceipt()
	if receipt.bootID != "" {
		transport.Set(jsvalue.Property("attempt_receipt", jsvalue.Obj(receipt.fields()...)))
		transport.Set(jsvalue.Property("attempt_trusted_at", at))
	}
	_, err = tx.ExecContext(ctx, "UPDATE valve_actuation_expectations SET transport_json=? WHERE expectation_id=?",
		valveJSON(*transport), id)
	if err != nil {
		return err
	}
	return tx.Commit()
}

func (b *backend) valveFlowRate(ctx context.Context, valve valveDevice) (sql.NullFloat64, sql.NullString, error) {
	var rate sql.NullFloat64
	var source sql.NullString
	if valve.zone.Valid {
		err := b.db.QueryRowContext(ctx, `SELECT measured_flow_rate_lpm, measurement_method
			FROM zone_irrigation_calibration WHERE zone_id=?`, valve.zone).Scan(&rate, &source)
		if err != nil && !errors.Is(err, sql.ErrNoRows) && !strings.Contains(err.Error(), "no such table: zone_irrigation_calibration") {
			return rate, source, err
		}
		if rate.Valid && rate.Float64 > 0 {
			if source.String == "" {
				source = sql.NullString{String: "calibrated", Valid: true}
			}
			return rate, source, nil
		}
	}
	return sql.NullFloat64{}, sql.NullString{String: "none", Valid: true}, nil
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
		jsvalue.Property("bytes_hex", jsvalue.Str(hex.EncodeToString(frame))),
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

func (b *backend) recordValveAcceptance(ctx context.Context, valve valveDevice, commandID, action string, minutes int) error {
	tx, err := b.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	target := "OPEN"
	var loggedMinutes any = minutes
	if action == valveClose {
		target, loggedMinutes = "CLOSED", nil
	}
	_, err = tx.ExecContext(ctx, "UPDATE devices SET target_state=? WHERE UPPER(deveui)=?", target, valve.eui)
	if err != nil {
		return err
	}

	// The live encoder labels manual opens and closes as interval ACKs.
	const commandType = "SET_STREGA_INTERVAL"
	at := valveISO(time.Now())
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
	_, err = tx.ExecContext(ctx, `INSERT INTO applied_commands
		(command_id, device_eui, command_type, applied_at, result, result_detail, originator)
		VALUES (?, ?, ?, ?, 'APPLIED', ?, 'edge') ON CONFLICT(command_id) DO NOTHING`,
		commandID, valve.eui, commandType, at, valveJSON(detail))
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO actuator_log(deveui, action, duration_minutes, reason, created_at, irrigation_zone_id)
		VALUES (?, ?, ?, 'manual_gui', ?, ?)`, valve.eui, action, loggedMinutes, valveISO(time.Now()), valve.zone)
	if err != nil {
		return fmt.Errorf("record valve actuator log: %w", err)
	}
	return tx.Commit()
}
