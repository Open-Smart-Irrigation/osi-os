package main

// LoRain frame facts and chain assessment of osi-rain (continuity, wake grid,
// promotion; docs/contracts/rainfall/lorain.md). No database. The chain's own
// repeat detection is left out: claimRainIdentity refuses a repeat or a
// conflict by the same rule before a frame is stored.

import (
	"cmp"
	"math"
	"slices"
	"strings"
	"unicode/utf16"

	"osi-edge/internal/jsnum"
	"osi-edge/internal/jsvalue"
)

const (
	loRainMMPerTip          = 0.5
	loRainGridToleranceS    = 60.0
	loRainReferenceInterval = 900.0
)

// Block lengths after the command byte, as the codec reads them.
var loRainBlockLengths = map[byte]int{0x03: 3, 0x04: 3, 0x06: 3, 0x0a: 4, 0x0b: 4, 0x12: 3}

// The reason an observation carries first.
var loRainReasonOrder = []string{"invalid_tips", "alarm_event", "build_unpinned", "session_reset", "frame_gap",
	"multi_block", "overlap_unqualified", "config_change", "config_mismatch", "received_only"}

// loRainPinnedBuild is an FPort and 0x0A build date (yymmdd) whose counter
// logic is accepted under D9. A gateway has none.
type loRainPinnedBuild struct {
	fPort     float64
	buildDate string
}

// loRainBase64 is Buffer.from(text, 'base64'): characters outside both
// alphabets are skipped and the first '=' ends the input.
func loRainBase64(text string) []byte {
	var out []byte
	var accumulator uint32
	bits := 0
	for _, r := range text {
		if r == '=' {
			break
		}
		var digit rune
		switch {
		case r >= 'A' && r <= 'Z':
			digit = r - 'A'
		case r >= 'a' && r <= 'z':
			digit = r - 'a' + 26
		case r >= '0' && r <= '9':
			digit = r - '0' + 52
		case r == '+' || r == '-':
			digit = 62
		case r == '/' || r == '_':
			digit = 63
		default:
			continue
		}
		accumulator = accumulator<<6 | uint32(digit)
		if bits += 6; bits >= 8 {
			bits -= 8
			out = append(out, byte(accumulator>>bits))
		}
	}
	return out
}

// loRainPayloadBlocks is every `06 81` rain block of a base64 payload, or null
// when the payload is absent or has a layout this reader does not know.
func loRainPayloadBlocks(data jsvalue.Value) jsvalue.Value {
	if zoneEnvNullish(data) || (data.Kind == jsvalue.String && len(data.Text) == 0) {
		return jsvalue.Nil()
	}
	frame := loRainBase64(data.MustString())
	blocks := []jsvalue.Value{}
	for i := 0; i < len(frame); {
		size := loRainBlockLengths[frame[i]]
		if size == 0 || i+1+size > len(frame) {
			return jsvalue.Nil()
		}
		if frame[i] == 0x06 && frame[i+1] == 0x81 {
			blocks = append(blocks, jsvalue.Num(float64(int(frame[i+2])<<8|int(frame[i+3]))))
		}
		i += 1 + size
	}
	return jsvalue.Arr(blocks...)
}

// loRainFacts is what one frame carries; an absent value is null.
type loRainFacts struct {
	hasRain, multiBlock, alarm, hasConfig bool
	tips, blocks                          jsvalue.Value
	confInterval, confHeartbeatWakes      jsvalue.Value
	buildDate                             jsvalue.Value
}

func loRainWhole(n float64) bool { return n == math.Trunc(n) && !math.IsInf(n, 0) }

func loRainPositiveInt(value jsvalue.Value) jsvalue.Value {
	if value.Kind == jsvalue.Number && value.Num > 0 && loRainWhole(value.Num) {
		return value
	}
	return jsvalue.Nil()
}

// loRainInteger is toIntOrNull.
func loRainInteger(value jsvalue.Value) jsvalue.Value {
	if zoneEnvNullish(value) || (value.Kind == jsvalue.String && len(value.Text) == 0) {
		return jsvalue.Nil()
	}
	if n := value.MustNumber(); loRainWhole(n) {
		return jsvalue.Num(n)
	}
	return jsvalue.Nil()
}

func loRainValidTips(value jsvalue.Value) bool {
	return value.Kind == jsvalue.Number && value.Num >= 0 && loRainWhole(value.Num)
}

