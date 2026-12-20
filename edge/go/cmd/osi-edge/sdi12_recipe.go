package main

// osi-sdi12-recipe: the deterministic Dragino SDI-12 recipe compiler, the
// Identify frame and matchProfile of osi-sdi12-normalize. Layout validation
// stays sdi12SentekLayout, so persistence, normalization and deployment share
// one accepted-layout grammar.

import (
	"encoding/base64"
	"encoding/hex"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf16"

	"osi-edge/internal/jsvalue"
)

const (
	sdi12MaxSlots              = 8
	sdi12NormalIntervalSeconds = 1200
	sdi12PowerWindowMS         = 8000
)

var (
	sdi12IdentifyCommand = regexp.MustCompile(`^[0-9A-Za-z]I!$`)
	// /\bSENTEK\b.*\b(XEPI|XPI|IPI)\b/i without Unicode case folding: a
	// non-unicode JavaScript /i never maps a non-ASCII letter to ASCII, and
	// its "." stops at every line terminator.
	sdi12SentekIdentity = regexp.MustCompile(`\b[Ss][Ee][Nn][Tt][Ee][Kk]\b[^\n\r\x{2028}\x{2029}]*\b([Xx][Ee][Pp][Ii]|[Xx][Pp][Ii]|[Ii][Pp][Ii])\b`)
)

type sdi12Slot struct {
	slot         int
	command, cut string
}

// sdi12Canonical is canonicalFromLayout: the validated layout, its depth map
// and its compiled recipe.
type sdi12Canonical struct {
	layout jsvalue.Value
	depths jsvalue.Value
	recipe jsvalue.Value
	hash   string
}

func sdi12Cut(values int) string {
	return strconv.Itoa(3+9*values) + ",2,2~" + strconv.Itoa(1+9*values)
}

func sdi12AddSlot(slots []sdi12Slot, command string, values int) []sdi12Slot {
	return append(slots, sdi12Slot{len(slots) + 1, command, sdi12Cut(values)})
}

func sdi12AddFamily(slots []sdi12Slot, address, first, tenth string, values int) []sdi12Slot {
	if values < 1 {
		return slots
	}
	firstNine := min(values, 9)
	slots = sdi12AddSlot(slots, address+first+"!,1,1,2", min(firstNine, 3))
	if firstNine > 3 {
		slots = sdi12AddSlot(slots, address+"D1!,0,0,2", min(firstNine-3, 3))
	}
	if firstNine > 6 {
		slots = sdi12AddSlot(slots, address+"D2!,0,0,2", firstNine-6)
	}
	if values == 10 {
		slots = sdi12AddSlot(slots, address+tenth+"!,1,1,2", 1)
	}
	return slots
}

func sdi12Frame(purpose string, data []byte) jsvalue.Value {
	p := jsvalue.Property
	return jsvalue.Obj(p("purpose", jsvalue.Str(purpose)),
		p("hex", jsvalue.Str(jsvalue.Upper(hex.EncodeToString(data)))),
		p("base64", jsvalue.Str(base64.StdEncoding.EncodeToString(data))))
}

// sdi12CommandFrame is encodeCommandFrame for the commands this compiler
// writes: "<command>!,a,b,c" with one-byte parameters.
func sdi12CommandFrame(slot int, value string) []byte {
	parts := strings.Split(value, ",")
	payload := []byte(parts[0])
	for _, part := range parts[1:] {
		n, _ := strconv.Atoi(part)
		payload = append(payload, byte(n))
	}
	frame := append([]byte{0xAF, byte(slot), 0x01, byte(len(payload))}, payload...)
	return append(frame, 0x00)
}

// sdi12CutFrame is encodeDataCutFrame for "a,b,c~d". Every value the compiler
// writes is at most 93.
func sdi12CutFrame(slot int, value string) []byte {
	head, last, _ := strings.Cut(value, "~")
	var payload []byte
	for _, part := range append(strings.Split(head, ","), last) {
		n, _ := strconv.Atoi(part)
		payload = append(payload, byte(n))
	}
	frame := append([]byte{0xAF, byte(slot), 0x02, byte(len(payload))}, payload...)
	return append(frame, 0x00)
}

// sdi12Compile is compileSentekRecipe on a validated layout; false when the
// recipe needs more than eight slots.
func sdi12Compile(layout sdi12Layout, hash string) (jsvalue.Value, bool) {
	slots := sdi12AddFamily(nil, layout.address, "M", "M1", len(layout.sensors))
	triScans := 0
	for _, sensor := range layout.sensors {
		if sensor.kind == "TRISCAN" && sensor.position <= 9 {
			triScans++
		}
	}
	slots = sdi12AddFamily(slots, layout.address, "M2", "M3", triScans)
	for _, sensor := range layout.sensors {
		if sensor.position == 10 && sensor.kind == "TRISCAN" {
			slots = sdi12AddSlot(slots, layout.address+"M3!,1,1,2", 1)
		}
	}
	if len(slots) > sdi12MaxSlots {
		return jsvalue.Value{}, false
	}
	frames := []jsvalue.Value{
		sdi12Frame("power_window", []byte{0x07, 0x03, 0x1F, 0x40}),
		sdi12Frame("all_data_mode", []byte{0xAB, 0x01}),
		sdi12Frame("payload_version", []byte{0xAE, 0x02}),
		sdi12Frame("data_uplink", []byte{0xAD, 0x01}),
		sdi12Frame("newline_disabled", []byte{0xA5, 0x00}),
		sdi12Frame("sdi12_timing", []byte{0xA9, 0x0D, 0x09}),
	}
	p := jsvalue.Property
	slotValues := make([]jsvalue.Value, len(slots))
	for i, active := range slots {
		slotValues[i] = jsvalue.Obj(p("slot", jsvalue.Num(float64(active.slot))),
			p("command", jsvalue.Str(active.command)), p("cut", jsvalue.Str(active.cut)))
		number := strconv.Itoa(active.slot)
		frames = append(frames, sdi12Frame("command_"+number, sdi12CommandFrame(active.slot, active.command)),
			sdi12Frame("cut_"+number, sdi12CutFrame(active.slot, active.cut)))
	}
	frames = append(frames, sdi12Frame("clear_unused_tail", []byte{0x09, byte(len(slots) + 1), 0x0F}),
		sdi12Frame("normal_interval", []byte{0x01, 0x00, 0x04, 0xB0}))
	return jsvalue.Obj(
		p("version", jsvalue.Num(2)),
		p("profile", jsvalue.Str("SENTEK_ENVIROSCAN")),
		p("address", jsvalue.Str(layout.address)),
		p("layoutHash", jsvalue.Str(hash)),
		p("normalIntervalSeconds", jsvalue.Num(sdi12NormalIntervalSeconds)),
		p("powerWindowMs", jsvalue.Num(sdi12PowerWindowMS)),
		p("slots", jsvalue.Arr(slotValues...)),
		p("frames", jsvalue.Arr(frames...)),
	), true
}

