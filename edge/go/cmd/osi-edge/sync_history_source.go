package main

import (
	"cmp"
	"context"
	"crypto/sha256"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"osi-edge/internal/history"
	"osi-edge/internal/jscollate"
	"osi-edge/internal/jsdate"
	"osi-edge/internal/jsvalue"
)

// Only the local source list supplies SQL identifiers. Radio uses a
// separate database and cannot be selected through a peer comparison.
type durableSource struct{ table, query, cursor, owner, date string }

func (s durableSource) ids() bool { return s.cursor == "id" }

func (s durableSource) valve() bool { return s.cursor == "expectation_id" }

func historyZoneSource(table string) durableSource {
	return durableSource{table, "SELECT z.*,coalesce(i.zone_uuid,'zone-id:'||z.zone_id) AS zone_uuid FROM " + table + " z LEFT JOIN irrigation_zones i ON i.id=z.zone_id AND i.deleted_at IS NULL", "zone_uuid||'|'||date", "zone_uuid", "date"}
}

var durableSources = []durableSource{
	{"device_data", "SELECT * FROM device_data", "id", "deveui", "recorded_at"},
	{"chameleon_readings", "SELECT * FROM chameleon_readings", "id", "deveui", "recorded_at"},
	{"dendrometer_readings", "SELECT * FROM dendrometer_readings", "id", "deveui", "recorded_at"},
	{"dendrometer_daily", "SELECT * FROM dendrometer_daily", "deveui||'|'||date", "deveui", "date"},
	historyZoneSource("zone_daily_environment"), historyZoneSource("zone_daily_recommendations"),
	{"irrigation_events", `SELECT e.*,coalesce(i.zone_uuid,'zone-id:'||e.irrigation_zone_id) AS zone_uuid FROM irrigation_events e LEFT JOIN irrigation_zones i ON i.id=e.irrigation_zone_id AND i.deleted_at IS NULL`, "id", "zone_uuid", "created_at"},
	{"valve_actuation_expectations", `SELECT vae.*,coalesce(i.zone_uuid,'zone-id:'||vae.zone_id) AS zone_uuid FROM valve_actuation_expectations vae LEFT JOIN irrigation_zones i ON i.id=vae.zone_id AND i.deleted_at IS NULL WHERE ` + historyValvePredicate, "expectation_id", "device_eui", "commanded_at"},
	{"tensiomark_observations", `SELECT id,device_data_id,deveui,recorded_at,received_at,hex(CAST(raw_response AS BLOB)) AS raw_response_hex,payload_base64,configuration_hash,configuration_json,disposition,normalized_json FROM tensiomark_observations`, "id", "deveui", "recorded_at"},
}

func (s durableSource) selectSQL() string { return "SELECT * FROM (" + s.query + ")" }

func (s historyReader) segmentRows(ctx context.Context, tx *farmConn, key string, limit int) ([]jsvalue.Value, error) {
	owner, day, ok := strings.Cut(key, "|")
	if !ok {
		return nil, fmt.Errorf("invalid history segment")
	}
	col := s.owner
	if col != "zone_uuid" {
		col = "upper(" + col + ")"
		owner = jsvalue.Upper(owner)
	}
	return s.rows(ctx, tx, s.selectSQL()+" WHERE "+col+"=? AND substr("+s.date+",1,10)=? ORDER BY "+s.cursor+" LIMIT ?", owner, day, limit)
}

func (s historyReader) lookup(ctx context.Context, tx *farmConn, key string) (jsvalue.Value, error) {
	parts := strings.SplitN(key, "|", 3)
	if s.ids() {
		return s.one(ctx, tx, s.selectSQL()+" WHERE id=?", key[strings.LastIndexByte(key, '|')+1:])
	}
	if len(parts) < 3 {
		return jsvalue.Value{}, fmt.Errorf("invalid dirty key")
	}
	if s.valve() {
		return s.one(ctx, tx, s.selectSQL()+" WHERE expectation_id=?", parts[2])
	}
	rows, err := s.segmentRows(ctx, tx, parts[1]+"|"+parts[2], 1)
	if err != nil || len(rows) == 0 {
		return jsvalue.Value{}, err
	}
	return rows[0], nil
}

func historyOrder(a, b string) int {
	tail := func(k string) (int64, error) { return strconv.ParseInt(k[strings.LastIndexByte(k, '|')+1:], 10, 64) }
	x, e := tail(a)
	y, f := tail(b)
	if e == nil && f == nil {
		return cmp.Compare(x, y)
	}
	return slices.Compare(jsvalue.Str(a).Text, jsvalue.Str(b).Text)
}

type historyRecord struct {
	key, natural, hash, segment, reason string
	payload                             jsvalue.Value
}

func historyDigest(s string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(s))) }

func (s durableSource) prepare(gateway string, row jsvalue.Value) historyRecord {
	if s.table == "device_data" {
		row = history.DeviceDataPayload(row)
	}
	r := historyRecord{payload: row}
	owner := dispatchText(row.Get(s.owner))
	if s.owner != "zone_uuid" {
		owner = jsvalue.Upper(owner)
	}
	day := row.Get(s.date).MustString()
	if len(day) != 10 {
		day = ""
		if t, ok := jsdate.Parse(row.Get(s.date).MustString(), jsdate.ProcessZone()); ok {
			day = jsdate.ISOString(t)[:10]
		}
	}
	if owner != "" && day != "" {
		r.segment = owner + "|" + day
	}
	r.key, _ = history.HistoryKey(s.table, gateway, row)
	var err error
	r.natural, err = history.NaturalKey(s.table, row)
	if err == nil {
		r.hash, err = history.HashHistoryRow(s.table, r.key, row)
	}
	if err != nil {
		r.reason = strings.TrimPrefix(err.Error(), "Error: ")
		r.natural = r.key
		r.hash = historyDigest("QUARANTINE\x00" + s.table + "\x00" + r.key + "\x00" + r.reason)
	}
	return r
}

type historySegment struct {
	Table       string `json:"tableName"`
	Key         string `json:"segmentKey"`
	Version     int    `json:"hashVersion"`
	Count       int    `json:"canonicalRowCount"`
	Syncable    int    `json:"syncableRowCount"`
	Quarantined int    `json:"quarantinedCount"`
	Tombstones  int    `json:"tombstoneCount"`
	Hash        string `json:"syncablePayloadHash"`
}

func (s historySegment) fingerprint() string {
	return rainJSON(jsvalue.Arr(jsvalue.Num(float64(s.Version)), jsvalue.Num(float64(s.Count)), jsvalue.Str(s.Hash), jsvalue.Num(float64(s.Quarantined)), jsvalue.Num(float64(s.Tombstones))))
}

func buildHistorySegment(table, key string, rows []historyRecord) historySegment {
	m := historySegment{Table: table, Key: key, Version: 1, Count: len(rows)}
	ordered := slices.Clone(rows)
	slices.SortStableFunc(ordered, func(a, b historyRecord) int { return jscollate.Compare(a.key, b.key) })
	hash := sha256.New()
	for _, r := range ordered {
		if r.reason != "" {
			m.Quarantined++
			continue
		}
		m.Syncable++
		fmt.Fprintf(hash, "%s\x00%s\n", r.key, r.hash)
	}
	m.Hash = fmt.Sprintf("%x", hash.Sum(nil))
	return m
}
