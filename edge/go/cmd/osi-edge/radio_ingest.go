package main

// Passive radio observation capture: the flows' radio-capture-fn with
// osi-radio-helper's chirpstack.js and normalize.js. Every device's uplink is
// captured when OSI_RADIO_CAPTURE_ENABLED is 1 or true. A field tester also gets
// its fPort 2 reply here (radio_fieldtester.go).

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"math"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf16"

	"github.com/google/uuid"

	"osi-edge/internal/ingest"
	"osi-edge/internal/jsdate"
	"osi-edge/internal/jsvalue"
)

const (
	radioCaptureMaxReceivers = 64
	radioCaptureMaxMetadata  = 64 * 1024
)

var (
	radioCaptureUUID4 = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)
	radioCaptureEUI   = regexp.MustCompile(`^[0-9A-F]{16}$`)
)

// The history lane calls this handler serially in broker arrival order.
type radioIngest struct {
	// mu serializes the store between the history lane and the observations
	// GET. Take it after b.writes and never while holding the farming.db gate:
	// the store reads and writes farming.db under it.
	mu     sync.Mutex
	closed bool
	store  *radioCaptureStore
	// Zero values mean the gateway's: radio.db beside farming.db, a 512 MiB
	// budget and a 32 MiB free-space floor.
	dbPath         string
	budgetBytes    int64
	freeFloorBytes uint64
	state, reason  string // the flows' radio_capture_status global

	// downlink is the field tester's ChirpStack client, kept between replies.
	// Only the history lane uses it, and close after that lane has stopped.
	// openDownlink replaces the client in tests; nil opens ChirpStack's.
	downlink     fieldTesterDownlink
	openDownlink func() (fieldTesterDownlink, error)
}

func radioCaptureEnabled() bool {
	switch jsvalue.Lower(os.Getenv("OSI_RADIO_CAPTURE_ENABLED")) {
	case "1", "true":
		return true
	}
	return false
}

func (r *radioIngest) handle(b *backend, ctx context.Context, uplink ingest.Uplink) (err error) {
	if !radioCaptureEnabled() {
		return nil
	}
	event, err := jsvalue.Parse(uplink.Payload)
	if err != nil {
		return fmt.Errorf("parse uplink: %w", err)
	}
	defer func() {
		if err != nil {
			r.state, r.reason = "paused", err.Error()
			err = fmt.Errorf("radio capture: %w", err)
			return
		}
		r.state, r.reason = "active", ""
	}()
	defer jsvalue.CatchConversion(&err)
	b.writes.RLock()
	defer b.writes.RUnlock()
	return r.capture(b, ctx, event)
}

func (r *radioIngest) capture(b *backend, ctx context.Context, event jsvalue.Value) error {
	tester := false
	if value := event.Get("deviceInfo").Get("devEui"); value.Truthy() {
		var present int
		err := b.db.QueryRowContext(ctx, "SELECT 1 FROM devices WHERE deveui=? AND type_id='RAK10701_FIELD_TESTER' AND deleted_at IS NULL",
			jsvalue.Upper(jsvalue.Trim(value.MustString()))).Scan(&present)
		switch {
		case err == nil:
			tester = true
		case !errors.Is(err, sql.ErrNoRows):
			log.Printf("ingest radio: field tester lookup failed: %v", err)
		}
	}
	stored, err := radioCaptureRows(ctx, b.db, "SELECT * FROM gateway_locations")
	if err != nil {
		return err
	}
	positions := make(map[string]jsvalue.Value, len(stored))
	for _, row := range stored {
		positions[row.Get("gateway_device_eui").MustString()] = row
	}
	observation, err := radioCaptureFromChirpStack(event, positions, tester)
	if err != nil {
		return err
	}
	// Before the recovery gate and the store, so neither can stop the reply.
	if tester {
		r.replyToFieldTester(b, ctx, event, observation)
	}

	identities, err := radioCaptureRows(ctx, b.db, "SELECT installation_uuid,recovery_state FROM installation_identity WHERE singleton_id=1")
	if err != nil {
		return err
	}
	if len(identities) == 0 || identities[0].Get("recovery_state").OrEmpty().MustString() != "ACTIVE" {
		return errors.New("installation recovery prevents radio capture")
	}
	stamped := identities[0].Get("installation_uuid").OrEmpty().MustString()
	gateway := jsvalue.Upper(jsvalue.Trim(os.Getenv("DEVICE_EUI")))
	if observation.recordedAt.Truthy() {
		if observation.location, err = radioCaptureLocation(ctx, b.db, observation.deveui, observation.recordedAt, stamped); err != nil {
			return err
		}
	}

	installation := jsvalue.Lower(jsvalue.Trim(stamped))
	return r.use(b, installation, gateway, func(store *radioCaptureStore) error {
		row, err := radioCaptureNormalize(observation, installation, time.Now())
		if err != nil {
			return err
		}
		return store.capture(ctx, b.db, row)
	})
}

