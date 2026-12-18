package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"reflect"
	"strings"
	"testing"

	"osi-edge/internal/jsvalue"
)

const (
	jwoTestGateway   = "0016C001F1000001"
	jwoTestOwner     = "11111111-1111-4111-8111-111111111111"
	jwoTestEntry     = "22222222-2222-4222-8222-222222222222"
	jwoTestEvent     = "33333333-3333-4333-8333-333333333333"
	jwoTestWorkspace = "44444444-4444-4444-8444-444444444444"
	jwoTestPlot      = "55555555-5555-4555-8555-555555555555"
	jwoTestCycleA    = "66666666-6666-4666-8666-666666666666"
	jwoTestCycleB    = "77777777-7777-4777-8777-777777777777"
	jwoTestResource  = "88888888-8888-4888-8888-888888888888"
	jwoTestTime      = "2026-12-01T08:00:00.000Z"
)

// A plot-less, farm-wide, version-one final entry. The values are inserted out
// of order to prove the aggregate sorts them.
var jwoTestEntryFixture = []string{
	`INSERT INTO journal_entries(entry_uuid,owner_user_uuid,user_id,author_principal_uuid,author_label,
		activity_code,template_code,template_version,layout_code,layout_version,catalog_version,
		occurred_start,occurred_timezone,occurred_utc_offset_minutes,recorded_at,origin,status,note,
		sync_version,gateway_device_eui,created_at,updated_at)
	 VALUES('` + jwoTestEntry + `','` + jwoTestOwner + `',1,'` + jwoTestOwner + `','farmer',
		'irrigation','irrigation',1,'farm_wide',1,11,
		'2026-12-01T07:00:00.000Z','UTC',0,'` + jwoTestTime + `','edge-ui','final','synthetic',
		1,'` + jwoTestGateway + `','` + jwoTestTime + `','` + jwoTestTime + `')`,
	`INSERT INTO journal_entry_values(entry_uuid,attribute_code,group_index,value_num,unit_code,entered_value_num,entered_unit_code)
	 VALUES('` + jwoTestEntry + `','attr.irrigation_depth',0,12.5,'mm',12.5,'mm')`,
	`INSERT INTO journal_entry_values(entry_uuid,attribute_code,group_index,value_num,unit_code,entered_value_num,entered_unit_code)
	 VALUES('` + jwoTestEntry + `','attr.duration_minutes',0,30,'min',30,'min')`,
}

const jwoTestValuesJSON = `[{"attribute_code":"attr.duration_minutes","group_index":0,"value_status":"observed","value_num":30,"value_text":null,"unit_code":"min","entered_value_num":30,"entered_unit_code":"min"},` +
	`{"attribute_code":"attr.irrigation_depth","group_index":0,"value_status":"observed","value_num":12.5,"value_text":null,"unit_code":"mm","entered_value_num":12.5,"entered_unit_code":"mm"}]`

// jwoTestEntryJSON is the stored entry as JSON.stringify writes the aggregate.
func jwoTestEntryJSON(contract string) string {
	return `{"contract_version":` + contract + `,"entry_uuid":"` + jwoTestEntry + `","owner_user_uuid":"` + jwoTestOwner +
		`","author_principal_uuid":"` + jwoTestOwner + `","author_label":"farmer","plot_uuid":null,"zone_uuid":null,` +
		`"device_eui":null,"season_uuid":null,"season_crop":null,"season_variety":null,"campaign_uuid":null,` +
		`"protocol_code":null,"protocol_version":null,"observation_unit_code":null,"pass_uuid":null,"batch_uuid":null,` +
		`"activity_code":"irrigation","template_code":"irrigation","template_version":1,"layout_code":"farm_wide",` +
		`"layout_version":1,"catalog_version":11,"occurred_start":"2026-12-01T07:00:00.000Z","occurred_end":null,` +
		`"occurred_timezone":"UTC","occurred_utc_offset_minutes":0,"recorded_at":"` + jwoTestTime + `","origin":"edge-ui",` +
		`"status":"final","voided_at":null,"voided_by_principal_uuid":null,"void_reason":null,"note":"synthetic",` +
		`"context_json":null,"sync_version":1,"gateway_device_eui":"` + jwoTestGateway + `","created_at":"` + jwoTestTime +
		`","updated_at":"` + jwoTestTime + `","deleted_at":null,"values":` + jwoTestValuesJSON + `}`
}