// loRainFrameFacts reads the decoded object and, for a frame with several rain
// blocks (T16), the payload's own blocks.
func loRainFrameFacts(object, blocks jsvalue.Value) loRainFacts {
	if !object.Truthy() {
		object = jsvalue.Obj()
	}
	has := func(key string) bool {
		return slices.ContainsFunc(object.Fields, func(f jsvalue.Field) bool { return string(utf16.Decode(f.Key)) == key })
	}
	facts := loRainFacts{
		hasRain:            has("rain_tips_delta") || has("rainlevel") || len(blocks.List) > 0,
		multiBlock:         len(blocks.List) > 1,
		alarm:              has("alarm_status"),
		hasConfig:          has("conf_interval") || has("conf_heartbeat") || has("conf_heavyrain") || has("conf_temperature_calibration"),
		tips:               jsvalue.Nil(),
		blocks:             blocks,
		confInterval:       loRainPositiveInt(object.Get("conf_interval")),
		confHeartbeatWakes: loRainPositiveInt(object.Get("conf_heartbeat")),
		buildDate:          jsvalue.Nil(),
	}
	delta := object.Get("rain_tips_delta")
	switch {
	case facts.multiBlock:
		total := 0.0
		for _, block := range blocks.List {
			total += block.MustNumber()
		}
		facts.tips = jsvalue.Num(total)
	case has("rain_tips_delta") && !zoneEnvNullish(delta):
		facts.tips = delta
	case has("rainlevel"):
		if level := object.Get("rainlevel"); level.Kind != jsvalue.Undefined {
			facts.tips = level
		}
	case has("rain_tips_delta"):
	case len(blocks.List) == 1:
		facts.tips = blocks.List[0]
	}
	if facts.tips.Kind == jsvalue.Number && (math.IsInf(facts.tips.Num, 0) || math.IsNaN(facts.tips.Num)) {
		facts.tips = jsvalue.Str(facts.tips.MustString())
	}
	if build := object.Get("fw_version"); build.Kind == jsvalue.Number && build.Num >= 0 && loRainWhole(build.Num) {
		text := build.MustString()
		facts.buildDate = jsvalue.Str(strings.Repeat("0", max(0, 6-len(text))) + text)
	}
	return facts
}

// stored is frameJson: the facts as config_json.frame keeps them.
func (f loRainFacts) stored(fPort jsvalue.Value) jsvalue.Value {
	p := jsvalue.Property
	return jsvalue.Obj(p("fPort", fPort), p("hasRain", jsvalue.Bool(f.hasRain)), p("tipsRaw", f.tips),
		p("multiBlock", jsvalue.Bool(f.multiBlock)), p("rainBlocks", f.blocks), p("alarm", jsvalue.Bool(f.alarm)),
		p("hasConfig", jsvalue.Bool(f.hasConfig)), p("confInterval", f.confInterval),
		p("confHeartbeatWakes", f.confHeartbeatWakes), p("buildDate", f.buildDate))
}

// loRainClass is one frame on its own.
type loRainClass struct {
	kind, status string
	additive     bool
	reasons      []string
}

func loRainClassify(f loRainFacts) loRainClass {
	switch {
	case f.hasRain && !loRainValidTips(f.tips):
		return loRainClass{kind: "ordinary", status: "rejected_invalid", reasons: []string{"invalid_tips"}}
	case f.hasRain:
		out := loRainClass{kind: "ordinary", status: "accepted", additive: true}
		if f.tips.Num == 0 && !f.alarm {
			out.kind = "heartbeat_zero"
		}
		if f.multiBlock {
			out.reasons = []string{"multi_block"}
		}
		return out
	case f.alarm:
		return loRainClass{kind: "alarm", status: "not_additive", reasons: []string{"alarm_event"}}
	case f.hasConfig:
		return loRainClass{kind: "config", status: "not_additive"}
	}
	return loRainClass{kind: "status", status: "not_additive"}
}

type loRainFrame struct {
	devAddr     string // "" is none
	fCnt, fPort jsvalue.Value
	atMs        int64
	facts       loRainFacts
}

// loRainState is the recorded configuration of a gauge; an unknown value is
// null.
type loRainState struct {
	confInterval, confHeartbeatWakes, fPort, buildDate jsvalue.Value
	stale                                              bool
}