func radioCaptureRows(ctx context.Context, db farmReadQueries, query string, args ...any) ([]jsvalue.Value, error) {
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return rowsToValues(rows)
}

// radioCaptureLocation is osi-installation-location-helper's resolveLocation.
func radioCaptureLocation(ctx context.Context, db farmReadQueries, deveui string, at jsvalue.Value, installation string) (jsvalue.Value, error) {
	if !radioCaptureEUI.MatchString(jsvalue.Upper(jsvalue.Trim(deveui))) {
		return jsvalue.Nil(), errors.New("deviceEui must be an uppercase 16-hex DevEUI")
	}
	instant, ok := rainInstant(jsvalue.Str(jsvalue.Trim(at.MustString())))
	if !ok {
		return jsvalue.Nil(), errors.New("at must be an ISO timestamp")
	}
	rows, err := radioCaptureRows(ctx, db, deviceInstallationLocationCurrentSQL, jsvalue.Upper(jsvalue.Trim(deveui)), installation, rainISO(instant))
	if err != nil || len(rows) == 0 {
		return jsvalue.Nil(), err
	}
	return rows[0], nil
}

// radioCaptureObservation is what fromChirpStack returns. Absent values are null.
type radioCaptureObservation struct {
	deveui     string
	recordedAt jsvalue.Value
	eventID    jsvalue.Value
	radio      []jsvalue.Field
	position   jsvalue.Value
	location   jsvalue.Value
	receivers  []radioCaptureReceiver
}

type radioCaptureReceiver struct {
	gateway                                                   string
	uplinkID, rssi, snr, channel, crcStatus, receiverLocation jsvalue.Value
}

// radioCaptureNullish is `value ?? null`.
func radioCaptureNullish(value jsvalue.Value) jsvalue.Value {
	if zoneEnvNullish(value) {
		return jsvalue.Nil()
	}
	return value
}

// radioCaptureText is String(a || b || ”).trim().toUpperCase().
func radioCaptureText(values ...jsvalue.Value) string {
	return jsvalue.Upper(jsvalue.Trim(loRainText(values...)))
}

func radioCaptureFromChirpStack(event jsvalue.Value, positions map[string]jsvalue.Value, tester bool) (radioCaptureObservation, error) {
	out := radioCaptureObservation{recordedAt: jsvalue.Nil(), eventID: jsvalue.Nil(), position: jsvalue.Nil(), location: jsvalue.Nil()}
	if event.Kind == jsvalue.String {
		parsed, err := jsvalue.Parse([]byte(event.MustString()))
		if err != nil {
			return out, err
		}
		event = parsed
	}
	if event.Kind != jsvalue.Object {
		return out, errors.New("invalid uplink envelope")
	}
	device := event.Get("deviceInfo")
	tx := event.Get("txInfo")
	lora := tx.Get("modulation").Get("lora")
	if value := event.Get("time"); value.Truthy() {
		out.recordedAt = value
	}
	out.deveui = radioCaptureText(device.Get("devEui"), event.Get("devEui"))

	for _, key := range []string{"deduplicationId", "deduplication_id"} {
		if value := event.Get(key); value.Truthy() {
			out.eventID = value
			break
		}
	}
	if !out.eventID.Truthy() {
		if key := ingest.EventKey("radio:"+out.deveui, event); key != "" {
			out.eventID = jsvalue.Str(key)
		}
	}

	field := func(name string, value jsvalue.Value) jsvalue.Field {
		return jsvalue.Property(name, radioCaptureNullish(value))
	}
	out.radio = []jsvalue.Field{
		field("frequency_hz", tx.Get("frequency")), field("spreading_factor", lora.Get("spreadingFactor")),
		field("bandwidth_hz", lora.Get("bandwidth")), field("coding_rate", lora.Get("codeRate")),
		field("f_cnt", event.Get("fCnt")), field("adr", event.Get("adr")), field("f_port", event.Get("fPort")),
	}
	if port := event.Get("fPort"); tester && port.Kind == jsvalue.Number && port.Num == 1 {
		out.position = radioCaptureTesterPosition(event.Get("data"), out.recordedAt)
	}

	if list := event.Get("rxInfo"); list.Kind == jsvalue.Array {
		for _, rx := range list.List {
			if zoneEnvNullish(rx) {
				return out, errors.New("invalid receiver entry")
			}
			gateway := radioCaptureText(rx.Get("gatewayId"))
			out.receivers = append(out.receivers, radioCaptureReceiver{
				gateway:          gateway,
				uplinkID:         radioCaptureNullish(rx.Get("uplinkId")),
				rssi:             radioCaptureNullish(rx.Get("rssi")),
				snr:              radioCaptureNullish(rx.Get("snr")),
				channel:          radioCaptureNullish(rx.Get("channel")),
				crcStatus:        radioCaptureNullish(rx.Get("crcStatus")),
				receiverLocation: radioCaptureReceiverPosition(positions[gateway], out.recordedAt),
			})
		}
	}
	return out, nil
}