// The canonical form of the version-one create mutation, keys sorted by hand,
// so the stored hash is checked against something other than the encoder.
const jwoTestCreateCanonical = `{"candidate":{"entry":{"activity_code":"irrigation","author_label":"farmer","author_principal_uuid":"` + jwoTestOwner +
	`","batch_uuid":null,"campaign_uuid":null,"catalog_version":11,"context_json":null,"contract_version":2,"created_at":"` + jwoTestTime +
	`","deleted_at":null,"device_eui":null,"entry_uuid":"` + jwoTestEntry + `","gateway_device_eui":"` + jwoTestGateway +
	`","layout_code":"farm_wide","layout_version":1,"note":"synthetic","observation_unit_code":null,"occurred_end":null,` +
	`"occurred_start":"2026-12-01T07:00:00.000Z","occurred_timezone":"UTC","occurred_utc_offset_minutes":0,"origin":"edge-ui",` +
	`"owner_user_uuid":"` + jwoTestOwner + `","pass_uuid":null,"plot_uuid":null,"protocol_code":null,"protocol_version":null,` +
	`"recorded_at":"` + jwoTestTime + `","season_crop":null,"season_uuid":null,"season_variety":null,"status":"final",` +
	`"sync_version":1,"template_code":"irrigation","template_version":1,"updated_at":"` + jwoTestTime + `","values":[` +
	`{"attribute_code":"attr.duration_minutes","entered_unit_code":"min","entered_value_num":30,"group_index":0,"unit_code":"min","value_num":30,"value_status":"observed","value_text":null},` +
	`{"attribute_code":"attr.irrigation_depth","entered_unit_code":"mm","entered_value_num":12.5,"group_index":0,"unit_code":"mm","value_num":12.5,"value_status":"observed","value_text":null}],` +
	`"void_reason":null,"voided_at":null,"voided_by_principal_uuid":null,"zone_uuid":null}},` +
	`"mutation_uuid":"` + jwoTestEvent + `","operation":"ENTRY_CREATE","origin":"edge-ui","recorded_at":"` + jwoTestTime +
	`","resource":{"base_version":0,"entry_uuid":"` + jwoTestEntry + `"},"workspace_uuid":"` + jwoTestWorkspace + `"}`

func jwoTestAuthority(workspace, gateway, authority, state, barrier string) string {
	quoted := func(s string) string {
		if s == "" {
			return "NULL"
		}
		return "'" + s + "'"
	}
	return `INSERT INTO journal_authority_state(workspace_uuid,gateway_device_eui,authority_state,state,barrier_uuid,updated_at) VALUES('` +
		workspace + `','` + gateway + `','` + authority + `',` + quoted(state) + `,` + quoted(barrier) + `,'` + jwoTestTime + `')`
}

var jwoTestCloudPrimary = jwoTestAuthority(jwoTestWorkspace, jwoTestGateway, "cloud_primary", "ACTIVATED", "")

func jwoTestBackend(t *testing.T, statements ...string) *backend {
	t.Helper()
	b := newHistoryWorkspacesBackend(t, "0", jwoTestEntryFixture...)
	// One at a time: a fixture here is a whole statement, not a script.
	for _, statement := range statements {
		b.historyExec(t, statement)
	}
	return b
}

func jwoTestTx(b *backend, fn func(journalWrite) error) error {
	ctx := context.Background()
	return b.db.withImmediateTx(ctx, func(tx *farmConn) error {
		return fn(journalWrite{ctx: ctx, tx: tx, p: journalReadPrincipal{
			userID: 1, actor: jwoTestOwner, owner: storedOf(jwoTestOwner), gateway: jwoTestGateway,
		}})
	})
}

