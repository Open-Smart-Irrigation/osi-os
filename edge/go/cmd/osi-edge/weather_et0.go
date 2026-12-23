package main

// Hourly FAO-56 and the temperature fallback follow osi-agronomy-daily/et0.js.
// Solar geometry uses the local day of year and the UTC hour midpoint.
import (
	"math"
	"time"

	"osi-edge/internal/jsvalue"
)

// Explicit conversions round products before addition on arm64. Keep the
// factor order from et0.js, including the declination terms of radiation.
type agronomySun struct {
	lon, sunset, sinPhi, sinDecl, cosTerm, scale, correction float64
}

func daySun(loc *weatherLocation, day time.Time) agronomySun {
	n := float64(day.YearDay())
	pi := float64(math.Pi)
	phi := pi / 180 * loc.latitude
	angle := float64(2 * pi / 365 * n)
	decl := 0.409 * math.Sin(angle-1.39)
	b := 2 * pi * (n - 81) / 364
	dr := 1 + float64(0.033*math.Cos(angle))
	return agronomySun{
		lon:    loc.longitude,
		sunset: math.Acos(max(-1, min(1, -math.Tan(phi)*math.Tan(decl)))),
		sinPhi: math.Sin(phi), sinDecl: math.Sin(decl),
		cosTerm:    math.Cos(phi) * math.Cos(decl),
		scale:      720 / pi * 0.082 * dr,
		correction: float64(0.1645*math.Sin(2*b)) - float64(0.1255*math.Cos(b)) - float64(0.025*math.Sin(b)),
	}
}

func (s agronomySun) dailyRadiation() float64 {
	return 2 * s.scale * (float64(s.sunset*s.sinPhi*s.sinDecl) + float64(s.cosTerm*math.Sin(s.sunset)))
}

func (s agronomySun) hourlyRadiation(utc int) (float64, float64) {
	pi := float64(math.Pi)
	a := pi / 12 * (float64(utc) + 0.5 + s.lon/15 + s.correction - 12)
	omega := math.Atan2(math.Sin(a), math.Cos(a))
	lo := max(-s.sunset, min(s.sunset, omega-pi/24))
	hi := max(-s.sunset, min(s.sunset, omega+pi/24))
	integral := float64((hi-lo)*s.sinPhi*s.sinDecl) + float64(s.cosTerm*(math.Sin(hi)-math.Sin(lo)))
	return omega, max(0, s.scale*integral)
}

func fullStationHour(row jsvalue.Value) bool {
	solar := row.Get("global_radiation_wm2")
	return !zoneEnvNullish(row.Get("air_temperature_c")) && !zoneEnvNullish(row.Get("relative_humidity_pct")) &&
		!zoneEnvNullish(row.Get("wind_speed_mps")) && solar.Kind == jsvalue.Number && solar.Num >= 0 && !math.IsInf(solar.Num, 0) && row.Get("sample_count").MustNumber() >= 3
}

type stationDay struct {
	eui                    string
	present, full, temps   int
	complete, tempComplete bool
	low, high, pressure    float64
}
type weatherHours map[string]jsvalue.Value

func stationInputs(eui string, rows weatherHours, starts []time.Time, sun agronomySun) stationDay {
	d := stationDay{eui: eui, low: math.Inf(1), high: math.Inf(-1)}
	var light, pressure float64
	var n int
	plausible := true
	for _, at := range starts {
		r, ok := rows[writerHour(at)]
		if !ok {
			continue
		}
		d.present++
		lo, hi := r.Get("air_temperature_min_c"), r.Get("air_temperature_max_c")
		if !zoneEnvNullish(lo) && !zoneEnvNullish(hi) {
			d.temps++
			d.low = min(d.low, lo.MustNumber())
			d.high = max(d.high, hi.MustNumber())
		}
		if v := r.Get("pressure_hpa"); !zoneEnvNullish(v) {
			n++
			pressure += v.MustNumber()
		}
		if !fullStationHour(r) {
			continue
		}
		d.full++
		luxW := r.Get("global_radiation_wm2").Num
		light += luxW
		if luxW == 0 {
			_, ra := sun.hourlyRadiation(at.Hour())
			if ra > 1 {
				plausible = false
			}
		}
	}
	if n > 0 {
		d.pressure = zoneEnvRounded(pressure/float64(n), 2) / 10
	}
	d.tempComplete = d.temps == len(starts)
	d.complete = d.full == len(starts) && light > 0 && plausible && light*3600/1e6 >= 0.06*sun.dailyRadiation()
	return d
}

type hourlyTerms struct {
	delta, gamma, es, ea, omega, ra, rso, rns, rsRso, rnl, rn, g, radTerm, aeroTerm float64
	sunUp, carryCandidate                                                           bool
}