type radioCaptureFix struct {
	latitude, longitude, altitude, hdop, satellites, accuracy float64
	rawLatitude, rawLongitude                                 int
}

// radioCaptureTesterFix reads the tester's ten-byte GPS frame. The caller
// checks the length.
func radioCaptureTesterFix(b []byte) radioCaptureFix {
	lat := int(b[0]&63)<<17 + int(b[1])<<9 + int(b[2])<<1 + int(b[3]>>7)
	lon := int(b[3]&127)<<16 + int(b[4])<<8 + int(b[5])
	latitudeSign, longitudeSign := 1.0, 1.0
	if b[0]&64 != 0 {
		latitudeSign = -1
	}
	if b[0]&128 != 0 {
		longitudeSign = -1
	}
	hdop := float64(b[8]) / 10
	return radioCaptureFix{
		latitude:  latitudeSign * float64(lat*108+53) / 1e7,
		longitude: longitudeSign * float64(lon*215+107) / 1e7,
		altitude:  float64(int(b[6])<<8+int(b[7])) - 1000,
		hdop:      hdop,
		// The conversion keeps the product rounded before the addition.
		accuracy:    (float64(hdop*5) + 5) / 10,
		satellites:  float64(b[9]),
		rawLatitude: lat, rawLongitude: lon,
	}
}

// radioCaptureTesterPosition is decodeTesterGps: null without a usable fix
// (RAK's reference server asks for HDOP <= 2 and at least five satellites).
func radioCaptureTesterPosition(data, at jsvalue.Value) jsvalue.Value {
	if data.Kind != jsvalue.String || len(data.Text) > 4096 {
		return jsvalue.Nil()
	}
	payload := loRainBase64(data.MustString())
	if len(payload) < 10 {
		return jsvalue.Nil()
	}
	fix := radioCaptureTesterFix(payload)
	if fix.hdop > 2 || fix.satellites < 5 || fix.rawLatitude == 0 && fix.rawLongitude == 0 ||
		math.Abs(fix.latitude) > 90 || math.Abs(fix.longitude) > 180 {
		return jsvalue.Nil()
	}
	p := jsvalue.Property
	return jsvalue.Obj(p("latitude", jsvalue.Num(fix.latitude)), p("longitude", jsvalue.Num(fix.longitude)),
		p("altitude_m", jsvalue.Num(fix.altitude)), p("accuracy_m", jsvalue.Num(fix.accuracy)), p("hdop", jsvalue.Num(fix.hdop)),
		p("satellites", jsvalue.Num(fix.satellites)), p("fix_time", at), p("source", jsvalue.Str("field_tester")))
}

