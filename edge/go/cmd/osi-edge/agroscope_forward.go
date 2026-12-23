package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"net"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	mqtt "github.com/eclipse/paho.mqtt.golang"

	"osi-edge/internal/ingest"
	"osi-edge/internal/jsvalue"
	"osi-edge/internal/procfence"
)

// agroscopeForward is the flows' second branch of the local uplink node:
// agroscope-forward-fn, codecs/agroscope_uplink_transform.js and
// agroscope-mqtt-out. It copies dendrometer uplinks to the Agroscope broker
// and only publishes. Forwarding is off unless AGROSCOPE_FORWARD_ENABLED
// turns it on; while it is off there is no publisher and so no connection.
type agroscopeForward struct {
	publisher agroscopePublisher // nil while forwarding is off
}

// agroscopePublisher sends one QoS 1, non-retained message. Publish runs on
// the uplink receiver and must not wait for the broker.
type agroscopePublisher interface {
	Publish(topic string, payload []byte) error
	Close()
}

type agroscopeBroker struct{ host, port, username, password string }

type agroscopeStart func(ctx context.Context, beforeDial func() error, broker agroscopeBroker) (agroscopePublisher, error)

// newAgroscopeForward reads the settings once: a process environment does not
// change while the flows run either. A broker address that cannot be used
// leaves forwarding off and the rest of the backend running.
func newAgroscopeForward(ctx context.Context, beforeDial func() error, start agroscopeStart) *agroscopeForward {
	f := &agroscopeForward{}
	if !agroscopeEnabled(os.Getenv("AGROSCOPE_FORWARD_ENABLED")) {
		return f
	}
	publisher, err := start(ctx, beforeDial, agroscopeBrokerFromEnv())
	if err != nil {
		log.Printf("Agroscope MQTT: forwarding is off: %v", err)
		return f
	}
	f.publisher = publisher
	return f
}

func agroscopeEnabled(value string) bool {
	return slices.Contains([]string{"1", "true", "yes", "on"}, jsvalue.Lower(jsvalue.Trim(value)))
}

// agroscopeBrokerFromEnv defaults to the address of the flows' broker node.
// node-red.init sets credentials only when it has both.
func agroscopeBrokerFromEnv() agroscopeBroker {
	broker := agroscopeBroker{host: os.Getenv("AGROSCOPE_MQTT_HOST"), port: os.Getenv("AGROSCOPE_MQTT_PORT")}
	if broker.host == "" {
		broker.host = "127.0.0.1"
	}
	if broker.port == "" {
		broker.port = "1883"
	}
	username, password := os.Getenv("AGROSCOPE_MQTT_USERNAME"), os.Getenv("AGROSCOPE_MQTT_PASSWORD")
	if username != "" && password != "" {
		broker.username, broker.password = username, password
	}
	return broker
}

func (f *agroscopeForward) close() {
	if f.publisher != nil {
		f.publisher.Close()
	}
}

func (f *agroscopeForward) handle(_ context.Context, uplink ingest.Uplink) error {
	if f.publisher == nil {
		return nil
	}
	topic, value, err := agroscopeMessage(uplink.Payload)
	if err != nil || topic == "" {
		return err
	}
	payload, err := jsvalue.Stringify(value)
	if err != nil {
		return err
	}
	return f.publisher.Publish(topic, payload)
}

// agroscopeMessage is the forward node from the mqtt in payload to the
// message, or an empty topic where the node returns null.
func agroscopeMessage(payload []byte) (topic string, value jsvalue.Value, err error) {
	defer jsvalue.CatchConversion(&err)
	if !agroscopeTextPayload(payload) {
		return "", jsvalue.Value{}, nil
	}
	data, err := jsvalue.Parse(payload)
	if err == nil && data.Kind == jsvalue.String {
		// The mqtt in node parsed once; the function parses a string again.
		data, err = jsvalue.Parse(data.UTF8(false))
	}
	if err != nil {
		return "", jsvalue.Value{}, fmt.Errorf("Agroscope forward invalid JSON: %w", err)
	}
	info := data.Get("deviceInfo")
	if !info.Truthy() {
		return "", jsvalue.Value{}, nil
	}
	// The node also accepts a top-level profile name here, but the transform
	// reads only deviceInfo's.
	profile := info.Get("deviceProfileName")
	if !profile.Truthy() {
		profile = data.Get("deviceProfileName")
	}
	name := jsvalue.Upper(profile.OrEmpty().MustString())
	if !strings.Contains(name, "DENDRO") && !strings.Contains(name, "LSN50") && !strings.Contains(name, "DRAGINO") {
		return "", jsvalue.Value{}, nil
	}
	topic, value = agroscopeUplink(data, info)
	return topic, value, nil
}