// sdi12Canonicalize is canonicalFromLayout; false is its invalid_layout.
func sdi12Canonicalize(input jsvalue.Value) (sdi12Canonical, bool) {
	layout, failure := sdi12SentekLayout(input)
	if failure != "" {
		return sdi12Canonical{}, false
	}
	value := layout.value()
	hash := sdi12SHA256(value)
	recipe, ok := sdi12Compile(layout, hash)
	if !ok {
		return sdi12Canonical{}, false
	}
	return sdi12Canonical{layout: value, depths: sdi12LayoutDepths(layout), recipe: recipe, hash: hash}, true
}

// sdi12LayoutDepths is validateSentekLayout's depth map over a canonical
// layout, in response position order.
func sdi12LayoutDepths(layout sdi12Layout) jsvalue.Value {
	depths := jsvalue.Obj()
	for _, sensor := range layout.sensors {
		channel, depth := strconv.Itoa(sensor.channel), jsvalue.Num(float64(sensor.depth))
		depths.Set(jsvalue.Property("vwc_"+channel, depth))
		if sensor.kind == "TRISCAN" {
			depths.Set(jsvalue.Property("soil_vic_"+channel, depth))
		}
	}
	return depths
}

// sdi12IdentifyFrame is encodeIdentifyFrame; false is its throw.
func sdi12IdentifyFrame(command string) ([]byte, bool) {
	if command != "?!" && !sdi12IdentifyCommand.MatchString(command) {
		return nil, false
	}
	frame := append([]byte{0xA8, byte(len(command))}, command...)
	return append(frame, 0x01, 0x01, 0x00), true
}

// sdi12MatchProfile is matchProfile over the shipped profiles: only
// SENTEK_ENVIROSCAN has an identity matcher. The slices count UTF-16 units.
func sdi12MatchProfile(identity jsvalue.Value) string {
	units := identity.Text
	if identity.Kind != jsvalue.String || len(units) < 17 {
		return ""
	}
	haystack := string(utf16.Decode(units[3:11])) + " " + string(utf16.Decode(units[11:17]))
	if sdi12SentekIdentity.MatchString(haystack) {
		return "SENTEK_ENVIROSCAN"
	}
	return ""
}

// sdi12HasTensiomarkLayout is hasTensiomarkLayout of a stored layout.
func sdi12HasTensiomarkLayout(stored jsvalue.Value) bool {
	layout, ok := sdi12Parsed(stored)
	return ok && sdi12Is(layout.Get("kind"), "tensiomark")
}

// sdi12DeepEqual is util.isDeepStrictEqual for parsed JSON: own keys in any
// order, numbers by Object.is.
func sdi12DeepEqual(a, b jsvalue.Value) bool {
	if a.Kind != b.Kind {
		return false
	}
	switch a.Kind {
	case jsvalue.Number:
		return a.Num == b.Num && math.Signbit(a.Num) == math.Signbit(b.Num) || math.IsNaN(a.Num) && math.IsNaN(b.Num)
	case jsvalue.String:
		return slices.Equal(a.Text, b.Text)
	case jsvalue.Boolean:
		return a.Bool == b.Bool
	case jsvalue.Array:
		if len(a.List) != len(b.List) {
			return false
		}
		for i := range a.List {
			if !sdi12DeepEqual(a.List[i], b.List[i]) {
				return false
			}
		}
		return true
	case jsvalue.Object:
		if len(a.Fields) != len(b.Fields) {
			return false
		}
		for _, field := range a.Fields {
			key := string(utf16.Decode(field.Key))
			other := b.Get(key)
			if other.Kind == jsvalue.Undefined || !sdi12DeepEqual(field.Value, other) {
				return false
			}
		}
		return true
	}
	return true
}

// sdi12StoredJSON is parseJson of the commissioning module on a column
// value: null for NULL, an empty string or text that does not parse.
func sdi12StoredJSON(value jsvalue.Value) jsvalue.Value {
	if value.Kind == jsvalue.Undefined || value.Kind == jsvalue.Null ||
		value.Kind == jsvalue.String && len(value.Text) == 0 {
		return jsvalue.Nil()
	}
	parsed, err := jsvalue.Parse([]byte(value.MustString()))
	if err != nil {
		return jsvalue.Nil()
	}
	return parsed
}
