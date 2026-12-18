package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io/fs"
	"net/http"
	"os"
	"reflect"
	"regexp"
	"slices"
	"testing"
	"time"

	"osi-edge/internal/jsdate"
)

// GET /api/history/{zones/:zoneId,gateways/:gatewayEui}/cards over a copy of
// the seed database with synthetic rows. Expected bodies follow the History
// API Router at 86d3e16c by reading; no Node-RED recording backs them.

const historyCardsGateway = "0016C001F1000001"

// historyCardsSeed: two owners share one gateway. Zone 1 holds one device of
// the second owner, zone 2 has no season and zone 3 is deleted.
const historyCardsSeed = `INSERT INTO users(id,username,password_hash,created_at,role,user_uuid,disabled_at) VALUES
(1,'farmer','synthetic-unused','2026-01-01','researcher','uuid-farmer',NULL),
(2,'second','synthetic-unused','2026-01-01','researcher','uuid-second',NULL),
(3,'boss','synthetic-unused','2026-01-01','admin','uuid-boss',NULL),
(4,'gone','synthetic-unused','2026-01-01','admin','uuid-gone','2026-02-01');
INSERT INTO irrigation_zones(id,name,user_id,zone_uuid,gateway_device_eui,deleted_at) VALUES
(1,'One',1,'zone-one','0016C001F1000001',NULL),
(2,'Two',2,'zone-two','0016C001F1000001',NULL),
(3,'Gone',1,'zone-gone','0016C001F1000001','2026-02-01');
INSERT INTO zone_seasons(zone_id,name,starts_on,ends_on,is_active) VALUES (1,'Season','2026-01-01','2026-12-31',1);
INSERT INTO devices(deveui,name,type_id,user_id,irrigation_zone_id,gateway_device_eui,temp_enabled,dendro_enabled,created_at,updated_at,deleted_at) VALUES
('A840410000000001','Row A','KIWI_SENSOR',1,1,'0016C001F1000001',0,0,'2026-01-01','2026-01-01',NULL),
('A840410000000002','A840410000000002','DRAGINO_LSN50',1,1,'0016C001F1000001',1,1,'2026-01-01','2026-01-01',NULL),
('A840410000000003','Valve','STREGA_VALVE',1,1,'0016C001F1000001',0,0,'2026-01-01','2026-01-01',NULL),
('A840410000000004','Neighbour','KIWI_SENSOR',2,1,'0016C001F1000001',0,0,'2026-01-01','2026-01-01',NULL),
('A840410000000005','Removed','KIWI_SENSOR',1,1,'0016C001F1000001',0,0,'2026-01-01','2026-01-01','2026-02-01');
INSERT INTO device_data(deveui,recorded_at,swt_1,swt_2,ambient_temperature,dendro_ratio,bat_v) VALUES
('A840410000000001','2026-06-01T10:00:00.000Z',5,5,20,NULL,3.5),
('A840410000000001','2026-06-02T10:00:00.000Z',30,40,36,NULL,3.6),
('A840410000000002','2026-06-03T00:00:00.000Z',100,100,18,0.4,3.1),
('A840410000000004','2026-06-10T00:00:00.000Z',200,200,40,NULL,2.9),
('A840410000000005','2026-06-11T00:00:00.000Z',200,200,40,NULL,2.8);
INSERT INTO irrigation_events(user_id,irrigation_zone_id,action,created_at) VALUES
(1,1,'irrigate','2026-06-01T00:00:00.000Z'),
(1,1,'irrigate','2026-06-05T00:00:00.000Z'),
(1,1,'skip','2026-06-04T00:00:00.000Z');
INSERT INTO gateway_locations(gateway_device_eui,updated_at) VALUES ('0016C001F1000001','2026-06-04T00:00:00.000Z');
INSERT INTO history_card_preferences(user_id,scope_type,zone_id,card_id,pinned,manual_order,open_count,last_opened_at) VALUES
(1,'zone',1,'zone-one:soil:root-zone',1,2,5,'2026-06-01T00:00:00.000Z'),
(1,'zone',1,'zone-one:environment:microclimate',0,NULL,1,'2026-06-02T00:00:00.000Z'),
(2,'zone',1,'zone-one:soil:root-zone',0,9,99,'2026-06-09T00:00:00.000Z');`

