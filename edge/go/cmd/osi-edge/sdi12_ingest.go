package main

// SDI-12 inbound ingest: the flows' "SDI12 IN" chain (sdi12-gate-fn,
// sdi12-config-query-fn and -sqlite, sdi12-write-fn, sdi12-identify-fn) over
// osi-sdi12-commissioning. A reading also counts as a recipe observation, and
// an unconfigured Sentek probe starts Identify on its first reading.

import (
	"context"
	"errors"
	"fmt"
	"log"
	"time"

	"osi-edge/internal/ingest"
	"osi-edge/internal/jsdate"
	"osi-edge/internal/jsvalue"
)

const (
	sdi12WarnWindow = 10 * time.Minute

	sdi12ConfigSQL = `SELECT d.sdi12_identity, d.soil_moisture_probe_depths_configured, d.sdi12_probe_profile, d.sdi12_probe_status, d.soil_moisture_probe_depths_json,
  d.chirpstack_app_id, d.sdi12_value_count, d.sdi12_channel_layout_json,
  r.status AS sdi12_deployment_status,
  r.queue_drained_at AS sdi12_deployment_queue_drained_at,
  r.last_observed_at AS sdi12_deployment_last_observed_at,
  r.desired_version AS sdi12_deployment_desired_version,
  r.desired_layout_hash AS sdi12_deployment_desired_layout_hash,
  r.compatible_layout_json AS sdi12_deployment_compatible_layout_json,
  r.compatible_recipe_json AS sdi12_deployment_compatible_recipe_json,
  r.compatible_at AS sdi12_deployment_compatible_at
FROM devices d
LEFT JOIN sdi12_recipe_deployments r ON r.deveui = d.deveui
WHERE d.deveui = ?`
)

// The history lane calls this handler serially in broker arrival order, so its
// state needs no lock. Like the flow context it replaces, the state does not
// survive a restart.
type sdi12Ingest struct {
	// Both are nil on a gateway.
	now       func() time.Time
	freeBytes func(dir string) (int64, error)

	buffers   map[string]*sdi12Buffer
	announced map[string]bool
	warned    map[string]time.Time
}

// sdi12Uplink is msg.sdi12.
type sdi12Uplink struct {
	eui           string
	port          float64
	payloadBase64 jsvalue.Value // the envelope's data, or null
	decoded       jsvalue.Value
	recordedAt    jsvalue.Value // the envelope's time, or null
	frames        []jsvalue.Value
	quarantine    *sdi12Quarantine
}

type sdi12Quarantine struct{ channel, raw string }

// key is sdi12Key: the durable identity of the assembled observation, or "".
func (u *sdi12Uplink) key() string {
	return ingest.SDI12Key(jsvalue.Obj(jsvalue.Property("frames", jsvalue.Arr(u.frames...))))
}

func (s *sdi12Ingest) handle(b *backend, ctx context.Context, uplink ingest.Uplink) (err error) {
	defer jsvalue.CatchConversion(&err)
	event, err := jsvalue.Parse(uplink.Payload)
	if err != nil {
		return fmt.Errorf("parse uplink: %w", err)
	}
	info := event.Get("deviceInfo")
	// Strict profile id match, no name fallback.
	if !event.Truthy() || !info.Truthy() ||
		!matchesProfileID(jsvalue.Trim(info.Get("deviceProfileId").OrEmpty().MustString()), "CHIRPSTACK_PROFILE_SDI12") {
		return nil
	}
	clock := time.Now
	if s.now != nil {
		clock = s.now
	}
	now := time.UnixMilli(clock().UnixMilli())
	eui := jsvalue.Upper(info.Get("devEui").OrEmpty().MustString())
	if b.dedup.IsDuplicate("sdi12", event, eui, now.UnixMilli()) {
		if s.warnDue("duplicate:"+eui, now) {
			log.Printf("ingest sdi12: duplicate uplink dropped (F83): %s fCnt=%s", eui, event.Get("fCnt").MustString())
		}
		return nil
	}

	up := &sdi12Uplink{
		eui:           eui,
		port:          event.Get("fPort").MustNumber(),
		payloadBase64: jsvalue.Nil(),
		decoded:       event.Get("object"),
		recordedAt:    event.Get("time"),
		frames: []jsvalue.Value{jsvalue.Obj(
			jsvalue.Property("event", event),
			jsvalue.Property("receivedAt", jsvalue.Str(jsdate.ISOString(now))),
		)},
	}
	if data := event.Get("data"); data.Kind == jsvalue.String {
		up.payloadBase64 = data
	}
	if !up.decoded.Truthy() {
		up.decoded = jsvalue.Obj()
	}
	if !up.recordedAt.Truthy() {
		up.recordedAt = jsvalue.Nil()
	}

	if up.port == 100 {
		return s.identifyReply(b, ctx, up, now)
	}
	unsupported := up.decoded.Get("unsupported_payload")
	if up.port == 2 && unsupported.Kind != jsvalue.Undefined {
		up.quarantine = &sdi12Quarantine{"sdi12_unsupported_payload", unsupported.MustString()}
		return s.write(b, ctx, up, now)
	}
	if up.port != 2 || up.decoded.Get("unsupported_fport").Kind != jsvalue.Undefined {
		return nil
	}
	payver := up.decoded.Get("Payver")
	if payver.Kind == jsvalue.Number && payver.Num == 2 && up.decoded.Get("SegCount").Kind != jsvalue.Undefined {
		ready, err := s.reassemble(up, now)
		if err != nil || !ready {
			return err
		}
	}
	return s.write(b, ctx, up, now)
}

