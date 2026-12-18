package main

// osi-sdi12-normalize: probe-profile parsing (index.js normalize and
// validateSentekLayout, and tensiomark-live.js).

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"osi-edge/internal/jsnum"
	"osi-edge/internal/jsvalue"
)

var (
	sdi12ValuesRE    = regexp.MustCompile(`^([+-]\d+(?:\.\d+)?)+$`)
	sdi12ValueRE     = regexp.MustCompile(`[+-]\d+(?:\.\d+)?`)
	sdi12SuffixRE    = regexp.MustCompile(`_\d+$`)
	sdi12RecordRE    = regexp.MustCompile(`^([0-9A-Za-z])([+-][0-9]+\.[0-9]+)([+-][0-9]+\.[0-9]+)\r\n$`)
	sdi12TensioIDRE  = regexp.MustCompile(`^11TENSIOMARK_2Vh_10A[0-9]{5}$`)
	sdi12SensorTypes = map[string]bool{"ENVIROSCAN": true, "TRISCAN": true}
)

type sdi12Channel struct {
	name  string
	value float64
}

type sdi12Unknown struct {
	name  string
	value jsvalue.Value
}

// sdi12Reading is a normalizer result. Every channel name is also its
// device_data column.
type sdi12Reading struct {
	channels   []sdi12Channel
	unknown    []sdi12Unknown
	recordedAt jsvalue.Value
	noResponse bool
	tensiomark *sdi12Evidence
}

func (r *sdi12Reading) add(name string, value float64) {
	r.channels = append(r.channels, sdi12Channel{name, value})
}

func (r *sdi12Reading) refuse(name string, value jsvalue.Value) {
	r.unknown = append(r.unknown, sdi12Unknown{name, value})
}

type sdi12Sensor struct {
	channel, position, depth int
	kind                     string
}

type sdi12Layout struct {
	address string
	sensors []sdi12Sensor // in response position order
	triScan bool
}

// value is the canonical layout object the recipe hash covers.
func (l sdi12Layout) value() jsvalue.Value {
	p := jsvalue.Property
	sensors := make([]jsvalue.Value, len(l.sensors))
	for i, sensor := range l.sensors {
		sensors[i] = jsvalue.Obj(p("channel", jsvalue.Num(float64(sensor.channel))),
			p("response_position", jsvalue.Num(float64(sensor.position))),
			p("depth_cm", jsvalue.Num(float64(sensor.depth))), p("type", jsvalue.Str(sensor.kind)))
	}
	return jsvalue.Obj(p("version", jsvalue.Num(1)), p("address", jsvalue.Str(l.address)), p("sensors", jsvalue.Arr(sensors...)))
}

// sdi12Parsed is a layout given as stored JSON text or as an object.
func sdi12Parsed(value jsvalue.Value) (jsvalue.Value, bool) {
	if value.Kind != jsvalue.String {
		return value, true
	}
	parsed, err := jsvalue.Parse([]byte(value.MustString()))
	return parsed, err == nil
}

func sdi12Keys(value jsvalue.Value, keys ...string) bool {
	if value.Kind != jsvalue.Object || len(value.Fields) != len(keys) {
		return false
	}
	for _, key := range keys {
		if value.Get(key).Kind == jsvalue.Undefined {
			return false
		}
	}
	return true
}

func sdi12Range(value jsvalue.Value, low, high float64) bool {
	return sdi12Integer(value) && value.Num >= low && value.Num <= high
}

