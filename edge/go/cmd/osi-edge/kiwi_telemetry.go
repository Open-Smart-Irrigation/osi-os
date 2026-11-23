package main

import (
	"fmt"
	"log"
	"net"
	"net/url"
	"os"
	"strings"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"

	"osi-edge/internal/ingest"
	"osi-edge/internal/jsvalue"
)

type kiwiCloud struct {
	mqtt.Client
}

func (cloud *kiwiCloud) start() {
	configured := os.Getenv("OSI_CLOUD_BROKER_URL")
	if configured == "" {
		return
	}
	address, err := url.Parse(configured)
	if err != nil || address.Hostname() == "" {
		log.Print("ingest kiwi: invalid telemetry broker URL")
		return
	}
	var defaultPort string
	switch address.Scheme {
	case "mqtt", "tcp":
		defaultPort = "1883"
	case "mqtts":
		defaultPort = "8883"
	case "ws":
		defaultPort = "80"
	case "wss":
		defaultPort = "443"
	default:
		log.Print("ingest kiwi: unsupported telemetry broker URL scheme")
		return
	}
	if address.Port() == "" {
		address.Host = net.JoinHostPort(address.Hostname(), defaultPort)
	}
	eui := os.Getenv("DEVICE_EUI")
	options := mqtt.NewClientOptions().AddBroker(address.String()).SetClientID("device_" + eui).
		SetUsername(eui).SetPassword(os.Getenv("DEVICE_MQTT_PASSWORD")).
		SetProtocolVersion(4).SetCleanSession(false).
		SetKeepAlive(time.Minute).SetConnectRetry(true).SetConnectRetryInterval(5 * time.Second).
		SetWriteTimeout(time.Second)
	cloud.Client = mqtt.NewClient(options)
	cloud.Connect()
}

func (cloud *kiwiCloud) stop() {
	if cloud.Client != nil {
		cloud.Disconnect(250)
	}
}

func (k *kiwiIngest) publishTelemetry(event, info jsvalue.Value, now time.Time) error {
	if k.cloud.Client == nil || !k.cloud.IsConnectionOpen() ||
		!isKiwiProfile(info.Get("deviceProfileId"), info.Get("deviceProfileName")) {
		return nil
	}
	blocked, err := kiwiCloudBlocked()
	if err != nil || blocked {
		return err
	}
	topic, value := kiwiTelemetry(event, info, now)
	payload, err := jsvalue.Stringify(value)
	if err != nil {
		return err
	}
	token := k.cloud.Publish(topic, 1, false, payload)
	return token.Error()
}

func kiwiCloudBlocked() (bool, error) {
	// Publication precedes journal removal, and identityd writes its
	// sentinel before consuming a queued request. Preserve the read order.
	if exists, err := kiwiPathExists("/data/db/osi-account-link-config.json"); exists || err != nil {
		return exists, err
	}
	requests, err := os.ReadDir(imagePath("/var/run/osi-node-red-restart-requests"))
	if err != nil && !os.IsNotExist(err) {
		return true, fmt.Errorf("read account restart requests: %w", err)
	}
	for _, request := range requests {
		name := request.Name()
		for _, prefix := range []string{"account_link-", "account_unlink-"} {
			if strings.HasPrefix(name, prefix) && strings.HasSuffix(name, ".json") &&
				len(name) > len(prefix)+len(".json") {
				return true, nil
			}
		}
	}
	return kiwiPathExists("/var/run/osi-identity-restart.json")
}

func kiwiPathExists(path string) (bool, error) {
	_, err := os.Stat(imagePath(path))
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil {
		return true, fmt.Errorf("check account recovery state: %w", err)
	}
	return true, nil
}

func kiwiTelemetry(event, info jsvalue.Value, now time.Time) (string, jsvalue.Value) {
	gateway := os.Getenv("DEVICE_EUI")
	if gateway == "" {
		gateway = "UNKNOWN"
	}
	gateway = strings.ToUpper(jsvalue.Trim(gateway))
	sensor := info.Get("devEui")
	if !sensor.Truthy() {
		sensor = jsvalue.Str(gateway)
	}
	stamp := event.Get("time")
	if !stamp.Truthy() {
		stamp = jsvalue.Str(ingest.ISOTime(now))
	}
	decoded := event.Get("object")
	light := decoded.Get("light_intensity")
	if light.Kind == jsvalue.Undefined || light.Kind == jsvalue.Null {
		light = decoded.Get("light_lux")
	}
	fields := []jsvalue.Field{
		jsvalue.Property("deviceEui", jsvalue.Str(strings.ToUpper(jsvalue.Trim(sensor.ToString())))),
		jsvalue.Property("deviceType", jsvalue.Str("KIWI_SENSOR")),
		jsvalue.Property("timestamp", stamp),
		jsvalue.Property("swt_wm1", kiwiTelemetryKPa(decoded, "swt_wm1", "watermark1_frequency")),
		jsvalue.Property("swt_wm2", kiwiTelemetryKPa(decoded, "swt_wm2", "watermark2_frequency")),
		jsvalue.Property("light_lux", kiwiNullIfAbsent(light)),
		jsvalue.Property("ambient_temperature", kiwiNullIfAbsent(decoded.Get("ambient_temperature"))),
		jsvalue.Property("relative_humidity", kiwiNullIfAbsent(decoded.Get("relative_humidity"))),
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
