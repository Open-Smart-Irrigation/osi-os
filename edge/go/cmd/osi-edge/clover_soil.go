package main

import (
	"encoding/base64"
	"encoding/binary"
	"math"

	"osi-edge/internal/jsvalue"
)

const (
	cloverMoistureRecord    = 0x0104
	cloverTemperatureRecord = 0x0202
)

// TEKTELIC T0005978 TRM v2.1, table 3, as in osi-clover-soil. Complete records
// are walked so bytes inside another value cannot pass for a soil header.
var cloverRecordLengths = map[uint16]int{
	0x00BA: 1, 0x00FF: 1, 0x00D3: 1, 0x00BD: 2,
	cloverMoistureRecord: 2, cloverTemperatureRecord: 2,
	0x0302: 2, 0x0367: 2, 0x0402: 2, 0x0467: 2, 0x0504: 2, 0x0604: 2,
	0x0965: 2, 0x0900: 1, 0x0A71: 6, 0x0A00: 1, 0x0B67: 2, 0x0B68: 1, 0x0C67: 2,
}

// Table 4: exclusive lower limits, Dry first and then 0.1 to 1.2 g/g.
var cloverGWCLowerKHz = [...]int{1399, 1396, 1391, 1386, 1381, 1376, 1371, 1366, 1361, 1356, 1351, 1346, 1341}

// cloverSoil holds the three stored columns; nil binds NULL.
type cloverSoil struct{ temperature, ratio, category any }

// readCloverSoil takes soil from the raw frame only: fPort 10, canonical
// base64 and complete known records. Anything else yields no soil at all.
func readCloverSoil(event jsvalue.Value) (soil cloverSoil) {
	port, data := event.Get("fPort"), event.Get("data")
	if port.Kind != jsvalue.Number || port.Num != 10 || data.Kind != jsvalue.String || !data.Truthy() {
		return soil
	}
	text := data.MustString()
	frame, err := base64.StdEncoding.DecodeString(text)
	if err != nil || base64.StdEncoding.EncodeToString(frame) != text {
		return soil
	}

	frequency, voltage := -1, -1
	for len(frame) > 0 {
		if len(frame) < 2 {
			return soil
		}
		header := binary.BigEndian.Uint16(frame)
		length, known := cloverRecordLengths[header]
		if !known || len(frame) < 2+length {
			return soil
		}
		value := frame[2 : 2+length]
		frame = frame[2+length:]
		var target *int
		switch header {
		case cloverMoistureRecord:
			target = &frequency
		case cloverTemperatureRecord:
			target = &voltage
		default:
			continue
		}
		if *target >= 0 {
			return soil
		}
		*target = int(binary.BigEndian.Uint16(value))
	}

	if frequency >= 1322 && frequency <= 1402 {
		bin := 0
		for bin < len(cloverGWCLowerKHz) && frequency <= cloverGWCLowerKHz[bin] {
			bin++
		}
		switch bin {
		case 0:
			soil.category = "Dry"
		case len(cloverGWCLowerKHz):
			soil.category = "Wet"
		default:
			soil.ratio = float64(bin) / 10
		}
	}
	// TRM 2.2.2 takes ln of millivolts. Round the product as JS does before
	// subtracting on FMA-capable CPUs.
	if voltage > 0 {
		soil.temperature = 236.36 - float64(32.46*math.Log(float64(voltage)))
	}
	return soil
}
