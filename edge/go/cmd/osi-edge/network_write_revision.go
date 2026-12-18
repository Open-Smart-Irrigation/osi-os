package main

import (
	"bytes"
	"context"
	"math"
	"regexp"
	"slices"
	"strings"
	"unicode/utf16"

	"osi-edge/internal/jsdate"
	"osi-edge/internal/jsvalue"
)

// The save path of osi-installation-location-helper: validateCommon,
// locationValues, radioValues and save.

// Only validation refusals are terminal for cloud commands. A storage
// failure must roll back even if its text happens to mention a revision.
type revisionRefusal string

func (e revisionRefusal) Error() string { return string(e) }

var (
	networkWriteUUID     = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)
	networkWriteHexUUID  = regexp.MustCompile(`^[0-9a-f]{32}$`)
	networkWriteConflict = regexp.MustCompile(`(?i)stale|mismatch|supersed|base revision`)
)

// networkRevisionKind is one revision table: its value columns, and the keys
// the saved row carries them under, in the order values returns them.
type networkRevisionKind struct {
	route, table  string
	columns, keys []string
	values        func(*networkWriteFields) []jsvalue.Value
}

var networkLocationRevision = networkRevisionKind{
	route: "installation-location",
	table: "device_installation_location_revisions",
	columns: []string{"latitude", "longitude", "altitude_m", "vertical_reference", "accuracy_m",
		"antenna_height_agl_m", "coordinate_source"},
	keys: []string{"latitude", "longitude", "altitudeM", "verticalReference", "accuracyM",
		"antennaHeightAglM", "coordinateSource"},
	values: func(f *networkWriteFields) []jsvalue.Value {
		latitude := f.number("latitude", func(n float64) bool { return n >= -90 && n <= 90 })
		longitude := f.number("longitude", func(n float64) bool { return n >= -180 && n <= 180 })
		if f.err == nil && (latitude.Kind == jsvalue.Null || longitude.Kind == jsvalue.Null) {
			f.err = revisionRefusal("latitude and longitude are required")
		}
		// Elements are read in this order, which decides the first error.
		return []jsvalue.Value{
			latitude,
			longitude,
			f.number("altitudeM", nil),
			f.text("verticalReference", jsvalue.Nil()),
			f.number("accuracyM", networkWriteNotNegative),
			f.number("antennaHeightAglM", networkWriteNotNegative),
			f.text("coordinateSource", jsvalue.Str("manual")),
		}
	},
}

var networkRadioRevision = networkRevisionKind{
	route:   "radio-configuration",
	table:   "device_radio_configuration_revisions",
	columns: []string{"tx_power_dbm", "antenna_gain_dbi", "feeder_loss_db", "configuration_source"},
	keys:    []string{"txPowerDbm", "antennaGainDbi", "feederLossDb", "configurationSource"},
	values: func(f *networkWriteFields) []jsvalue.Value {
		return []jsvalue.Value{
			f.number("txPowerDbm", nil),
			f.number("antennaGainDbi", func(n float64) bool { return n >= 0 && n <= 13 }),
			f.number("feederLossDb", networkWriteNotNegative),
			f.text("configurationSource", jsvalue.Str("unknown")),
		}
	},
}

func networkWriteNotNegative(n float64) bool { return n >= 0 }

// networkWriteFields reads the values object and keeps the first error.
type networkWriteFields struct {
	values jsvalue.Value
	err    error
}

// number is numberOrNull.
func (f *networkWriteFields) number(key string, valid func(float64) bool) jsvalue.Value {
	value := f.values.Get(key)
	if f.err != nil || value.Kind == jsvalue.Undefined || value.Kind == jsvalue.Null {
		return jsvalue.Nil()
	}
	invalid := revisionRefusal(key + " is invalid")
	if value.Kind == jsvalue.Boolean ||
		value.Kind == jsvalue.String && jsvalue.Trim(string(utf16.Decode(value.Text))) == "" {
		f.err = invalid
		return jsvalue.Nil()
	}
	n, err := value.CoerceNumber()
	switch {
	case err != nil:
		f.err = err
	case math.IsNaN(n) || math.IsInf(n, 0) || valid != nil && !valid(n):
		f.err = invalid
	default:
		return jsvalue.Num(n)
	}
	return jsvalue.Nil()
}