// radioCaptureReceiverPosition reflects the stored gateway location. A static
// position has no freshness window; any other one needs a fix at most five
// minutes before the uplink.
func radioCaptureReceiverPosition(row, at jsvalue.Value) jsvalue.Value {
	if !row.Truthy() || zoneEnvNullish(row.Get("latitude")) || zoneEnvNullish(row.Get("longitude")) {
		return jsvalue.Nil()
	}
	p := jsvalue.Property
	position := func(fixTime, source jsvalue.Value) jsvalue.Value {
		return jsvalue.Obj(p("latitude", row.Get("latitude")), p("longitude", row.Get("longitude")),
			p("altitude_m", radioCaptureNullish(row.Get("altitude_m"))), p("accuracy_m", radioCaptureNullish(row.Get("accuracy_m"))),
			p("fix_time", fixTime), p("source", source), p("sync_version", radioCaptureNullish(row.Get("sync_version"))))
	}
	first := func(values ...jsvalue.Value) jsvalue.Value {
		for _, value := range values {
			if value.Truthy() {
				return value
			}
		}
		return jsvalue.Nil()
	}
	source := row.Get("source")
	if source.Kind == jsvalue.String && source.MustString() == "static" {
		return position(first(row.Get("last_good_fix_at"), row.Get("updated_at")), jsvalue.Str("static"))
	}
	fixed, fixedOK := rainInstant(first(row.Get("last_good_fix_at"), row.Get("last_fix_at")))
	received, receivedOK := rainInstant(at)
	if !fixedOK || !receivedOK || received-fixed < 0 || received-fixed > 300000 {
		return jsvalue.Nil()
	}
	if !source.Truthy() {
		source = jsvalue.Str("gpsd")
	}
	return position(jsvalue.Str(rainISO(fixed)), source)
}

// radioCaptureNumber is normalize.js's number().
func radioCaptureNumber(value jsvalue.Value, integer, nonNegative bool) (jsvalue.Value, error) {
	if zoneEnvNullish(value) {
		return jsvalue.Nil(), nil
	}
	n := value.Num
	if value.Kind != jsvalue.Number || math.IsNaN(n) || math.IsInf(n, 0) ||
		integer && (n != math.Trunc(n) || math.Abs(n) > 1<<53-1) || nonNegative && n < 0 {
		return jsvalue.Nil(), errors.New("invalid numeric metadata")
	}
	return value, nil
}

func radioCaptureTime(value jsvalue.Value) (jsvalue.Value, error) {
	at, ok := ingest.EventTime(value)
	if !ok {
		return jsvalue.Nil(), errors.New("invalid timestamp")
	}
	return jsvalue.Str(jsdate.ISOString(at)), nil
}

// radioCaptureNumbers reads members of source in order and appends them to out.
type radioCaptureNumbers struct {
	source jsvalue.Value
	out    []jsvalue.Field
	err    error
}

func (n *radioCaptureNumbers) add(key string, integer, nonNegative bool) {
	value, err := radioCaptureNumber(n.source.Get(key), integer, nonNegative)
	n.keep(key, value, err)
}

func (n *radioCaptureNumbers) keep(key string, value jsvalue.Value, err error) {
	if n.err == nil {
		n.err = err
	}
	n.out = append(n.out, jsvalue.Property(key, value))
}

// radioCapturePosition is normalize.js's position().
func radioCapturePosition(value jsvalue.Value) (jsvalue.Value, error) {
	if zoneEnvNullish(value) {
		return jsvalue.Nil(), nil
	}
	n := &radioCaptureNumbers{source: value}
	n.add("latitude", false, false)
	n.add("longitude", false, false)
	if n.err != nil {
		return jsvalue.Nil(), n.err
	}
	latitude, longitude := n.out[0].Value, n.out[1].Value
	if latitude.Kind == jsvalue.Null || longitude.Kind == jsvalue.Null ||
		latitude.Num < -90 || latitude.Num > 90 || longitude.Num < -180 || longitude.Num > 180 {
		return jsvalue.Nil(), errors.New("invalid WGS84 position")
	}
	n.add("altitude_m", false, false)
	n.add("accuracy_m", false, false)
	n.add("hdop", false, false)
	n.add("satellites", true, false)
	fixTime, err := radioCaptureNullish(value.Get("fix_time")), error(nil)
	if fixTime.Kind != jsvalue.Null {
		fixTime, err = radioCaptureTime(fixTime)
	}
	n.keep("fix_time", fixTime, err)
	source := radioCaptureNullish(value.Get("source"))
	if source.Kind != jsvalue.Null {
		source = jsvalue.Str(source.MustString())
	}
	n.keep("source", source, nil)
	n.add("sync_version", true, false)
	return jsvalue.Obj(n.out...), n.err
}

