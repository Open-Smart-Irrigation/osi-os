package main

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"osi-edge/internal/jsvalue"
)

func analysisChannelsFixture(t *testing.T) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "harness", "scenarios", "wave2-analysis-channels.json"))
	if err != nil {
		t.Fatal(err)
	}
	var scenario struct {
		Steps []struct{ ID, SQL string }
	}
	if err := json.Unmarshal(raw, &scenario); err != nil {
		t.Fatal(err)
	}
	for _, step := range scenario.Steps {
		if step.ID == "seed" && step.SQL != "" {
			return step.SQL
		}
	}
	t.Fatal("missing analysis channels seed")
	return ""
}

func TestAnalysisChannelsAuth(t *testing.T) {
	for _, scoped := range []string{"0", "1"} {
		t.Run(scoped, func(t *testing.T) {
			b := newHistoryWorkspacesBackend(t, scoped, analysisChannelsFixture(t))
			for _, tc := range []struct {
				name, method, suffix, auth, body string
				status                           int
			}{
				{"missing", "GET", "", "", historyErrorUnauthorized, 401},
				{"malformed", "GET", "", "Bearer abc.def", historyErrorInvalidToken, 401},
				{"expired", "GET", "", historySignedToken(`{"userId":1,"username":"farmer","exp":1}`), historyErrorTokenExpired, 401},
				{"null", "GET", "", historySignedToken("null"), historyErrorNullPayload, 500},
				{"missing user", "GET", "", historySessionToken(t, 424242, "absent"), `{"error":"User not found"}`, 401},
				{"head", "HEAD", "", historySessionToken(t, 1, "stale-name"), `{"error":"Analysis endpoint not found"}`, 404},
				{"slash", "GET", "/", historySessionToken(t, 1, "stale-name"), `{"error":"Analysis endpoint not found"}`, 404},
			} {
				t.Run(tc.name, func(t *testing.T) {
					w := historyRequest(b, tc.method, "/api/analysis/channels"+tc.suffix, tc.auth)
					if w.Code != tc.status || w.Body.String() != tc.body || w.Header().Get("Access-Control-Allow-Methods") != "GET,POST,PUT,DELETE,OPTIONS" {
						t.Fatalf("HTTP %d %s %v, want %d %s", w.Code, w.Body.String(), w.Header(), tc.status, tc.body)
					}
				})
			}
			w := historyRequest(b, "GET", "/api/analysis/channels", historySessionToken(t, 3, "disabled"))
			if scoped == "1" && (w.Code != 403 || w.Body.String() != `{"error":"account disabled"}`) {
				t.Fatalf("scoped disabled account: %d %s", w.Code, w.Body.String())
			}
			if scoped == "0" && w.Code != 200 {
				t.Fatalf("legacy disabled account: %d %s", w.Code, w.Body.String())
			}
		})
	}
}

func TestAnalysisChannelsMissingAccountUUID(t *testing.T) {
	b := newHistoryWorkspacesBackend(t, "1")
	b.historyExec(t, "UPDATE users SET user_uuid=NULL WHERE id=1")
	token := historySessionToken(t, 1, "farmer")
	w := historyRequest(b, http.MethodGet, "/api/analysis/channels/", token)
	if w.Code != 500 || w.Body.String() != `{"error":"resolveScope called without user_uuid"}` {
		t.Fatalf("missing account UUID: %d %s", w.Code, w.Body.String())
	}
}