// loRainStateFrom is normalizeConfig.
func loRainStateFrom(config jsvalue.Value) loRainState {
	state := loRainState{
		confInterval:       loRainPositiveInt(config.Get("confInterval")),
		confHeartbeatWakes: loRainPositiveInt(config.Get("confHeartbeatWakes")),
		fPort:              loRainInteger(config.Get("fPort")),
		buildDate:          jsvalue.Nil(),
		stale:              config.Get("stale").Truthy(),
	}
	if build := config.Get("buildDate"); !zoneEnvNullish(build) && !(build.Kind == jsvalue.String && len(build.Text) == 0) {
		state.buildDate = jsvalue.Str(build.MustString())
	}
	return state
}

func (s loRainState) value() jsvalue.Value {
	p := jsvalue.Property
	return jsvalue.Obj(p("confInterval", s.confInterval), p("confHeartbeatWakes", s.confHeartbeatWakes),
		p("fPort", s.fPort), p("buildDate", s.buildDate), p("stale", jsvalue.Bool(s.stale)))
}

func (s loRainState) configured() bool {
	return !zoneEnvNullish(s.confInterval) && !zoneEnvNullish(s.confHeartbeatWakes)
}

// loRainResult is one assessed frame; amount and the verified bounds are null
// when the frame is not counted or not verified.
type loRainResult struct {
	kind, status, basis        string
	tips, amount, state        jsvalue.Value
	measuredStart, measuredEnd jsvalue.Value
	reasons                    []string
}

func loRainAmount(tips float64) float64 {
	return jsnum.Round(float64(tips*loRainMMPerTip*10)) / 10
}

func loRainPinned(pinned []loRainPinnedBuild, fPort, buildDate jsvalue.Value) bool {
	if zoneEnvNullish(fPort) || zoneEnvNullish(buildDate) {
		return false
	}
	return slices.ContainsFunc(pinned, func(p loRainPinnedBuild) bool {
		return p.fPort == fPort.Num && p.buildDate == buildDate.MustString()
	})
}