// agroscopeTextPayload is the mqtt in node's is-utf8 check. A payload with
// DEL or a control character other than tab, LF and CR stays a Buffer, which
// has no deviceInfo.
func agroscopeTextPayload(payload []byte) bool {
	for _, c := range payload {
		if c == 0x7f || c < 0x20 && c != '\t' && c != '\n' && c != '\r' {
			return false
		}
	}
	return utf8.Valid(payload)
}

// agroscopeUplink is toAgroscopeUplink. The misspelt VDC_intput_V is the
// Dragino codec's own field name and part of the receiver's format.
func agroscopeUplink(data, info jsvalue.Value) (string, jsvalue.Value) {
	decoded := data.Get("object")
	if !agroscopeDendrometer(info, decoded) || agroscopeChameleonV3(data) {
		return "", jsvalue.Value{}
	}
	eui := info.Get("devEui")
	if !eui.Truthy() {
		eui = data.Get("devEui")
	}
	devEui := agroscopeDevEUI(eui.OrEmpty().MustString())
	payloadHex := agroscopePayloadHex(data.Get("data"))
	at := data.Get("time").OrEmpty().TrimmedString()
	voltage, ok := agroscopeFirstFinite(decoded, "VDC_intput_V", "VDC_input_V", "ADC_CH0V", "adc_ch0v")
	if devEui == "" || payloadHex == "" || !at.Truthy() || !ok {
		return "", jsvalue.Value{}
	}
	p := jsvalue.Property
	var readings []jsvalue.Field
	if battery, ok := agroscopeFirstFinite(decoded, "Bat_V", "BatV", "bat_v", "Battery", "battery"); ok {
		readings = append(readings, p("Bat_V", battery))
	}
	readings = append(readings, p("VDC_intput_V", voltage))
	fPort := data.Get("fPort")
	if fPort.Kind == jsvalue.Undefined || fPort.Kind == jsvalue.Null {
		fPort = jsvalue.Str("")
	}
	return "OSI_dendro/" + devEui + "/uplink", jsvalue.Obj(p("DevEUI_uplink", jsvalue.Obj(
		p("Time", at),
		p("DevEUI", jsvalue.Str(devEui)),
		p("FPort", jsvalue.Str(fPort.MustString())),
		p("payload_hex", jsvalue.Str(payloadHex)),
		p("payload", jsvalue.Obj(readings...)),
	)))
}

// agroscopeDendrometer is isDendrometerProfile: an LSN50 with a Chameleon
// reader shares the profile family but is not a dendrometer.
func agroscopeDendrometer(info, decoded jsvalue.Value) bool {
	name := jsvalue.Upper(info.Get("deviceProfileName").OrEmpty().MustString())
	if strings.Contains(name, "CHAMELEON") ||
		decoded.Get("Chameleon_Payload_Version").Kind != jsvalue.Undefined ||
		decoded.Get("Chameleon_Array_ID").Kind != jsvalue.Undefined {
		return false
	}
	return strings.Contains(name, "DENDRO") || strings.Contains(name, "LSN50") || strings.Contains(name, "DRAGINO")
}

// agroscopeChameleonV3 is isChameleonV3Frame: a profile codec older than the
// V3 frame decodes it without Chameleon keys, so the raw bytes decide.
func agroscopeChameleonV3(data jsvalue.Value) bool {
	if data.Get("fPort").MustNumber() != 2 || !data.Get("data").Truthy() {
		return false
	}
	frame := loRainBase64(data.Get("data").MustString())
	return len(frame) >= 41 && frame[8] == 3 && (frame[6]&0x7c)>>2 == 2
}

func agroscopeDevEUI(raw string) string {
	return jsvalue.Upper(strings.Map(func(r rune) rune {
		if r >= '0' && r <= '9' || r >= 'a' && r <= 'f' || r >= 'A' && r <= 'F' {
			return r
		}
		return -1
	}, raw))
}

// agroscopePayloadHex is payloadHex, which catches a failed conversion.
func agroscopePayloadHex(data jsvalue.Value) string {
	text, err := data.OrEmpty().CoerceString()
	if err != nil {
		return ""
	}
	return hex.EncodeToString(loRainBase64(text))
}

// agroscopeFirstFinite is firstFinite with numberOrNull: null and "" are
// absent, every other value counts when Number() makes it finite.
func agroscopeFirstFinite(source jsvalue.Value, keys ...string) (jsvalue.Value, bool) {
	for _, key := range keys {
		value := source.Get(key)
		if value.Kind == jsvalue.Undefined || value.Kind == jsvalue.Null ||
			value.Kind == jsvalue.String && len(value.Text) == 0 {
			continue
		}
		if n := value.MustNumber(); n-n == 0 { // neither NaN nor infinite
			return jsvalue.Num(n), true
		}
	}
	return jsvalue.Value{}, false
}

