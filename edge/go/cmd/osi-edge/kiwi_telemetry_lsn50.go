package main

// Build Telemetry's LSN50 and STREGA messages (de8abaa0 flows.json, node
// 8809bb5239dfb3d4, lines 136-291 of its function): the cloud telemetry of
// an LSN50 uplink with its dendrometer and Chameleon fields, and of a STREGA
// valve uplink. Both go to devices/<gateway>/telemetry with QoS 1 through
// the same account guard as the KIWI message.

import (
	"context"
	"math"
	"os"
	"strings"
	"sync"
	"time"

	"osi-edge/internal/jsnum"
	"osi-edge/internal/jsvalue"
)

// lsn50CloudDendro is the flow context Build Telemetry measures
// dendro_delta_mm from, per sensor. It is apart from the storage writer's
// state and, like it, starts over on a restart.
type lsn50CloudDendro struct {
	mu       sync.Mutex
	previous map[string]lsn50DendroSample
}

// lsn50Telemetry is the LSN50 branch. FPort 11 (WATERMARK) and an IM6 V3
// frame its codec left undecoded send nothing and leave the state alone.
func (b *backend) lsn50Telemetry(ctx context.Context, event, info jsvalue.Value, now time.Time) (string, jsvalue.Value, error) {
	frame := &lsn50Uplink{event: event}
	frame.raw, frame.mode = lsn50FrameBytes(event)
	if event.Get("fPort").MustNumber() == 11 || frame.unreadChameleonV3() {
		return "", jsvalue.Value{}, nil
	}
	_, sensor := telemetryIdentity(info)
	object := event.Get("object")
	temperature, battery := kiwiFinite(object.Get("TempC1")), kiwiFinite(object.Get("BatV"))
	signal, reference := kiwiFinite(object.Get("ADC_CH0V")), kiwiFinite(object.Get("ADC_CH1V"))
	if len(frame.raw) >= 7 {
		// Not the storage rule: without a Chameleon payload version the raw
		// temperature replaces the codec's also when the raw one is null.
		if raw := frame.temperature(); !frame.chameleon() && (zoneEnvNullish(temperature) || zoneEnvNullish(raw)) {
			temperature = raw
		}
		if zoneEnvNullish(battery) {
			battery = frame.word(0)
		}
		if zoneEnvNullish(signal) {
			signal = frame.word(4)
		}
		if zoneEnvNullish(reference) && frame.mode == 3 && len(frame.raw) >= 9 {
			reference = frame.word(7)
		}
	}
	modeCode, modeLabel, observedAt := jsvalue.Nil(), jsvalue.Nil(), jsvalue.Nil()
	if frame.mode != 0 {
		modeCode = jsvalue.Num(float64(frame.mode))
		modeLabel = jsvalue.Str("MOD" + jsnum.String(float64(frame.mode)))
		observedAt = telemetryStamp(event, now)
	}

	var config jsvalue.Value
	if sensor != "" {
		err := b.db.withReadSnapshot(ctx, func(q farmReadQueries) error {
			rows, err := q.QueryContext(ctx, `SELECT dendro_enabled, temp_enabled, COALESCE(device_mode, 1) AS device_mode,
				COALESCE(dendro_force_legacy, 0) AS dendro_force_legacy, dendro_stroke_mm, dendro_ratio_at_retracted,
				dendro_ratio_at_extended, dendro_ratio_zero, dendro_ratio_span,
				COALESCE(dendro_invert_direction, 0) AS dendro_invert_direction, dendro_baseline_position_mm,
				dendro_baseline_mode_used, dendro_baseline_calibration_signature,
				COALESCE(chameleon_enabled, 0) AS chameleon_enabled, chameleon_swt1_depth_cm, chameleon_swt2_depth_cm,
				chameleon_swt3_depth_cm FROM devices WHERE deveui = ? LIMIT 1`, sensor)
			if err != nil {
				return err
			}
			defer rows.Close()
			values, err := rowsToValues(rows)
			if err == nil && len(values) > 0 {
				config = values[0]
			}
			return err
		})
		if err != nil {
			return "", jsvalue.Value{}, err
		}
	}
	found := config.Kind == jsvalue.Object
	dendroEnabled, tempEnabled := !zoneEnvNullish(signal), !zoneEnvNullish(temperature)
	mode := 1.0
	if found {
		dendroEnabled = config.Get("dendro_enabled").MustNumber() == 1
		tempEnabled = config.Get("temp_enabled").MustNumber() == 1
		if configured := config.Get("device_mode"); configured.Truthy() {
			mode = configured.MustNumber()
		}
	}
	if frame.mode != 0 {
		mode = float64(frame.mode)
	}
	if !tempEnabled {
		temperature = jsvalue.Nil()
	}

	reading := lsn50DendroReading{ratio: jsvalue.Nil(), raw: jsvalue.Nil(), position: jsvalue.Nil(), valid: jsvalue.Nil(), side: jsvalue.Nil()}
	modeUsed, delta, stem := jsvalue.Nil(), jsvalue.Nil(), jsvalue.Nil()
	b.cloudDendro.mu.Lock()
	if b.cloudDendro.previous == nil {
		b.cloudDendro.previous = map[string]lsn50DendroSample{}
	}
	if !dendroEnabled || mode == 9 {
		delete(b.cloudDendro.previous, sensor)
	} else {
		reading = readLSN50Dendrometer(config, mode, signal, reference)
		modeUsed = jsvalue.Str(reading.mode)
		if zoneEnvNullish(reading.raw) {
			delete(b.cloudDendro.previous, sensor)
		} else {
			// Delta and stem change use the unclamped position; no baseline is written.
			position := reading.raw.Num
			if previous, ok := b.cloudDendro.previous[sensor]; ok && previous.mode == reading.mode && previous.signature == reading.signature {
				delta = lsn50Round(float64(position-previous.positionMm), 1000)
			}
			b.cloudDendro.previous[sensor] = lsn50DendroSample{position, reading.mode, reading.signature}
			stem = jsvalue.Num(0)
			if baseline := kiwiFinite(config.Get("dendro_baseline_position_mm")); found && !zoneEnvNullish(baseline) &&
				config.Get("dendro_baseline_mode_used").OrEmpty().MustString() == reading.mode &&
				config.Get("dendro_baseline_calibration_signature").OrEmpty().MustString() == reading.signature {
				stem = jsvalue.Num(jsnum.Round(float64((position - baseline.Num) * 1000)))
			}
		}
	}
	b.cloudDendro.mu.Unlock()

	chameleon := jsvalue.Num(0)
	depths := [3]jsvalue.Value{jsvalue.Nil(), jsvalue.Nil(), jsvalue.Nil()}
	if found {
		if enabled := config.Get("chameleon_enabled"); enabled.Truthy() {
			chameleon = enabled
		}
		for i, key := range []string{"chameleon_swt1_depth_cm", "chameleon_swt2_depth_cm", "chameleon_swt3_depth_cm"} {
			if depth := config.Get(key); depth.Truthy() {
				depths[i] = depth
			}
		}
	}
	decoded := event.Get("object")
	wm1 := kiwiTelemetryKPa(decoded, "swt_wm1", "watermark1_frequency")
	wm2 := kiwiTelemetryKPa(decoded, "swt_wm2", "watermark2_frequency")
	topic, value := kiwiTelemetry(event, info, now, "DRAGINO_LSN50", wm1, wm2, []jsvalue.Field{
		jsvalue.Property("ext_temperature_c", temperature),
		jsvalue.Property("bat_v", battery),
		jsvalue.Property("adc_ch0v", signal),
		jsvalue.Property("adc_ch1v", reference),
		jsvalue.Property("dendro_ratio", reading.ratio),
		jsvalue.Property("dendro_mode_used", modeUsed),
		jsvalue.Property("dendro_position_raw_mm", reading.raw),
		jsvalue.Property("dendro_position_mm", reading.position),
		jsvalue.Property("dendro_delta_mm", delta),
		jsvalue.Property("dendro_stem_change_um", stem),
		jsvalue.Property("dendro_valid", reading.valid),
		jsvalue.Property("dendro_saturated", jsvalue.Num(reading.saturated)),
		jsvalue.Property("dendro_saturation_side", reading.side),
		jsvalue.Property("lsn50_mode_code", modeCode),
		jsvalue.Property("lsn50_mode_label", modeLabel),
		jsvalue.Property("lsn50_mode_observed_at", observedAt),
		jsvalue.Property("chameleon_enabled", chameleon),
		jsvalue.Property("chameleon_swt1_depth_cm", depths[0]),
		jsvalue.Property("chameleon_swt2_depth_cm", depths[1]),
		jsvalue.Property("chameleon_swt3_depth_cm", depths[2]),
	})
	return topic, value, nil
}

