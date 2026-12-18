package main

// Local Journal outbox, ported from osi-journal/lifecycle.js
// (journalAuthority, emitJournalOutbox, the crop-cycle projection and
// journalReceipt). Every statement runs on the caller's open transaction and
// only queues rows in SQLite; nothing here transports them.

import (
	"errors"
	"math"
	"slices"

	"github.com/google/uuid"

	"osi-edge/internal/jsvalue"
)

// jwoSource is one aggregate to queue. version, at and gateway keep the
// JavaScript value, so a stored column is bound back as it was read.
type jwoSource struct {
	aggregate jsvalue.Value
	kind, key string
	version   jsvalue.Value
	at        jsvalue.Value
	gateway   jsvalue.Value
}

func (j journalWrite) emitResource(aggregate jsvalue.Value, kind, key string, version int64, at, op string) (jsvalue.Value, error) {
	return j.jwoEmit(jwoSource{
		aggregate: aggregate, kind: kind, key: key, version: jsvalue.Num(float64(version)),
		at: jsvalue.Str(at), gateway: jsvalue.Str(j.p.gateway),
	}, jsvalue.Nil(), op, "")
}

func (j journalWrite) emitEntry(entryUUID, op, eventUUID string) (jsvalue.Value, error) {
	entry, found, err := j.row("SELECT * FROM journal_entries WHERE entry_uuid=?", entryUUID)
	if err != nil {
		return jsvalue.Value{}, err
	}
	if !found {
		return jsvalue.Value{}, errJournalAggregate
	}
	values, err := j.rows("SELECT * FROM journal_entry_values WHERE entry_uuid=? ORDER BY group_index,attribute_code", entryUUID)
	if err != nil {
		return jsvalue.Value{}, err
	}
	aggregate, err := journalEntryAggregate(entry, values)
	if err != nil {
		return jsvalue.Value{}, err
	}
	return j.jwoEmit(jwoSource{
		aggregate: aggregate, kind: "JOURNAL_ENTRY", key: entryUUID, version: entry.Get("sync_version"),
		at: entry.Get("updated_at"), gateway: entry.Get("gateway_device_eui"),
	}, entry, op, eventUUID)
}

// jwoEmit is emitJournalOutbox. entry is the stored row for a Journal entry
// and null for every other aggregate.
func (j journalWrite) jwoEmit(src jwoSource, entry jsvalue.Value, op, eventUUID string) (jsvalue.Value, error) {
	var none jsvalue.Value
	if eventUUID == "" {
		eventUUID = uuid.NewString()
	}
	gateway, err := jwoArg(src.gateway)
	if err != nil {
		return none, err
	}
	workspace, v2, err := j.jwoAuthority(gateway)
	if err != nil {
		return none, err
	}
	emission := func(mutationUUID jsvalue.Value, mode string) jsvalue.Value {
		return jsvalue.Obj(
			jsvalue.Property("aggregate", src.aggregate),
			jsvalue.Property("entry", entry),
			jsvalue.Property("event_uuid", jsvalue.Str(eventUUID)),
			jsvalue.Property("mutation_uuid", mutationUUID),
			jsvalue.Property("replication_mode", jsvalue.Str(mode)),
		)
	}
	// A cloud-primary workspace has no V2 crop-cycle mutation and must not
	// fall through to the V1 outbox.
	if v2 && src.kind == "JOURNAL_CROP_CYCLE" {
		return emission(jsvalue.Nil(), "v2"), nil
	}
	// Refuse before queueing what the cloud's V2 validator would refuse.
	if v2 && entry.Kind == jsvalue.Object && op == "JOURNAL_ENTRY_UPSERTED" &&
		jwoIs(entry.Get("status"), "final") &&
		(entry.Get("plot_uuid").Kind == jsvalue.Null || entry.Get("plot_uuid").Kind == jsvalue.Undefined) &&
		!jwoIs(entry.Get("layout_code"), "farm_wide") {
		catalog, err := entry.Get("catalog_version").CoerceNumber()
		if err != nil {
			return none, err
		}
		if catalog >= 11 {
			return none, jwError(422, "plot_required", "plot_uuid is required for non-farm-wide final entries")
		}
	}
	// The V2 union has no plot-group mutation: groups stay on the V1 route.
	if v2 && src.kind != "JOURNAL_PLOT_GROUP" {
		mutation, err := jwoMutation(src, entry, op, eventUUID, workspace)
		if err != nil {
			return none, err
		}
		if err := j.jwoEnqueue(mutation); err != nil {
			return none, err
		}
		return emission(jsvalue.Str(eventUUID), "v2"), nil
	}
	payload, err := jsvalue.Stringify(src.aggregate)
	if err != nil {
		return none, err
	}
	version, err := jwoArg(src.version)
	if err != nil {
		return none, err
	}
	at, err := jwoArg(src.at)
	if err != nil {
		return none, err
	}
	if err := j.exec("INSERT INTO sync_outbox ("+
		"event_uuid,aggregate_type,aggregate_key,op,payload_json,sync_version,occurred_at,gateway_device_eui"+
		") VALUES (?,?,?,?,?,?,?,?)",
		eventUUID, src.kind, src.key, op, string(payload), version, at, gateway); err != nil {
		return none, err
	}
	return emission(jsvalue.Nil(), "v1"), nil
}

