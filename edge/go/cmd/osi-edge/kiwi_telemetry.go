package main

import (
	"context"
	"os"
	"strings"
	"time"

	"osi-edge/internal/ingest"
	"osi-edge/internal/jsdate"
	"osi-edge/internal/jsvalue"
)

func (b *backend) publishKiwiTelemetry(ctx context.Context, uplink ingest.Uplink) error {
	if b.cloud == nil {
		return nil
	}
	topic, value, err := b.buildTelemetry(ctx, uplink)
	if err != nil || topic == "" {
		return err
	}
	payload, err := jsvalue.Stringify(value)
	if err != nil {
		return err
	}
	if !b.cloudLinked() {
		return nil
	}
	return b.cloud.Publish(topic, payload)
}

// buildTelemetry is Build Telemetry: the topic and message of one uplink, or
// an empty topic where the node returns null. Its LSN50 state moves whether
// or not the account guard after it lets the message through.
func (b *backend) buildTelemetry(ctx context.Context, uplink ingest.Uplink) (string, jsvalue.Value, error) {
	event, info, err := parseKiwiUplink(uplink)
	if err != nil || !event.Truthy() {
		return "", jsvalue.Value{}, err
	}
	profileID, profileName := info.Get("deviceProfileId"), info.Get("deviceProfileName")
	deviceType := kiwiTelemetryType(profileID, profileName)
	switch deviceType {
	case "STREGA_VALVE":
		topic, value := stregaTelemetry(event, info, uplink.Received)
		return topic, value, nil
	case "DRAGINO_LSN50":
		return b.lsn50Telemetry(ctx, event, info, uplink.Received)
	}
	decoded := event.Get("object")
	wm1 := kiwiTelemetryKPa(decoded, "swt_wm1", "watermark1_frequency")
	wm2 := kiwiTelemetryKPa(decoded, "swt_wm2", "watermark2_frequency")
	// An unrecognized profile publishes only with a WATERMARK value.
	if deviceType == "KIWI_SENSOR" && !isKiwiProfile(profileID, profileName) &&
		wm1.Kind == jsvalue.Null && wm2.Kind == jsvalue.Null {
		return "", jsvalue.Value{}, nil
	}
	topic, value := kiwiTelemetry(event, info, uplink.Received, deviceType, wm1, wm2, nil)
	return topic, value, nil
}

// kiwiTelemetryType is Build Telemetry's getProfileKind, with Clover folded
// into KIWI_SENSOR and an unknown profile as KIWI_SENSOR. It tests SDI-12
// before LSN50 and LSN50 before STREGA. An SDI-12 uplink takes the KIWI
// payload with its own deviceType and is sent even without WATERMARK values.
func kiwiTelemetryType(profileID, profileName jsvalue.Value) string {
	if isKiwiProfile(profileID, profileName) {
		return "KIWI_SENSOR"
	}
	id := jsvalue.Trim(profileID.OrEmpty().MustString())
	name := jsvalue.Upper(profileName.OrEmpty().MustString())
	switch {
	case matchesProfileID(id, "CHIRPSTACK_PROFILE_SDI12") ||
		strings.Contains(name, "SDI-12") || strings.Contains(name, "SDI12"):
		return "DRAGINO_SDI12"
	case matchesProfileID(id, "CHIRPSTACK_PROFILE_LSN50") ||
		strings.Contains(name, "LSN50") || strings.Contains(name, "DRAGINO"):
		return "DRAGINO_LSN50"
	case matchesProfileID(id, "CHIRPSTACK_PROFILE_STREGA", "CHIRPSTACK_PROFILE_STREGA_GEN2") ||
		strings.Contains(name, "STREGA"):
		return "STREGA_VALVE"
	}
	return "KIWI_SENSOR"
}

