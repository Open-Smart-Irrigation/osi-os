package main

// What the MOD9, dendrometer and Chameleon writers share of the flows' Decode
// LSN50 node and of osi-device-writer: which uplinks are an LSN50's, the frame's
// own mode and leading bytes, the stored instant and the dead letters.

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	"osi-edge/internal/ingest"
	"osi-edge/internal/jsdate"
	"osi-edge/internal/jsvalue"
)

// lsn50Uplink is one LSN50 uplink before a writer takes its mode.
type lsn50Uplink struct {
	event jsvalue.Value
	eui   string
	raw   []byte
	// mode is the frame's own mode 1 to 9, or 0 when the frame gives none.
	mode int
}

// readLSN50Uplink returns nil for an uplink no LSN50 mode writer owns.
func readLSN50Uplink(payload []byte) (*lsn50Uplink, error) {
	event, err := jsvalue.Parse(payload)
	if err != nil {
		return nil, fmt.Errorf("parse uplink: %w", err)
	}
	info := event.Get("deviceInfo")
	if !event.Truthy() || !info.Truthy() {
		return nil, nil
	}
	if !isLSN50Profile(info) {
		return nil, nil
	}
	eui := jsvalue.Upper(jsvalue.Trim(info.Get("devEui").OrEmpty().MustString()))
	if eui == "" {
		return nil, errors.New("missing devEui")
	}
	// FPort 11 is WATERMARK: watermarkIngest owns it, its duplicate check
	// included.
	if event.Get("fPort").MustNumber() == 11 {
		return nil, nil
	}

	uplink := &lsn50Uplink{event: event, eui: eui}
	uplink.raw, uplink.mode = lsn50FrameBytes(event)
	return uplink, nil
}

// lsn50FrameBytes is the uplink's frame and the mode detectLsn50ModeCode reads
// from it.
func lsn50FrameBytes(event jsvalue.Value) (raw []byte, mode int) {
	if data := event.Get("data"); data.Truthy() {
		raw = loRainBase64(data.MustString())
	}
	if len(raw) >= 7 {
		if observed := int((raw[6]>>2)&0x1f) + 1; observed <= 9 {
			mode = observed
		}
	}
	return raw, mode
}

// isLSN50Profile is the profile test of Decode LSN50: the configured LSN50
// profile id, or a profile name naming LSN50 or DRAGINO.
func isLSN50Profile(info jsvalue.Value) bool {
	profileID := jsvalue.Trim(info.Get("deviceProfileId").OrEmpty().MustString())
	profileName := jsvalue.Upper(info.Get("deviceProfileName").OrEmpty().MustString())
	return matchesProfileID(profileID, "CHIRPSTACK_PROFILE_LSN50") || strings.Contains(profileName, "LSN50") ||
		strings.Contains(profileName, "DRAGINO")
}

// chameleon reports a frame the codec decoded as a Chameleon one.
func (u *lsn50Uplink) chameleon() bool {
	return !zoneEnvNullish(u.event.Get("object").Get("Chameleon_Payload_Version"))
}

// unreadChameleonV3 is isUnreadChameleonV3 of osi-dendro-helper: a V3 (IM6)
// frame the codec did not decode as V3. An older codec reads it as stock MOD3
// and invents values from the probe's bytes.
func (u *lsn50Uplink) unreadChameleonV3() bool {
	if u.event.Get("fPort").MustNumber() != 2 || u.mode != 3 || len(u.raw) < 41 || u.raw[8] != 3 {
		return false
	}
	version := u.event.Get("object").Get("Chameleon_Payload_Version")
	return version.Kind != jsvalue.Number || version.Num != 3
}

// stamp is the uplink time, or now when the uplink has none.
func (u *lsn50Uplink) stamp(now time.Time) (time.Time, error) {
	value := u.event.Get("time")
	if !value.Truthy() {
		return now, nil
	}
	stamp, valid := ingest.EventTime(value)
	if !valid {
		return time.Time{}, errors.New("invalid uplink time")
	}
	return stamp, nil
}

// temperature needs at least 4 bytes; 0x7fff is a disconnected probe.
func (u *lsn50Uplink) temperature() jsvalue.Value {
	if u.raw[2] == 0x7f && u.raw[3] == 0xff {
		return jsvalue.Nil()
	}
	return jsvalue.Num(float64(int16(uint16(u.raw[2])<<8|uint16(u.raw[3]))) / 10)
}

// word is the unsigned millivolt value at byte i, in volts.
func (u *lsn50Uplink) word(i int) jsvalue.Value {
	return jsvalue.Num(float64(int(u.raw[i])<<8|int(u.raw[i+1])) / 1000)
}

// lsn50RecordedAt is clampRecordedAt of osi-device-writer on an ISO timestamp.
func lsn50RecordedAt(eui, timestamp string, now time.Time) string {
	at, _ := rainInstant(jsvalue.Str(timestamp))
	if at >= kiwiTimestampFloor.UnixMilli() && at <= now.Add(time.Hour).UnixMilli() {
		return timestamp
	}
	clamped := jsdate.ISOString(time.UnixMilli(now.UnixMilli()))
	log.Printf("ingest lsn50: timestamp_clamped: implausible timestamp for %s clamped to %s", eui, clamped)
	return clamped
}

// lsn50Unknown is the unknown map of osi-lsn50-normalize for a stored row, in
// the key order of buildDecoded: the decoder keys that the frame's map has no
// column for. MOD9 frames use MODE9_MAP, every other frame DEFAULT_MAP.
var lsn50Unknown = map[bool][]string{
	false: {"rainCountCumulative", "rainTipsDelta", "rainMmDelta", "rainMmPerHour", "rainMmPer10Min", "rainMmToday",
		"rainDeltaStatus", "flowCountCumulative", "flowPulsesDelta", "flowLitersDelta", "flowLitersPerMin",
		"flowLitersPer10Min", "flowLitersToday", "flowDeltaStatus", "counterIntervalSeconds"},
	true: {"adcV", "adcCh1V", "swt1Kpa", "swt2Kpa", "swt3Kpa", "dendroRatio", "dendroModeUsed", "positionRawMm",
		"positionMm", "dendroValid", "deltaMm", "dendroStemChangeUm", "dendroSaturated", "dendroSaturationSide"},
}

// lsn50DeadLetter is what osi-device-writer does after it inserts an LSN50 row:
// one unknown_channel quarantine row per unknown key, then the cap. Apply
// Config's MOD9 branch sets dendroSaturated to 0; every other unknown key is
// null or unset, so its raw value is null.
func lsn50DeadLetter(ctx context.Context, tx *farmConn, eui string, mod9 bool) error {
	for _, key := range lsn50Unknown[mod9] {
		var raw any
		if mod9 && key == "dendroSaturated" {
			raw = "0"
		}
		if err := sdi12DeadLetter(ctx, tx, eui, key, "unknown_channel", raw); err != nil {
			return err
		}
	}
	return sdi12EvictQuarantine(ctx, tx)
}