func jwoTestEmit(t *testing.T, b *backend, op, eventUUID string) jsvalue.Value {
	t.Helper()
	var emission jsvalue.Value
	if err := jwoTestTx(b, func(j journalWrite) (err error) {
		emission, err = j.emitEntry(jwoTestEntry, op, eventUUID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return emission
}

func jwoTestJSON(t *testing.T, v jsvalue.Value) string {
	t.Helper()
	data, err := jsvalue.Stringify(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func jwoTestParse(t *testing.T, text string) jsvalue.Value {
	t.Helper()
	v, err := jsvalue.Parse([]byte(text))
	if err != nil {
		t.Fatal(err)
	}
	return v
}

// jwoTestCounts asserts the number of V1 events and V2 mutations queued.
func jwoTestCounts(t *testing.T, b *backend, events, mutations int) {
	t.Helper()
	var gotEvents, gotMutations int
	if err := b.db.QueryRow("SELECT (SELECT COUNT(*) FROM sync_outbox),(SELECT COUNT(*) FROM journal_edge_mutations)").
		Scan(&gotEvents, &gotMutations); err != nil {
		t.Fatal(err)
	}
	if gotEvents != events || gotMutations != mutations {
		t.Fatalf("queued = %d events, %d mutations; want %d, %d", gotEvents, gotMutations, events, mutations)
	}
}

type jwoTestMutation struct {
	workspace, operation, resource, payload, hash, status, recordedAt string
	base                                                              int
}

func jwoTestReadMutation(t *testing.T, b *backend, id string) jwoTestMutation {
	t.Helper()
	var m jwoTestMutation
	if err := b.db.QueryRow(`SELECT workspace_uuid,operation,resource_uuid,payload_json,payload_sha256,status,recorded_at,base_version
		FROM journal_edge_mutations WHERE mutation_uuid=?`, id).
		Scan(&m.workspace, &m.operation, &m.resource, &m.payload, &m.hash, &m.status, &m.recordedAt, &m.base); err != nil {
		t.Fatal(err)
	}
	return m
}

func jwoTestSHA(text string) string {
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:])
}

func jwoTestString(t *testing.T, v jsvalue.Value) string {
	t.Helper()
	text, err := v.CoerceString()
	if err != nil {
		t.Fatal(err)
	}
	return text
}

func TestJournalWriteOutboxEntryV1(t *testing.T) {
	b := jwoTestBackend(t)
	emission := jwoTestEmit(t, b, "JOURNAL_ENTRY_UPSERTED", "")
	jwoTestCounts(t, b, 1, 0)

	var id, kind, key, op, payload, at, gateway string
	var version int
	if err := b.db.QueryRow(`SELECT event_uuid,aggregate_type,aggregate_key,op,payload_json,sync_version,occurred_at,gateway_device_eui
		FROM sync_outbox`).Scan(&id, &kind, &key, &op, &payload, &version, &at, &gateway); err != nil {
		t.Fatal(err)
	}
	got := []any{kind, key, op, version, at, gateway}
	want := []any{"JOURNAL_ENTRY", jwoTestEntry, "JOURNAL_ENTRY_UPSERTED", 1, jwoTestTime, jwoTestGateway}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("row = %v, want %v", got, want)
	}
	if payload != jwoTestEntryJSON("1") {
		t.Fatalf("payload = %s\nwant %s", payload, jwoTestEntryJSON("1"))
	}
	if _, ok := canonicalJournalUUID(id); !ok || id != jwoTestString(t, emission.Get("event_uuid")) {
		t.Fatalf("event_uuid = %q", id)
	}
	if got := jwoTestJSON(t, emission.Get("aggregate")); got != payload {
		t.Fatalf("aggregate = %s", got)
	}
	if !jwoIs(emission.Get("replication_mode"), "v1") || emission.Get("mutation_uuid").Kind != jsvalue.Null ||
		!jwoIs(emission.Get("entry").Get("entry_uuid"), jwoTestEntry) {
		t.Fatalf("emission = %s", jwoTestJSON(t, emission))
	}
	if got := jwoTestJSON(t, jwReceipt(emission)); got != `{"outbox_event_uuid":"`+id+`"}` {
		t.Fatalf("receipt = %s", got)
	}
}

func TestJournalWriteOutboxEntryV2(t *testing.T) {
	envelope := func(operation, base, candidate, recordedAt, hash string) string {
		return `{"mutation_uuid":"` + jwoTestEvent + `","workspace_uuid":"` + jwoTestWorkspace + `","operation":"` + operation +
			`","resource":{"entry_uuid":"` + jwoTestEntry + `","base_version":` + base + `},"candidate":` + candidate +
			`,"origin":"edge-ui","recorded_at":"` + recordedAt + `","payload_sha256":"` + hash + `"}`
	}
	// The stored hash covers the canonical form of everything but itself.
	checkHash := func(t *testing.T, m jwoTestMutation) {
		t.Helper()
		parsed := jwoTestParse(t, m.payload)
		parsed.Fields = parsed.Fields[:len(parsed.Fields)-1]
		canonical, err := jsvalue.Canonical(parsed)
		if err != nil || m.hash != jwoTestSHA(string(canonical)) {
			t.Fatalf("hash = %s, canonical %s, %v", m.hash, canonical, err)
		}
	}

	t.Run("create", func(t *testing.T) {
		b := jwoTestBackend(t, jwoTestCloudPrimary)
		emission := jwoTestEmit(t, b, "JOURNAL_ENTRY_UPSERTED", jwoTestEvent)
		jwoTestCounts(t, b, 0, 1)
		m := jwoTestReadMutation(t, b, jwoTestEvent)
		hash := jwoTestSHA(jwoTestCreateCanonical)
		want := jwoTestMutation{
			workspace: jwoTestWorkspace, operation: "ENTRY_CREATE", resource: jwoTestEntry, hash: hash,
			status: "pending", recordedAt: jwoTestTime, base: 0,
			payload: envelope("ENTRY_CREATE", "0", `{"entry":`+jwoTestEntryJSON("2")+`}`, jwoTestTime, hash),
		}
		if m != want {
			t.Fatalf("mutation = %+v\nwant %+v", m, want)
		}
		if got := jwoTestJSON(t, emission.Get("aggregate")); got != jwoTestEntryJSON("1") {
			t.Fatalf("aggregate changed: %s", got)
		}
		wantReceipt := `{"outbox_event_uuid":null,"mutation_uuid":"` + jwoTestEvent + `"}`
		if got := jwoTestJSON(t, jwReceipt(emission)); got != wantReceipt {
			t.Fatalf("receipt = %s", got)
		}
	})

	t.Run("correct", func(t *testing.T) {
		b := jwoTestBackend(t, jwoTestCloudPrimary, `UPDATE journal_entries SET sync_version=2`)
		jwoTestEmit(t, b, "JOURNAL_ENTRY_UPSERTED", jwoTestEvent)
		m := jwoTestReadMutation(t, b, jwoTestEvent)
		if m.operation != "ENTRY_CORRECT" || m.base != 1 || m.resource != jwoTestEntry {
			t.Fatalf("mutation = %+v", m)
		}
		checkHash(t, m)
	})

	t.Run("void", func(t *testing.T) {
		const voidedAt = "2026-12-02T09:00:00.000Z"
		b := jwoTestBackend(t, jwoTestCloudPrimary, `UPDATE journal_entries SET status='voided',sync_version=3,
			voided_at='`+voidedAt+`',updated_at='`+voidedAt+`',voided_by_principal_uuid='`+jwoTestOwner+`',void_reason='synthetic void'`)
		jwoTestEmit(t, b, "JOURNAL_ENTRY_VOIDED", jwoTestEvent)
		jwoTestCounts(t, b, 0, 1)
		m := jwoTestReadMutation(t, b, jwoTestEvent)
		candidate := `{"status":"voided","voided_at":"` + voidedAt + `","voided_by_principal_uuid":"` + jwoTestOwner +
			`","void_reason":"synthetic void"}`
		if m.operation != "ENTRY_VOID" || m.base != 2 || m.recordedAt != voidedAt ||
			m.payload != envelope("ENTRY_VOID", "2", candidate, voidedAt, m.hash) {
			t.Fatalf("mutation = %+v", m)
		}
		checkHash(t, m)
	})
}

func TestJournalWriteOutboxAuthority(t *testing.T) {
	const barrier = "99999999-9999-4999-8999-999999999999"
	row := func(authority, state, barrier string) []string {
		return []string{jwoTestAuthority(jwoTestWorkspace, jwoTestGateway, authority, state, barrier)}
	}
	for _, tc := range []struct {
		name string
		rows []string
		v2   bool
	}{
		{"no row", nil, false},
		{"legacy without state", row("legacy", "", ""), false},
		{"cloud primary", row("cloud_primary", "", ""), true},
		{"prepare requested", row("legacy", "PREPARE_REQUESTED", ""), false},
		{"commands fenced", row("legacy", "COMMANDS_FENCED", ""), false},
		{"barrier recorded", row("legacy", "BARRIER_RECORDED", ""), true},
		{"legacy drained", row("legacy", "LEGACY_DRAINED", ""), true},
		{"reconciled", row("legacy", "RECONCILED", ""), true},
		{"activated", row("legacy", "ACTIVATED", ""), true},
		{"blocked before barrier", row("legacy", "BLOCKED", ""), false},
		{"blocked after barrier", row("legacy", "BLOCKED", barrier), true},
		{"aborted", row("legacy", "ABORTED", ""), false},
		{"another gateway", []string{jwoTestAuthority(jwoTestWorkspace, "0016C001F1000002", "cloud_primary", "", "")}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := jwoTestBackend(t, tc.rows...)
			emission := jwoTestEmit(t, b, "JOURNAL_ENTRY_UPSERTED", jwoTestEvent)
			if tc.v2 {
				jwoTestCounts(t, b, 0, 1)
			} else {
				jwoTestCounts(t, b, 1, 0)
			}
			if jwoIs(emission.Get("replication_mode"), "v2") != tc.v2 {
				t.Fatalf("emission = %s", jwoTestJSON(t, emission))
			}
		})
	}
	t.Run("ambiguous", func(t *testing.T) {
		b := jwoTestBackend(t, jwoTestCloudPrimary,
			jwoTestAuthority(jwoTestResource, jwoTestGateway, "legacy", "", ""))
		err := jwoTestTx(b, func(j journalWrite) error {
			_, err := j.emitEntry(jwoTestEntry, "JOURNAL_ENTRY_UPSERTED", "")
			return err
		})
		if err == nil || !strings.HasPrefix(err.Error(), "journal_authority_ambiguous") {
			t.Fatalf("error = %v", err)
		}
		jwoTestCounts(t, b, 0, 0)
	})
}

func TestJournalWriteOutboxResources(t *testing.T) {
	const plot = `{"contract_version":1,"plot_uuid":"` + jwoTestPlot + `","plot_code":"P1","name":"Synthetic",` +
		`"zone_uuid":null,"station_code":null,"crop_hint":null,"area_m2":12.5,"active":1,"sync_version":3,` +
		`"owner_user_uuid":"` + jwoTestOwner + `","gateway_device_eui":"` + jwoTestGateway + `","created_at":"` + jwoTestTime +
		`","updated_at":"` + jwoTestTime + `","deleted_at":null,"settings":{"plot_uuid":"` + jwoTestPlot +
		`","layout_code":"open_field","updated_at":"` + jwoTestTime + `","updated_by_principal_uuid":"` + jwoTestOwner +
		`","sync_version":3,"context_json":null}}`
	const code = "custom." + jwoTestResource
	const vocab = `{"contract_version":1,"code":"` + code + `","kind":"attribute","parent_code":null,"value_type":"number",` +
		`"quantity_kind":null,"basis":null,"default_unit_code":null,"labels_json":"{\"en\":\"Synthetic\"}","icon_key":null,` +
		`"constraints_json":null,"agrovoc_uri":null,"icasa_code":null,"adapt_code":null,"scope":"custom","owner_user_uuid":"` +
		jwoTestOwner + `","gateway_device_eui":"` + jwoTestGateway + `","custom_field_uuid":"` + jwoTestResource +
		`","active":1,"sort_order":0,"sync_version":2,"created_at":"` + jwoTestTime + `","deleted_at":null,"mappings":[` +
		`{"scheme_uri":"urn:synthetic","scheme_version":null,"mapping_role":"attribute","external_id":"x",` +
		`"external_parent_id":null,"mapping_relation":"exact","source_uri":null,"active":1}]}`
	const product = `{"contract_version":1,"product_uuid":"` + jwoTestResource + `","scope":"custom","owner_user_uuid":"` +
		jwoTestOwner + `","gateway_device_eui":"` + jwoTestGateway + `","name":"Synthetic","kind":"fertilizer",` +
		`"composition_json":null,"active":1,"sync_version":1,"created_at":"` + jwoTestTime + `","deleted_at":null}`

	emit := func(t *testing.T, b *backend, aggregate, kind, key, op string, version int64) (jsvalue.Value, error) {
		t.Helper()
		var emission jsvalue.Value
		parsed := jwoTestParse(t, aggregate)
		err := jwoTestTx(b, func(j journalWrite) (err error) {
			emission, err = j.emitResource(parsed, kind, key, version, jwoTestTime, op)
			return err
		})
		return emission, err
	}
	// queued emits a V2 resource and returns its row and expected payload.
	queued := func(t *testing.T, aggregate, kind, key string, version int64, operation, resource, candidate, origin string) jwoTestMutation {
		t.Helper()
		b := jwoTestBackend(t, jwoTestCloudPrimary)
		emission, err := emit(t, b, aggregate, kind, key, kind+"_UPSERTED", version)
		if err != nil {
			t.Fatal(err)
		}
		jwoTestCounts(t, b, 0, 1)
		if got := jwoTestJSON(t, emission.Get("aggregate")); got != aggregate || emission.Get("entry").Kind != jsvalue.Null {
			t.Fatalf("emission = %s", jwoTestJSON(t, emission))
		}
		id := jwoTestString(t, emission.Get("mutation_uuid"))
		m := jwoTestReadMutation(t, b, id)
		parsed := jwoTestParse(t, m.payload)
		parsed.Fields = parsed.Fields[:len(parsed.Fields)-1]
		canonical, err := jsvalue.Canonical(parsed)
		if err != nil || m.hash != jwoTestSHA(string(canonical)) {
			t.Fatalf("hash = %s, %v", m.hash, err)
		}
		want := `{"mutation_uuid":"` + id + `","workspace_uuid":"` + jwoTestWorkspace + `","operation":"` + operation +
			`","resource":` + resource + `,"candidate":` + candidate + `,"origin":"` + origin + `","recorded_at":"` +
			jwoTestTime + `","payload_sha256":"` + m.hash + `"}`
		if m.payload != want || m.operation != operation || m.recordedAt != jwoTestTime {
			t.Fatalf("payload = %s\nwant %s", m.payload, want)
		}
		return m
	}
	contract2 := func(aggregate string) string {
		return strings.Replace(aggregate, `"contract_version":1`, `"contract_version":2`, 1)
	}

	t.Run("v1 resource", func(t *testing.T) {
		b := jwoTestBackend(t)
		emission, err := emit(t, b, plot, "JOURNAL_PLOT", jwoTestPlot, "JOURNAL_PLOT_UPSERTED", 3)
		if err != nil {
			t.Fatal(err)
		}
		jwoTestCounts(t, b, 1, 0)
		var got, want []any
		var kind, key, op, payload, at, gateway string
		var version int
		if err := b.db.QueryRow(`SELECT aggregate_type,aggregate_key,op,payload_json,sync_version,occurred_at,gateway_device_eui
			FROM sync_outbox WHERE event_uuid=?`, jwoTestString(t, emission.Get("event_uuid"))).
			Scan(&kind, &key, &op, &payload, &version, &at, &gateway); err != nil {
			t.Fatal(err)
		}
		got = []any{kind, key, op, payload, version, at, gateway}
		want = []any{"JOURNAL_PLOT", jwoTestPlot, "JOURNAL_PLOT_UPSERTED", plot, 3, jwoTestTime, jwoTestGateway}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("row = %v, want %v", got, want)
		}
	})
	t.Run("v2 plot snapshot", func(t *testing.T) {
		// The settings row's own plot_uuid is not part of the V2 shape.
		snapshot := strings.Replace(contract2(plot), `"settings":{"plot_uuid":"`+jwoTestPlot+`",`, `"settings":{`, 1)
		m := queued(t, plot, "JOURNAL_PLOT", jwoTestPlot, 3, "PLOT_SNAPSHOT",
			`{"gateway_device_eui":"`+jwoTestGateway+`","plot_uuid":"`+jwoTestPlot+`","projection_version":3}`,
			`{"plot":`+snapshot+`}`, "edge-worker")
		if m.resource != jwoTestPlot || m.base != 2 {
			t.Fatalf("mutation = %+v", m)
		}
	})
	t.Run("v2 custom vocabulary", func(t *testing.T) {
		termed := strings.Replace(contract2(vocab), `{"scheme_uri"`, `{"term_code":"`+code+`","scheme_uri"`, 1)
		m := queued(t, vocab, "JOURNAL_VOCAB", jwoTestResource, 2, "CUSTOM_VOCAB_UPSERT",
			`{"custom_field_uuid":"`+jwoTestResource+`","base_version":1}`, `{"custom_vocab":`+termed+`}`, "edge-ui")
		if m.resource != jwoTestResource || m.base != 1 {
			t.Fatalf("mutation = %+v", m)
		}
	})
	t.Run("v2 product", func(t *testing.T) {
		m := queued(t, product, "JOURNAL_PRODUCT", jwoTestResource, 1, "PRODUCT_UPSERT",
			`{"product_uuid":"`+jwoTestResource+`","base_version":0}`, `{"product":`+contract2(product)+`}`, "edge-ui")
		if m.resource != jwoTestResource || m.base != 0 {
			t.Fatalf("mutation = %+v", m)
		}
	})
	t.Run("v2 plot group stays v1", func(t *testing.T) {
		b := jwoTestBackend(t, jwoTestCloudPrimary)
		emission, err := emit(t, b, `{"contract_version":1,"group_uuid":"`+jwoTestResource+`"}`,
			"JOURNAL_PLOT_GROUP", jwoTestResource, "JOURNAL_PLOT_GROUP_UPSERTED", 1)
		if err != nil || !jwoIs(emission.Get("replication_mode"), "v1") {
			t.Fatalf("emission = %v, %v", emission, err)
		}
		jwoTestCounts(t, b, 1, 0)
	})
	t.Run("v2 unsupported type", func(t *testing.T) {
		b := jwoTestBackend(t, jwoTestCloudPrimary)
		_, err := emit(t, b, `{}`, "JOURNAL_OTHER", jwoTestResource, "JOURNAL_OTHER_UPSERTED", 1)
		if err == nil || !strings.HasPrefix(err.Error(), "journal_v2_unsupported_resource") {
			t.Fatalf("error = %v", err)
		}
		jwoTestCounts(t, b, 0, 0)
	})
	t.Run("v2 invalid snapshot", func(t *testing.T) {
		b := jwoTestBackend(t, jwoTestCloudPrimary)
		missing := strings.Replace(plot, `"plot_code":"P1",`, ``, 1)
		if _, err := emit(t, b, missing, "JOURNAL_PLOT", jwoTestPlot, "JOURNAL_PLOT_UPSERTED", 3); err == nil {
			t.Fatal("an absent snapshot field was queued")
		}
		jwoTestCounts(t, b, 0, 0)
	})
}

