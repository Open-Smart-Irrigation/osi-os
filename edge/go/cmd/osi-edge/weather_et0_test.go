package main

import (
	"encoding/json"
	"math"
	"os"
	"testing"
	"time"

	"osi-edge/internal/jsvalue"
)

type etHourInput struct {
	HourStartUTC                              time.Time
	TMeanC, RhPct, WindSpeedMs, SolarRadMjM2h float64
}

type etInput struct {
	etHourInput
	WindHeightM, ElevationM, LatDeg, LonDeg, TMinC, TMaxC float64
	DayOfYear                                             int
	NightRsRso                                            *float64
	Hours                                                 []etHourInput
}

func (in etInput) sun() agronomySun {
	return daySun(&weatherLocation{latitude: in.LatDeg, longitude: in.LonDeg}, time.Date(2026, 1, in.DayOfYear, 0, 0, 0, 0, time.UTC))
}

func TestWeatherET0Vectors(t *testing.T) {
	data, err := os.ReadFile("../../../../docs/contracts/agronomy/et0-vectors.json")
	if err != nil {
		t.Fatal(err)
	}
	var vectors struct {
		Fao56Hourly, Hargreaves []struct {
			Name                 string
			Input                etInput
			Et0Mm, Tolerance     float64
			Terms, TermTolerance map[string]float64
		}
		Fao56HourlyDays []struct {
			Name                    string
			Input                   etInput
			SumMm, Et0Mm, LastRsRso float64
			Hourly                  []struct {
				HourStartUTC time.Time
				Et0Mm        float64
				SunUp        bool
				RsRsoSource  string
			}
		}
		ElevationFromPressure []struct{ PressureKpa, ElevationM float64 }
	}
	if err = json.Unmarshal(data, &vectors); err != nil {
		t.Fatal(err)
	}
	if len(vectors.Fao56Hourly) != 5 || len(vectors.Fao56HourlyDays) != 1 || len(vectors.Hargreaves) != 6 || len(vectors.ElevationFromPressure) != 3 {
		t.Fatal("unexpected vector counts")
	}
	near := func(name string, got, want, tol float64) {
		t.Helper()
		if !(math.Abs(got-want) <= tol) {
			t.Errorf("%s: %.12g want %.12g ± %g", name, got, want, tol)
		}
	}
	// Tolerances for the sections without explicit tolerances follow et0.test.js.
	for _, v := range vectors.ElevationFromPressure {
		near("elevation", elevationFromPressure(v.PressureKpa), v.ElevationM, 0.05)
	}
	for _, v := range vectors.Hargreaves {
		d := stationDay{low: v.Input.TMinC, high: v.Input.TMaxC}
		near(v.Name, d.hargreaves(v.Input.sun()), v.Et0Mm, 0.005)
	}
	for _, v := range vectors.Fao56Hourly {
		in := v.Input
		night := 0.5
		if in.NightRsRso != nil {
			night = *in.NightRsRso
		}
		h, ok := in.sun().hourlyTerms(in.HourStartUTC.Hour(), in.TMeanC, in.RhPct, windAtTwoMetres(in.WindSpeedMs, in.WindHeightM), in.SolarRadMjM2h, in.ElevationM, night)
		if !ok {
			t.Fatal(v.Name)
		}
		near(v.Name, h.mm(), v.Et0Mm, v.Tolerance)
		terms := map[string]float64{"delta": h.delta, "gamma": h.gamma, "es": h.es, "ea": h.ea, "omega": h.omega, "ra": h.ra, "rso": h.rso, "rns": h.rns, "rsRso": h.rsRso, "rnl": h.rnl, "rn": h.rn, "g": h.g, "radTerm": h.radTerm, "aeroTerm": h.aeroTerm}
		for k, want := range v.Terms {
			tol := v.Tolerance
			if v.TermTolerance != nil {
				tol = v.TermTolerance["default"]
				if exact, ok := v.TermTolerance[k]; ok {
					tol = exact
				}
			}
			got, ok := terms[k]
			if !ok {
				t.Fatal(k)
			}
			near(v.Name+"."+k, got, want, tol)
		}
	}
	for _, v := range vectors.Fao56HourlyDays {
		in := v.Input
		if len(v.Hourly) != 24 || len(in.Hours) != 24 {
			t.Fatal(v.Name)
		}
		sun := in.sun()
		carry, source, sum := 0.5, "default", 0.0
		rows := weatherHours{}
		var starts []time.Time
		for i, r := range in.Hours {
			at := r.HourStartUTC
			starts = append(starts, at)
			rows[writerHour(at)] = jsvalue.Obj(jsvalue.Property("air_temperature_c", jsvalue.Num(r.TMeanC)), jsvalue.Property("relative_humidity_pct", jsvalue.Num(r.RhPct)), jsvalue.Property("wind_speed_mps", jsvalue.Num(r.WindSpeedMs)), jsvalue.Property("global_radiation_wm2", jsvalue.Num(r.SolarRadMjM2h/0.0036)), jsvalue.Property("sample_count", jsvalue.Num(3)))
			h, ok := sun.hourlyTerms(at.Hour(), r.TMeanC, r.RhPct, windAtTwoMetres(r.WindSpeedMs, in.WindHeightM), r.SolarRadMjM2h, in.ElevationM, carry)
			expected := v.Hourly[i]
			label := source
			if h.sunUp {
				label = "measured"
			}
			if !ok || !at.Equal(expected.HourStartUTC) || h.sunUp != expected.SunUp || label != expected.RsRsoSource {
				t.Fatalf("hour %d: %+v %s", i, h, label)
			}
			if h.carryCandidate {
				carry, source = h.rsRso, "carried"
			}
			near(at.String(), h.mm(), expected.Et0Mm, 1e-4)
			sum += h.mm()
		}
		mm, ok := (stationDay{}).fao56(rows, nil, starts, agronomySun{}, sun, jsvalue.Num(in.ElevationM))
		if !ok {
			t.Fatal(v.Name)
		}
		near(v.Name, mm, v.Et0Mm, 0)
		near("sum", sum, v.SumMm, 1e-4)
		near("last ratio", carry, v.LastRsRso, 1e-4)
	}
}

func TestWeatherKcVectors(t *testing.T) {
	raw, err := os.ReadFile("../../../../docs/contracts/agronomy/kc-vectors.json")
	if err != nil {
		t.Fatal(err)
	}
	vectors, err := jsvalue.Parse(raw)
	if err != nil || len(vectors.List) != 1335 {
		t.Fatalf("crop vectors: %d, %v", len(vectors.List), err)
	}
	for i, v := range vectors.List {
		r := zoneEnvResolveKc(v.Get("cropType"), v.Get("phenologicalStage"), v.Get("stageStartedOn"), zoneEnvString(v.Get("date")))
		for key, value := range map[string]jsvalue.Value{"kc": jsvalue.Num(r.kc), "kcSource": jsvalue.Str(r.source), "cropId": r.cropID, "stage": r.stage, "kcStageDay": r.stageDay, "stageOverrun": r.stageOverrun} {
			if got, want := weatherStringify(t, value), weatherStringify(t, v.Get(key)); got != want {
				t.Fatalf("crop vector %d %s: %s want %s", i, key, got, want)
			}
		}
	}
}
