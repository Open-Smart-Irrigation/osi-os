package main

import (
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"
)

const analysisViewsFixture = `INSERT INTO users(id,username,password_hash,created_at,role,user_uuid) VALUES
(2,'second','synthetic-unused','2026-01-01','viewer','views-owner-b'),
(3,'disabled','synthetic-unused','2026-01-01','viewer','views-owner-disabled'),
(4,'no-uuid','synthetic-unused','2026-01-01','viewer','views-owner-missing');
UPDATE users SET user_uuid=NULL WHERE id=4;
UPDATE users SET disabled_at='2026-01-01' WHERE id=3;
INSERT INTO irrigation_zones(id,name,user_id,zone_uuid,latitude,longitude,weather_source) VALUES
(11,'Zone A',1,'views-zone-a',47,8,'open_meteo'),(12,'Zone B',2,'views-zone-b',NULL,NULL,'auto');
INSERT INTO devices(deveui,name,type_id,user_id,irrigation_zone_id,created_at,updated_at,chameleon_enabled) VALUES
('A840410000000001','Soil A','KIWI_SENSOR',1,11,'2026-01-01','2026-01-01',0),
('A840410000000002','Soil B','KIWI_SENSOR',2,12,'2026-01-01','2026-01-01',1),
('A840410000000003','Rain B','AQUASCOPE_LORAIN',2,NULL,'2026-01-01','2026-01-01',0),
('A840410000000004','Watermark A','DRAGINO_LSN50',1,11,'2026-01-01','2026-01-01',0),
('A840410000000005','Station B','SENSECAP_S2120',2,12,'2026-01-01','2026-01-01',0);
INSERT INTO watermark_readings(deveui,recorded_at,payload_hex,frame_status,conversion_version) VALUES
('A840410000000004','2026-01-01','00','frame_rejected','synthetic');
INSERT INTO weather_locations(location_key,provider,latitude,longitude) VALUES('open_meteo:47.00:8.00','open_meteo',47,8);
INSERT INTO weather_station_zones(deveui,zone_id) VALUES('A840410000000005',11);
INSERT INTO analysis_views(id,user_id,owner_user_uuid,name,view_json,is_default,created_at,updated_at) VALUES
(21,1,NULL,'Broken','{invalid',1,'2026-01-01','2026-01-03'),
(22,1,'','Array','["first",null]',0,'2026-01-01','2026-01-03'),
(23,1,'stored-owner','Selection',CAST('{"id":-9,"name":"stored JSON","selectors":[{"extra":1,"seriesId":" baf6a433e015ebb0 "},{"seriesId":"78dc1f7cb91991d5"},{"seriesId":"df5235555f413f17"},{"seriesId":"3451c4d55621be68"},{"seriesId":"a474f6cf0c8e5374"},{"seriesId":"6013db7cb0b873a5"},{"seriesId":"945f188f0834b51d"},{"seriesId":"4cd6c155b51f2ecc"},null,{"seriesId":0},{"seriesId":["retired"]},{"seriesId":"retired"}],"droppedSeriesIds":["old"],"2":"index","nested":{"b":2,"a":1}}' AS BLOB),0,'2026-01-01','2026-01-04'),
(31,2,(SELECT user_uuid FROM users WHERE id=1),'Second','"text"',0,'2026-01-01','2026-01-05');`

const (
	analysisViewsArray  = `{"0":"first","1":null,"id":22,"userId":1,"ownerUserUuid":null,"name":"Array","isDefault":false,"createdAt":"2026-01-01","updatedAt":"2026-01-03","selectors":[],"droppedSeriesIds":[]}`
	analysisViewsBroken = `{"schemaVersion":1,"name":"Broken","selectors":[],"id":21,"userId":1,"ownerUserUuid":null,"isDefault":true,"createdAt":"2026-01-01","updatedAt":"2026-01-03","droppedSeriesIds":[]}`
	analysisViewsSecond = `[{"0":"t","1":"e","2":"x","3":"t","id":31,"userId":2,"ownerUserUuid":"owner-a-account","name":"Second","isDefault":false,"createdAt":"2026-01-01","updatedAt":"2026-01-05","selectors":[],"droppedSeriesIds":[]}]`
)

func analysisViewsSelection(selectors, dropped string) string {
	return `{"2":"index","id":23,"name":"Selection","selectors":[` + selectors + `],"droppedSeriesIds":[` + dropped +
		`],"nested":{"b":2,"a":1},"userId":1,"ownerUserUuid":"stored-owner","isDefault":false,"createdAt":"2026-01-01","updatedAt":"2026-01-04"}`
}

func checkAnalysisViews(t *testing.T, b *backend, bearer, views string) {
	t.Helper()
	w := historyRequest(b, http.MethodGet, analysisViewsPath+"?ignored=1", bearer)
	stamp, body, ok := strings.Cut(w.Body.String(), `","views":`)
	const prefix = `{"generatedAt":"`
	if !ok || !strings.HasPrefix(stamp, prefix) || body != views+"}" {
		t.Fatalf("body = %s, want views %s", w.Body.String(), views)
	}
	if _, err := time.Parse("2006-01-02T15:04:05.000Z", strings.TrimPrefix(stamp, prefix)); err != nil {
		t.Fatalf("generatedAt = %q: %v", stamp, err)
	}
	if w.Code != 200 || !reflect.DeepEqual(w.Header(), historyContractHeaders) {
		t.Fatalf("response = %d %v", w.Code, w.Header())
	}
}