// sdi12SentekLayout is validateSentekLayout; the second result is its error
// code, empty when the layout is valid.
func sdi12SentekLayout(input jsvalue.Value) (sdi12Layout, string) {
	var layout sdi12Layout
	value, ok := sdi12Parsed(input)
	if !ok {
		return layout, "invalid_json"
	}
	if value.Kind != jsvalue.Object {
		return layout, "object_required"
	}
	if !sdi12Keys(value, "address", "sensors", "version") {
		return layout, "unexpected_layout_fields"
	}
	if version := value.Get("version"); version.Kind != jsvalue.Number || version.Num != 1 {
		return layout, "unsupported_version"
	}
	address := value.Get("address")
	if address.Kind != jsvalue.String || !sdi12Address.MatchString(address.MustString()) {
		return layout, "invalid_address"
	}
	sensors := value.Get("sensors")
	if sensors.Kind != jsvalue.Array || len(sensors.List) < 1 || len(sensors.List) > 10 {
		return layout, "sensor_count"
	}
	layout.address = address.MustString()
	channels, positions, depths := map[float64]bool{}, map[float64]bool{}, map[float64]bool{}
	for _, sensor := range sensors.List {
		if sensor.Kind != jsvalue.Object {
			return layout, "invalid_sensor"
		}
		if !sdi12Keys(sensor, "channel", "depth_cm", "response_position", "type") {
			return layout, "unexpected_sensor_fields"
		}
		channel, position, depth, kind := sensor.Get("channel"), sensor.Get("response_position"), sensor.Get("depth_cm"), sensor.Get("type")
		if !sdi12Range(channel, 1, 10) || channels[channel.Num] {
			return layout, "invalid_channel"
		}
		if !sdi12Range(position, 1, 10) || positions[position.Num] {
			return layout, "invalid_response_position"
		}
		if !sdi12Range(depth, 1, 1000) || depths[depth.Num] {
			return layout, "invalid_depth"
		}
		if kind.Kind != jsvalue.String || !sdi12SensorTypes[kind.MustString()] {
			return layout, "invalid_sensor_type"
		}
		channels[channel.Num], positions[position.Num], depths[depth.Num] = true, true, true
		layout.sensors = append(layout.sensors, sdi12Sensor{int(channel.Num), int(position.Num), int(depth.Num), kind.MustString()})
		layout.triScan = layout.triScan || kind.MustString() == "TRISCAN"
	}
	slices.SortFunc(layout.sensors, func(a, b sdi12Sensor) int { return a.position - b.position })
	for i := range layout.sensors {
		if !positions[float64(i+1)] {
			return layout, "non_contiguous_response_positions"
		}
	}
	return layout, ""
}

type sdi12Entry struct {
	index     int
	channel   string
	transform string
}

type sdi12Profile struct {
	expected int // 0 means a variable count
	values   []sdi12Entry
	variable bool // remaps its entries to a learned count
}

func sdi12Seq(n int) []sdi12Entry {
	out := make([]sdi12Entry, n)
	for i := range out {
		out[i] = sdi12Entry{index: i, channel: "vwc_" + strconv.Itoa(i+1)}
	}
	return out
}

var sdi12Profiles = map[string]sdi12Profile{
	"GENERIC_VWC":       {values: sdi12Seq(8)},
	"SENTEK_ENVIROSCAN": {values: sdi12Seq(8), variable: true},
	"DELTAT_PR2_4":      {values: sdi12Seq(8), variable: true},
	"DELTAT_PR2_6":      {values: sdi12Seq(8), variable: true},
	"TENSIOMARK":        {expected: 2, values: []sdi12Entry{{0, "swt_1", "pf_to_kpa"}, {1, "soil_temp_1", ""}}},
	"IMKO_PICO64":       {expected: 2, values: []sdi12Entry{{0, "vwc_1", ""}, {1, "soil_temp_1", ""}}},
	"HYDRASCOUT": {expected: 6, values: []sdi12Entry{
		{0, "vwc_1", ""}, {1, "soil_temp_1", ""}, {2, "soil_ec_1", ""},
		{3, "vwc_2", ""}, {4, "soil_temp_2", ""}, {5, "soil_ec_2", ""}}},
}

func sdi12KPa(pf float64) (float64, bool) {
	kpa := math.Pow(10, pf-1)
	return kpa, !math.IsNaN(kpa) && !math.IsInf(kpa, 0) && kpa > 0
}