// warnDue allows one warning per key and window.
func (s *sdi12Ingest) warnDue(key string, now time.Time) bool {
	if last, seen := s.warned[key]; seen && now.Sub(last) < sdi12WarnWindow {
		return false
	}
	if s.warned == nil {
		s.warned = map[string]time.Time{}
	}
	s.warned[key] = now
	return true
}

func sdi12Config(ctx context.Context, db *farmDB, eui string) (jsvalue.Value, error) {
	rows, err := queryValues(ctx, db, sdi12ConfigSQL, eui)
	if err != nil || len(rows) == 0 {
		return jsvalue.Obj(), err
	}
	return rows[0], nil
}

func sdi12Is(value jsvalue.Value, want string) bool {
	return value.Kind == jsvalue.String && value.MustString() == want
}

// sdi12RecordedAt is clampRecordedAt of osi-device-writer.
func sdi12RecordedAt(raw jsvalue.Value, now time.Time) (string, bool) {
	if zoneEnvNullish(raw) || (raw.Kind == jsvalue.String && len(raw.Text) == 0) {
		return jsdate.ISOString(now), false
	}
	at, ok := parseRecordedAtMs(jsvalue.Str(raw.MustString()))
	if !ok || at.Before(kiwiTimestampFloor) || at.After(now.Add(time.Hour)) {
		return jsdate.ISOString(now), true
	}
	return jsdate.ISOString(at), false
}

// write is handleWrite. The archive commits on its own first: a later failure
// keeps the raw row, and an archive failure never blocks the canonical write.
func (s *sdi12Ingest) write(b *backend, ctx context.Context, up *sdi12Uplink, now time.Time) error {
	row, err := sdi12Config(ctx, b.db, up.eui)
	if err != nil {
		return fmt.Errorf("read SDI12 config: %w", err)
	}
	key := up.key()
	b.writes.RLock()
	defer b.writes.RUnlock()

	if up.quarantine == nil {
		if err := s.archive(b, ctx, up, row, key, now); err != nil {
			log.Printf("ingest sdi12: SDI12 archive failed: %v", err)
		}
	}
	var layout sdi12Tensiomark
	configured := false
	if sdi12Is(row.Get("sdi12_probe_profile"), "TENSIOMARK") {
		layout, configured = sdi12TensiomarkLayout(row.Get("sdi12_channel_layout_json"))
	}
	observation := sdi12Observation{eui: upperTrim(up.eui), key: key, profile: orNil(row.Get("sdi12_probe_profile")),
		layout: row.Get("sdi12_channel_layout_json")}
	if up.quarantine != nil && !configured {
		observation.observedAt, _ = sdi12RecordedAt(up.recordedAt, now)
		return sdi12Reject(ctx, b.db, up, key, row, observation)
	}

	var reading sdi12Reading
	if configured {
		reading = sdi12NormalizeTensiomarkUplink(up, layout)
	} else {
		reading = sdi12Normalize(up.decoded, row, up.recordedAt)
	}
	if reading.noResponse {
		log.Printf("ingest sdi12: %s: probe returned NULL (no response)", up.eui)
	}
	var written sdi12Written
	writeErr := b.db.withImmediateTx(ctx, func(tx *farmConn) (err error) {
		defer jsvalue.CatchConversion(&err)
		if reading.tensiomark != nil {
			written, err = sdi12WriteTensiomark(ctx, tx, reading, up, key, now)
		} else {
			written, err = sdi12WriteDeviceData(ctx, tx, reading, up.eui, key, now)
		}
		return err
	})
	if writeErr == nil && written.deadLettered > 0 && s.warnDue("dead-letter:"+up.eui, now) {
		log.Printf("ingest sdi12: dead-lettered %d channels for %s", written.deadLettered, up.eui)
	}
	if writeErr == nil && written.duplicate {
		return nil
	}
	if sdi12ShouldObserve(row) {
		at := reading.recordedAt
		if !at.Truthy() {
			at = up.recordedAt
		}
		observation.observedAt, _ = sdi12RecordedAt(at, now)
		observation.reading = &reading
		observation.clean = writeErr == nil && written.inserted && written.deadLettered == 0
		b.sdi12ObserveBestEffort(ctx, observation)
	}
	if writeErr != nil {
		return fmt.Errorf("SDI12 write rolled back for %s: %w", up.eui, writeErr)
	}
	b.sdi12FirstJoin(ctx, up.eui, row)
	return nil
}

// sdi12Reject is recordRejectedAcquisition: the dead letter, its receipt and a
// due recipe observation commit together.
func sdi12Reject(ctx context.Context, db *farmDB, up *sdi12Uplink, key string, row jsvalue.Value, observation sdi12Observation) error {
	err := db.withImmediateTx(ctx, func(tx *farmConn) (err error) {
		defer jsvalue.CatchConversion(&err)
		claimed, err := sdi12Claim(ctx, tx, up.eui, key, "sdi12-rejection")
		if err != nil || !claimed {
			return err
		}
		eui := upperTrim(up.eui)
		if err := sdi12DeadLetter(ctx, tx, eui, up.quarantine.channel, "unknown_channel", up.quarantine.raw); err != nil {
			return err
		}
		if err := sdi12EvictQuarantine(ctx, tx); err != nil {
			return err
		}
		if !sdi12ShouldObserve(row) {
			return nil
		}
		return sdi12ObserveTx(ctx, tx, observation)
	})
	if err != nil {
		return errors.Join(fmt.Errorf("SDI12 quarantine rolled back for %s", up.eui), err)
	}
	return nil
}
