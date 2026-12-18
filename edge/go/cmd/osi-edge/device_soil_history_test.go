package main

import (
	"encoding/json"
	"testing"
)

// The soil card labels old samples using the current depths. Explicit
// Chameleon depths override the generic map until cleared.
func TestDeviceSoilHistoryReadback(t *testing.T) {
	const eui = "A840410000000002"
	b, _ := newHistoryCardsBackend(t, "0",
		`UPDATE devices SET temp_enabled=0, dendro_enabled=0 WHERE deveui='`+eui+`'`,
		`UPDATE device_data SET swt_3=55 WHERE deveui='`+eui+`'`)
	token := historySessionToken(t, 1, "farmer")
	put := func(route, body string) {
		t.Helper()
		w := historyPreferenceRequest(b, "PUT", "/api/devices/"+eui+"/"+route, token, "application/json", body)
		if w.Code != 200 {
			t.Fatalf("PUT %s: %d %s", route, w.Code, w.Body)
		}
	}
	type channel struct {
		DeviceSourceID, ChannelKey, MetadataBasis, Unit string
		DepthCm                                         *float64
		Value                                           float64
		Points                                          []struct{ Value float64 }
	}
	check := func(first float64, third bool) {
		t.Helper()
		body := historyCardsBody(t, b, historyCardDataZone+historyCardsSoil+"/data?aggregation=raw&"+historyCardDataJune, 1, "farmer")
		var card struct{ Series, Profiles []channel }
		if err := json.Unmarshal([]byte(body), &card); err != nil {
			t.Fatal(err)
		}
		want := map[string]float64{"swt_1": first, "swt_2": 40}
		if third {
			want["swt_3"] = 65
		}
		for name, channels := range map[string][]channel{"series": card.Series, "profiles": card.Profiles} {
			depths := map[string]float64{}
			for _, c := range channels {
				if c.DeviceSourceID != historyCardDataLSN50 {
					continue
				}
				if c.DepthCm == nil || c.MetadataBasis != "current_configuration" || c.Unit != "kPa" {
					t.Fatalf("%s metadata: %+v", name, c)
				}
				depths[c.ChannelKey] = *c.DepthCm
				value := c.Value
				if name == "series" {
					if len(c.Points) != 1 {
						t.Fatalf("%s points: %+v", c.ChannelKey, c.Points)
					}
					value = c.Points[0].Value
				}
				expected := 100.0
				if c.ChannelKey == "swt_3" {
					expected = 55
				}
				historyCardDataEqual(t, name+" "+c.ChannelKey+" kPa", value, expected)
			}
			historyCardDataEqual(t, name+" depths", depths, want)
		}
	}
	put("soil-moisture-depths", `{"soilMoistureProbeDepths":{"swt_1":20,"swt_2":40}}`)
	check(20, false)
	put("chameleon", `{"enabled":true}`)
	put("chameleon/depth", `{"chameleonSwt1DepthCm":22.5,"chameleonSwt3DepthCm":65}`)
	check(22.5, true)
	put("chameleon/depth", `{"chameleonSwt1DepthCm":null}`)
	check(20, true)
	put("chameleon", `{"enabled":false}`)
	check(20, false)
	var stored float64
	if err := b.db.QueryRowContext(t.Context(), "SELECT swt_3 FROM device_data WHERE deveui=?", eui).Scan(&stored); err != nil || stored != 55 {
		t.Fatalf("stored SWT3 = %g, err=%v", stored, err)
	}
}