// jwoAuthority is journalAuthority: the gateway's workspace and whether it
// queues V2 mutations.
func (j journalWrite) jwoAuthority(gateway any) (jsvalue.Value, bool, error) {
	rows, err := j.rows("SELECT workspace_uuid,authority_state,state,barrier_uuid FROM journal_authority_state "+
		"WHERE gateway_device_eui=? ORDER BY workspace_uuid", gateway)
	if err != nil {
		return jsvalue.Value{}, false, err
	}
	if len(rows) > 1 {
		return jsvalue.Value{}, false, errors.New("journal_authority_ambiguous: Gateway belongs to multiple journal workspaces")
	}
	if len(rows) == 0 {
		return jsvalue.Nil(), false, nil
	}
	row := rows[0]
	state, barrier := row.Get("state"), row.Get("barrier_uuid").Kind
	v2 := jwoIs(row.Get("authority_state"), "cloud_primary") ||
		jwoIs(state, "BARRIER_RECORDED", "LEGACY_DRAINED", "RECONCILED", "ACTIVATED") ||
		jwoIs(state, "BLOCKED") && barrier != jsvalue.Null && barrier != jsvalue.Undefined
	return row.Get("workspace_uuid"), v2, nil
}

// emitCycles is emitAffectedCropCycles: each cycle once, in sorted order.
func (j journalWrite) emitCycles(ids []string) error {
	unique := slices.Clone(ids)
	slices.Sort(unique)
	for _, id := range slices.Compact(unique) {
		if err := j.jwoEmitCycle(id); err != nil {
			return err
		}
	}
	return nil
}

// jwoEmitCycle is emitCropCycleProjection. The cycle has its own version
// because membership changes without changing the plot resource.
func (j journalWrite) jwoEmitCycle(cycleUUID string) error {
	cycle, found, err := j.row("SELECT cc.*,je.owner_user_uuid FROM journal_crop_cycles AS cc "+
		"JOIN journal_entries AS je ON je.entry_uuid=cc.opened_by_entry_uuid WHERE cc.cycle_uuid=?", cycleUUID)
	if err != nil {
		return err
	}
	if !found {
		return errors.New("cycle_not_found: Crop cycle was not found for projection")
	}
	memberships, err := j.rows("SELECT cycle_uuid,plot_uuid,ends_on,closed_by_entry_uuid,close_reason "+
		"FROM journal_crop_cycle_plots WHERE cycle_uuid=? ORDER BY plot_uuid", cycleUUID)
	if err != nil {
		return err
	}
	number, err := cycle.Get("sync_version").CoerceNumber()
	if err != nil {
		return err
	}
	version := jsvalue.Num(number)
	plots := make([]jsvalue.Value, len(memberships))
	for i, row := range memberships {
		plots[i] = jsvalue.Obj(jwoPick(row, "cycle_uuid", "plot_uuid", "ends_on", "closed_by_entry_uuid", "close_reason")...)
	}
	fields := []jsvalue.Field{jsvalue.Property("contract_version", jsvalue.Num(1))}
	fields = append(fields, jwoPick(cycle, "cycle_uuid", "owner_user_uuid", "crop_code", "variety", "group_uuid",
		"opened_by_entry_uuid", "starts_on", "gateway_device_eui", "created_by_principal_uuid")...)
	fields = append(fields, jsvalue.Property("sync_version", version))
	fields = append(fields, jwoPick(cycle, "created_at", "updated_at", "deleted_at")...)
	fields = append(fields, jsvalue.Property("plots", jsvalue.Arr(plots...)))
	key, err := cycle.Get("cycle_uuid").CoerceString()
	if err != nil {
		return err
	}
	_, err = j.jwoEmit(jwoSource{
		aggregate: jsvalue.Obj(fields...), kind: "JOURNAL_CROP_CYCLE", key: key, version: version,
		at: cycle.Get("updated_at"), gateway: cycle.Get("gateway_device_eui"),
	}, jsvalue.Nil(), "JOURNAL_CROP_CYCLE_UPSERTED", "")
	return err
}

// jwReceipt is journalReceipt.
func jwReceipt(emission jsvalue.Value) jsvalue.Value {
	if jwoIs(emission.Get("replication_mode"), "v2") {
		return jsvalue.Obj(jsvalue.Property("outbox_event_uuid", jsvalue.Nil()),
			jsvalue.Property("mutation_uuid", emission.Get("mutation_uuid")))
	}
	return jsvalue.Obj(jsvalue.Property("outbox_event_uuid", emission.Get("event_uuid")))
}

// jwoPick copies the named fields in the given order.
func jwoPick(row jsvalue.Value, keys ...string) []jsvalue.Field {
	fields := make([]jsvalue.Field, len(keys))
	for i, key := range keys {
		fields[i] = jsvalue.Property(key, row.Get(key))
	}
	return fields
}

// jwoIs is `value === one of the literals`: only a string can match.
func jwoIs(v jsvalue.Value, literals ...string) bool {
	if v.Kind != jsvalue.String {
		return false
	}
	text, err := v.CoerceString()
	return err == nil && slices.Contains(literals, text)
}

// jwoArg binds a column value back as node-sqlite3 does.
func jwoArg(v jsvalue.Value) (any, error) {
	switch v.Kind {
	case jsvalue.Undefined, jsvalue.Null:
		return nil, nil
	case jsvalue.String:
		return v.CoerceString()
	case jsvalue.Number:
		if v.Num == math.Trunc(v.Num) && math.Abs(v.Num) <= 9007199254740991 {
			return int64(v.Num), nil
		}
		return v.Num, nil
	}
	return nil, errJournalAggregate
}