func TestAnalysisChannelsTensiomarkConfiguration(t *testing.T) {
	layout := `{"version":1,"kind":"tensiomark","source_unit":"pF","field_order":"temperature_pf","qualification":"bench_observed","sensors":[{"address":"0","channel":2,"identity":"011TENSIOMARK_2Vh_10A00000","depth_cm":null,"calibration_range":"unverified"}]}`
	device := analysisChannelsRow{
		"type_id":                   storedOf("DRAGINO_SDI12"),
		"sdi12_probe_profile":       storedOf("TENSIOMARK"),
		"sdi12_channel_layout_json": storedOf(layout),
	}
	want := map[string]bool{"swt_2": true, "soil_temp_2": true, "bat_v": true}
	if got := device.describeAnalysisChannels().current; !reflect.DeepEqual(got, want) {
		t.Fatalf("validated layout channels = %v, want %v", got, want)
	}
	device["sdi12_channel_layout_json"] = storedOf(strings.Replace(layout, "unverified", "unknown", 1))
	want = map[string]bool{"bat_v": true}
	if got := device.describeAnalysisChannels().current; !reflect.DeepEqual(got, want) {
		t.Fatalf("invalid layout channels = %v, want %v", got, want)
	}
}

func TestAnalysisChannelsCatalog(t *testing.T) {
	for _, scoped := range []string{"0", "1"} {
		t.Run(scoped, func(t *testing.T) {
			t.Setenv("DEVICE_EUI", " ")
			t.Setenv("GATEWAY_DEVICE_EUI", "ignored")
			t.Setenv("OSI_WEATHER_PROVIDER_DEFAULT", "")
			b := newHistoryWorkspacesBackend(t, scoped, analysisChannelsFixture(t))
			token := historySessionToken(t, 1, "stale-name")
			get := func(suffix string) jsvalue.Value {
				t.Helper()
				w := historyRequest(b, http.MethodGet, "/api/analysis/channels"+suffix, token)
				if w.Code != 200 || w.Header().Get("Content-Type") != "application/json; charset=utf-8" {
					t.Fatalf("HTTP %d %s", w.Code, w.Body.String())
				}
				value, err := jsvalue.Parse(w.Body.Bytes())
				if err != nil {
					t.Fatal(err)
				}
				if _, err := time.Parse("2006-01-02T15:04:05.000Z", value.Get("generatedAt").MustString()); err != nil {
					t.Fatal(err)
				}
				return value
			}
			catalog := get("")
			query := get("?zoneId=21&userId=2&deviceEui=ignored&sourceKind=invalid")
			for _, field := range []string{"channels", "sources"} {
				if !reflect.DeepEqual(catalog.Get(field), query.Get(field)) {
					t.Fatalf("query values changed %s", field)
				}
			}
			var names []string
			for _, source := range catalog.Get("sources").List {
				names = append(names, source.Get("name").MustString())
			}
			want := []string{"Tracer", "Kiwi Sensor", "Watermark", "Valve", "Station A", "Probe"}
			if scoped == "1" {
				want = []string{"Tracer", "Kiwi Sensor", "Other owner", "Station B", "Valve", "Station A", "Probe", "Other unassigned"}
			}
			if !reflect.DeepEqual(names, want) {
				t.Fatalf("source order/scope = %q, want %q", names, want)
			}
			tracer := catalog.Get("sources").List[0]
			if tracer.Get("presentation").MustString() != "specialized" || tracer.Get("destination").MustString() != "network" ||
				tracer.Get("limitation").Kind != jsvalue.Null || tracer.Get("channelIds").Kind != jsvalue.Array || len(tracer.Get("channelIds").List) != 0 {
				t.Fatalf("field tester source = %+v", tracer)
			}
			channels := catalog.Get("channels").List
			first, _ := jsvalue.Stringify(channels[0])
			const expected = `{"seriesId":"869a2010` + `e4e9d33d","hubEui":"UNKNOWN","zoneId":20,"zoneName":"Beds","cardType":"soil","sourceKey":"soil-src-b159117a9c08","channelKey":"swt_1","displayName":"Kiwi Sensor - Soil tension 1","unit":"kPa","availability":"available","deviceName":"Kiwi Sensor","depthCm":null,"depthReference":null,"sourceKind":"device","deviceSourceId":"device-b159117a9c08","configurationState":"current"}`
			if string(first) != expected {
				t.Fatalf("first channel = %s", first)
			}
			var weather []string
			foundVWC, foundVIC, foundSWT3, foundWatermark, foundValve := false, false, false, false, false
			for _, channel := range channels {
				name := channel.Get("deviceName").MustString()
				key := channel.Get("channelKey").MustString()
				kind := channel.Get("sourceKind").MustString()
				if channel.Get("zoneId").Num == 20 && kind != "device" {
					weather = append(weather, name+"/"+key)
				}
				if name == "Probe" {
					if channel.Get("zoneId").Kind != jsvalue.Null || channel.Get("zoneName").Kind != jsvalue.Null {
						t.Fatalf("unassigned probe has a zone: %+v", channel)
					}
					switch key {
					case "vwc_2":
						foundVWC = channel.Get("depthCm").Num == 25 && channel.Get("configurationState").MustString() == "current"
					case "soil_vic_2":
						foundVIC = channel.Get("depthCm").Num == 20 && channel.Get("depthReference").MustString() == "current_layout"
					}
				}
				if name == "Kiwi Sensor" && key == "swt_3" {
					foundSWT3 = channel.Get("depthCm").Num == 35
				}
				if name == "Valve" && key == "bat_v" {
					foundValve = channel.Get("cardType").MustString() == "device_health" &&
						channel.Get("configurationState").MustString() == "current"
				}
				if name == "Watermark" && key == "ext_temperature_c" {
					foundWatermark = channel.Get("cardType").MustString() == "soil" &&
						channel.Get("displayName").MustString() == "Watermark - Soil temperature" &&
						channel.Get("depthCm").Kind == jsvalue.Null
				}
			}
			if !foundVWC || !foundVIC || !foundSWT3 || !foundValve || (scoped == "0") != foundWatermark {
				t.Fatalf("vwc=%v vic=%v swt3=%v watermark=%v valve=%v", foundVWC, foundVIC, foundSWT3, foundWatermark, foundValve)
			}
			prefix := []string{"Open-Meteo 1.23°N 2.67°W/ambient_temperature", "Open-Meteo 1.23°N 2.67°W/relative_humidity",
				"Open-Meteo 1.23°N 2.67°W/rain_mm_per_hour", "Open-Meteo 1.23°N 2.67°W/wind_speed_mps",
				"Open-Meteo 1.23°N 2.67°W/global_radiation_wm2", "Open-Meteo 1.23°N 2.67°W/et0_mm"}
			for _, station := range []string{"Station A", "Station B"} {
				if station == "Station B" && scoped == "0" {
					continue
				}
				for _, key := range []string{"ambient_temperature", "relative_humidity", "wind_speed_mps", "barometric_pressure_hpa", "light_lux", "global_radiation_wm2", "rain_mm_per_hour"} {
					prefix = append(prefix, station+" (hourly)/"+key)
				}
			}
			prefix = append(prefix, "Beds daily agronomy/et0_mm", "Beds daily agronomy/etc_mm")
			if !reflect.DeepEqual(weather, prefix) {
				t.Fatalf("weather order = %q, want %q", weather, prefix)
			}
			b.historyExec(t, "DROP TABLE weather_provider_hours")
			deviceOnly := get("")
			if !reflect.DeepEqual(catalog.Get("sources"), deviceOnly.Get("sources")) {
				t.Fatal("missing weather table changed the device sources")
			}
			for _, channel := range deviceOnly.Get("channels").List {
				if channel.Get("sourceKind").MustString() != "device" {
					t.Fatalf("weather channel with missing table: %+v", channel)
				}
			}
			if scoped == "0" {
				b.historyExec(t, "DROP TABLE watermark_readings")
				w := historyRequest(b, "GET", "/api/analysis/channels", token)
				if w.Code != 500 || w.Body.String() != `{"error":"SQLITE_ERROR: no such table: watermark_readings"}` {
					t.Fatalf("missing WATERMARK evidence dependency: %d %s", w.Code, w.Body.String())
				}
			}
		})
	}
}