// text is `text(value) || fallback`.
func (f *networkWriteFields) text(key string, fallback jsvalue.Value) jsvalue.Value {
	if f.err != nil {
		return jsvalue.Nil()
	}
	text, err := networkWriteText(f.values.Get(key))
	if err != nil {
		f.err = err
		return jsvalue.Nil()
	}
	if len(text.Text) == 0 {
		return fallback
	}
	return text
}

// networkWriteText is text(): null and undefined give the empty string.
func networkWriteText(value jsvalue.Value) (jsvalue.Value, error) {
	if value.Kind == jsvalue.Undefined || value.Kind == jsvalue.Null {
		return jsvalue.Str(""), nil
	}
	return value.CoerceTrimmedString()
}

// networkWriteOr is `a || b`.
func networkWriteOr(a, b jsvalue.Value) jsvalue.Value {
	if a.Truthy() {
		return a
	}
	return b
}

// networkWriteStored is a column as a JavaScript value to convert; a Buffer
// converts through its bytes, not through its JSON form.
func networkWriteStored(value storedValue) jsvalue.Value {
	if !value.notNull() {
		return jsvalue.Nil()
	}
	return jsvalue.Str(value.jsString())
}

func networkWriteRequiredUUID(value jsvalue.Value, name string) (jsvalue.Value, error) {
	text, err := networkWriteText(value)
	if err != nil {
		return jsvalue.Value{}, err
	}
	uuid := jsvalue.Lower(string(utf16.Decode(text.Text)))
	if !networkWriteUUID.MatchString(uuid) {
		return jsvalue.Value{}, revisionRefusal(name + " must be a canonical UUID v4")
	}
	return jsvalue.Str(uuid), nil
}

// networkWriteOptionalUUID is null for an absent or blank value.
func networkWriteOptionalUUID(value jsvalue.Value, name string) (jsvalue.Value, error) {
	text, err := networkWriteText(value)
	if err != nil {
		return jsvalue.Value{}, err
	}
	if len(text.Text) == 0 {
		return jsvalue.Nil(), nil
	}
	return networkWriteRequiredUUID(value, name)
}

// networkWriteActorUUID keeps a gateway-local 32-hex user_uuid as stored.
func networkWriteActorUUID(actor storedValue) (jsvalue.Value, error) {
	if text, ok := actor.text(); ok && networkWriteHexUUID.MatchString(text) {
		return jsvalue.Str(text), nil
	}
	return networkWriteOptionalUUID(networkWriteStored(actor), "actorUserUuid")
}

// networkWriteTime is timestamp().
func networkWriteTime(value jsvalue.Value, name string) (jsvalue.Value, error) {
	text, err := networkWriteText(value)
	if err != nil {
		return jsvalue.Value{}, err
	}
	at, ok := jsdate.Parse(string(utf16.Decode(text.Text)), nil)
	if len(text.Text) == 0 || !ok {
		return jsvalue.Value{}, revisionRefusal(name + " must be an ISO timestamp")
	}
	return jsvalue.Str(jsdate.ISOString(at)), nil
}

// networkWriteArg binds a value as node-sqlite3 does.
func networkWriteArg(value jsvalue.Value) any {
	switch value.Kind {
	case jsvalue.String:
		return string(utf16.Decode(value.Text))
	case jsvalue.Number:
		return value.Num
	}
	return nil
}

// networkWriteSame is `===` between a column value and a request value.
func networkWriteSame(a, b jsvalue.Value) bool {
	if a.Kind != b.Kind {
		return false
	}
	switch a.Kind {
	case jsvalue.Null:
		return true
	case jsvalue.String:
		return slices.Equal(a.Text, b.Text)
	case jsvalue.Number:
		return a.Num == b.Num
	}
	return false
}

// networkWriteRow is db.get inside the transaction: the row as it serializes,
// and whether there is one.
func networkWriteRow(ctx context.Context, tx *farmConn, query string, args ...any) (jsvalue.Value, bool, error) {
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return jsvalue.Value{}, false, err
	}
	defer rows.Close()
	columns, err := rows.Columns()
	if err != nil {
		return jsvalue.Value{}, false, err
	}
	values := make([]storedValue, len(columns))
	scans := make([]any, len(columns))
	for i := range values {
		scans[i] = &values[i]
	}
	if !rows.Next() {
		return jsvalue.Value{}, false, rows.Err()
	}
	if err := rows.Scan(scans...); err != nil {
		return jsvalue.Value{}, false, err
	}
	fields := make([]jsvalue.Field, len(columns))
	for i, column := range columns {
		fields[i] = jsvalue.Property(column, values[i].json())
	}
	return jsvalue.Obj(fields...), true, rows.Err()
}

