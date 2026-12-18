package main

// osi-sdi12-reassemble and the gate's use of it: per-device reassembly of
// Dragino AT+DATAUP=1 multi-segment uplinks (payload version 2).

import (
	"errors"
	"log"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"osi-edge/internal/ingest"
	"osi-edge/internal/jsvalue"
)

const (
	sdi12Window      = 10 * time.Minute
	sdi12MaxSegments = 15
)

type sdi12Segment struct {
	ascii      string
	frame      jsvalue.Value
	batV       jsvalue.Value
	exti       jsvalue.Value
	recordedAt jsvalue.Value
}

type sdi12Buffer struct {
	count    int
	first    time.Time
	segments map[int]sdi12Segment
}

func (buffer *sdi12Buffer) seen() []int {
	indices := make([]int, 0, len(buffer.segments))
	for index := range buffer.segments {
		indices = append(indices, index)
	}
	slices.Sort(indices)
	return indices
}

func (buffer *sdi12Buffer) quarantine() *sdi12Quarantine {
	var seen []string
	for _, index := range buffer.seen() {
		seen = append(seen, strconv.Itoa(index))
	}
	return &sdi12Quarantine{"sdi12_segments_incomplete",
		strconv.Itoa(buffer.count) + ":[" + strings.Join(seen, ",") + "]"}
}

func sdi12Integer(value jsvalue.Value) bool {
	return value.Kind == jsvalue.Number && !math.IsInf(value.Num, 0) && math.Trunc(value.Num) == value.Num
}

// assembled is the message the normalizer reads in place of the last segment.
func (segment sdi12Segment) assembled(ascii string) jsvalue.Value {
	recordedAt := segment.recordedAt
	if !recordedAt.Truthy() {
		recordedAt = jsvalue.Nil()
	}
	p := jsvalue.Property
	return jsvalue.Obj(p("BatV", segment.batV), p("EXTI_Trigger", segment.exti), p("Payver", jsvalue.Num(2)),
		p("data_sum", jsvalue.Str(ascii)), p("Node_type", jsvalue.Str("SDI12")), p("recordedAt", recordedAt))
}

// reassemble takes one segment. It reports whether up is now to be written: a
// complete sequence, a single frame, or a reset to dead-letter.
func (s *sdi12Ingest) reassemble(up *sdi12Uplink, now time.Time) (bool, error) {
	count, index := up.decoded.Get("SegCount"), up.decoded.Get("SegIndex")
	if !sdi12Integer(count) || count.Num < 1 || count.Num > sdi12MaxSegments {
		return false, errors.New("SDI12 reassemble: bad segment count " + count.MustString())
	}
	if !sdi12Integer(index) || index.Num < 0 {
		return false, errors.New("SDI12 reassemble: bad segment index " + index.MustString())
	}
	n := int(count.Num)
	// An index past every possible count only needs to read as out of range.
	i := int(min(index.Num, sdi12MaxSegments))
	segment := sdi12Segment{
		ascii:      up.decoded.Get("data_sum").OrEmpty().MustString(),
		frame:      up.frames[0],
		batV:       up.decoded.Get("BatV"),
		exti:       up.decoded.Get("EXTI_Trigger"),
		recordedAt: up.recordedAt,
	}
	eui := up.eui
	if n == 1 {
		delete(s.buffers, eui) // a device back on single frames keeps no orphan buffer
		s.complete(up, segment, segment.ascii, []jsvalue.Value{segment.frame})
		return true, nil
	}
	buffer := s.buffers[eui]
	if buffer != nil {
		// A repeated MQTT envelope is not a second segment at the same index.
		if previous, found := buffer.segments[i]; found {
			key := ingest.EventKey("sdi12", segment.frame.Get("event"))
			if key != "" && key == ingest.EventKey("sdi12", previous.frame.Get("event")) {
				return false, nil
			}
		}
	}
	reset := false
	if buffer != nil {
		_, repeated := buffer.segments[i]
		reset = buffer.count != n || i >= buffer.count || now.Sub(buffer.first) > sdi12Window || repeated
	} else if i >= n {
		up.quarantine = &sdi12Quarantine{"sdi12_segments_incomplete", strconv.Itoa(n) + ":[]"}
		return true, nil
	}
	if reset {
		up.quarantine = buffer.quarantine()
		delete(s.buffers, eui)
		if i < n {
			s.start(eui, n, now).segments[i] = segment
		}
		return true, nil
	}
	if buffer == nil {
		buffer = s.start(eui, n, now)
	}
	buffer.segments[i] = segment
	seen := buffer.seen()
	if len(seen) < buffer.count {
		return false, nil
	}
	var ascii strings.Builder
	frames := make([]jsvalue.Value, 0, len(seen))
	for _, at := range seen {
		ascii.WriteString(buffer.segments[at].ascii)
		frames = append(frames, buffer.segments[at].frame)
	}
	last := buffer.segments[buffer.count-1]
	delete(s.buffers, eui)
	s.complete(up, last, ascii.String(), frames)
	if !s.announced[eui] {
		if s.announced == nil {
			s.announced = map[string]bool{}
		}
		s.announced[eui] = true
		log.Printf("ingest sdi12: multi-segment reassembled: %s %d segments, %d bytes", eui, n, ascii.Len())
	}
	return true, nil
}

func (s *sdi12Ingest) start(eui string, count int, now time.Time) *sdi12Buffer {
	if s.buffers == nil {
		s.buffers = map[string]*sdi12Buffer{}
	}
	s.buffers[eui] = &sdi12Buffer{count: count, first: now, segments: map[int]sdi12Segment{}}
	return s.buffers[eui]
}

func (s *sdi12Ingest) complete(up *sdi12Uplink, last sdi12Segment, ascii string, frames []jsvalue.Value) {
	up.frames = frames
	up.decoded = last.assembled(ascii)
	if at := up.decoded.Get("recordedAt"); at.Truthy() {
		up.recordedAt = at
	}
}