func TestJournalWriteOutboxCycles(t *testing.T) {
	cycle := func(id string, version string) string {
		return `INSERT INTO journal_crop_cycles(cycle_uuid,crop_code,opened_by_entry_uuid,starts_on,gateway_device_eui,
			created_by_principal_uuid,sync_version,created_at,updated_at) VALUES('` + id + `','agroscope.crop.barley_spring','` +
			jwoTestEntry + `','2026-12-01','` + jwoTestGateway + `','` + jwoTestOwner + `',` + version + `,'` + jwoTestTime +
			`','` + jwoTestTime + `')`
	}
	fixture := []string{
		`INSERT INTO journal_plots(plot_uuid,plot_code,gateway_device_eui,owner_user_uuid) VALUES('` + jwoTestPlot + `','P1','` +
			jwoTestGateway + `','` + jwoTestOwner + `')`,
		cycle(jwoTestCycleA, "4"), cycle(jwoTestCycleB, "1"),
		`INSERT INTO journal_crop_cycle_plots(cycle_uuid,plot_uuid) VALUES('` + jwoTestCycleA + `','` + jwoTestPlot + `')`,
	}
	payload := func(id, version, plots string) string {
		return `{"contract_version":1,"cycle_uuid":"` + id + `","owner_user_uuid":"` + jwoTestOwner +
			`","crop_code":"agroscope.crop.barley_spring","variety":null,"group_uuid":null,"opened_by_entry_uuid":"` + jwoTestEntry +
			`","starts_on":"2026-12-01","gateway_device_eui":"` + jwoTestGateway + `","created_by_principal_uuid":"` + jwoTestOwner +
			`","sync_version":` + version + `,"created_at":"` + jwoTestTime + `","updated_at":"` + jwoTestTime +
			`","deleted_at":null,"plots":` + plots + `}`
	}
	emit := func(b *backend, ids ...string) error {
		return jwoTestTx(b, func(j journalWrite) error { return j.emitCycles(ids) })
	}

	t.Run("v1 projection", func(t *testing.T) {
		b := jwoTestBackend(t, fixture...)
		if err := emit(b, jwoTestCycleB, jwoTestCycleA, jwoTestCycleB); err != nil {
			t.Fatal(err)
		}
		jwoTestCounts(t, b, 2, 0)
		plots := `[{"cycle_uuid":"` + jwoTestCycleA + `","plot_uuid":"` + jwoTestPlot +
			`","ends_on":null,"closed_by_entry_uuid":null,"close_reason":null}]`
		for i, want := range []struct {
			id      string
			version int
			payload string
		}{
			{jwoTestCycleA, 4, payload(jwoTestCycleA, "4", plots)},
			{jwoTestCycleB, 1, payload(jwoTestCycleB, "1", "[]")},
		} {
			var kind, key, op, got string
			var version int
			if err := b.db.QueryRow(`SELECT aggregate_type,aggregate_key,op,payload_json,sync_version FROM sync_outbox
				ORDER BY rowid LIMIT 1 OFFSET ?`, i).Scan(&kind, &key, &op, &got, &version); err != nil {
				t.Fatal(err)
			}
			if kind != "JOURNAL_CROP_CYCLE" || op != "JOURNAL_CROP_CYCLE_UPSERTED" || key != want.id ||
				version != want.version || got != want.payload {
				t.Fatalf("row %d = %s %s %s %d %s", i, kind, key, op, version, got)
			}
		}
	})
	t.Run("v2 queues nothing", func(t *testing.T) {
		b := jwoTestBackend(t, append(fixture[:len(fixture):len(fixture)], jwoTestCloudPrimary)...)
		if err := emit(b, jwoTestCycleA); err != nil {
			t.Fatal(err)
		}
		jwoTestCounts(t, b, 0, 0)
	})
	t.Run("missing cycle rolls back", func(t *testing.T) {
		b := jwoTestBackend(t, fixture...)
		err := emit(b, jwoTestCycleA, jwoTestResource) // the existing cycle sorts first
		if err == nil || !strings.HasPrefix(err.Error(), "cycle_not_found") {
			t.Fatalf("error = %v", err)
		}
		jwoTestCounts(t, b, 0, 0)
	})
}