// sdi12Apply is applyValue: transform, clamp or bound, and round to 2 dp.
func sdi12Apply(entry sdi12Entry, raw float64) (float64, string) {
	v := raw
	switch entry.transform {
	case "pf_to_kpa":
		kpa, ok := sdi12KPa(v)
		if !ok {
			return 0, "not_finite"
		}
		v = kpa
	case "sentek_sf_to_vwc":
		// Sentek's default moisture curve: SF = A * VWC^B + C.
		const a, b, c = 0.1957, 0.404, 0.02852
		switch {
		case math.IsNaN(v) || math.IsInf(v, 0) || v < 0:
			v = math.NaN()
		case v <= c:
			v = 0
		default:
			v = math.Pow((v-c)/a, 1/b)
		}
	}
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return 0, "not_finite"
	}
	low, high := math.Inf(-1), math.Inf(1)
	switch sdi12SuffixRE.ReplaceAllString(entry.channel, "") {
	case "swt":
		v = min(300, max(0, v))
	case "vwc":
		low, high = 0, 100
	case "soil_vic":
		low = 0
	case "soil_temp":
		low, high = -30, 70
	case "soil_ec":
		low, high = 0, 100000
	}
	if v < low || v > high {
		return 0, "out_of_range"
	}
	return jsnum.Round(v*100) / 100, ""
}

func sdi12LearnedCount(row jsvalue.Value) (int, bool) {
	value := row.Get("sdi12_value_count")
	if !sdi12Integer(value) {
		return 0, false
	}
	return int(value.Num), true
}

// sdi12ResolvedCount is resolveCount; 0 means any count.
func sdi12ResolvedCount(profile sdi12Profile, row jsvalue.Value) int {
	if profile.expected != 0 {
		return profile.expected
	}
	if learned, ok := sdi12LearnedCount(row); ok && learned >= 1 && learned <= 8 {
		return learned
	}
	return 0
}

// sdi12Normalize is normalize over the config row. A configured Tensiomark
// layout never reaches it: the writer reads the original bytes instead.
func sdi12Normalize(decoded, row, recordedAt jsvalue.Value) sdi12Reading {
	reading := sdi12Reading{recordedAt: recordedAt}
	raw := ""
	if data := decoded.Get("data_sum"); data.Kind == jsvalue.String {
		raw = jsvalue.Trim(data.MustString())
	}
	if bat := decoded.Get("BatV"); bat.Kind == jsvalue.Number {
		reading.add("bat_v", bat.Num)
	}
	id := row.Get("sdi12_probe_profile")
	var profile sdi12Profile
	found := false
	if id.Kind == jsvalue.String {
		profile, found = sdi12Profiles[id.MustString()]
	}
	evidence := raw
	if evidence == "" {
		evidence = "(empty)"
	}
	whole := jsvalue.Str(raw)

	switch {
	case raw == "NULL" || raw == "":
		reading.noResponse = true
		return reading
	case !found:
		reading.refuse("sdi12_unconfigured", jsvalue.Str(evidence))
		return reading
	case sdi12Is(id, "TENSIOMARK"):
		reading.refuse("sdi12_tensiomark_unqualified", decoded.Get("data_sum"))
		return reading
	}

	var values []float64
	if sdi12ValuesRE.MatchString(raw) {
		for _, token := range sdi12ValueRE.FindAllString(raw, -1) {
			value, _ := strconv.ParseFloat(token, 64) // overflow parses as infinity, as parseFloat
			values = append(values, value)
		}
	}
	var layout sdi12Layout
	layoutError, hasLayout := "", false
	if stored := row.Get("sdi12_channel_layout_json"); sdi12Is(id, "SENTEK_ENVIROSCAN") && !zoneEnvNullish(stored) {
		layout, layoutError = sdi12SentekLayout(stored)
		hasLayout = true
	}
	expected := 0
	if !hasLayout || layoutError != "" {
		expected = sdi12ResolvedCount(profile, row)
	}

	switch {
	case values == nil:
		reading.refuse("unparseable_sdi12", jsvalue.Str(evidence))
	case hasLayout && layoutError != "":
		reading.refuse("sdi12_layout_invalid", jsvalue.Str(layoutError))
	case hasLayout && layout.triScan:
		sdi12Mixed(&reading, layout, values, whole)
	case hasLayout && len(values) != len(layout.sensors):
		reading.refuse("sdi12_layout_value_count", whole)
	case expected != 0 && len(values) != expected:
		// A glued address digit or a truncated response must never produce a
		// partial write.
		reading.refuse("sdi12_value_count", whole)
	default:
		entries := profile.values
		if hasLayout {
			entries = make([]sdi12Entry, len(layout.sensors))
			for i, sensor := range layout.sensors {
				entries[i] = sdi12Entry{index: sensor.position - 1, channel: "vwc_" + strconv.Itoa(sensor.channel)}
			}
		} else if learned, ok := sdi12LearnedCount(row); ok && learned >= 1 && learned <= 8 && profile.variable {
			entries = sdi12Seq(learned)
		}
		for _, entry := range entries {
			if entry.index >= len(values) {
				continue
			}
			value, failure := sdi12Apply(entry, values[entry.index])
			if failure != "" {
				reading.refuse(entry.channel+":"+failure, jsvalue.Num(values[entry.index]))
				continue
			}
			reading.add(entry.channel, value)
		}
	}
	return reading
}