// stregaTelemetry is the STREGA_VALVE branch.
func stregaTelemetry(event, info jsvalue.Value, now time.Time) (string, jsvalue.Value) {
	gateway, sensor := telemetryIdentity(info)
	object := event.Get("object")
	valve := object.Get("Valve")
	if zoneEnvNullish(valve) {
		valve = object.Get("Actuator")
	}
	state := jsvalue.Nil()
	if !zoneEnvNullish(valve) {
		switch jsvalue.Trim(valve.MustString()) {
		case "1":
			state = jsvalue.Str("OPEN")
		case "0":
			state = jsvalue.Str("CLOSED")
		}
	}
	// isGen2StregaProfile: the Gen2 profile id, else GEN2 in the profile name.
	id := jsvalue.Trim(info.Get("deviceProfileId").OrEmpty().MustString())
	gen2Profile := jsvalue.Trim(os.Getenv("CHIRPSTACK_PROFILE_STREGA_GEN2"))
	gen2 := (gen2Profile != "" && id == gen2Profile) ||
		strings.Contains(jsvalue.Upper(info.Get("deviceProfileName").OrEmpty().MustString()), "GEN2")
	battery := kiwiFinite(object.Get("Battery"))
	percent, volts := jsvalue.Nil(), jsvalue.Nil()
	switch {
	case gen2 && !zoneEnvNullish(battery):
		volts = jsvalue.Num(battery.Num / 1000)
	case !gen2 && !zoneEnvNullish(battery) && battery.Num >= 0:
		percent = jsvalue.Num(math.Max(0, math.Min(100, jsnum.Round(battery.Num))))
	}
	temperature, humidity := kiwiFinite(object.Get("Temperature")), kiwiFinite(object.Get("Hygrometry"))
	if !zoneEnvNullish(temperature) && temperature.Num == 125 && !zoneEnvNullish(humidity) && humidity.Num == 100 {
		temperature, humidity = jsvalue.Nil(), jsvalue.Nil()
	} else {
		if !zoneEnvNullish(temperature) {
			if temperature.Num < -50 || temperature.Num > 100 {
				temperature = jsvalue.Nil()
			} else {
				temperature = jsvalue.Num(jsnum.Round(float64(temperature.Num*10)) / 10)
			}
		}
		if !zoneEnvNullish(humidity) {
			humidity = jsvalue.Num(jsnum.Round(float64(math.Min(math.Max(humidity.Num, 0), 100)*10)) / 10)
		}
	}
	text := func(key string) jsvalue.Value {
		if value := object.Get(key); !zoneEnvNullish(value) {
			return jsvalue.Str(value.MustString())
		}
		return jsvalue.Nil()
	}
	return "devices/" + gateway + "/telemetry", jsvalue.Obj(
		jsvalue.Property("deviceEui", jsvalue.Str(sensor)),
		jsvalue.Property("gatewayDeviceEui", jsvalue.Str(gateway)),
		jsvalue.Property("deviceType", jsvalue.Str("STREGA_VALVE")),
		jsvalue.Property("timestamp", telemetryStamp(event, now)),
		jsvalue.Property("state", state),
		jsvalue.Property("current_state", state),
		jsvalue.Property("battery_raw", battery),
		jsvalue.Property("bat_pct", percent),
		jsvalue.Property("bat_v", volts),
		jsvalue.Property("ambient_temperature", temperature),
		jsvalue.Property("relative_humidity", humidity),
		jsvalue.Property("tamper", text("Tamper")),
		jsvalue.Property("cable", text("Cable")),
		jsvalue.Property("leakage", text("Leakage")),
		jsvalue.Property("fraud", text("Fraud")),
	)
}