func TestJournalWriteOutboxRefusals(t *testing.T) {
	const onPlotLayout = `UPDATE journal_entries SET layout_code='open_field'`
	emit := func(b *backend, eventUUID string) error {
		return jwoTestTx(b, func(j journalWrite) error {
			_, err := j.emitEntry(jwoTestEntry, "JOURNAL_ENTRY_UPSERTED", eventUUID)
			return err
		})
	}

	t.Run("plot required", func(t *testing.T) {
		b := jwoTestBackend(t, jwoTestCloudPrimary, onPlotLayout)
		want := jwError(422, "plot_required", "plot_uuid is required for non-farm-wide final entries")
		if err := emit(b, ""); !reflect.DeepEqual(err, want) {
			t.Fatalf("error = %#v, want %#v", err, want)
		}
		jwoTestCounts(t, b, 0, 0)
	})
	t.Run("catalog 10 may be plotless", func(t *testing.T) {
		b := jwoTestBackend(t, jwoTestCloudPrimary, onPlotLayout, `UPDATE journal_entries SET catalog_version=10`)
		if err := emit(b, ""); err != nil {
			t.Fatal(err)
		}
		jwoTestCounts(t, b, 0, 1)
	})
	t.Run("v1 may be plotless", func(t *testing.T) {
		b := jwoTestBackend(t, onPlotLayout)
		if err := emit(b, ""); err != nil {
			t.Fatal(err)
		}
		jwoTestCounts(t, b, 1, 0)
	})
	t.Run("invalid candidate", func(t *testing.T) {
		b := jwoTestBackend(t, jwoTestCloudPrimary, `UPDATE journal_entries SET recorded_at='2026-12-01T08:00:00Z'`)
		if err := emit(b, ""); err == nil || !strings.HasPrefix(err.Error(), "TypeError: journal V2") {
			t.Fatalf("error = %v", err)
		}
		jwoTestCounts(t, b, 0, 0)
	})
	for _, tc := range []struct {
		name  string
		setup []string
	}{
		{"rollback v1", nil},
		{"rollback v2", []string{jwoTestCloudPrimary}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := jwoTestBackend(t, tc.setup...)
			later := errors.New("later step failed")
			err := jwoTestTx(b, func(j journalWrite) error {
				if _, err := j.emitEntry(jwoTestEntry, "JOURNAL_ENTRY_UPSERTED", ""); err != nil {
					return err
				}
				return later
			})
			if !errors.Is(err, later) {
				t.Fatalf("error = %v", err)
			}
			jwoTestCounts(t, b, 0, 0)
		})
	}
	t.Run("replay keeps one mutation", func(t *testing.T) {
		b := jwoTestBackend(t, jwoTestCloudPrimary)
		for range 2 {
			if err := emit(b, jwoTestEvent); err != nil {
				t.Fatal(err)
			}
		}
		jwoTestCounts(t, b, 0, 1)
	})
	t.Run("changed replay conflicts", func(t *testing.T) {
		b := jwoTestBackend(t, jwoTestCloudPrimary)
		if err := emit(b, jwoTestEvent); err != nil {
			t.Fatal(err)
		}
		before := jwoTestReadMutation(t, b, jwoTestEvent)
		b.historyExec(t, `UPDATE journal_entries SET note='changed'`)
		if err := emit(b, jwoTestEvent); err == nil || !strings.HasPrefix(err.Error(), "idempotency_conflict") {
			t.Fatalf("error = %v", err)
		}
		jwoTestCounts(t, b, 0, 1)
		if after := jwoTestReadMutation(t, b, jwoTestEvent); after != before {
			t.Fatalf("queued mutation changed: %+v", after)
		}
	})
	t.Run("duplicate v1 event", func(t *testing.T) {
		b := jwoTestBackend(t)
		if err := emit(b, jwoTestEvent); err != nil {
			t.Fatal(err)
		}
		if err := emit(b, jwoTestEvent); err == nil {
			t.Fatal("a duplicate event_uuid was queued")
		}
		jwoTestCounts(t, b, 1, 0)
	})
}