// radioCaptureRadio is normalize.js's radio().
func radioCaptureRadio(value jsvalue.Value) (jsvalue.Value, error) {
	adr := value.Get("adr")
	if adr.Kind != jsvalue.Null {
		if adr.Kind != jsvalue.Boolean && !(adr.Kind == jsvalue.Number && (adr.Num == 0 || adr.Num == 1)) {
			return jsvalue.Nil(), errors.New("invalid boolean metadata")
		}
		adr = jsvalue.Bool(adr.Truthy())
	}
	codingRate := value.Get("coding_rate")
	if codingRate.Kind != jsvalue.Null && codingRate.Kind != jsvalue.String {
		return jsvalue.Nil(), errors.New("invalid radio metadata")
	}
	n := &radioCaptureNumbers{source: value}
	n.add("frequency_hz", true, true)
	n.add("spreading_factor", true, true)
	n.add("bandwidth_hz", true, true)
	n.keep("coding_rate", codingRate, nil)
	n.add("f_cnt", true, true)
	n.keep("adr", adr, nil)
	n.add("f_port", true, true)
	return jsvalue.Obj(n.out...), n.err
}

// radioCaptureDeviceLocation is normalize.js's deviceLocation().
func radioCaptureDeviceLocation(value jsvalue.Value, installation string) (jsvalue.Value, error) {
	if zoneEnvNullish(value) {
		return jsvalue.Nil(), nil
	}
	invalid := errors.New("invalid device location")
	if value.Kind != jsvalue.Object {
		return jsvalue.Nil(), invalid
	}
	n := &radioCaptureNumbers{source: value}
	text := func(key string) jsvalue.Value {
		member := radioCaptureNullish(value.Get(key))
		if member.Kind != jsvalue.Null {
			member = jsvalue.Str(member.MustString())
		}
		n.keep(key, member, nil)
		return member
	}
	revision := text("revision_uuid")
	n.add("latitude", false, false)
	n.add("longitude", false, false)
	n.add("altitude_m", false, false)
	n.add("accuracy_m", false, false)
	n.add("antenna_height_agl_m", false, false)
	effective, err := radioCaptureNullish(value.Get("effective_from")), error(nil)
	if effective.Kind != jsvalue.Null {
		effective, err = radioCaptureTime(effective)
	}
	n.keep("effective_from", effective, err)
	source := text("coordinate_source")
	owner := radioCaptureNullish(value.Get("installation_uuid"))
	if owner.Kind != jsvalue.Null {
		owner = jsvalue.Str(jsvalue.Lower(owner.MustString()))
	}
	n.keep("installation_uuid", owner, nil)
	n.add("sync_version", true, true)
	if n.err != nil {
		return jsvalue.Nil(), n.err
	}
	out := jsvalue.Obj(n.out...)
	latitude, longitude := out.Get("latitude"), out.Get("longitude")
	accuracy, height := out.Get("accuracy_m"), out.Get("antenna_height_agl_m")
	if latitude.Kind == jsvalue.Null || longitude.Kind == jsvalue.Null ||
		latitude.Num < -90 || latitude.Num > 90 || longitude.Num < -180 || longitude.Num > 180 ||
		!revision.Truthy() || !effective.Truthy() || !source.Truthy() ||
		owner.Kind != jsvalue.String || owner.MustString() != installation ||
		accuracy.Kind != jsvalue.Null && accuracy.Num < 0 || height.Kind != jsvalue.Null && height.Num < 0 {
		return jsvalue.Nil(), invalid
	}
	return out, nil
}

type radioCaptureRow struct {
	installation, deveui, recordedAt, eventID, metadata string
}

func radioCaptureReceiverKey(receiver jsvalue.Value) string {
	id := receiver.Get("uplink_id_num")
	if zoneEnvNullish(id) {
		return receiver.Get("gateway_id").MustString() + "|null"
	}
	return receiver.Get("gateway_id").MustString() + "|" + id.MustString()
}

// radioCaptureReceivers keeps one entry per gateway and uplink id, in gateway
// then uplink id order. Two different entries for one key are a conflict.
func radioCaptureReceivers(receivers []jsvalue.Value) ([]jsvalue.Value, error) {
	seen := make(map[string]string, len(receivers))
	out := make([]jsvalue.Value, 0, len(receivers))
	for _, receiver := range receivers {
		key, text := radioCaptureReceiverKey(receiver), rainJSON(receiver)
		if old, found := seen[key]; found {
			if old != text {
				return nil, errors.New("conflicting receiver metadata")
			}
			continue
		}
		seen[key] = text
		out = append(out, receiver)
	}
	slices.SortStableFunc(out, func(a, b jsvalue.Value) int {
		if order := strings.Compare(a.Get("gateway_id").MustString(), b.Get("gateway_id").MustString()); order != 0 {
			return order
		}
		left, right := a.Get("uplink_id_num"), b.Get("uplink_id_num")
		switch {
		case zoneEnvNullish(left):
			return -1
		case zoneEnvNullish(right):
			return 1
		}
		switch difference := left.MustNumber() - right.MustNumber(); {
		case difference < 0:
			return -1
		case difference > 0:
			return 1
		}
		return 0
	})
	return out, nil
}