func (h hourlyTerms) mm() float64 { return h.radTerm + h.aeroTerm }

// Station measurements are at 2 m. Other input heights use the FAO-56
// logarithmic wind profile before computing the aerodynamic term.
func windAtTwoMetres(speed, height float64) float64 {
	if math.Abs(height-2) < 1e-9 {
		return speed
	}
	return speed * 4.87 / math.Log(float64(67.8*height)-5.42)
}

func elevationFromPressure(pressure float64) float64 {
	lapse, exponent := 0.0065, 5.26
	return 293 / lapse * (1 - math.Pow(pressure/101.3, 1/exponent))
}

func (s agronomySun) hourlyTerms(utc int, t, rh, u, solar, z, night float64) (h hourlyTerms, ok bool) {
	pressure := 101.3 * math.Pow((293-float64(0.0065*z))/293, 5.26)
	h.gamma = float64(0.000665 * pressure)
	h.es = float64(0.6108 * math.Exp(17.27*t/(t+237.3)))
	h.delta = 4098 * h.es / math.Pow(t+237.3, 2)
	h.ea = h.es * rh / 100
	h.omega, h.ra = s.hourlyRadiation(utc)
	h.rso = max(1e-4, (0.75+float64(2e-5*z))*h.ra)
	h.rns = float64(0.77 * solar)
	h.rsRso = night
	soilFraction := 0.5
	h.sunUp = math.Abs(h.omega) <= s.sunset
	if h.sunUp {
		h.rsRso = max(0.3, min(1, solar/h.rso))
		h.carryCandidate = h.omega >= s.sunset-0.79 && h.omega <= s.sunset-0.52
		soilFraction = 0.1
	}
	sigma := float64(4.903e-9)
	h.rnl = float64(sigma / 24 * math.Pow(t+273.16, 4) * (0.34 - float64(0.14*math.Sqrt(h.ea))) * (float64(1.35*h.rsRso) - 0.35))
	h.rn = h.rns - h.rnl
	h.g = float64(soilFraction * h.rn)
	denom := h.delta + float64(h.gamma*(1+float64(0.34*u)))
	if !(denom > 0) {
		return h, false
	}
	h.radTerm = float64(0.408 * h.delta * (h.rn - h.g) / denom)
	h.aeroTerm = float64(h.gamma * 37 / (t + 273) * u * (h.es - h.ea) / denom)
	return h, true
}

func (s agronomySun) terms(r jsvalue.Value, utc int, z, night float64) (mm, carry float64, ok bool) {
	temp, rh, wind := r.Get("air_temperature_c"), r.Get("relative_humidity_pct"), r.Get("wind_speed_mps")
	if !fullStationHour(r) || temp.Kind != jsvalue.Number || rh.Kind != jsvalue.Number || wind.Kind != jsvalue.Number || rh.Num < 0 || rh.Num > 100 || wind.Num < 0 || math.IsInf(wind.Num, 0) {
		return 0, night, false
	}
	solar := float64(r.Get("global_radiation_wm2").Num * 0.0036)
	h, ok := s.hourlyTerms(utc, temp.Num, rh.Num, windAtTwoMetres(wind.Num, 2), solar, z, night)
	carry = night
	if h.carryCandidate {
		carry = h.rsRso
	}
	return h.mm(), carry, ok
}

func (d stationDay) fao56(rows weatherHours, prior, starts []time.Time, yesterday, today agronomySun, altitude jsvalue.Value) (float64, bool) {
	z := 0.0
	if !zoneEnvNullish(altitude) && !math.IsNaN(altitude.MustNumber()) && !math.IsInf(altitude.MustNumber(), 0) {
		z = altitude.MustNumber()
	} else if d.pressure > 0 && !math.IsInf(d.pressure, 0) {
		z = elevationFromPressure(d.pressure)
	}
	carry := 0.5
	for _, at := range prior {
		if _, next, ok := yesterday.terms(rows[writerHour(at)], at.Hour(), z, carry); ok {
			carry = next
		}
	}
	sum := 0.0
	for _, at := range starts {
		mm, next, ok := today.terms(rows[writerHour(at)], at.Hour(), z, carry)
		if !ok {
			return 0, false
		}
		carry = next
		sum += mm
	}
	return zoneEnvRounded(max(0, sum), 2), len(starts) > 0
}

func (d stationDay) hargreaves(sun agronomySun) float64 {
	mm := 0.0023 * ((d.high+d.low)/2 + 17.8) * math.Sqrt(d.high-d.low) * (0.408 * sun.dailyRadiation())
	return zoneEnvRounded(max(0, mm), 2)
}