// sdi12Mixed is the production recipe contract: all VWC values in response
// order, then the salinity group of the TriSCAN modules in that order. One bad
// value rejects the whole group.
func sdi12Mixed(reading *sdi12Reading, layout sdi12Layout, values []float64, whole jsvalue.Value) {
	var triScan []sdi12Sensor
	for _, sensor := range layout.sensors {
		if sensor.kind == "TRISCAN" {
			triScan = append(triScan, sensor)
		}
	}
	if len(values) == len(layout.sensors) {
		// A VWC-only vector does not prove the salinity command ran.
		reading.refuse("sdi12_vic_framing_unverified", whole)
		return
	}
	if len(values) != len(layout.sensors)+len(triScan) {
		reading.refuse("sdi12_vic_value_count", whole)
		return
	}
	var entries []sdi12Entry
	for _, sensor := range layout.sensors {
		entry := sdi12Entry{index: sensor.position - 1, channel: "vwc_" + strconv.Itoa(sensor.channel)}
		if sensor.kind == "TRISCAN" {
			entry.transform = "sentek_sf_to_vwc"
		}
		entries = append(entries, entry)
	}
	for i, sensor := range triScan {
		entries = append(entries, sdi12Entry{index: len(layout.sensors) + i, channel: "soil_vic_" + strconv.Itoa(sensor.channel)})
	}
	var channels []sdi12Channel
	for _, entry := range entries {
		value, failure := sdi12Apply(entry, values[entry.index])
		if failure != "" {
			reading.refuse("sdi12_vic_"+entry.channel+":"+failure, whole)
			return
		}
		channels = append(channels, sdi12Channel{entry.channel, value})
	}
	reading.channels = append(reading.channels, channels...)
}

// sdi12Tensiomark is a validated Tensiomark layout.
type sdi12Tensiomark struct {
	layout    jsvalue.Value
	hash      string
	addresses []string // in channel order
	channels  []string // "1" or "2", in channel order
}

type sdi12Evidence struct {
	raw, hash, configuration, disposition string
	channels                              []sdi12Channel
	nativePf                              []jsvalue.Field
}

