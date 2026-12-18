package main

import (
	"encoding/binary"
	"math"

	"osi-edge/internal/jsnum"
	"osi-edge/internal/jsvalue"
)

// The three 200SS segments return positive tension in kPa.
func wmTension(ohm, temp float64) (float64, bool) {
	r := ohm / 1000
	td := 1 + .018*(temp-24)
	var k float64
	switch {
	case ohm <= 550:
		return 0, true
	case ohm <= 1000:
		k = (23.156*r - 12.736) * td
	case ohm <= 8000:
		k = (3.213*r + 4.093) / (1 - .009733*r - .01205*temp)
	default:
		k = 2.246 + 5.239*r*td + .06756*r*r*td*td
	}
	return jsnum.Round(k*10) / 10, k >= 0 && k <= 200
}

// Output order follows calibration.js CHANNEL_RESULT_COLUMNS. Preserve
// diagnostic bounds separately from the selected canonical estimate.
func wmChannel(frame []byte, i int, cal jsvalue.Value) []any {
	out := make([]any, 8)
	finish := func(status string) []any { out[6] = status; return out }
	word := binary.BigEndian.Uint16
	p := frame[9+i*9:]
	if p[0]&0x1b != 0 {
		return finish("invalid_sample")
	}
	for _, j := range []int{1, 3, 5, 7} {
		if word(p[j:]) > 4095 {
			return finish("invalid_sample")
		}
	}
	fwd, rev := word(p[3:]), word(p[7:])
	if fwd >= 4087 || rev <= 8 {
		return finish("open")
	}
	var coeff [4]float64
	for j := range coeff {
		x := cal.Get(watermarkCalibrationFields[i*4+j]).MustNumber()
		if math.IsNaN(x) || x != 0 && x < 2.2250738585072014e-308 || j < 2 && (x < 25000 || x > 65000) || j >= 2 && x > 500 {
			return finish("calibration_required")
		}
		coeff[j] = x
	}
	up, down, sf, sr := coeff[0], coeff[1], coeff[2], coeff[3]
	xf, xr := float64(fwd)/4095, float64(rev)/4095
	af, ar := (1-xf)/up, xr/down
	r := (xf + 1 - xr - af*sf - ar*sr) / (af + ar)
	out[0] = jsnum.Round(up*xf/(1-xf) - sf)
	out[1] = jsnum.Round(down*(1-xr)/xr - sr)
	if mv := word(frame[2:]); mv > 0 {
		out[3] = jsnum.Round((xf-af*(r+sf))*float64(mv)*10) / 10
	}
	raw := int16(word(frame[4:]))
	temp := float64(raw) / 100
	missing := frame[8]&7 != 2 || raw == -32768
	if rev == 4095 || fwd == 0 {
		out[4] = jsnum.Round(r)
		if r < 300 {
			return finish("short_suspected")
		}
		if r > 550 {
			if !missing && temp >= 0 && temp <= 50 {
				if k, ok := wmTension(r, temp); ok {
					// At warm temperatures the segment transition can drop sharply.
					if r > 8000 {
						edge, _ := wmTension(8000, temp)
						k = math.Max(edge, k)
					}
					out[5], out[7] = k, k
				}
			}
			return finish("wet_offset_clipped")
		}
	} else {
		out[2] = jsnum.Round(r)
		if r < 300 {
			return finish("short")
		}
	}
	if missing {
		return finish("temperature_missing")
	}
	if temp < 0 || temp > 50 {
		return finish("temperature_out_of_range")
	}
	k, ok := wmTension(r, temp)
	if !ok {
		return finish("outside_200ss_range")
	}
	out[7] = k
	if r <= 550 {
		return finish("saturated")
	}
	if p[0]&4 != 0 {
		return finish("unsettled")
	}
	return finish("ok")
}