// radioCaptureNormalize is normalizeUplink: the bounded, versioned row.
func radioCaptureNormalize(observation radioCaptureObservation, installation string, now time.Time) (radioCaptureRow, error) {
	var row radioCaptureRow
	if !radioCaptureUUID4.MatchString(installation) {
		return row, errors.New("validated installation UUID required")
	}
	deveui := jsvalue.Upper(jsvalue.Trim(observation.deveui))
	if !radioCaptureEUI.MatchString(deveui) {
		return row, errors.New("valid DevEUI required")
	}
	p := jsvalue.Property
	var receivers []jsvalue.Value
	for _, item := range observation.receivers {
		if !radioCaptureEUI.MatchString(jsvalue.Upper(item.gateway)) {
			return row, errors.New("receiver gateway_id required")
		}
		if item.crcStatus.Kind != jsvalue.Null && item.crcStatus.Kind != jsvalue.String {
			return row, errors.New("invalid receiver metadata")
		}
		n := &radioCaptureNumbers{source: jsvalue.Obj(p("uplink_id_num", item.uplinkID), p("rssi_dbm", item.rssi),
			p("snr_db", item.snr), p("channel", item.channel))}
		n.keep("gateway_id", jsvalue.Str(item.gateway), nil)
		n.add("uplink_id_num", true, true)
		n.add("rssi_dbm", false, false)
		n.add("snr_db", false, false)
		n.add("channel", true, true)
		n.keep("crc_status", item.crcStatus, nil)
		position, err := radioCapturePosition(item.receiverLocation)
		n.keep("position", position, err)
		if n.err != nil {
			return row, n.err
		}
		receivers = append(receivers, jsvalue.Obj(n.out...))
	}
	receivers, err := radioCaptureReceivers(receivers)
	if err != nil {
		return row, err
	}
	if len(receivers) > radioCaptureMaxReceivers {
		return row, errors.New("receiver fan-out exceeds 64")
	}

	ingested := jsdate.ISOString(now)
	timestampSource := "ingest"
	if observation.recordedAt.Truthy() {
		timestampSource = "network"
	}
	radio, err := radioCaptureRadio(jsvalue.Obj(observation.radio...))
	if err != nil {
		return row, err
	}
	position, err := radioCapturePosition(observation.position)
	if err != nil {
		return row, err
	}
	location, err := radioCaptureDeviceLocation(observation.location, installation)
	if err != nil {
		return row, err
	}
	metadata := rainJSON(jsvalue.Obj(p("version", jsvalue.Num(1)), p("ingested_at", jsvalue.Str(ingested)),
		p("timestamp_source", jsvalue.Str(timestampSource)),
		p("deduplication_uncertain", jsvalue.Bool(!observation.eventID.Truthy())),
		p("radio", radio), p("reported_position", position), p("receivers", jsvalue.Arr(receivers...)), p("device_location", location)))
	if len(metadata) > radioCaptureMaxMetadata {
		return row, errors.New("radio metadata exceeds 64 KiB")
	}

	eventID := observation.eventID
	if zoneEnvNullish(eventID) {
		eventID = jsvalue.Str(uuid.NewString())
	}
	if eventID.Kind != jsvalue.String || jsvalue.Trim(eventID.MustString()) == "" || len(utf16.Encode([]rune(eventID.MustString()))) > 256 {
		return row, errors.New("invalid deduplication id")
	}
	recordedAt := jsvalue.Str(ingested)
	if observation.recordedAt.Truthy() {
		if recordedAt, err = radioCaptureTime(observation.recordedAt); err != nil {
			return row, err
		}
	}
	return radioCaptureRow{installation: installation, deveui: deveui, recordedAt: recordedAt.MustString(),
		eventID: jsvalue.Trim(eventID.MustString()), metadata: metadata}, nil
}