func TestAnalysisViewsListCatalogMembershipAndWireOrder(t *testing.T) {
	for _, example := range []struct {
		name, scoped, selectors, dropped string
	}{
		{
			"legacy", "0",
			`{"extra":1,"seriesId":"baf6a433e015ebb0"},{"seriesId":"3451c4d55621be68"},{"seriesId":"6013db7cb0b873a5"},{"seriesId":"4cd6c155b51f2ecc"}`,
			`"78dc1f7cb91991d5","df5235555f413f17","a474f6cf0c8e5374","945f188f0834b51d","retired","retired"`,
		},
		{
			"scoped", "1",
			`{"extra":1,"seriesId":"baf6a433e015ebb0"},{"seriesId":"78dc1f7cb91991d5"},{"seriesId":"df5235555f413f17"},{"seriesId":"3451c4d55621be68"},{"seriesId":"6013db7cb0b873a5"},{"seriesId":"945f188f0834b51d"},{"seriesId":"4cd6c155b51f2ecc"}`,
			`"a474f6cf0c8e5374","retired","retired"`,
		},
	} {
		t.Run(example.name, func(t *testing.T) {
			t.Setenv("OSI_WEATHER_PROVIDER_DEFAULT", "open_meteo")
			b := newHistoryWorkspacesBackend(t, example.scoped)
			first := historySessionToken(t, 1, "old-username")
			checkAnalysisViews(t, b, first, "[]")
			historyRun(t, b, analysisViewsFixture)
			want := "[" + analysisViewsSelection(example.selectors, example.dropped) + "," + analysisViewsArray + "," + analysisViewsBroken + "]"
			checkAnalysisViews(t, b, first, want)
			checkAnalysisViews(t, b, historySessionToken(t, 2, "second"), analysisViewsSecond)
		})
	}
}

func TestAnalysisViewsListDroppedProviderWithoutLocationRow(t *testing.T) {
	t.Setenv("OSI_WEATHER_PROVIDER_DEFAULT", "open_meteo")
	b := newHistoryWorkspacesBackend(t, "0", analysisViewsFixture)
	b.historyExec(t, "DELETE FROM weather_locations WHERE location_key = 'open_meteo:47.00:8.00'")
	want := analysisViewsSelection(
		`{"extra":1,"seriesId":"baf6a433e015ebb0"},{"seriesId":"3451c4d55621be68"},{"seriesId":"4cd6c155b51f2ecc"}`,
		`"78dc1f7cb91991d5","df5235555f413f17","a474f6cf0c8e5374","6013db7cb0b873a5","945f188f0834b51d","retired","retired"`)
	checkAnalysisViews(t, b, historySessionToken(t, 1, "farmer"), "["+want+","+analysisViewsArray+","+analysisViewsBroken+"]")
}

func TestAnalysisViewsListErrorOrder(t *testing.T) {
	for _, scoped := range []string{"0", "1"} {
		t.Run("scoped="+scoped, func(t *testing.T) {
			b := newHistoryWorkspacesBackend(t, scoped, analysisViewsFixture)
			b.historyExec(t, `INSERT INTO users(id,username,password_hash,created_at,role,user_uuid) VALUES(0,'zero','synthetic-unused','2026-01-01','viewer','views-zero')`)
			b.historyExec(t, `INSERT INTO analysis_views(user_id,name,view_json) VALUES(1,'Bad selector','{"selectors":[{"seriesId":{"toString":1}}]}')`)
			valid := historySessionToken(t, 1, "farmer")
			unknown := historySessionToken(t, 999, "ghost")
			disabled := historySessionToken(t, 3, "disabled")
			noUUID := historySessionToken(t, 4, "no-uuid")
			zero := historySignedToken(`{"userId":null,"username":"zero"}`)
			alias := "/api/ANALYSIS/Views/"
			notFound := `{"error":"Analysis endpoint not found"}`

			for _, example := range []struct {
				method, path, auth string
				status             int
				body               string
			}{
				{"GET", alias, "", 401, historyErrorUnauthorized},
				{"GET", analysisViewsPath, "Bearer abc.def", 401, historyErrorInvalidToken},
				{"GET", analysisViewsPath, historySignedToken("null"), 500, historyErrorNullPayload},
				{"GET", analysisViewsPath, historySignedToken(`{"userId":1,"username":"farmer","exp":1}`), 401, historyErrorTokenExpired},
				{"GET", alias, unknown, 401, `{"error":"User not found"}`},
				{"GET", alias, zero, 404, notFound},
				{"GET", analysisViewsPath, zero, 400, `{"error":"userId is required"}`},
				{"GET", alias, valid, 404, notFound},
				{"HEAD", analysisViewsPath, valid, 404, notFound},
				{"GET", analysisViewsPath, valid, 500, `{"error":"Cannot convert object to primitive value"}`},
			} {
				historyCheck(t, historyRequest(b, example.method, example.path, example.auth), example.status, example.body)
			}
			if scoped == "1" {
				historyCheck(t, historyRequest(b, "GET", alias, disabled), 403, `{"error":"account disabled"}`)
				historyCheck(t, historyRequest(b, "GET", alias, noUUID), 500, `{"error":"resolveScope called without user_uuid"}`)
			} else {
				checkAnalysisViews(t, b, disabled, "[]")
				checkAnalysisViews(t, b, noUUID, "[]")
			}
		})
	}
}