// newHistoryCardsBackend also returns the database path, for the write proof.
func newHistoryCardsBackend(t *testing.T, scoped string, statements ...string) (*backend, string) {
	t.Helper()
	t.Setenv("AUTH_TOKEN_SECRET", historyTestSecret)
	t.Setenv("JWT_SECRET", "")
	t.Setenv("OSI_SCOPED_ACCESS", scoped)
	path := copySeed(t, t.TempDir())
	db, err := openDB(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	b := &backend{db: db}
	historyRun(t, b, historyCardsSeed)
	historyRun(t, b, statements...)
	return b, path
}

var historyCardsGeneratedAt = regexp.MustCompile(`"generatedAt":"\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d\.\d{3}Z"`)

// historyCardsBody asserts a 200 with the router's headers and returns the body with generatedAt fixed.
func historyCardsBody(t *testing.T, b *backend, target string, userID float64, username string) string {
	t.Helper()
	w := historyRequest(b, http.MethodGet, target, historySessionToken(t, userID, username))
	if w.Code != 200 || !reflect.DeepEqual(w.Header(), historyContractHeaders) {
		t.Fatalf("%s as %s: %d %s %v", target, username, w.Code, w.Body.String(), w.Header())
	}
	body := w.Body.String()
	if !historyCardsGeneratedAt.MatchString(body) {
		t.Fatalf("%s: generatedAt is not toISOString(): %s", target, body)
	}
	return historyCardsGeneratedAt.ReplaceAllString(body, `"generatedAt":"T"`)
}

type historyCardView struct {
	CardID            string
	SupportedRanges   []string
	SourceDeviceCount int
	SourceLabels      []string
	SourceDevices     []map[string]any
	Metadata          struct {
		LastSeenAt        *string
		CalibrationStatus *string
	}
	Ordering struct {
		Pinned        bool
		Score         float64
		RecentRank    *int
		CriticalAlert bool
	}
}

// historyCardsByID decodes a response's cards, keyed by card id, and their
// order.
func historyCardsByID(t *testing.T, body string) (map[string]historyCardView, []string) {
	t.Helper()
	var response struct{ Cards []historyCardView }
	if err := json.Unmarshal([]byte(body), &response); err != nil {
		t.Fatalf("%v in %s", err, body)
	}
	cards := map[string]historyCardView{}
	var ids []string
	for _, card := range response.Cards {
		cards[card.CardID] = card
		ids = append(ids, card.CardID)
	}
	return cards, ids
}

const (
	historyCardsSoil        = "zone-one:soil:root-zone"
	historyCardsDendro      = "zone-one:dendro:dendro-src-b159117a9c08"
	historyCardsEnvironment = "zone-one:environment:microclimate"
	historyCardsIrrigation  = "zone-one:irrigation:zone-valves"
	historyCardsHub         = historyCardsGateway + ":gateway:hub"
)

// historyCardsAvailable is every summary's availability object.
const historyCardsAvailable = `"availability":{"available":true,"reasons":[]}`

func TestHistoryCardsZoneSummaries(t *testing.T) {
	b, _ := newHistoryCardsBackend(t, "0")
	const unknownTail = `"signal":{"status":"unknown"},"coveragePct":null,"coverageConfidence":"unknown","syncState":"local","calibrationStatus":null},` + historyCardsAvailable
	want := `{"zoneId":1,"zoneUuid":"zone-one","generatedAt":"T","cards":[` +
		`{"cardId":"zone-one:soil:root-zone","cardType":"soil","scope":"zone","title":"Soil Moisture","subtitle":"Root-zone tension","defaultView":"soil-profile","views":["soil-profile","line-chart","calendar","irrigation-response"],"supportedRanges":["12h","24h","7d","30d","season"],"defaultRange":"24h","sourceDeviceCount":1,"sourceLabel":"Row A","sourceLabels":["Row A"],"sourceDevices":[{"name":"Row A","typeId":"KIWI_SENSOR","role":"soil","sourceKey":"soil-src-d1506631a773"}],"metadata":{"lastSeenAt":"2026-06-02T10:00:00.000Z","battery":{"status":"ok","latest":3.6,"unit":"V"},` + unknownTail +
		`,"ordering":{"pinned":true,"score":5,"recentRank":2,"manualOrder":2,"criticalAlert":false}},` +
		`{"cardId":"zone-one:dendro:dendro-src-b159117a9c08","cardType":"dendro","scope":"zone","title":"Dendro - Growth Timeline","subtitle":"Stem movement and recovery","defaultView":"growth-timeline","views":["growth-timeline","line-chart","stress-events","calendar"],"supportedRanges":["12h","24h","7d","30d","season"],"defaultRange":"7d","sourceDeviceCount":1,"sourceLabel":"Dragino Lsn50","sourceLabels":["Dragino Lsn50"],"sourceDevices":[{"name":"Dragino Lsn50","typeId":"DRAGINO_LSN50","role":"dendro","sourceKey":"dendro-src-b159117a9c08"}],"metadata":{"lastSeenAt":"2026-06-03T00:00:00.000Z","battery":{"status":"ok","latest":3.1,"unit":"V"},` + unknownTail +
		`,"ordering":{"pinned":false,"score":1,"recentRank":null,"manualOrder":null,"criticalAlert":true}},` +
		`{"cardId":"zone-one:environment:microclimate","cardType":"environment","scope":"zone","title":"Environment - Microclimate","subtitle":"Temperature, humidity, and rain context","defaultView":"line-chart","views":["line-chart","daily-min-max","calendar"],"supportedRanges":["12h","24h","7d","30d","season"],"defaultRange":"24h","sourceDeviceCount":2,"sourceLabel":null,"sourceLabels":["Row A","Dragino Lsn50"],"sourceDevices":[{"name":"Row A","typeId":"KIWI_SENSOR","role":"environment","sourceKey":"environment-src-d1506631a773"},{"name":"Dragino Lsn50","typeId":"DRAGINO_LSN50","role":"environment","sourceKey":"environment-src-b159117a9c08"}],"metadata":{"lastSeenAt":"2026-06-03T00:00:00.000Z","battery":{"status":"ok","latest":3.1,"unit":"V"},` + unknownTail +
		`,"ordering":{"pinned":false,"score":2,"recentRank":1,"manualOrder":null,"criticalAlert":true}},` +
		`{"cardId":"zone-one:irrigation:zone-valves","cardType":"irrigation","scope":"zone","title":"Irrigation - Events","subtitle":"Valve actions and irrigation outcomes","defaultView":"event-timeline","views":["event-timeline","calendar"],"supportedRanges":["12h","24h","7d","30d","season"],"defaultRange":"7d","sourceDeviceCount":1,"sourceLabel":"Valve","sourceLabels":["Valve"],"sourceDevices":[{"name":"Valve","typeId":"STREGA_VALVE","role":"irrigation","sourceKey":"irrigation-src-831865e6e3a2"}],"metadata":{"lastSeenAt":"2026-06-05T00:00:00.000Z","battery":{"status":"unknown"},` + unknownTail +
		`,"ordering":{"pinned":false,"score":1,"recentRank":null,"manualOrder":null,"criticalAlert":true}}]}`
	if got := historyCardsBody(t, b, "/api/history/zones/1/cards", 1, "farmer"); got != want {
		t.Fatalf("body = %s\nwant %s", got, want)
	}
}

func TestHistoryCardsGatewaySummary(t *testing.T) {
	b, _ := newHistoryCardsBackend(t, "0")
	summary := func(lastSeen string, score, critical string) string {
		return `{"gatewayEui":"0016C001F1000001","generatedAt":"T","cards":[` +
			`{"cardId":"0016C001F1000001:gateway:hub","cardType":"gateway","scope":"gateway","title":"Gateway - Hub Status","subtitle":"Local gateway connectivity","defaultView":"status-overview","views":["status-overview"],"supportedRanges":["12h","24h","7d","30d"],"defaultRange":"24h","sourceDeviceCount":0,"sourceLabel":null,"sourceLabels":[],"sourceDevices":[],` +
			`"metadata":{"lastSeenAt":"` + lastSeen + `","battery":{"status":"unknown"},"signal":{"status":"unknown"},"coveragePct":null,"coverageConfidence":"unknown","syncState":"local","calibrationStatus":null},` + historyCardsAvailable +
			`,"ordering":{"pinned":false,"score":` + score + `,"recentRank":null,"manualOrder":null,"criticalAlert":` + critical + `}}]}`
	}
	// The other owner's and the deleted device's newer uplinks do not count; the
	// location row is newer than the owner's own uplinks.
	target := "/api/history/gateways/00-16-c0-01-f1-00-00-01/cards"
	if got, want := historyCardsBody(t, b, target, 1, "farmer"), summary("2026-06-04T00:00:00.000Z", "1", "true"); got != want {
		t.Fatalf("body = %s\nwant %s", got, want)
	}
	recent := jsdate.ISOString(time.Now().Add(-time.Minute))
	historyRun(t, b, `UPDATE gateway_locations SET updated_at='`+recent+`'`)
	if got, want := historyCardsBody(t, b, target, 1, "farmer"), summary(recent, "0", "false"); got != want {
		t.Fatalf("body = %s\nwant %s", got, want)
	}
}

func TestHistoryCardsUnscopedIsolation(t *testing.T) {
	b, _ := newHistoryCardsBackend(t, "0")
	for _, example := range []struct {
		target   string
		userID   float64
		username string
		status   int
		body     string
	}{
		{"/api/history/zones/2/cards", 1, "farmer", 404, `{"error":"Zone not found or access denied"}`},
		{"/api/history/zones/1/cards", 2, "second", 404, `{"error":"Zone not found or access denied"}`},
		{"/api/history/zones/3/cards", 1, "farmer", 404, `{"error":"Zone not found or access denied"}`},
		{"/api/history/zones/abc/cards", 1, "farmer", 400, `{"error":"Invalid zone ID"}`},
		{"/api/history/gateways/nope/cards", 1, "farmer", 400, `{"error":"Invalid gateway EUI"}`},
		// An admin owns nothing here, and unscoped reads are by owner.
		{"/api/history/gateways/" + historyCardsGateway + "/cards", 3, "boss", 404, `{"error":"Gateway not found or access denied"}`},
	} {
		historyCheck(t, historyRequest(b, http.MethodGet, example.target, historySessionToken(t, example.userID, example.username)),
			example.status, example.body)
	}
	// The second owner's gateway view dates from their own device.
	cards, _ := historyCardsByID(t, historyCardsBody(t, b, "/api/history/gateways/"+historyCardsGateway+"/cards", 2, "second"))
	if seen := cards[historyCardsHub].Metadata.LastSeenAt; seen == nil || *seen != "2026-06-10T00:00:00.000Z" {
		t.Fatalf("second owner's gateway last seen = %v", seen)
	}
	// Leading digits are the zone, as with Number.parseInt.
	if _, ids := historyCardsByID(t, historyCardsBody(t, b, "/api/history/zones/1abc/cards", 1, "farmer")); len(ids) != 4 {
		t.Fatalf("cards = %v", ids)
	}
}

func TestHistoryCardsScopedAccess(t *testing.T) {
	// A trigger fills a missing uuid on insert, so the update empties it.
	b, _ := newHistoryCardsBackend(t, "1",
		`INSERT INTO users(id,username,password_hash,created_at,role) VALUES(5,'nouuid','synthetic-unused','2026-01-01','admin')`,
		`UPDATE users SET user_uuid=NULL WHERE id=5`)
	gateway := "/api/history/gateways/" + historyCardsGateway + "/cards"

	// Zone reads are account-wide; preferences stay the caller's own.
	cards, ids := historyCardsByID(t, historyCardsBody(t, b, "/api/history/zones/1/cards", 2, "second"))
	wantIDs := []string{historyCardsSoil, historyCardsDendro, historyCardsEnvironment, historyCardsIrrigation}
	soil := cards[historyCardsSoil]
	if !slices.Equal(ids, wantIDs) || !slices.Equal(soil.SourceLabels, []string{"Row A", "Neighbour"}) ||
		soil.Ordering.Pinned || soil.Ordering.Score != 100 || soil.Ordering.RecentRank == nil || *soil.Ordering.RecentRank != 1 {
		t.Fatalf("second in zone 1: %v %+v", ids, soil)
	}
	if body := historyCardsBody(t, b, "/api/history/zones/2/cards", 1, "farmer"); body != `{"zoneId":2,"zoneUuid":"zone-two","generatedAt":"T","cards":[]}` {
		t.Fatalf("empty zone = %s", body)
	}

	hub, _ := historyCardsByID(t, historyCardsBody(t, b, gateway, 3, "boss"))
	if seen := hub[historyCardsHub].Metadata.LastSeenAt; seen == nil || *seen != "2026-06-10T00:00:00.000Z" {
		t.Fatalf("admin gateway last seen = %v", seen)
	}

	for _, example := range []struct {
		target   string
		userID   float64
		username string
		status   int
		body     string
	}{
		{gateway, 1, "farmer", 403, `{"error":"insufficient role"}`},
		// The role is checked before the gateway is looked up or parsed.
		{"/api/history/gateways/nope/cards", 1, "farmer", 403, `{"error":"insufficient role"}`},
		{gateway + "/", 1, "farmer", 403, `{"error":"insufficient role"}`},
		{gateway, 5, "nouuid", 401, `{"error":"Unauthorized"}`},
		{gateway, 1, "ghost", 403, `{"error":"forbidden"}`},
		{"/api/history/zones/1/cards", 1, "ghost", 403, `{"error":"forbidden"}`},
		{"/api/history/gateways/0016C001F1000002/cards", 3, "boss", 404, `{"error":"Gateway not found or access denied"}`},
		{"/api/history/zones/3/cards", 3, "boss", 404, `{"error":"Zone not found or access denied"}`},
	} {
		historyCheck(t, historyRequest(b, http.MethodGet, example.target, historySessionToken(t, example.userID, example.username)),
			example.status, example.body)
	}

	// The sign-in gate refuses a disabled account before the route.
	w := historyRequest(b, http.MethodGet, gateway, historySessionToken(t, 4, "gone"))
	if w.Code != 401 || w.Body.String() != `{"message":"Unauthorized"}` {
		t.Fatalf("disabled account = %d %s", w.Code, w.Body.String())
	}
}

func TestHistoryCardsRequestShape(t *testing.T) {
	b, _ := newHistoryCardsBackend(t, "0")
	token := historySessionToken(t, 1, "farmer")
	for _, target := range []string{"/api/history/zones/1/cards", "/api/history/gateways/" + historyCardsGateway + "/cards"} {
		historyCheck(t, historyRequest(b, http.MethodGet, target, ""), 401, historyErrorUnauthorized)
		historyCheck(t, historyRequest(b, http.MethodGet, target, "Bearer a.b"), 401, historyErrorInvalidToken)
		historyCheck(t, historyRequest(b, http.MethodGet, target+"/", token), 404, historyErrorNotFound)
		if w := historyRequest(b, http.MethodHead, target, token); w.Code != 404 {
			t.Fatalf("HEAD %s = %d", target, w.Code)
		}
	}
	historyCheck(t, historyRequest(b, http.MethodGet, "/api/history/Zones/1/cards", token), 404, historyErrorNotFound)
}

func TestHistoryCardsSoilSourcesAndWarnings(t *testing.T) {
	b, _ := newHistoryCardsBackend(t, "0",
		`INSERT INTO irrigation_zones(id,name,user_id,zone_uuid) VALUES(4,'Four',1,'zone-four')`,
		`INSERT INTO devices(deveui,name,type_id,user_id,irrigation_zone_id,temp_enabled,created_at,updated_at) VALUES
			('A840410000000011','Plain','DRAGINO_LSN50',1,4,0,'2026-01-01','2026-01-01'),
			('A840410000000012','Watermark','DRAGINO_LSN50',1,4,1,'2026-01-01','2026-01-01')`,
		`INSERT INTO watermark_readings(deveui,recorded_at,payload_hex,frame_status,conversion_version)
			VALUES('A840410000000012','2026-06-01T00:00:00.000Z','00','accepted',1)`,
		`INSERT INTO device_data(deveui,recorded_at,swt_1,swt_3,bat_pct) VALUES('A840410000000011','2026-06-01T00:00:00.000Z',30,500,80)`)
	const soil = "zone-four:soil:root-zone"
	cards, ids := historyCardsByID(t, historyCardsBody(t, b, "/api/history/zones/4/cards", 1, "farmer"))
	// A WATERMARK node is a soil source despite temp_enabled, and its
	// temperature is a soil temperature, so no environment card exists.
	card := cards[soil]
	if !slices.Equal(ids, []string{soil}) || card.SourceDeviceCount != 2 || card.Ordering.CriticalAlert ||
		card.Metadata.CalibrationStatus != nil || card.SourceDevices[0]["chameleonEnabled"] != false ||
		!slices.Equal(card.SupportedRanges, []string{"12h", "24h", "7d", "30d"}) {
		t.Fatalf("cards %v = %+v", ids, card)
	}

	historyRun(t, b, `UPDATE devices SET chameleon_enabled=1 WHERE deveui='A840410000000011'`,
		`INSERT INTO chameleon_readings(deveui,recorded_at,calibration_status) VALUES('A840410000000011','2026-06-01T00:00:00.000Z','pending')`)
	cards, _ = historyCardsByID(t, historyCardsBody(t, b, "/api/history/zones/4/cards", 1, "farmer"))
	card = cards[soil]
	// SWT3 now counts: the mean of 30 and 500 warns.
	if !card.Ordering.CriticalAlert || card.Ordering.Score != 1 || card.SourceDevices[0]["chameleonEnabled"] != true ||
		card.Metadata.CalibrationStatus == nil || *card.Metadata.CalibrationStatus != "pending" {
		t.Fatalf("chameleon soil = %+v", card)
	}
}

// historyCardsFiles is the database and its write-ahead log byte for byte.
func historyCardsFiles(t *testing.T, path string) []byte {
	t.Helper()
	data := readFixture(t, path)
	log, err := os.ReadFile(path + "-wal")
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
	return append(data, log...)
}

// Neither route creates a table or a default season, or stores a preference.
func TestHistoryCardsReadOnly(t *testing.T) {
	for _, mode := range []struct {
		scoped string
		userID float64
		admin  string
	}{{"0", 1, "farmer"}, {"1", 3, "boss"}} {
		b, path := newHistoryCardsBackend(t, mode.scoped, "UPDATE zone_seasons SET is_active=0 WHERE zone_id=1")
		before := historyCardsFiles(t, path)
		body := historyCardsBody(t, b, "/api/history/zones/1/cards", 1, "farmer")
		if bytes.Contains([]byte(body), []byte(`"season"`)) {
			t.Fatalf("scoped %s: advertised inactive season in %s", mode.scoped, body)
		}
		// Zone 2 has no season; the router would have inserted one.
		historyCardsBody(t, b, "/api/history/zones/2/cards", 2, "second")
		historyCardsBody(t, b, "/api/history/gateways/"+historyCardsGateway+"/cards", mode.userID, mode.admin)
		if !bytes.Equal(before, historyCardsFiles(t, path)) {
			t.Fatalf("scoped %s: a card request changed the database", mode.scoped)
		}
		// The comparison does see a write.
		historyRun(t, b, `INSERT INTO zone_seasons(zone_id,name,starts_on,ends_on,is_active) VALUES (2,'Season','2026-01-01','2026-12-31',1)`)
		if bytes.Equal(before, historyCardsFiles(t, path)) {
			t.Fatalf("scoped %s: the write proof is blind", mode.scoped)
		}
	}
}