// The broker node's settings: MQTT 3.1.1, clean session, keepalive 60 s,
// mqttReconnectTime 15 s.
const (
	agroscopeKeepAlive = 60 * time.Second
	agroscopeReconnect = 15 * time.Second
	agroscopeTimeout   = 30 * time.Second
	agroscopeBacklog   = 1024
)

type agroscopeMessageOut struct {
	topic   string
	payload []byte
}

// agroscopeMQTT owns the connection. Its own goroutine hands messages to the
// MQTT client, whose Publish can wait on a stalled socket.
type agroscopeMQTT struct {
	client mqtt.Client
	queue  chan agroscopeMessageOut
	cancel context.CancelFunc
}

func startAgroscopeMQTT(parent context.Context, beforeDial func() error, broker agroscopeBroker) (agroscopePublisher, error) {
	address, err := broker.address()
	if err != nil {
		return nil, err
	}
	id := make([]byte, 8)
	if _, err := rand.Read(id); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(parent)
	opts := mqtt.NewClientOptions().AddBroker("tcp://" + address).
		SetClientID("nodered_" + hex.EncodeToString(id)).
		SetUsername(broker.username).SetPassword(broker.password).
		SetProtocolVersion(4).SetCleanSession(true).SetKeepAlive(agroscopeKeepAlive).
		SetConnectTimeout(agroscopeTimeout).SetWriteTimeout(agroscopeTimeout).
		SetConnectRetry(true).SetConnectRetryInterval(agroscopeReconnect).
		SetAutoReconnect(true).SetMaxReconnectInterval(agroscopeReconnect)
	opts.SetCustomOpenConnectionFn(func(_ *url.URL, _ mqtt.ClientOptions) (net.Conn, error) {
		if err := beforeDial(); err != nil {
			return nil, err
		}
		dialer := net.Dialer{Timeout: agroscopeTimeout}
		return dialer.DialContext(ctx, "tcp", address)
	})
	opts.SetConnectionNotificationHandler(func(_ mqtt.Client, event mqtt.ConnectionNotification) {
		if ctx.Err() != nil {
			return
		}
		switch event := event.(type) {
		case mqtt.ConnectionNotificationConnected:
			log.Print("Agroscope MQTT: connected")
		case mqtt.ConnectionNotificationLost:
			log.Printf("Agroscope MQTT: connection lost: %v", event.Reason)
		case mqtt.ConnectionNotificationFailed:
			log.Printf("Agroscope MQTT: connection failed: %v", event.Reason)
		}
	})
	m := &agroscopeMQTT{client: mqtt.NewClient(opts), queue: make(chan agroscopeMessageOut, agroscopeBacklog), cancel: cancel}
	go m.send(ctx)
	m.client.Connect()
	log.Printf("Agroscope MQTT: forwarding dendrometer uplinks to %s", address)
	return m, nil
}

// address refuses what the TCP client cannot dial. Node-RED also takes a
// URL as the broker; no gateway setting uses one.
func (b agroscopeBroker) address() (string, error) {
	if strings.ContainsAny(b.host, "/@ \t") {
		return "", errors.New("AGROSCOPE_MQTT_HOST is not a host name or address")
	}
	port, err := strconv.ParseUint(b.port, 10, 16)
	if err != nil || port == 0 {
		return "", errors.New("AGROSCOPE_MQTT_PORT is not a port number")
	}
	joined := net.JoinHostPort(b.host, strconv.FormatUint(port, 10))
	if _, err := url.Parse("tcp://" + joined); err != nil {
		return "", errors.New("AGROSCOPE_MQTT_HOST is not a host name or address")
	}
	return joined, nil
}

// Publish keeps nothing while the broker is unreachable, as the pinned
// Node-RED broker node does. The client resends a message that was handed to
// it and not acknowledged after it reconnects.
func (m *agroscopeMQTT) Publish(topic string, payload []byte) error {
	procfence.Admit() // no new publish after a fatal scheduler fault
	if !m.client.IsConnectionOpen() {
		return nil
	}
	select {
	case m.queue <- agroscopeMessageOut{topic, payload}:
		return nil
	default:
		return errors.New("Agroscope MQTT: the broker is too slow, uplink not forwarded")
	}
}

func (m *agroscopeMQTT) send(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case message := <-m.queue:
			token := m.client.Publish(message.topic, 1, false, message.payload)
			select {
			case <-token.Done(): // refused at once, or already acknowledged
				if err := token.Error(); err != nil && ctx.Err() == nil {
					log.Printf("Agroscope MQTT: publish: %v", err)
				}
			default:
			}
		}
	}
}

func (m *agroscopeMQTT) Close() {
	m.cancel()
	m.client.Disconnect(250)
}
