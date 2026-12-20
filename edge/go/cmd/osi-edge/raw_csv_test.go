package main

import (
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

const (
	sensorDownload = "/download-sensordata"
	fieldDownload  = "/download-fieldtest"
	sensorHeader   = "ts,deveui,device_name,device_type,zone_id,swt_wm1,swt_wm2,light_lux,ambient_temperature,relative_humidity\n"
	fieldHeader    = "ts,dev_eui,f_cnt,dr,spreading_factor,frequency_hz,bandwidth_hz,code_rate,confirmed,latitude,longitude,altitude_m,hdop,sats,accuracy_m,gateway_id,rssi_dbm,snr_db,channel,crc_status\n"
)

func rawCSVFixture(t *testing.T) grantFixture {
	t.Helper()
	g := newGrantFixture(t, "zone")
	historyRun(t, g.b, membershipRows, "UPDATE users SET role='viewer' WHERE id=2")
	g.b.rawCSVNow = func() time.Time { return time.Date(2026, 3, 2, 0, 30, 1, 123456789, time.FixedZone("test", 3600)) }
	g.b.fieldTestCSV = true
	return g
}

func rawRead(t *testing.T, g grantFixture, path, token string, status int) *httptest.ResponseRecorder {
	t.Helper()
	before := historyPreferenceChangeCount(t, g.b)
	w := historyPreferenceRequest(g.b, "GET", path, token, "", "")
	if historyPreferenceChangeCount(t, g.b) != before {
		t.Fatal("download wrote rows")
	}
	if w.Code != status {
		t.Fatalf("%s = %d %q, want %d", path, w.Code, w.Body.String(), status)
	}
	if status == 200 {
		name := "sensordata"
		if strings.HasPrefix(path, fieldDownload) {
			name = "fieldtest"
		}
		if w.Header().Get("Content-Type") != "text/csv; charset=utf-8" || w.Header().Get("Content-Disposition") != `attachment; filename="`+name+`_2026-03-01T23-30-01.123Z.csv"` {
			t.Fatal(w.Header())
		}
	} else if w.Header().Get("Content-Disposition") != "" {
		t.Fatal("attachment on error")
	}
	// fn_build_sensor_sql_params' catch and fn_http500 answer a refusal or
	// a sensor download failure with its Content-Type alone: no CORS headers.
	if status == 401 || status == 403 || status == 500 && !strings.HasPrefix(path, fieldDownload) {
		h := w.Header()
		if h.Get("Content-Type") != "application/json; charset=utf-8" || h.Get("Access-Control-Allow-Origin") != "" ||
			h.Get("Access-Control-Allow-Methods") != "" || h.Get("Access-Control-Allow-Headers") != "" {
			t.Fatal("refusal headers:", h)
		}
	}
	return w
}

// rawDatabaseRefused: /download/database is always refused (AGENTS.md
// Security). The fixture runs with scoped access, so the Admin Read Guard
// answers first. The CSV opt-ins do not change any of it.
func rawDatabaseRefused(t *testing.T, g grantFixture) {
	t.Helper()
	for _, c := range []struct {
		token  string
		status int
		body   string
	}{
		{"", 401, `{"message":"Unauthorized"}`},
		{g.collab, 403, `{"message":"Forbidden"}`},
		{g.admin, 403, `{"error":"Database download is disabled"}`},
	} {
		if w := rawRead(t, g, "/download/database", c.token, c.status); w.Body.String() != c.body {
			t.Fatalf("/download/database = %d %s, want %s", w.Code, w.Body.String(), c.body)
		}
	}
}

func TestRawCSVOptIn(t *testing.T) {
	g := newGrantFixture(t, "zone")
	for _, path := range []string{sensorDownload, fieldDownload} {
		rawRead(t, g, path, g.admin, 404)
	}
	rawDatabaseRefused(t, g)
	g.b.rawCSVNow = cfClock
	rawDatabaseRefused(t, g)
	// The Field testing tab is disabled in 0.9: the stock clock alone leaves
	// its download closed.
	rawRead(t, g, fieldDownload, g.admin, 404)
	g.b.fieldTestCSV = true
	for _, path := range []string{sensorDownload, fieldDownload} {
		if w := historyPreferenceRequest(g.b, "POST", path, g.admin, "", ""); w.Code != 404 {
			t.Fatal(w.Code)
		}
	}
}

func TestRawCSVSession(t *testing.T) {
	g := rawCSVFixture(t)
	for _, mode := range []string{"0", "1"} {
		t.Setenv("OSI_SCOPED_ACCESS", mode)
		for _, path := range []string{sensorDownload, fieldDownload} {
			for _, token := range []string{"", "Bearer bad", historySignedToken(`{"userId":1,"username":"farmer","exp":1}`)} {
				rawRead(t, g, path, token, 401)
			}
			rawRead(t, g, path, g.admin, 200)
		}
	}
	g.b.historyExec(t, "UPDATE users SET disabled_at='2026-01-01' WHERE id=1")
	for _, path := range []string{sensorDownload, fieldDownload} {
		rawRead(t, g, path, g.admin, 401)
	}
}

func TestRawCSVScope(t *testing.T) {
	g := rawCSVFixture(t)
	wrong := historySessionToken(t, 1, "other")
	t.Setenv("OSI_SCOPED_ACCESS", "0")
	rawRead(t, g, fieldDownload, g.collab, 200)
	rawRead(t, g, sensorDownload, wrong, 200)
	t.Setenv("OSI_SCOPED_ACCESS", "1")
	rawRead(t, g, sensorDownload, g.collab, 200)
	jwrWant(t, g.request(t, "GET", fieldDownload, g.collab, "", 403), `{"message":"Forbidden"}`)
	jwrWant(t, g.request(t, "GET", sensorDownload, wrong, "", 403), `{"message":"forbidden"}`)
	rawRead(t, g, fieldDownload, g.collab, 403)
	rawRead(t, g, sensorDownload, wrong, 403)
	rawRead(t, g, fieldDownload, wrong, 401)
	g.b.historyExec(t, "UPDATE users SET role='viewer' WHERE id=1")
	rawRead(t, g, fieldDownload, g.admin, 403)
}

func TestRawCSVEmpty(t *testing.T) {
	g := rawCSVFixture(t)
	for path, want := range map[string]string{sensorDownload: sensorHeader, fieldDownload: fieldHeader} {
		if got := rawRead(t, g, path, g.admin, 200).Body.String(); got != want {
			t.Fatalf("%q", got)
		}
	}
}

func TestRawCSVSensors(t *testing.T) {
	g := rawCSVFixture(t)
	historyRun(t, g.b, `UPDATE devices SET name='=a,"b"'||char(13)||char(10)||'c' WHERE name='Probe'`,
		`INSERT INTO device_data(deveui,recorded_at,swt_wm1,swt_wm2,swt_1,light_lux,ambient_temperature,relative_humidity) VALUES
 ('A840410000000002','2026-01-03',1,2,99,3,4,5),
 ('A840410000000004','2026-01-02',NULL,NULL,55,NULL,NULL,NULL),
 ('A840410000000002','2026-01-01',0,12.5,88,100,-3.25,55)`)
	const first = "2026-01-01,A840410000000002,\"'=a,\"\"b\"\"\r\nc\",DRAGINO_LSN50,1,0,12.5,100,'-3.25,55\n"
	const middle = "2026-01-02,A840410000000004,Free,KIWI_SENSOR,,,,,,\n"
	const last = "2026-01-03,A840410000000002,\"'=a,\"\"b\"\"\r\nc\",DRAGINO_LSN50,1,1,2,3,4,5\n"
	for query, body := range map[string]string{
		"": first + middle + last,
		"?from=2026-01-01&to=2026-01-03&deveui=%20A840410000000002&zone_id=1": first + last,
		"?from=2026-01-02&to=2026-01-02":                                      middle,
		"?zone_id=1":                                                          first + last,
		"?deveui=A840410000000004":                                            middle,
		"?zone_id=2":                                                          "",
		"?deveui=a840410000000002":                                            "",
		"?deveui=a&deveui=b&zone_id=%20&dev_eui=none":                         first + middle + last,
	} {
		if got := rawRead(t, g, sensorDownload+query, g.collab, 200).Body.String(); got != sensorHeader+body {
			t.Fatalf("%s: %q", query, got)
		}
	}
}

func TestRawCSVField(t *testing.T) {
	g := rawCSVFixture(t)
	historyRun(t, g.b, `INSERT INTO field_tester_uplinks(deduplication_id,ts,dev_eui,payload_b64,f_cnt,dr,spreading_factor,frequency_hz,bandwidth_hz,code_rate,confirmed,latitude,longitude,altitude_m,hdop,sats,accuracy_m) VALUES
 ('rx','2026-01-02','A','',7,5,8,868100000,125000,'4/5',0,-1,2,3,4,5,6),
 ('none','2026-01-01','B','',1,2,3,4,5,'+rate',1,6,7,8,9,10,11)`,
		`INSERT INTO field_tester_rxinfo(deduplication_id,gateway_id,rssi_dbm,snr_db,channel,crc_status) VALUES
 ('rx','@one',-90,-2.5,0,'ok'),('rx','two',-85,3,1,'a,b')`)
	const none = "2026-01-01,B,1,2,3,4,5,'+rate,1,6,7,8,9,10,11,,,,,\n"
	const base = "2026-01-02,A,7,5,8,868100000,125000,4/5,0,'-1,2,3,4,5,6,"
	const one = base + "'@one,'-90,'-2.5,0,ok\n"
	const two = base + "two,'-85,3,1,\"a,b\"\n"
	// Receiver order within the same timestamp is unspecified.
	if got := rawRead(t, g, fieldDownload, g.admin, 200).Body.String(); got != fieldHeader+none+one+two && got != fieldHeader+none+two+one {
		t.Fatalf("%q", got)
	}
	for query, body := range map[string]string{
		"?from=2026-01-02&to=2026-01-02&dev_eui=A&gateway_id=two%20": two,
		"?gateway_id=%40one":        one,
		"?dev_eui=B&deveui=A":       none,
		"?dev_eui=B&gateway_id=two": "",
		"?to=2026-01-01":            none,
		"?from=2026-01-03":          "",
	} {
		if got := rawRead(t, g, fieldDownload+query, g.admin, 200).Body.String(); got != fieldHeader+body {
			t.Fatalf("%s: %q", query, got)
		}
	}
}

func TestRawCSVFailure(t *testing.T) {
	g := rawCSVFixture(t)
	historyRun(t, g.b, "CREATE TEMP VIEW device_data AS SELECT 1 AS hidden", "CREATE TEMP VIEW field_tester_uplinks AS SELECT 1 AS hidden")
	for path, want := range map[string]string{sensorDownload: "Unable to export sensor data", fieldDownload: "Unable to export field test data"} {
		if got := rawRead(t, g, path, g.admin, 500).Body.String(); got != `{"message":"`+want+`"}` {
			t.Fatal(got)
		}
	}
}