// kiwiTelemetry is the message Build Telemetry ends with. lsn50 holds the
// fields from ext_temperature_c on for an LSN50 uplink; nil gives the values
// every other device sends.
func kiwiTelemetry(event, info jsvalue.Value, now time.Time, deviceType string, wm1, wm2 jsvalue.Value, lsn50 []jsvalue.Field) (string, jsvalue.Value) {
	gateway, sensor := telemetryIdentity(info)
	decoded := event.Get("object")
	light := decoded.Get("light_intensity")
	if light.Kind == jsvalue.Undefined || light.Kind == jsvalue.Null {
		light = decoded.Get("light_lux")
	}
	fields := []jsvalue.Field{
		jsvalue.Property("deviceEui", jsvalue.Str(sensor)),
		jsvalue.Property("deviceType", jsvalue.Str(deviceType)),
		jsvalue.Property("timestamp", telemetryStamp(event, now)),
		jsvalue.Property("swt_wm1", wm1),
		jsvalue.Property("swt_wm2", wm2),
		jsvalue.Property("light_lux", kiwiNullIfAbsent(light)),
		jsvalue.Property("ambient_temperature", kiwiNullIfAbsent(decoded.Get("ambient_temperature"))),
		jsvalue.Property("relative_humidity", kiwiNullIfAbsent(decoded.Get("relative_humidity"))),
	}
	if lsn50 != nil {
		return "devices/" + gateway + "/telemetry", jsvalue.Obj(append(fields, lsn50...)...)
	}
	for _, name := range []string{
		"ext_temperature_c", "bat_v", "adc_ch0v", "adc_ch1v", "dendro_ratio", "dendro_mode_used",
		"dendro_position_raw_mm", "dendro_position_mm", "dendro_delta_mm", "dendro_stem_change_um", "dendro_valid",
	} {
		fields = append(fields, jsvalue.Property(name, jsvalue.Nil()))
	}
	fields = append(fields, jsvalue.Property("dendro_saturated", jsvalue.Num(0)))
	for _, name := range []string{"dendro_saturation_side", "lsn50_mode_code", "lsn50_mode_label", "lsn50_mode_observed_at"} {
		fields = append(fields, jsvalue.Property(name, jsvalue.Nil()))
	}
	fields = append(fields, jsvalue.Property("chameleon_enabled", jsvalue.Num(0)))
	for _, name := range []string{"chameleon_swt1_depth_cm", "chameleon_swt2_depth_cm", "chameleon_swt3_depth_cm"} {
		fields = append(fields, jsvalue.Property(name, jsvalue.Nil()))
	}
	return "devices/" + gateway + "/telemetry", jsvalue.Obj(fields...)
}

// telemetryIdentity is Build Telemetry's piEui and sensorEui.
func telemetryIdentity(info jsvalue.Value) (gateway, sensor string) {
	gateway = os.Getenv("DEVICE_EUI")
	if gateway == "" {
		gateway = "UNKNOWN"
	}
	gateway = jsvalue.Upper(jsvalue.Trim(gateway))
	eui := info.Get("devEui")
	if !eui.Truthy() {
		eui = jsvalue.Str(gateway)
	}
	return gateway, jsvalue.Upper(jsvalue.Trim(eui.MustString()))
}

// telemetryStamp is data.time || new Date().toISOString().
func telemetryStamp(event jsvalue.Value, now time.Time) jsvalue.Value {
	if stamp := event.Get("time"); stamp.Truthy() {
		return stamp
	}
	return jsvalue.Str(jsdate.ISOString(now))
}

func kiwiTelemetryKPa(decoded jsvalue.Value, valueKey, frequencyKey string) jsvalue.Value {
	if reported := decoded.Get(valueKey); reported.Kind != jsvalue.Undefined && reported.Kind != jsvalue.Null {
		return kiwiFinite(reported)
	}
	// Build Telemetry recognizes only watermark*_frequency. The storage
	// node also understands the legacy input5_frequency and input6_frequency.
	return kiwiKPa(kiwiFinite(decoded.Get(frequencyKey)))
}

func kiwiNullIfAbsent(value jsvalue.Value) jsvalue.Value {
	if value.Kind == jsvalue.Undefined {
		return jsvalue.Nil()
	}
	return value
}