// sdi12TensiomarkLayout is validateTensiomarkLayout.
func sdi12TensiomarkLayout(input jsvalue.Value) (sdi12Tensiomark, bool) {
	var out sdi12Tensiomark
	value, ok := sdi12Parsed(input)
	if !ok || !sdi12Keys(value, "version", "kind", "source_unit", "field_order", "qualification", "sensors") {
		return out, false
	}
	version, sensors := value.Get("version"), value.Get("sensors")
	if version.Kind != jsvalue.Number || version.Num != 1 || !sdi12Is(value.Get("kind"), "tensiomark") ||
		!sdi12Is(value.Get("source_unit"), "pF") || !sdi12Is(value.Get("field_order"), "temperature_pf") ||
		!sdi12Is(value.Get("qualification"), "bench_observed") ||
		sensors.Kind != jsvalue.Array || len(sensors.List) < 1 || len(sensors.List) > 2 {
		return out, false
	}
	addresses, channels := map[string]bool{}, map[float64]bool{}
	for _, sensor := range sensors.List {
		if !sdi12Keys(sensor, "address", "channel", "identity", "depth_cm", "calibration_range") {
			return out, false
		}
		address, channel, identity, depth := sensor.Get("address"), sensor.Get("channel"), sensor.Get("identity"), sensor.Get("depth_cm")
		if address.Kind != jsvalue.String || !sdi12Address.MatchString(address.MustString()) || addresses[address.MustString()] ||
			!sdi12Range(channel, 1, 2) || channels[channel.Num] || identity.Kind != jsvalue.String {
			return out, false
		}
		rest, prefixed := strings.CutPrefix(identity.MustString(), address.MustString())
		if !prefixed || !sdi12TensioIDRE.MatchString(rest) ||
			(depth.Kind != jsvalue.Null && !sdi12Range(depth, 1, 1000)) ||
			!sdi12Is(sensor.Get("calibration_range"), "unverified") {
			return out, false
		}
		addresses[address.MustString()], channels[channel.Num] = true, true
	}
	ordered := slices.Clone(sensors.List)
	slices.SortFunc(ordered, func(a, b jsvalue.Value) int { return int(a.Get("channel").Num - b.Get("channel").Num) })
	p := jsvalue.Property
	canonical := make([]jsvalue.Value, len(ordered))
	for i, sensor := range ordered {
		canonical[i] = jsvalue.Obj(p("address", sensor.Get("address")), p("channel", sensor.Get("channel")),
			p("identity", sensor.Get("identity")), p("depth_cm", sensor.Get("depth_cm")),
			p("calibration_range", sensor.Get("calibration_range")))
		out.addresses = append(out.addresses, sensor.Get("address").MustString())
		out.channels = append(out.channels, sensor.Get("channel").MustString())
	}
	out.layout = jsvalue.Obj(p("version", jsvalue.Num(1)), p("kind", jsvalue.Str("tensiomark")),
		p("source_unit", jsvalue.Str("pF")), p("field_order", jsvalue.Str("temperature_pf")),
		p("qualification", jsvalue.Str("bench_observed")), p("sensors", jsvalue.Arr(canonical...)))
	out.hash = sdi12SHA256(out.layout)
	return out, true
}

func sdi12JSON(value jsvalue.Value) string {
	text, _ := jsvalue.Stringify(value) // fails only past the encoder's limits
	return string(text)
}

func sdi12SHA256(value jsvalue.Value) string {
	hash := sha256.Sum256([]byte(sdi12JSON(value)))
	return hex.EncodeToString(hash[:])
}