// assessLoRainChain assesses one device's frames together; results come back
// in the order of frames. firstContinuous says the first frame directly follows
// a received frame of its session: the fixtures assume it, ingestion does not.
func assessLoRainChain(frames []loRainFrame, config jsvalue.Value, pinned []loRainPinnedBuild, firstContinuous bool) []loRainResult {
	type work struct {
		frame             loRainFrame
		class             loRainClass
		kind, nonAdditive string
		reasons           map[string]bool
		state             loRainState
	}
	all := make([]work, len(frames))
	ordered := make([]*work, len(frames))
	for i, frame := range frames {
		class := loRainClassify(frame.facts)
		all[i] = work{frame: frame, class: class, kind: class.kind, reasons: map[string]bool{}}
		for _, reason := range class.reasons {
			all[i].reasons[reason] = true
		}
		ordered[i] = &all[i]
	}
	slices.SortStableFunc(ordered, func(a, b *work) int { return cmp.Compare(a.frame.atMs, b.frame.atMs) })

	state := loRainStateFrom(config)
	sessionBuild := state.buildDate
	var prev, anchor, lastOffGrid *work
	overlapPending := false
	transition := -1 // observed spacings since a configuration change; -1 is none

	for _, w := range ordered {
		f, facts := w.frame, w.frame.facts
		newSession := !firstContinuous
		gap := false
		if prev != nil {
			counted := !zoneEnvNullish(f.fCnt) && !zoneEnvNullish(prev.frame.fCnt)
			newSession = f.devAddr != prev.frame.devAddr || (counted && f.fCnt.Num < prev.frame.fCnt.Num)
			gap = !newSession && counted && f.fCnt.Num > prev.frame.fCnt.Num+1
		}
		if newSession {
			w.reasons["session_reset"] = true
			if prev != nil {
				sessionBuild = jsvalue.Nil()
			}
			anchor, lastOffGrid, overlapPending = nil, nil, false
		}
		if gap {
			w.reasons["frame_gap"] = true
		}

		// Silence longer than the recorded heartbeat bound contradicts the configuration.
		if prev != nil && !newSession && !gap && state.configured() && !state.stale &&
			float64(f.atMs-prev.frame.atMs)/1000 > float64(state.confHeartbeatWakes.Num*state.confInterval.Num)+loRainGridToleranceS {
			w.reasons["config_mismatch"] = true
		}

		// Wake grid: button frames, same-slot pairs, zero reports.
		grid := loRainReferenceInterval
		if !zoneEnvNullish(state.confInterval) {
			grid = state.confInterval.Num
		}
		if facts.hasRain && w.class.status == "accepted" {
			if anchor == nil {
				anchor = w
			} else {
				delta := float64(f.atMs-anchor.frame.atMs) / 1000
				switch {
				case math.Abs(delta-float64(jsnum.Round(delta/grid)*grid)) > loRainGridToleranceS:
					if lastOffGrid != nil {
						// Two consecutive off-grid frames: the grid itself is in doubt.
						for _, x := range []*work{lastOffGrid, w} {
							x.nonAdditive, x.kind = "", x.class.kind
							delete(x.reasons, "overlap_unqualified")
							x.reasons["config_mismatch"] = true
						}
						overlapPending, anchor, lastOffGrid = false, w, nil
					} else {
						w.kind, w.nonAdditive = "button", "overlap_unqualified"
						w.reasons["overlap_unqualified"] = true
						overlapPending, lastOffGrid = true, w
					}
				case delta < grid-loRainGridToleranceS:
					for _, x := range []*work{anchor, w} {
						x.nonAdditive = "overlap_unqualified"
						x.reasons["overlap_unqualified"] = true
					}
					overlapPending, lastOffGrid = true, nil
				default:
					if overlapPending {
						w.reasons["overlap_unqualified"] = true
						overlapPending = false
					}
					if facts.tips.Num == 0 && !facts.alarm {
						w.kind = "heartbeat_zero"
						if jsnum.Round(delta/grid) == 1 {
							w.kind = "ordinary"
						}
					}
					if transition >= 0 && !facts.hasConfig {
						wakes := 0.0
						if !zoneEnvNullish(state.confHeartbeatWakes) {
							wakes = state.confHeartbeatWakes.Num
						}
						if delta <= float64(wakes*grid)+loRainGridToleranceS {
							transition++
						} else {
							transition = 0
						}
					}
					anchor, lastOffGrid = w, nil
				}
			}
		}

		// Build and port (promotion condition 3).
		if !zoneEnvNullish(facts.buildDate) {
			if !zoneEnvNullish(state.buildDate) && facts.buildDate.MustString() != state.buildDate.MustString() {
				state.stale = true
			}
			state.buildDate, sessionBuild = facts.buildDate, facts.buildDate
		}
		if !zoneEnvNullish(f.fPort) {
			if !zoneEnvNullish(state.fPort) && f.fPort.Num != state.fPort.Num {
				state.stale = true
			}
			state.fPort = f.fPort
		}
		if !loRainPinned(pinned, f.fPort, sessionBuild) {
			w.reasons["build_unpinned"] = true
		}

		// Configuration reply (promotion condition 1).
		interval, wakes := facts.confInterval, facts.confHeartbeatWakes
		if !zoneEnvNullish(interval) || !zoneEnvNullish(wakes) {
			differs := func(got, recorded jsvalue.Value) bool {
				return !zoneEnvNullish(got) && !zoneEnvNullish(recorded) && got.Num != recorded.Num
			}
			changed := differs(interval, state.confInterval) || differs(wakes, state.confHeartbeatWakes)
			if !zoneEnvNullish(interval) {
				state.confInterval = interval
			}
			if !zoneEnvNullish(wakes) {
				state.confHeartbeatWakes = wakes
			}
			state.stale = false
			if changed {
				transition = 0
			}
		}
		if transition >= 2 {
			transition = -1
		} else if transition >= 0 {
			w.reasons["config_change"] = true
		}
		if !state.configured() || state.stale {
			w.reasons["received_only"] = true
		}
		w.state = state
		prev = w
	}

	out := make([]loRainResult, len(all))
	for i, w := range all {
		result := loRainResult{
			kind: w.kind, status: w.class.status, basis: "unknown", tips: w.frame.facts.tips, amount: jsvalue.Nil(),
			state: w.state.value(), measuredStart: jsvalue.Nil(), measuredEnd: jsvalue.Nil(), reasons: []string{},
		}
		if result.status == "accepted" && w.nonAdditive != "" {
			result.status = w.nonAdditive
		}
		for _, reason := range loRainReasonOrder {
			if w.reasons[reason] {
				result.reasons = append(result.reasons, reason)
			}
		}
		if w.class.additive && w.nonAdditive == "" {
			result.amount = jsvalue.Num(loRainAmount(w.frame.facts.tips.Num))
			if len(result.reasons) == 0 && !zoneEnvNullish(w.state.confInterval) {
				result.basis = "protocol_verified"
				result.measuredStart = jsvalue.Str(rainISO(w.frame.atMs - int64(float64(w.state.confInterval.Num*1000))))
				result.measuredEnd = jsvalue.Str(rainISO(w.frame.atMs))
			}
		}
		out[i] = result
	}
	return out
}
