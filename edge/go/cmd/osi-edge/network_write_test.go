package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"osi-edge/internal/auth"
	"osi-edge/internal/jsdate"
	"osi-edge/internal/jsvalue"
)

// The three network PUTs through the normal router over a disposable copy of
// the seed with synthetic rows only.

const (
	networkWriteSecret       = "synthetic-network-write"
	networkWriteGateway      = "0016C001F1000001"
	networkWriteOtherGateway = "0016C001F1000009"
	networkWriteInstallID    = "44444444-4444-4444-8444-444444444444"
	networkWriteResearcher   = "11111111-1111-4111-8111-111111111111"
	networkWriteViewer       = "22222222-2222-4222-8222-222222222222"
	networkWriteAdminHex     = "abcdef0123456789abcdef0123456789"

	networkWriteOwn        = "A840410000000001" // the researcher's zone
	networkWriteForeign    = "A840410000000002" // the viewer's zone
	networkWriteWeather    = "A840410000000003" // weather station, no zone
	networkWriteElsewhere  = "A840410000000004" // another gateway
	networkWriteUnassigned = "A840410000000005" // no stored gateway
)

type networkWriteTest struct {
	t  *testing.T
	b  *backend
	db *farmDB
}

func newNetworkWriteTest(t *testing.T, scoped string) *networkWriteTest {
	t.Helper()
	t.Setenv("OSI_SCOPED_ACCESS", scoped)
	t.Setenv("AUTH_TOKEN_SECRET", networkWriteSecret)
	db, err := openDB(copySeed(t, t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	f := &networkWriteTest{t: t, b: &backend{db: db}, db: db}
	f.exec(`INSERT INTO users(id,username,password_hash,created_at,role,user_uuid,disabled_at) VALUES
		(1,'alice','synthetic-unused','2020-01-01','researcher','` + networkWriteResearcher + `',NULL),
		(2,'viewer','synthetic-unused','2020-01-01','viewer','` + networkWriteViewer + `',NULL),
		(3,'gone','synthetic-unused','2020-01-01','researcher','33333333-3333-4333-8333-333333333333','2020-01-02'),
		(4,'admin','synthetic-unused','2020-01-01','admin','` + networkWriteAdminHex + `',NULL)`)
	f.exec(`INSERT INTO irrigation_zones(id,name,user_id,zone_uuid,gateway_device_eui) VALUES
		(1,'alice zone',1,'zone-alice','0016C001F1000001'),
		(2,'viewer zone',2,'zone-viewer','0016C001F1000001'),
		(3,'admin zone',4,'zone-admin','0016C001F1000001')`)
	for _, d := range []struct {
		eui, kind     string
		zone, gateway any
	}{
		{networkWriteOwn, "KIWI_SENSOR", 1, networkWriteGateway},
		{networkWriteForeign, "KIWI_SENSOR", 2, networkWriteGateway},
		{networkWriteWeather, "SENSECAP_S2120", nil, networkWriteGateway},
		{networkWriteElsewhere, "KIWI_SENSOR", 1, networkWriteOtherGateway},
		{networkWriteUnassigned, "KIWI_SENSOR", 1, nil},
	} {
		f.exec(`INSERT INTO devices(deveui,name,type_id,irrigation_zone_id,gateway_device_eui,created_at,updated_at)
			VALUES(?,'synthetic',?,?,?,'2020-01-01','2020-01-01')`, d.eui, d.kind, d.zone, d.gateway)
	}
	f.exec(`INSERT INTO installation_identity(singleton_id,installation_uuid,current_gateway_device_eui,created_at,updated_at)
		VALUES(1,?,?,'2020-01-01','2020-01-01')`, networkWriteInstallID, networkWriteGateway)
	return f
}

func (f *networkWriteTest) exec(query string, args ...any) {
	f.t.Helper()
	if _, err := f.db.ExecContext(context.Background(), query, args...); err != nil {
		f.t.Fatal(err)
	}
}

func (f *networkWriteTest) value(query string, args ...any) string {
	f.t.Helper()
	var got any
	if err := f.db.QueryRowContext(context.Background(), query, args...).Scan(&got); err != nil {
		f.t.Fatal(err)
	}
	return fmt.Sprint(got)
}

func (f *networkWriteTest) revisions() string {
	f.t.Helper()
	return f.value(`SELECT (SELECT count(*) FROM device_installation_location_revisions) +
		(SELECT count(*) FROM device_radio_configuration_revisions)`)
}

func (f *networkWriteTest) events(aggregate string) string {
	f.t.Helper()
	return f.value("SELECT count(*) FROM sync_outbox WHERE aggregate_type=?", aggregate)
}

// token signs for one of the fixture accounts; "" sends no header.
func (f *networkWriteTest) token(user string) string {
	f.t.Helper()
	if user == "" {
		return ""
	}
	if user == "forged" {
		return "Bearer e30.forged"
	}
	id := map[string]float64{"alice": 1, "viewer": 2, "gone": 3, "admin": 4}[user]
	token, err := auth.Issue(networkWriteSecret, jsvalue.Num(id), jsvalue.Str(user), jsvalue.Obj(), time.Now().UnixMilli())
	if err != nil {
		f.t.Fatal(err)
	}
	return "Bearer " + token
}

func (f *networkWriteTest) serve(method, path, authorization, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	if body != "" {
		r.Header.Set("Content-Type", "application/json")
	}
	if authorization != "" {
		r.Header.Set("Authorization", authorization)
	}
	w := httptest.NewRecorder()
	f.b.ServeHTTP(w, r)
	return w
}

// want makes one request and checks the status and, when given, a fragment of
// the body.
func (f *networkWriteTest) want(user, method, path, body string, status int, fragment string) string {
	f.t.Helper()
	w := f.serve(method, path, f.token(user), body)
	if w.Code != status || !strings.Contains(w.Body.String(), fragment) {
		f.t.Errorf("%s %s %s %s = %d %s, want %d containing %s",
			user, method, path, body, w.Code, w.Body.String(), status, fragment)
	}
	return w.Body.String()
}

func (f *networkWriteTest) object(body string) map[string]any {
	f.t.Helper()
	var got map[string]any
	if err := json.Unmarshal([]byte(body), &got); err != nil {
		f.t.Fatalf("%v: %s", err, body)
	}
	return got
}

func networkWritePath(eui, route string) string { return "/api/devices/" + eui + "/" + route }

func networkWriteRevisionID(n int) string {
	return fmt.Sprintf("%08d-5555-4555-8555-555555555555", n)
}

// networkWriteLocationBody builds a PUT body; extra is appended to the object.
func networkWriteLocationBody(revision, base int, latitude, extra string) string {
	previous := "null"
	if base != 0 {
		previous = `"` + networkWriteRevisionID(base) + `"`
	}
	return `{"revision_uuid":"` + networkWriteRevisionID(revision) + `","base_revision_uuid":` + previous +
		`,"latitude":` + latitude + `,"longitude":8,"effectiveFrom":"2020-05-01T10:00:00Z"` + extra + `}`
}

func TestNetworkWriteInstallationLocationLifecycle(t *testing.T) {
	f := newNetworkWriteTest(t, "1")
	path := networkWritePath(networkWriteOwn, "installation-location")

	created := f.object(f.want("alice", "PUT", path,
		networkWriteLocationBody(1, 0, "47.5", `,"altitudeM":400,"verticalReference":" MSL "`), 201, ""))
	for key, want := range map[string]any{
		"revisionUuid": networkWriteRevisionID(1), "deviceEui": networkWriteOwn,
		"installationUuid": networkWriteInstallID, "gatewayEui": networkWriteGateway,
		"baseRevisionUuid": nil, "actorUserUuid": networkWriteResearcher, "revisionNo": 1.0,
		"effectiveFrom": "2020-05-01T10:00:00.000Z", "latitude": 47.5, "longitude": 8.0,
		"altitudeM": 400.0, "verticalReference": "MSL", "accuracyM": nil, "antennaHeightAglM": nil,
		"coordinateSource": "manual", "supersedesRevisionUuid": nil,
	} {
		if got := created[key]; got != want {
			t.Errorf("created %s = %v, want %v", key, got, want)
		}
	}
	if created["recordedAt"] != created["now"] {
		t.Errorf("recordedAt %v is not the write time %v", created["recordedAt"], created["now"])
	}
	stored := f.value(`SELECT latitude||'|'||revision_no||'|'||sync_version||'|'||actor_user_uuid||'|'||source_gateway_device_eui
		FROM device_installation_location_revisions`)
	if want := "47.5|1|1|" + networkWriteResearcher + "|" + networkWriteGateway; stored != want {
		t.Errorf("stored row = %s, want %s", stored, want)
	}
	event := f.object(f.value("SELECT payload_json FROM sync_outbox WHERE op='DEVICE_INSTALLATION_LOCATION_REVISED'"))
	if event["revision_uuid"] != networkWriteRevisionID(1) || event["latitude"] != 47.5 || event["sync_version"] != 1.0 {
		t.Errorf("outbox payload = %v", event)
	}
	read := f.object(f.want("alice", "GET", path, "", 200, ""))
	if read["revisionUuid"] != networkWriteRevisionID(1) || read["latitude"] != 47.5 || read["vertical_reference"] != "MSL" {
		t.Errorf("readback = %v", read)
	}

	// An exact replay without recordedAt keeps the stored one and adds nothing.
	replay := f.object(f.want("alice", "PUT", path,
		networkWriteLocationBody(1, 0, "47.5", `,"altitudeM":400,"verticalReference":"MSL"`), 200, `"replayed":true`))
	if replay["recorded_at"] != created["recordedAt"] || replay["revisionNo"] != 1.0 {
		t.Errorf("replay = %v", replay)
	}
	f.want("alice", "PUT", path, networkWriteLocationBody(1, 0, "48", ""), 409, "revision UUID payload mismatch")
	f.want("alice", "PUT", path, networkWriteLocationBody(2, 0, "48", ""), 409, "stale base revision")
	f.want("alice", "PUT", path, networkWriteLocationBody(2, 9, "48", ""), 409, "stale base revision")
	if f.revisions() != "1" || f.events("DEVICE_INSTALLATION_LOCATION") != "1" {
		t.Fatalf("after replay and conflicts: %s revisions, %s events", f.revisions(), f.events("DEVICE_INSTALLATION_LOCATION"))
	}

	// A correction keeps the effective time; the nested values form is accepted.
	supersedes := `,"supersedesRevisionUuid":"` + networkWriteRevisionID(1) + `"`
	nested := `{"revisionUuid":"` + networkWriteRevisionID(2) + `","baseRevisionUuid":"` + networkWriteRevisionID(1) +
		`","values":{"latitude":48,"longitude":8,"effectiveFrom":"2020-06-01T00:00:00Z"` + supersedes + `}}`
	f.want("alice", "PUT", path, nested, 400, "correction must retain effective time")
	f.want("alice", "PUT", path,
		strings.Replace(nested, "2020-06-01T00:00:00Z", "2020-05-01T10:00:00Z", 1), 201, `"revisionNo":2`)
	if got := f.object(f.want("alice", "GET", path, "", 200, "")); got["latitude"] != 48.0 {
		t.Errorf("current after correction = %v", got)
	}
	var history []map[string]any
	if err := json.Unmarshal([]byte(f.want("alice", "GET", path+"/revisions", "", 200, "")), &history); err != nil || len(history) != 2 {
		t.Fatalf("history = %v, %v", history, err)
	}
	if f.events("DEVICE_INSTALLATION_LOCATION") != "2" {
		t.Errorf("events = %s", f.events("DEVICE_INSTALLATION_LOCATION"))
	}

	// A first revision cannot name a base; numbers stay unique per device
	// across installations.
	f.exec("UPDATE installation_identity SET installation_uuid='99999999-9999-4999-8999-999999999999'")
	f.want("alice", "PUT", path, networkWriteLocationBody(3, 2, "49", ""), 409, "base revision does not exist")
	f.want("alice", "PUT", path, networkWriteLocationBody(3, 0, "49",
		`,"supersedesRevisionUuid":"`+networkWriteRevisionID(2)+`"`), 409, "superseded revision belongs to another device or installation")
	f.want("alice", "PUT", path, networkWriteLocationBody(3, 0, "49", ""), 201, `"revisionNo":3`)
}

func TestNetworkWriteRadioConfigurationLifecycle(t *testing.T) {
	f := newNetworkWriteTest(t, "1")
	path := networkWritePath(networkWriteOwn, "radio-configuration")
	body := `{"revision_uuid":"` + networkWriteRevisionID(1) + `","effectiveFrom":"2020-05-01T10:00:00Z",` +
		`"txPowerDbm":14,"antennaGainDbi":"2.5","feederLossDb":0}`
	f.want("alice", "PUT", path, body, 201, `"configurationSource":"unknown"`)
	read := f.object(f.want("alice", "GET", path, "", 200, ""))
	if read["revisionUuid"] != networkWriteRevisionID(1) || read["tx_power_dbm"] != 14.0 || read["antenna_gain_dbi"] != 2.5 {
		t.Errorf("readback = %v", read)
	}
	f.want("alice", "PUT", path, body, 200, `"replayed":true`)
	f.want("alice", "PUT", path, strings.Replace(body, `:14`, `:16`, 1), 409, "revision UUID payload mismatch")
	f.want("alice", "PUT", path, strings.Replace(body, networkWriteRevisionID(1), networkWriteRevisionID(2), 1),
		409, "stale base revision")
	if f.events("DEVICE_RADIO_CONFIGURATION") != "1" ||
		f.value("SELECT count(*) FROM sync_outbox WHERE op='DEVICE_RADIO_CONFIGURATION_REVISED'") != "1" {
		t.Errorf("radio events = %s", f.events("DEVICE_RADIO_CONFIGURATION"))
	}
}

func TestNetworkWriteScopedAuthorization(t *testing.T) {
	f := newNetworkWriteTest(t, "1")
	body := networkWriteLocationBody(1, 0, "47", "")
	own := networkWritePath(networkWriteOwn, "installation-location")
	gateway := "/api/gateway/location"
	position := `{"latitude":46.5,"longitude":6.5}`

	for _, path := range []string{own, networkWritePath(networkWriteOwn, "radio-configuration"), gateway} {
		f.want("", "PUT", path, body, 401, `{"error":"Unauthorized"}`)
		f.want("forged", "PUT", path, body, 401, `{"error":"Invalid token"}`)
		// The sign-in gate refuses a disabled account before the route.
		f.want("gone", "PUT", path, body, 401, `{"message":"Unauthorized"}`)
	}
	for _, c := range []struct {
		user, path string
		status     int
		body       string
	}{
		{"viewer", own, 403, `{"error":"forbidden"}`},
		{"viewer", networkWritePath(networkWriteForeign, "installation-location"), 403, `{"error":"insufficient role"}`},
		{"viewer", networkWritePath(networkWriteWeather, "radio-configuration"), 403, `{"error":"insufficient role"}`},
		{"alice", networkWritePath(networkWriteForeign, "installation-location"), 403, `{"error":"forbidden"}`},
		{"alice", networkWritePath(networkWriteForeign, "radio-configuration"), 403, `{"error":"forbidden"}`},
		// An admin role alone grants no zone.
		{"admin", own, 403, `{"error":"forbidden"}`},
		{"alice", networkWritePath(networkWriteElsewhere, "installation-location"), 403, `{"error":"device belongs to another gateway"}`},
		{"alice", networkWritePath("A8404100000000FF", "installation-location"), 404, `{"error":"device not found"}`},
		{"alice", networkWritePath("nothex", "installation-location"), 400, `{"error":"invalid device EUI"}`},
		{"alice", "/api/Devices/" + networkWriteOwn + "/installation-location", 404, `{"error":"network API route not found"}`},
		{"alice", own + "/", 404, `{"error":"network API route not found"}`},
		{"admin", gateway + "/", 404, `{"error":"network API route not found"}`},
		{"alice", gateway, 403, `{"error":"insufficient role"}`},
		{"viewer", gateway, 403, `{"error":"insufficient role"}`},
	} {
		request := body
		if strings.HasPrefix(c.path, gateway) {
			request = position
		}
		f.want(c.user, "PUT", c.path, request, c.status, c.body)
	}
	if f.revisions() != "0" || f.value("SELECT count(*) FROM gateway_locations") != "0" {
		t.Fatalf("a refusal wrote: %s revisions", f.revisions())
	}

	// A weather station needs no zone; a fresh grant opens a zone and its
	// revocation closes it on the next request.
	f.want("alice", "PUT", networkWritePath(networkWriteWeather, "installation-location"), body, 201, "")
	foreign := networkWritePath(networkWriteForeign, "installation-location")
	f.exec(`INSERT INTO user_zone_assignments(assignment_uuid,user_uuid,zone_uuid,created_at)
		VALUES('grant-1',?,'zone-viewer','2020-01-01')`, networkWriteResearcher)
	f.want("alice", "PUT", foreign, networkWriteLocationBody(2, 0, "47", ""), 201, "")
	f.exec("UPDATE user_zone_assignments SET deleted_at='2020-01-02'")
	f.want("alice", "PUT", foreign, networkWriteLocationBody(3, 2, "47", ""), 403, `{"error":"forbidden"}`)
	// A device without a stored gateway takes the current one.
	f.want("alice", "PUT", networkWritePath(networkWriteUnassigned, "installation-location"),
		networkWriteLocationBody(4, 0, "47", ""), 201, `"gatewayEui":"`+networkWriteGateway+`"`)

	f.exec("UPDATE installation_identity SET recovery_state='RESTORING', recovery_operation_uuid='synthetic'")
	f.want("alice", "PUT", own, body, 503, `{"error":"active installation unavailable"}`)
	f.want("admin", "PUT", gateway, position, 503, `{"error":"active installation unavailable"}`)
}

func TestNetworkWriteLegacyAuthorization(t *testing.T) {
	f := newNetworkWriteTest(t, "0")
	// Outside scoped mode every enabled account writes as admin, with no zone rule.
	f.want("viewer", "PUT", networkWritePath(networkWriteOwn, "installation-location"),
		networkWriteLocationBody(1, 0, "47", ""), 201, `"actorUserUuid":"`+networkWriteViewer+`"`)
	f.want("admin", "PUT", networkWritePath(networkWriteForeign, "installation-location"),
		networkWriteLocationBody(2, 0, "47", ""), 201, `"actorUserUuid":"`+networkWriteAdminHex+`"`)
	f.want("alice", "PUT", "/api/gateway/location", `{"latitude":46.5,"longitude":6.5}`, 200, `"source":"static"`)
	f.want("alice", "PUT", networkWritePath(networkWriteElsewhere, "installation-location"),
		networkWriteLocationBody(3, 0, "47", ""), 403, "device belongs to another gateway")
	f.want("gone", "PUT", networkWritePath(networkWriteOwn, "installation-location"),
		networkWriteLocationBody(4, 1, "47", ""), 401, "Unauthorized")
}

func TestNetworkWriteRevisionValidation(t *testing.T) {
	f := newNetworkWriteTest(t, "1")
	location := networkWritePath(networkWriteOwn, "installation-location")
	radio := networkWritePath(networkWriteOwn, "radio-configuration")
	id := `"revision_uuid":"` + networkWriteRevisionID(1) + `"`
	timed := `{` + id + `,"effectiveFrom":"2020-05-01T10:00:00Z"`
	placed := timed + `,"latitude":47,"longitude":8`
	const uuidRevision = "revisionUuid must be a canonical UUID v4"

	for _, c := range []struct{ path, body, want string }{
		{location, `{}`, uuidRevision},
		{location, `[]`, uuidRevision},
		{location, `{"revision_uuid":"1234"}`, uuidRevision},
		{location, `{` + id + `}`, "effectiveFrom must be an ISO timestamp"},
		{location, `{` + id + `,"effectiveFrom":"soon"}`, "effectiveFrom must be an ISO timestamp"},
		{location, `{` + id + `,"values":"text"}`, "effectiveFrom must be an ISO timestamp"},
		{location, placed + `,"recordedAt":"soon"}`, "recordedAt must be an ISO timestamp"},
		{location, placed + `,"base_revision_uuid":"x"}`, "baseRevisionUuid must be a canonical UUID v4"},
		// `undefined || 0` is 0, which is not blank.
		{location, placed + `,"baseRevisionUuid":0}`, "baseRevisionUuid must be a canonical UUID v4"},
		{location, timed + `,"longitude":8}`, "latitude and longitude are required"},
		{location, timed + `,"latitude":91,"longitude":8}`, "latitude is invalid"},
		{location, timed + `,"latitude":true,"longitude":8}`, "latitude is invalid"},
		{location, timed + `,"latitude":" ","longitude":8}`, "latitude is invalid"},
		{location, timed + `,"latitude":47,"longitude":-181}`, "longitude is invalid"},
		{location, timed + `,"latitude":{"valueOf":1,"toString":1},"longitude":8}`, "Cannot convert object to primitive value"},
		{location, placed + `,"altitudeM":"high"}`, "altitudeM is invalid"},
		{location, placed + `,"accuracyM":-1}`, "accuracyM is invalid"},
		{location, placed + `,"antennaHeightAglM":-1}`, "antennaHeightAglM is invalid"},
		{radio, timed + `,"txPowerDbm":"loud"}`, "txPowerDbm is invalid"},
		{radio, timed + `,"antennaGainDbi":13.5}`, "antennaGainDbi is invalid"},
		{radio, timed + `,"feederLossDb":-0.1}`, "feederLossDb is invalid"},
	} {
		f.want("alice", "PUT", c.path, c.body, 400, `{"error":"`+c.want+`"}`)
	}
	// The reference matches "supersed" even in the invalid field's name.
	f.want("alice", "PUT", location, placed+`,"supersedesRevisionUuid":"x"}`,
		409, `{"error":"supersedesRevisionUuid must be a canonical UUID v4"}`)
	// A base revision on an empty history, and a self-superseding one.
	f.want("alice", "PUT", location, placed+`,"base_revision_uuid":"`+networkWriteRevisionID(2)+`"}`,
		409, "base revision does not exist")
	f.want("alice", "PUT", location, placed+`,"supersedesRevisionUuid":"`+networkWriteRevisionID(1)+`"}`,
		409, "revision cannot supersede itself")
	if f.revisions() != "0" || f.events("DEVICE_INSTALLATION_LOCATION") != "0" {
		t.Fatalf("a rejected body wrote: %s revisions", f.revisions())
	}
}

func TestNetworkWriteRevisionCoercion(t *testing.T) {
	f := newNetworkWriteTest(t, "1")
	upper := "ABCDEF01-2345-4678-9ABC-DEF012345678"
	got := f.object(f.want("alice", "PUT", networkWritePath(strings.ToLower(networkWriteOwn), "installation-location"),
		`{"revision_uuid":[" `+upper+` "],"base_revision_uuid":"","effectiveFrom":"2020-05-01T10:00:00+02:00",`+
			`"latitude":" 47.5 ","longitude":[],"accuracyM":"0x10","altitudeM":null,"coordinateSource":"  ","values":0}`,
		201, ""))
	for key, want := range map[string]any{
		"revisionUuid": "abcdef01-2345-4678-9abc-def012345678", "deviceEui": networkWriteOwn,
		"baseRevisionUuid": nil, "effectiveFrom": "2020-05-01T08:00:00.000Z", "latitude": 47.5,
		"longitude": 0.0, "accuracyM": 16.0, "altitudeM": nil, "coordinateSource": "manual",
	} {
		if got[key] != want {
			t.Errorf("%s = %v, want %v", key, got[key], want)
		}
	}
}

func TestNetworkWriteConcurrentBaseRevision(t *testing.T) {
	f := newNetworkWriteTest(t, "1")
	token := f.token("alice")
	path := networkWritePath(networkWriteOwn, "installation-location")
	results := make(chan int)
	for _, revision := range []int{1, 2} {
		go func() {
			results <- f.serve("PUT", path, token, networkWriteLocationBody(revision, 0, "47", "")).Code
		}()
	}
	codes := []int{<-results, <-results}
	slices.Sort(codes)
	if !slices.Equal(codes, []int{http.StatusCreated, http.StatusConflict}) || f.revisions() != "1" {
		t.Fatalf("codes = %v, revisions = %s", codes, f.revisions())
	}
}

func TestNetworkWriteGatewayLocation(t *testing.T) {
	f := newNetworkWriteTest(t, "1")
	const path = "/api/gateway/location"
	for _, c := range []struct{ body, want string }{
		{`{}`, "invalid coordinate"},
		{`[]`, "invalid coordinate"},
		{`{"latitude":200,"longitude":6.5}`, "invalid coordinate"},
		{`{"latitude":46.5,"longitude":"east"}`, "invalid coordinate"},
		{`{"latitude":46.5,"longitude":6.5,"altitude_m":"abc"}`, "invalid altitude"},
		{`{"latitude":46.5,"longitude":6.5,"accuracy_m":-5}`, "invalid accuracy"},
	} {
		f.want("admin", "PUT", path, c.body, 400, `{"error":"`+c.want+`"}`)
	}
	f.want("admin", "PUT", path, `{"latitude":{"valueOf":1,"toString":1},"longitude":6.5}`,
		500, `{"error":"Cannot convert object to primitive value"}`)
	if f.value("SELECT count(*) FROM gateway_locations") != "0" {
		t.Fatal("a rejected position was stored")
	}

	f.exec("INSERT INTO sync_link_state(peer_node,linked,gateway_device_eui,updated_at) VALUES('cloud',1,?,'2020-01-01')",
		networkWriteGateway)
	f.want("admin", "PUT", path, `{"latitude":46.5,"longitude":6.5,"altitude_m":400,"accuracy_m":5}`, 200,
		`{"gateway_device_eui":"`+networkWriteGateway+`","latitude":46.5,"longitude":6.5,"source":"static"}`)
	f.want("admin", "PUT", path, `{"latitude":46.6,"longitude":"6.6","altitude_m":null}`, 200, `"longitude":6.6`)
	row := f.value(`SELECT latitude||'|'||longitude||'|'||altitude_m||'|'||accuracy_m||'|'||status||'|'||source||'|'||sync_version
		FROM gateway_locations`)
	if row != "46.6|6.6|400.0|5.0|static|static|2" {
		t.Errorf("stored = %s", row)
	}
	if f.events("GATEWAY_LOCATION") != "2" {
		t.Errorf("events = %s", f.events("GATEWAY_LOCATION"))
	}
	read := f.object(f.want("admin", "GET", "/api/gateways/"+networkWriteGateway+"/location", "", 200, ""))
	if read["latitude"] != 46.6 || read["altitude_m"] != 400.0 || read["source"] != "static" || read["sync_version"] != 2.0 {
		t.Errorf("readback = %v", read)
	}

	// A current gpsd fix keeps precedence; a stale or future one does not.
	stamp := func(offset time.Duration) string { return jsdate.ISOString(time.Now().Add(offset)) }
	for _, c := range []struct {
		lastFix, lastGood any
		status            int
	}{
		{nil, stamp(-10 * time.Second), 409},
		{stamp(-10 * time.Second), nil, 409},
		{stamp(-10 * time.Second), stamp(-400 * time.Second), 200},
		{nil, stamp(time.Hour), 200},
		{nil, nil, 200},
	} {
		f.exec("UPDATE gateway_locations SET source='gpsd', latitude=47, last_fix_at=?, last_good_fix_at=?",
			c.lastFix, c.lastGood)
		f.want("admin", "PUT", path, `{"latitude":46.5,"longitude":6.5}`, c.status, "")
		want := "47.0|gpsd"
		if c.status == 200 {
			want = "46.5|static"
		}
		if got := f.value("SELECT latitude||'|'||source FROM gateway_locations"); got != want {
			t.Errorf("gpsd case %v/%v stored %s, want %s", c.lastFix, c.lastGood, got, want)
		}
	}
	// Number(null) is 0.
	f.want("admin", "PUT", path, `{"latitude":null,"longitude":null}`, 200, `"latitude":0,"longitude":0`)
}

func TestNetworkWriteRollback(t *testing.T) {
	f := newNetworkWriteTest(t, "1")
	path := networkWritePath(networkWriteOwn, "installation-location")
	body := networkWriteLocationBody(1, 0, "47", "")

	// The outbox trigger is part of the write: its failure stores nothing.
	f.exec(`CREATE TRIGGER network_write_outbox BEFORE INSERT ON sync_outbox
		BEGIN SELECT RAISE(ABORT,'synthetic outbox failure'); END`)
	f.want("alice", "PUT", path, body, 400, "synthetic outbox failure")
	f.exec("INSERT INTO sync_link_state(peer_node,linked,gateway_device_eui,updated_at) VALUES('cloud',1,?,'2020-01-01')",
		networkWriteGateway)
	f.want("admin", "PUT", "/api/gateway/location", `{"latitude":46.5,"longitude":6.5}`, 500, "synthetic outbox failure")
	f.exec("DROP TRIGGER network_write_outbox")
	f.exec("DELETE FROM sync_link_state")

	// A deferred constraint fails the COMMIT after the revision and its event
	// were both written; both roll back and the connection stays usable.
	f.exec("CREATE TABLE network_write_parent(id INTEGER PRIMARY KEY)")
	f.exec("CREATE TABLE network_write_child(id INTEGER REFERENCES network_write_parent(id) DEFERRABLE INITIALLY DEFERRED)")
	f.exec(`CREATE TRIGGER network_write_commit AFTER INSERT ON device_installation_location_revisions
		BEGIN INSERT INTO network_write_child VALUES(1); END`)
	f.want("alice", "PUT", path, body, 400, "FOREIGN KEY constraint failed")
	if f.revisions() != "0" || f.events("DEVICE_INSTALLATION_LOCATION") != "0" ||
		f.value("SELECT count(*) FROM network_write_child") != "0" ||
		f.value("SELECT count(*) FROM gateway_locations") != "0" {
		t.Fatalf("rollback left %s revisions, %s events", f.revisions(), f.events("DEVICE_INSTALLATION_LOCATION"))
	}
	f.exec("DROP TRIGGER network_write_commit")
	f.want("alice", "PUT", path, body, 201, `"revisionNo":1`)
}