// sdi12NormalizeTensiomarkUplink validates the original bytes: the shared codec
// can turn a malformed response into valid numeric text.
func sdi12NormalizeTensiomarkUplink(up *sdi12Uplink, layout sdi12Tensiomark) sdi12Reading {
	reading := sdi12Reading{recordedAt: up.recordedAt}
	raw := ""
	reject := func(disposition string) sdi12Reading {
		reading.tensiomark = &sdi12Evidence{raw: raw, hash: layout.hash, configuration: sdi12JSON(layout.layout),
			disposition: disposition, channels: reading.channels}
		return reading
	}
	if up.payloadBase64.Kind != jsvalue.String {
		return reject("rejected_framing")
	}
	encoded := up.payloadBase64.MustString()
	if encoded == "" || len(encoded) > 4096 {
		return reject("rejected_framing")
	}
	data, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil || base64.StdEncoding.EncodeToString(data) != encoded {
		return reject("rejected_framing")
	}
	if len(data) >= 2 {
		reading.add("bat_v", float64((int(data[0])<<8|int(data[1]))&0x7fff)/1000)
	}
	var body []byte
	if len(data) >= 3 {
		body = data[3:]
	}
	raw = jsvalue.Latin1(string(body))
	if up.port != 2 || len(data) < 3 || data[2] != 1 {
		return reject("rejected_framing")
	}
	if len(body) > 0 && body[0] >= 0xf0 {
		// Each wrapper holds one command's complete response, not a fragment.
		var parts [][]byte
		slots := map[byte]bool{}
		for offset := 0; offset < len(body); {
			marker := body[offset]
			if marker < 0xf1 || offset+2 > len(body) || slots[marker] {
				return reject("rejected_framing")
			}
			slots[marker] = true
			length := int(body[offset+1])
			offset += 2
			if offset+length > len(body) {
				return reject("rejected_framing")
			}
			parts = append(parts, body[offset:offset+length])
			offset += length
		}
		var joined []byte
		for _, part := range parts {
			joined = append(joined, part...)
		}
		raw = jsvalue.Latin1(string(joined))
		for _, part := range parts {
			if !sdi12RecordRE.MatchString(jsvalue.Latin1(string(part))) {
				return reject("rejected_framing")
			}
		}
	}
	return sdi12TensiomarkText(reading, raw, layout)
}

// sdi12TensiomarkText is normalizeTensiomarkUplink's text stage,
// normalizeTensiomark. reading holds only the retained bat_v.
func sdi12TensiomarkText(reading sdi12Reading, raw string, layout sdi12Tensiomark) sdi12Reading {
	finish := func(disposition string, nativePf []jsvalue.Field) sdi12Reading {
		reading.tensiomark = &sdi12Evidence{raw: raw, hash: layout.hash, configuration: sdi12JSON(layout.layout),
			disposition: disposition, channels: reading.channels, nativePf: nativePf}
		return reading
	}
	if raw == "" || raw == "NULL" {
		reading.noResponse = true
		return finish("rejected_framing", nil)
	}
	body, terminated := strings.CutSuffix(raw, "\r\n")
	if !terminated {
		return finish("rejected_framing", nil)
	}
	type record struct {
		temperature, pf float64
		token           string
	}
	records := map[string]record{}
	for _, line := range strings.Split(body, "\r\n") {
		match := sdi12RecordRE.FindStringSubmatch(line + "\r\n")
		if match == nil {
			return finish("rejected_framing", nil)
		}
		if _, repeated := records[match[1]]; repeated {
			return finish("rejected_addresses", nil)
		}
		temperature, _ := strconv.ParseFloat(match[2], 64)
		pf, _ := strconv.ParseFloat(match[3], 64)
		records[match[1]] = record{temperature, pf, match[3]}
	}
	if len(records) != len(layout.addresses) {
		return finish("rejected_addresses", nil)
	}
	for _, address := range layout.addresses {
		if _, found := records[address]; !found {
			return finish("rejected_addresses", nil)
		}
	}
	var channels []sdi12Channel
	var nativePf []jsvalue.Field
	for i, address := range layout.addresses {
		r := records[address]
		kpa, ok := sdi12KPa(r.pf)
		if !ok || r.temperature < -40 || r.temperature > 80 || r.temperature == -99.88 || r.pf < 0 || r.pf > 7 {
			return finish("rejected_values", nil)
		}
		channels = append(channels, sdi12Channel{"soil_temp_" + layout.channels[i], r.temperature},
			sdi12Channel{"swt_" + layout.channels[i], kpa})
		nativePf = append(nativePf, jsvalue.Property("swt_"+layout.channels[i], jsvalue.Str(r.token)))
	}
	reading.channels = append(reading.channels, channels...)
	return finish("accepted", nativePf)
}