// networkWriteRevision is save() on an authorized request. It returns the row
// the route answers with, and whether it was an exact replay.
func networkWriteRevision(ctx context.Context, tx *farmConn, kind networkRevisionKind, eui string,
	access networkWriteAccess, input jsvalue.Value) (jsvalue.Value, bool, error) {
	fail := func(err error) (jsvalue.Value, bool, error) { return jsvalue.Value{}, false, err }
	refuse := func(text string) (jsvalue.Value, bool, error) { return fail(revisionRefusal(text)) }

	values := networkWriteOr(input.Get("values"), input)
	now := timestamp()
	device := jsvalue.Str(eui)

	installation, err := networkWriteRequiredUUID(networkWriteStored(access.installation), "installationUuid")
	if err != nil {
		return fail(err)
	}
	revision, err := networkWriteRequiredUUID(networkWriteOr(input.Get("revision_uuid"), input.Get("revisionUuid")), "revisionUuid")
	if err != nil {
		return fail(err)
	}
	effective, err := networkWriteTime(values.Get("effectiveFrom"), "effectiveFrom")
	if err != nil {
		return fail(err)
	}
	recorded, err := networkWriteTime(networkWriteOr(values.Get("recordedAt"), jsvalue.Str(now)), "recordedAt")
	if err != nil {
		return fail(err)
	}
	gatewayText, err := networkWriteText(networkWriteStored(access.gateway))
	if err != nil {
		return fail(err)
	}
	gatewayEUI := jsvalue.Upper(string(utf16.Decode(gatewayText.Text)))
	if !hex16.MatchString(gatewayEUI) {
		return refuse("gatewayEui must be an uppercase 16-hex DevEUI")
	}
	gateway := jsvalue.Str(gatewayEUI)
	base, err := networkWriteOptionalUUID(networkWriteOr(input.Get("base_revision_uuid"), input.Get("baseRevisionUuid")), "baseRevisionUuid")
	if err != nil {
		return fail(err)
	}
	actor, err := networkWriteActorUUID(access.actor)
	if err != nil {
		return fail(err)
	}
	reader := &networkWriteFields{values: values}
	measured := kind.values(reader)
	if reader.err != nil {
		return fail(reader.err)
	}
	supersedes, err := networkWriteOptionalUUID(values.Get("supersedesRevisionUuid"), "supersedesRevisionUuid")
	if err != nil {
		return fail(err)
	}

	// save()'s own transaction: the request's transaction holds it here.
	current, found, err := networkWriteRow(ctx, tx,
		"SELECT deveui, gateway_device_eui FROM devices WHERE deveui=? AND deleted_at IS NULL LIMIT 1", eui)
	if err != nil {
		return fail(err)
	}
	if !found {
		return refuse("device does not exist")
	}
	if assigned := current.Get("gateway_device_eui"); assigned.Truthy() && !networkWriteSame(assigned, gateway) {
		return refuse("device gateway assignment mismatch")
	}
	identity, found, err := networkWriteRow(ctx, tx,
		"SELECT installation_uuid FROM installation_identity WHERE singleton_id=1 AND recovery_state='ACTIVE' LIMIT 1")
	if err != nil {
		return fail(err)
	}
	if !found || !networkWriteSame(identity.Get("installation_uuid"), installation) {
		return refuse("installation identity mismatch")
	}

	existing, found, err := networkWriteRow(ctx, tx,
		"SELECT * FROM "+kind.table+" WHERE revision_uuid=? LIMIT 1", networkWriteArg(revision))
	if err != nil {
		return fail(err)
	}
	if found {
		if given := values.Get("recordedAt"); given.Kind == jsvalue.Undefined || given.Kind == jsvalue.Null {
			recorded = existing.Get("recorded_at")
		}
		stored := []jsvalue.Value{existing.Get("device_eui"), existing.Get("installation_uuid"),
			existing.Get("source_gateway_device_eui"), existing.Get("base_revision_uuid")}
		for _, column := range kind.columns {
			stored = append(stored, existing.Get(column))
		}
		stored = append(stored, existing.Get("effective_from"), existing.Get("recorded_at"),
			existing.Get("actor_user_uuid"), existing.Get("supersedes_revision_uuid"))
		incoming := []jsvalue.Value{device, installation, gateway, base}
		incoming = append(incoming, measured...)
		incoming = append(incoming, effective, recorded, actor, supersedes)
		was, err := jsvalue.Stringify(jsvalue.Arr(stored...))
		if err != nil {
			return fail(err)
		}
		is, err := jsvalue.Stringify(jsvalue.Arr(incoming...))
		if err != nil {
			return fail(err)
		}
		if !bytes.Equal(was, is) {
			return refuse("revision UUID payload mismatch")
		}
		existing.Set(jsvalue.Property("revisionNo", existing.Get("revision_no")))
		existing.Set(jsvalue.Property("replayed", jsvalue.Bool(true)))
		return existing, true, nil
	}

	head, found, err := networkWriteRow(ctx, tx,
		"SELECT revision_uuid, revision_no FROM "+kind.table+" WHERE device_eui=? AND installation_uuid=?"+
			" AND revision_uuid NOT IN (SELECT supersedes_revision_uuid FROM "+kind.table+
			" WHERE supersedes_revision_uuid IS NOT NULL) ORDER BY revision_no DESC LIMIT 1",
		eui, networkWriteArg(installation))
	if err != nil {
		return fail(err)
	}
	if found {
		if !networkWriteSame(base, head.Get("revision_uuid")) {
			return refuse("stale base revision")
		}
	} else if base.Kind != jsvalue.Null {
		return refuse("base revision does not exist")
	}
	// The number is unique per device across installations.
	highest, _, err := networkWriteRow(ctx, tx,
		"SELECT COALESCE(MAX(revision_no),0) AS revision_no FROM "+kind.table+" WHERE device_eui=?", eui)
	if err != nil {
		return fail(err)
	}
	number := highest.Get("revision_no").Num + 1
	if supersedes.Kind != jsvalue.Null {
		if networkWriteSame(supersedes, revision) {
			return refuse("revision cannot supersede itself")
		}
		prior, found, err := networkWriteRow(ctx, tx,
			"SELECT device_eui, installation_uuid, effective_from FROM "+kind.table+" WHERE revision_uuid=? LIMIT 1",
			networkWriteArg(supersedes))
		if err != nil {
			return fail(err)
		}
		if !found || !networkWriteSame(prior.Get("device_eui"), device) ||
			!networkWriteSame(prior.Get("installation_uuid"), installation) {
			return refuse("superseded revision belongs to another device or installation")
		}
		if !networkWriteSame(prior.Get("effective_from"), effective) {
			return refuse("correction must retain effective time")
		}
	}

	columns := []string{"revision_uuid", "device_eui", "installation_uuid", "source_gateway_device_eui",
		"base_revision_uuid", "revision_no"}
	columns = append(columns, kind.columns...)
	columns = append(columns, "effective_from", "recorded_at", "actor_user_uuid", "supersedes_revision_uuid",
		"sync_version", "created_at")
	inserted := []jsvalue.Value{revision, device, installation, gateway, base, jsvalue.Num(number)}
	inserted = append(inserted, measured...)
	inserted = append(inserted, effective, recorded, actor, supersedes, jsvalue.Num(number), jsvalue.Str(now))
	args := make([]any, len(inserted))
	for i, value := range inserted {
		args[i] = networkWriteArg(value)
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO "+kind.table+" ("+strings.Join(columns, ",")+") VALUES ("+
		strings.TrimSuffix(strings.Repeat("?,", len(columns)), ",")+")", args...); err != nil {
		return fail(err)
	}

	f := jsvalue.Property
	row := []jsvalue.Field{
		f("revisionUuid", revision),
		f("deviceEui", device),
		f("installationUuid", installation),
		f("gatewayEui", gateway),
		f("baseRevisionUuid", base),
		f("actorUserUuid", actor),
		f("revisionNo", jsvalue.Num(number)),
		f("effectiveFrom", effective),
		f("recordedAt", recorded),
		f("now", jsvalue.Str(now)),
	}
	for i, key := range kind.keys {
		row = append(row, f(key, measured[i]))
	}
	row = append(row, f("supersedesRevisionUuid", supersedes))
	return jsvalue.Obj(row...), false, nil
}
