package main

import (
	"context"
	"errors"
	"net"
	"strings"
	"testing"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"
	"github.com/eclipse/paho.mqtt.golang/packets"

	"osi-edge/internal/ingest"
)

const agroscopeTestTopic = "OSI_dendro/A840410000000001/uplink"

// agroscopeCases are answers of the f7466016 JavaScript itself:
// agroscope-forward-fn with codecs/agroscope_uplink_transform.js on Node
// 20.18.3, behind the mqtt in node's is-utf8 check and JSON parse. want is the
// published payload, "" where the node returns null; fails where it reports an
// error. Every message goes to agroscopeTestTopic.
var agroscopeCases = []struct {
	name, uplink, want string
	fails              bool
}{
	{"LSN50 profile", `{"deviceInfo":{"devEui":"a840410000000001","deviceProfileName":"OSI Dragino LSN50"},"time":"2026-07-07T09:48:32.101+02:00","fPort":2,"data":"DT4AAQ==","object":{"BatV":3.39,"ADC_CH0V":1.234,"Work_mode":"IIC"}}`, `{"DevEUI_uplink":{"Time":"2026-07-07T09:48:32.101+02:00","DevEUI":"A840410000000001","FPort":"2","payload_hex":"0d3e0001","payload":{"Bat_V":3.39,"VDC_intput_V":1.234}}}`, false},
	{"dendrometer profile", `{"deviceInfo":{"devEui":"a840410000000001","deviceProfileName":"Partner dendro v2"},"time":"2026-07-07T09:48:32.101+02:00","fPort":2,"data":"DT4AAQ==","object":{"BatV":3.39,"ADC_CH0V":1.234,"Work_mode":"IIC"}}`, `{"DevEUI_uplink":{"Time":"2026-07-07T09:48:32.101+02:00","DevEUI":"A840410000000001","FPort":"2","payload_hex":"0d3e0001","payload":{"Bat_V":3.39,"VDC_intput_V":1.234}}}`, false},
	{"Dragino profile, lower case", `{"deviceInfo":{"devEui":"a840410000000001","deviceProfileName":"dragino node"},"time":"2026-07-07T09:48:32.101+02:00","fPort":2,"data":"DT4AAQ==","object":{"BatV":3.39,"ADC_CH0V":1.234,"Work_mode":"IIC"}}`, `{"DevEUI_uplink":{"Time":"2026-07-07T09:48:32.101+02:00","DevEUI":"A840410000000001","FPort":"2","payload_hex":"0d3e0001","payload":{"Bat_V":3.39,"VDC_intput_V":1.234}}}`, false},
	{"SDI-12 profile named Dragino", `{"deviceInfo":{"devEui":"a840410000000001","deviceProfileName":"OSI Dragino SDI-12"},"time":"2026-07-07T09:48:32.101+02:00","fPort":2,"data":"DT4AAQ==","object":{"BatV":3.39,"ADC_CH0V":1.234,"Work_mode":"IIC"}}`, `{"DevEUI_uplink":{"Time":"2026-07-07T09:48:32.101+02:00","DevEUI":"A840410000000001","FPort":"2","payload_hex":"0d3e0001","payload":{"Bat_V":3.39,"VDC_intput_V":1.234}}}`, false},
	{"KIWI profile", `{"deviceInfo":{"devEui":"a840410000000001","deviceProfileName":"OSI KIWI Sensor"},"time":"2026-07-07T09:48:32.101+02:00","fPort":2,"data":"DT4AAQ==","object":{"BatV":3.39,"ADC_CH0V":1.234,"Work_mode":"IIC"}}`, "", false},
	{"LoRain profile", `{"deviceInfo":{"devEui":"a840410000000001","deviceProfileName":"OSI Aqua-Scope LoRain"},"time":"2026-07-07T09:48:32.101+02:00","fPort":2,"data":"DT4AAQ==","object":{"BatV":3.39,"ADC_CH0V":1.234,"Work_mode":"IIC"}}`, "", false},
	{"STREGA profile", `{"deviceInfo":{"devEui":"a840410000000001","deviceProfileName":"OSI STREGA Valve"},"time":"2026-07-07T09:48:32.101+02:00","fPort":2,"data":"DT4AAQ==","object":{"BatV":3.39,"ADC_CH0V":1.234,"Work_mode":"IIC"}}`, "", false},
	{"no profile name", `{"deviceInfo":{"devEui":"a840410000000001"},"time":"2026-07-07T09:48:32.101+02:00","fPort":2,"data":"DT4AAQ==","object":{"BatV":3.39,"ADC_CH0V":1.234,"Work_mode":"IIC"}}`, "", false},
	{"profile name at the top level only", `{"deviceInfo":{"devEui":"a840410000000001"},"time":"2026-07-07T09:48:32.101+02:00","fPort":2,"data":"DT4AAQ==","object":{"BatV":3.39,"ADC_CH0V":1.234,"Work_mode":"IIC"},"deviceProfileName":"OSI Dragino LSN50"}`, "", false},
	{"Chameleon profile", `{"deviceInfo":{"devEui":"a840410000000001","deviceProfileName":"LSN50 Chameleon"},"time":"2026-07-07T09:48:32.101+02:00","fPort":2,"data":"DT4AAQ==","object":{"BatV":3.39,"ADC_CH0V":1.234,"Work_mode":"IIC"}}`, "", false},
	{"Chameleon version key", `{"deviceInfo":{"devEui":"a840410000000001","deviceProfileName":"OSI Dragino LSN50"},"time":"2026-07-07T09:48:32.101+02:00","fPort":2,"data":"DT4AAQ==","object":{"ADC_CH0V":1.1,"Chameleon_Payload_Version":null}}`, "", false},
	{"Chameleon array key", `{"deviceInfo":{"devEui":"a840410000000001","deviceProfileName":"OSI Dragino LSN50"},"time":"2026-07-07T09:48:32.101+02:00","fPort":2,"data":"DT4AAQ==","object":{"ADC_CH0V":1.1,"Chameleon_Array_ID":"x"}}`, "", false},
	{"Chameleon V3 frame", `{"deviceInfo":{"devEui":"a840410000000001","deviceProfileName":"OSI Dragino LSN50"},"time":"2026-07-07T09:48:32.101+02:00","fPort":2,"data":"AAECAwQFCAcDCQoLDA0ODxAREhMUFRYXGBkaGxwdHh8gISIjJCUmJyg=","object":{"BatV":3.39,"ADC_CH0V":1.234,"Work_mode":"IIC"}}`, "", false},
	{"V3 frame on another port", `{"deviceInfo":{"devEui":"a840410000000001","deviceProfileName":"OSI Dragino LSN50"},"time":"2026-07-07T09:48:32.101+02:00","fPort":3,"data":"AAECAwQFCAcDCQoLDA0ODxAREhMUFRYXGBkaGxwdHh8gISIjJCUmJyg=","object":{"BatV":3.39,"ADC_CH0V":1.234,"Work_mode":"IIC"}}`, `{"DevEUI_uplink":{"Time":"2026-07-07T09:48:32.101+02:00","DevEUI":"A840410000000001","FPort":"3","payload_hex":"000102030405080703090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f202122232425262728","payload":{"Bat_V":3.39,"VDC_intput_V":1.234}}}`, false},
	{"V3 frame one byte short", `{"deviceInfo":{"devEui":"a840410000000001","deviceProfileName":"OSI Dragino LSN50"},"time":"2026-07-07T09:48:32.101+02:00","fPort":2,"data":"AAECAwQFCAcDCQoLDA0ODxAREhMUFRYXGBkaGxwdHh8gISIjJCUmJw==","object":{"BatV":3.39,"ADC_CH0V":1.234,"Work_mode":"IIC"}}`, `{"DevEUI_uplink":{"Time":"2026-07-07T09:48:32.101+02:00","DevEUI":"A840410000000001","FPort":"2","payload_hex":"000102030405080703090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f2021222324252627","payload":{"Bat_V":3.39,"VDC_intput_V":1.234}}}`, false},
	{"V3 frame in another mode", `{"deviceInfo":{"devEui":"a840410000000001","deviceProfileName":"OSI Dragino LSN50"},"time":"2026-07-07T09:48:32.101+02:00","fPort":2,"data":"AAECAwQFBAcDCQoLDA0ODxAREhMUFRYXGBkaGxwdHh8gISIjJCUmJyg=","object":{"BatV":3.39,"ADC_CH0V":1.234,"Work_mode":"IIC"}}`, `{"DevEUI_uplink":{"Time":"2026-07-07T09:48:32.101+02:00","DevEUI":"A840410000000001","FPort":"2","payload_hex":"000102030405040703090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f202122232425262728","payload":{"Bat_V":3.39,"VDC_intput_V":1.234}}}`, false},
	{"V3 frame, port as text", `{"deviceInfo":{"devEui":"a840410000000001","deviceProfileName":"OSI Dragino LSN50"},"time":"2026-07-07T09:48:32.101+02:00","fPort":"2","data":"AAECAwQFCAcDCQoLDA0ODxAREhMUFRYXGBkaGxwdHh8gISIjJCUmJyg=","object":{"BatV":3.39,"ADC_CH0V":1.234,"Work_mode":"IIC"}}`, "", false},
	{"top-level EUI", `{"deviceInfo":{"deviceProfileName":"LSN50"},"time":"2026-07-07T09:48:32.101+02:00","fPort":2,"data":"DT4AAQ==","object":{"BatV":3.39,"ADC_CH0V":1.234,"Work_mode":"IIC"},"devEui":"a8-40-41-00-00-00-00-01"}`, `{"DevEUI_uplink":{"Time":"2026-07-07T09:48:32.101+02:00","DevEUI":"A840410000000001","FPort":"2","payload_hex":"0d3e0001","payload":{"Bat_V":3.39,"VDC_intput_V":1.234}}}`, false},
	{"EUI without hex digits", `{"deviceInfo":{"deviceProfileName":"LSN50","devEui":"xyz"},"time":"2026-07-07T09:48:32.101+02:00","fPort":2,"data":"DT4AAQ==","object":{"BatV":3.39,"ADC_CH0V":1.234,"Work_mode":"IIC"}}`, "", false},
	{"no EUI", `{"deviceInfo":{"deviceProfileName":"LSN50"},"time":"2026-07-07T09:48:32.101+02:00","fPort":2,"data":"DT4AAQ==","object":{"BatV":3.39,"ADC_CH0V":1.234,"Work_mode":"IIC"}}`, "", false},
	{"no time", `{"deviceInfo":{"devEui":"a840410000000001","deviceProfileName":"OSI Dragino LSN50"},"fPort":2,"data":"DT4AAQ==","object":{"BatV":3.39,"ADC_CH0V":1.234,"Work_mode":"IIC"}}`, "", false},
	{"blank time", `{"deviceInfo":{"devEui":"a840410000000001","deviceProfileName":"OSI Dragino LSN50"},"time":"  ","fPort":2,"data":"DT4AAQ==","object":{"BatV":3.39,"ADC_CH0V":1.234,"Work_mode":"IIC"}}`, "", false},
	{"padded time", "{\"deviceInfo\":{\"devEui\":\"a840410000000001\",\"deviceProfileName\":\"OSI Dragino LSN50\"},\"time\":\" 2026-07-07T09:48:32Z\xc2\xa0\",\"fPort\":2,\"data\":\"DT4AAQ==\",\"object\":{\"BatV\":3.39,\"ADC_CH0V\":1.234,\"Work_mode\":\"IIC\"}}", `{"DevEUI_uplink":{"Time":"2026-07-07T09:48:32Z","DevEUI":"A840410000000001","FPort":"2","payload_hex":"0d3e0001","payload":{"Bat_V":3.39,"VDC_intput_V":1.234}}}`, false},
	{"numeric time", `{"deviceInfo":{"devEui":"a840410000000001","deviceProfileName":"OSI Dragino LSN50"},"time":1234.5,"fPort":2,"data":"DT4AAQ==","object":{"BatV":3.39,"ADC_CH0V":1.234,"Work_mode":"IIC"}}`, `{"DevEUI_uplink":{"Time":"1234.5","DevEUI":"A840410000000001","FPort":"2","payload_hex":"0d3e0001","payload":{"Bat_V":3.39,"VDC_intput_V":1.234}}}`, false},
	{"no data", `{"deviceInfo":{"devEui":"a840410000000001","deviceProfileName":"OSI Dragino LSN50"},"time":"2026-07-07T09:48:32.101+02:00","fPort":2,"object":{"BatV":3.39,"ADC_CH0V":1.234,"Work_mode":"IIC"}}`, "", false},
	{"data without base64 digits", `{"deviceInfo":{"devEui":"a840410000000001","deviceProfileName":"OSI Dragino LSN50"},"time":"2026-07-07T09:48:32.101+02:00","fPort":2,"data":"====","object":{"BatV":3.39,"ADC_CH0V":1.234,"Work_mode":"IIC"}}`, "", false},
	{"URL-safe data", `{"deviceInfo":{"devEui":"a840410000000001","deviceProfileName":"OSI Dragino LSN50"},"time":"2026-07-07T09:48:32.101+02:00","fPort":2,"data":"_-8","object":{"BatV":3.39,"ADC_CH0V":1.234,"Work_mode":"IIC"}}`, `{"DevEUI_uplink":{"Time":"2026-07-07T09:48:32.101+02:00","DevEUI":"A840410000000001","FPort":"2","payload_hex":"ffef","payload":{"Bat_V":3.39,"VDC_intput_V":1.234}}}`, false},
	{"spaced data", `{"deviceInfo":{"devEui":"a840410000000001","deviceProfileName":"OSI Dragino LSN50"},"time":"2026-07-07T09:48:32.101+02:00","fPort":2,"data":"DT 4A\nAQ","object":{"BatV":3.39,"ADC_CH0V":1.234,"Work_mode":"IIC"}}`, `{"DevEUI_uplink":{"Time":"2026-07-07T09:48:32.101+02:00","DevEUI":"A840410000000001","FPort":"2","payload_hex":"0d3e0001","payload":{"Bat_V":3.39,"VDC_intput_V":1.234}}}`, false},
	{"no object", `{"deviceInfo":{"devEui":"a840410000000001","deviceProfileName":"OSI Dragino LSN50"},"time":"2026-07-07T09:48:32.101+02:00","fPort":2,"data":"DT4AAQ=="}`, "", false},
	{"object is a list", `{"deviceInfo":{"devEui":"a840410000000001","deviceProfileName":"OSI Dragino LSN50"},"time":"2026-07-07T09:48:32.101+02:00","fPort":2,"data":"DT4AAQ==","object":[1]}`, "", false},
	{"no voltage", `{"deviceInfo":{"devEui":"a840410000000001","deviceProfileName":"OSI Dragino LSN50"},"time":"2026-07-07T09:48:32.101+02:00","fPort":2,"data":"DT4AAQ==","object":{"BatV":3.3}}`, "", false},
	{"no battery", `{"deviceInfo":{"devEui":"a840410000000001","deviceProfileName":"OSI Dragino LSN50"},"time":"2026-07-07T09:48:32.101+02:00","fPort":2,"data":"DT4AAQ==","object":{"ADC_CH0V":1.5}}`, `{"DevEUI_uplink":{"Time":"2026-07-07T09:48:32.101+02:00","DevEUI":"A840410000000001","FPort":"2","payload_hex":"0d3e0001","payload":{"VDC_intput_V":1.5}}}`, false},
	{"first finite voltage wins", `{"deviceInfo":{"devEui":"a840410000000001","deviceProfileName":"OSI Dragino LSN50"},"time":"2026-07-07T09:48:32.101+02:00","fPort":2,"data":"DT4AAQ==","object":{"VDC_intput_V":"n/a","VDC_input_V":"0.75","ADC_CH0V":2}}`, `{"DevEUI_uplink":{"Time":"2026-07-07T09:48:32.101+02:00","DevEUI":"A840410000000001","FPort":"2","payload_hex":"0d3e0001","payload":{"VDC_intput_V":0.75}}}`, false},
	{"exact misspelt key first", `{"deviceInfo":{"devEui":"a840410000000001","deviceProfileName":"OSI Dragino LSN50"},"time":"2026-07-07T09:48:32.101+02:00","fPort":2,"data":"DT4AAQ==","object":{"adc_ch0v":4,"ADC_CH0V":3,"VDC_input_V":2,"VDC_intput_V":1,"battery":9,"Bat_V":8}}`, `{"DevEUI_uplink":{"Time":"2026-07-07T09:48:32.101+02:00","DevEUI":"A840410000000001","FPort":"2","payload_hex":"0d3e0001","payload":{"Bat_V":8,"VDC_intput_V":1}}}`, false},
	{"empty and null voltages", `{"deviceInfo":{"devEui":"a840410000000001","deviceProfileName":"OSI Dragino LSN50"},"time":"2026-07-07T09:48:32.101+02:00","fPort":2,"data":"DT4AAQ==","object":{"VDC_intput_V":"","VDC_input_V":null,"ADC_CH0V":0}}`, `{"DevEUI_uplink":{"Time":"2026-07-07T09:48:32.101+02:00","DevEUI":"A840410000000001","FPort":"2","payload_hex":"0d3e0001","payload":{"VDC_intput_V":0}}}`, false},
	{"boolean voltage", `{"deviceInfo":{"devEui":"a840410000000001","deviceProfileName":"OSI Dragino LSN50"},"time":"2026-07-07T09:48:32.101+02:00","fPort":2,"data":"DT4AAQ==","object":{"ADC_CH0V":true,"BatV":false}}`, `{"DevEUI_uplink":{"Time":"2026-07-07T09:48:32.101+02:00","DevEUI":"A840410000000001","FPort":"2","payload_hex":"0d3e0001","payload":{"Bat_V":0,"VDC_intput_V":1}}}`, false},
	{"small and large numbers", `{"deviceInfo":{"devEui":"a840410000000001","deviceProfileName":"OSI Dragino LSN50"},"time":"2026-07-07T09:48:32.101+02:00","fPort":2,"data":"DT4AAQ==","object":{"ADC_CH0V":1e-07,"BatV":1e+21}}`, `{"DevEUI_uplink":{"Time":"2026-07-07T09:48:32.101+02:00","DevEUI":"A840410000000001","FPort":"2","payload_hex":"0d3e0001","payload":{"Bat_V":1e+21,"VDC_intput_V":1e-7}}}`, false},
	{"negative zero", `{"deviceInfo":{"devEui":"a840410000000001","deviceProfileName":"LSN50"},"time":"t","data":"AQ","object":{"ADC_CH0V":-0,"BatV":1e999}}`, `{"DevEUI_uplink":{"Time":"t","DevEUI":"A840410000000001","FPort":"","payload_hex":"01","payload":{"VDC_intput_V":0}}}`, false},
	{"no port", `{"deviceInfo":{"devEui":"a840410000000001","deviceProfileName":"OSI Dragino LSN50"},"time":"2026-07-07T09:48:32.101+02:00","data":"DT4AAQ==","object":{"BatV":3.39,"ADC_CH0V":1.234,"Work_mode":"IIC"}}`, `{"DevEUI_uplink":{"Time":"2026-07-07T09:48:32.101+02:00","DevEUI":"A840410000000001","FPort":"","payload_hex":"0d3e0001","payload":{"Bat_V":3.39,"VDC_intput_V":1.234}}}`, false},
	{"null port", `{"deviceInfo": {"devEui": "a840410000000001", "deviceProfileName": "OSI Dragino LSN50"}, "time": "2026-07-07T09:48:32.101+02:00", "fPort": null, "data": "DT4AAQ==", "object": {"BatV": 3.39, "ADC_CH0V": 1.234, "Work_mode": "IIC"}}`, `{"DevEUI_uplink":{"Time":"2026-07-07T09:48:32.101+02:00","DevEUI":"A840410000000001","FPort":"","payload_hex":"0d3e0001","payload":{"Bat_V":3.39,"VDC_intput_V":1.234}}}`, false},
	{"port zero", `{"deviceInfo":{"devEui":"a840410000000001","deviceProfileName":"OSI Dragino LSN50"},"time":"2026-07-07T09:48:32.101+02:00","fPort":0,"data":"DT4AAQ==","object":{"BatV":3.39,"ADC_CH0V":1.234,"Work_mode":"IIC"}}`, `{"DevEUI_uplink":{"Time":"2026-07-07T09:48:32.101+02:00","DevEUI":"A840410000000001","FPort":"0","payload_hex":"0d3e0001","payload":{"Bat_V":3.39,"VDC_intput_V":1.234}}}`, false},
	{"text port", `{"deviceInfo":{"devEui":"a840410000000001","deviceProfileName":"OSI Dragino LSN50"},"time":"2026-07-07T09:48:32.101+02:00","fPort":"x","data":"DT4AAQ==","object":{"BatV":3.39,"ADC_CH0V":1.234,"Work_mode":"IIC"}}`, `{"DevEUI_uplink":{"Time":"2026-07-07T09:48:32.101+02:00","DevEUI":"A840410000000001","FPort":"x","payload_hex":"0d3e0001","payload":{"Bat_V":3.39,"VDC_intput_V":1.234}}}`, false},
	{"JSON text inside a JSON string", `"{\"deviceInfo\":{\"devEui\":\"a840410000000001\",\"deviceProfileName\":\"OSI Dragino LSN50\"},\"time\":\"2026-07-07T09:48:32.101+02:00\",\"fPort\":2,\"data\":\"DT4AAQ==\",\"object\":{\"BatV\":3.39,\"ADC_CH0V\":1.234,\"Work_mode\":\"IIC\"}}"`, `{"DevEUI_uplink":{"Time":"2026-07-07T09:48:32.101+02:00","DevEUI":"A840410000000001","FPort":"2","payload_hex":"0d3e0001","payload":{"Bat_V":3.39,"VDC_intput_V":1.234}}}`, false},
	{"invalid JSON inside a string", `"{"`, "", true},
	{"invalid JSON", "{", "", true},
	{"empty payload", "", "", true},
	{"null", "null", "", false},
	{"number", "5", "", false},
	{"list", "[]", "", false},
	{"deviceInfo is text", `{"deviceInfo":"x","deviceProfileName":"LSN50"}`, "", false},
	{"empty deviceInfo", `{"deviceInfo":null}`, "", false},
	{"byte order mark", "\xef\xbb\xbf{\"deviceInfo\":{\"devEui\":\"a840410000000001\",\"deviceProfileName\":\"OSI Dragino LSN50\"},\"time\":\"2026-07-07T09:48:32.101+02:00\",\"fPort\":2,\"data\":\"DT4AAQ==\",\"object\":{\"BatV\":3.39,\"ADC_CH0V\":1.234,\"Work_mode\":\"IIC\"}}", "", true},
	{"invalid UTF-8", "\xff{\"deviceInfo\":{\"devEui\":\"a840410000000001\",\"deviceProfileName\":\"OSI Dragino LSN50\"},\"time\":\"2026-07-07T09:48:32.101+02:00\",\"fPort\":2,\"data\":\"DT4AAQ==\",\"object\":{\"BatV\":3.39,\"ADC_CH0V\":1.234,\"Work_mode\":\"IIC\"}}", "", false},
	{"DEL inside a string", "{\"deviceInfo\":{\"devEui\":\"a840410000000001\",\"deviceProfileName\":\"OSI Dragino LSN50\"},\"time\":\"t\x7f\",\"fPort\":2,\"data\":\"DT4AAQ==\",\"object\":{\"BatV\":3.39,\"ADC_CH0V\":1.234,\"Work_mode\":\"IIC\"}}", "", false},
	{"raw control character", "\x01{", "", false},
	{"profile name cannot convert", `{"deviceInfo":{"devEui":"a840410000000001","deviceProfileName":{"toString":1}},"time":"2026-07-07T09:48:32.101+02:00","fPort":2,"data":"DT4AAQ==","object":{"BatV":3.39,"ADC_CH0V":1.234,"Work_mode":"IIC"}}`, "", true},
	{"data cannot convert, port 2", `{"deviceInfo":{"devEui":"a840410000000001","deviceProfileName":"OSI Dragino LSN50"},"time":"2026-07-07T09:48:32.101+02:00","fPort":2,"data":{"toString":1},"object":{"BatV":3.39,"ADC_CH0V":1.234,"Work_mode":"IIC"}}`, "", true},
	{"data cannot convert, port 3", `{"deviceInfo":{"devEui":"a840410000000001","deviceProfileName":"OSI Dragino LSN50"},"time":"2026-07-07T09:48:32.101+02:00","fPort":3,"data":{"toString":1},"object":{"BatV":3.39,"ADC_CH0V":1.234,"Work_mode":"IIC"}}`, "", false},
	{"voltage cannot convert", `{"deviceInfo":{"devEui":"a840410000000001","deviceProfileName":"OSI Dragino LSN50"},"time":"2026-07-07T09:48:32.101+02:00","fPort":2,"data":"DT4AAQ==","object":{"ADC_CH0V":{"toString":1}}}`, "", true},
	{"port cannot convert", `{"deviceInfo":{"devEui":"a840410000000001","deviceProfileName":"OSI Dragino LSN50"},"time":"2026-07-07T09:48:32.101+02:00","fPort":{"toString":1},"data":"DT4AAQ==","object":{"BatV":3.39,"ADC_CH0V":1.234,"Work_mode":"IIC"}}`, "", true},
	{"unicode time", "{\"deviceInfo\":{\"devEui\":\"a840410000000001\",\"deviceProfileName\":\"OSI Dragino LSN50\"},\"time\":\"\xc3\xa9\xe2\x80\xa8\\\"\\\\\",\"fPort\":2,\"data\":\"DT4AAQ==\",\"object\":{\"BatV\":3.39,\"ADC_CH0V\":1.234,\"Work_mode\":\"IIC\"}}", "{\"DevEUI_uplink\":{\"Time\":\"\xc3\xa9\xe2\x80\xa8\\\"\\\\\",\"DevEUI\":\"A840410000000001\",\"FPort\":\"2\",\"payload_hex\":\"0d3e0001\",\"payload\":{\"Bat_V\":3.39,\"VDC_intput_V\":1.234}}}", false},
}

type agroscopeSent struct{ topic, payload string }

type agroscopeRecorder struct {
	sent   []agroscopeSent
	err    error
	closed int
}

func (r *agroscopeRecorder) Publish(topic string, payload []byte) error {
	r.sent = append(r.sent, agroscopeSent{topic, string(payload)})
	return r.err
}
func (r *agroscopeRecorder) Close() { r.closed++ }

func agroscopeTestEnv(t *testing.T, enabled, address string) {
	t.Helper()
	host, port := "", ""
	if address != "" {
		var err error
		if host, port, err = net.SplitHostPort(address); err != nil {
			t.Fatal(err)
		}
	}
	for name, value := range map[string]string{
		"AGROSCOPE_FORWARD_ENABLED": enabled, "AGROSCOPE_MQTT_HOST": host, "AGROSCOPE_MQTT_PORT": port,
		"AGROSCOPE_MQTT_USERNAME": "", "AGROSCOPE_MQTT_PASSWORD": "",
	} {
		t.Setenv(name, value)
	}
}

func agroscopeAllowDial() error { return nil }

func TestAgroscopeForwardMatchesNode(t *testing.T) {
	for _, tc := range agroscopeCases {
		t.Run(tc.name, func(t *testing.T) {
			out := &agroscopeRecorder{}
			f := &agroscopeForward{publisher: out}
			err := f.handle(t.Context(), ingest.Uplink{Payload: []byte(tc.uplink)})
			if (err != nil) != tc.fails {
				t.Fatalf("error = %v, want an error: %t", err, tc.fails)
			}
			if tc.want == "" {
				if len(out.sent) != 0 {
					t.Fatalf("published %v, want nothing", out.sent)
				}
				return
			}
			if want := (agroscopeSent{agroscopeTestTopic, tc.want}); len(out.sent) != 1 || out.sent[0] != want {
				t.Fatalf("published %v\nwant %v", out.sent, want)
			}
		})
	}
}

func TestAgroscopeForwardReportsErrors(t *testing.T) {
	f := &agroscopeForward{publisher: &agroscopeRecorder{}}
	if err := f.handle(t.Context(), ingest.Uplink{Payload: []byte("{")}); err == nil || !strings.HasPrefix(err.Error(), "Agroscope forward invalid JSON: ") {
		t.Errorf("invalid JSON: %v", err)
	}
	refused := errors.New("synthetic refusal")
	f.publisher = &agroscopeRecorder{err: refused}
	if err := f.handle(t.Context(), ingest.Uplink{Payload: []byte(agroscopeCases[0].uplink)}); !errors.Is(err, refused) {
		t.Errorf("publisher refusal: %v", err)
	}
}

func TestAgroscopeEnabledValues(t *testing.T) {
	for value, enabled := range map[string]bool{
		"1": true, "true": true, "yes": true, "on": true, " TRUE ": true, "On": true,
		"": false, "0": false, "false": false, "no": false, "off": false, "2": false, "enabled": false,
	} {
		agroscopeTestEnv(t, value, "")
		out, starts := &agroscopeRecorder{}, 0
		f := newAgroscopeForward(t.Context(), agroscopeAllowDial, func(_ context.Context, _ func() error, broker agroscopeBroker) (agroscopePublisher, error) {
			starts++
			if want := (agroscopeBroker{host: "127.0.0.1", port: "1883"}); broker != want {
				t.Errorf("default broker = %+v, want %+v", broker, want)
			}
			return out, nil
		})
		if err := f.handle(t.Context(), ingest.Uplink{Payload: []byte(agroscopeCases[0].uplink)}); err != nil {
			t.Errorf("%q: %v", value, err)
		}
		f.close()
		want := 0
		if enabled {
			want = 1
		}
		if starts != want || len(out.sent) != want || out.closed != want {
			t.Errorf("%q: %d publishers, %d messages, %d closes, want %d of each", value, starts, len(out.sent), out.closed, want)
		}
	}
}

// The production publisher with a reachable broker configured: off must not
// even open a connection.
func TestAgroscopeDisabledNeverDials(t *testing.T) {
	for _, value := range []string{"", "0", "false"} {
		ln, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		agroscopeTestEnv(t, value, ln.Addr().String())
		dials := 0
		f := newAgroscopeForward(t.Context(), func() error { dials++; return nil }, startAgroscopeMQTT)
		// Invalid JSON is not even parsed while forwarding is off.
		for _, uplink := range []string{agroscopeCases[0].uplink, "{"} {
			if err := f.handle(t.Context(), ingest.Uplink{Payload: []byte(uplink)}); err != nil {
				t.Errorf("%q: %v", value, err)
			}
		}
		if f.publisher != nil || dials != 0 {
			t.Errorf("%q: publisher %v, %d dial checks", value, f.publisher, dials)
		}
		ln.(*net.TCPListener).SetDeadline(time.Now().Add(100 * time.Millisecond))
		if conn, err := ln.Accept(); err == nil {
			conn.Close()
			t.Errorf("%q: the broker was dialed", value)
		}
		f.close()
		ln.Close()
	}
}

func TestAgroscopeBrokerSettings(t *testing.T) {
	agroscopeTestEnv(t, "1", "")
	t.Setenv("AGROSCOPE_MQTT_HOST", "broker.example")
	t.Setenv("AGROSCOPE_MQTT_PORT", "2883")
	t.Setenv("AGROSCOPE_MQTT_USERNAME", "user")
	if got, want := agroscopeBrokerFromEnv(), (agroscopeBroker{host: "broker.example", port: "2883"}); got != want {
		t.Errorf("username alone: %+v, want %+v", got, want)
	}
	t.Setenv("AGROSCOPE_MQTT_PASSWORD", "synthetic")
	if got, want := agroscopeBrokerFromEnv(), (agroscopeBroker{"broker.example", "2883", "user", "synthetic"}); got != want {
		t.Errorf("both credentials: %+v, want %+v", got, want)
	}
	for _, tc := range []struct{ host, port, want string }{
		{"127.0.0.1", "1883", "127.0.0.1:1883"},
		{"::1", "1883", "[::1]:1883"},
		{"mqtts://broker.example", "1883", ""},
		{"user@broker.example", "1883", ""},
		{"broker.example", "0", ""},
		{"broker.example", "65536", ""},
		{"broker.example", "mqtt", ""},
	} {
		got, err := agroscopeBroker{host: tc.host, port: tc.port}.address()
		if got != tc.want || (err != nil) != (tc.want == "") {
			t.Errorf("%s port %s: %q, %v, want %q", tc.host, tc.port, got, err, tc.want)
		}
	}
	t.Setenv("AGROSCOPE_MQTT_PORT", "mqtt")
	f := newAgroscopeForward(t.Context(), agroscopeAllowDial, startAgroscopeMQTT)
	if err := f.handle(t.Context(), ingest.Uplink{Payload: []byte(agroscopeCases[0].uplink)}); f.publisher != nil || err != nil {
		t.Errorf("invalid port: publisher %v, error %v, want forwarding off", f.publisher, err)
	}
}

// agroscopeTestBroker accepts MQTT 3.1.1 on loopback and acknowledges a
// PUBLISH only when told to.
type agroscopeTestBroker struct {
	connects  chan *packets.ConnectPacket
	publishes chan *packets.PublishPacket
	ack       chan bool // false closes the socket instead
}

func newAgroscopeTestBroker(t *testing.T) (*agroscopeTestBroker, string) {
	t.Helper()
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	b := &agroscopeTestBroker{make(chan *packets.ConnectPacket, 4), make(chan *packets.PublishPacket, 4), make(chan bool, 4)}
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go b.serve(conn)
		}
	}()
	return b, ln.Addr().String()
}

func (b *agroscopeTestBroker) serve(conn net.Conn) {
	defer conn.Close()
	for {
		packet, err := packets.ReadPacket(conn)
		if err != nil {
			return
		}
		switch p := packet.(type) {
		case *packets.ConnectPacket:
			b.connects <- p
			if packets.NewControlPacket(packets.Connack).Write(conn) != nil {
				return
			}
		case *packets.PublishPacket:
			b.publishes <- p
			if !<-b.ack {
				return
			}
			ack := packets.NewControlPacket(packets.Puback).(*packets.PubackPacket)
			ack.MessageID = p.MessageID
			if ack.Write(conn) != nil {
				return
			}
		}
	}
}

func agroscopeReceive[T any](t *testing.T, from <-chan T, what string) T {
	t.Helper()
	select {
	case v := <-from:
		return v
	case <-time.After(10 * time.Second):
		t.Fatalf("no %s", what)
		panic("unreachable")
	}
}

func agroscopeWaitOpen(t *testing.T, client mqtt.Client) {
	t.Helper()
	for limit := time.Now().Add(10 * time.Second); !client.IsConnectionOpen(); time.Sleep(time.Millisecond) {
		if time.Now().After(limit) {
			t.Fatal("the client did not connect")
		}
	}
}

func TestAgroscopeMQTTPublishes(t *testing.T) {
	broker, address := newAgroscopeTestBroker(t)
	agroscopeTestEnv(t, "1", address)
	t.Setenv("AGROSCOPE_MQTT_USERNAME", "user")
	t.Setenv("AGROSCOPE_MQTT_PASSWORD", "synthetic")
	f := newAgroscopeForward(t.Context(), agroscopeAllowDial, startAgroscopeMQTT)
	defer f.close()
	connect := agroscopeReceive(t, broker.connects, "CONNECT")
	if connect.ProtocolVersion != 4 || !connect.CleanSession || connect.Keepalive != 60 || connect.WillFlag ||
		connect.Username != "user" || string(connect.Password) != "synthetic" ||
		!strings.HasPrefix(connect.ClientIdentifier, "nodered_") || len(connect.ClientIdentifier) != len("nodered_")+16 {
		t.Errorf("CONNECT = %v", connect)
	}
	agroscopeWaitOpen(t, f.publisher.(*agroscopeMQTT).client)

	uplink := ingest.Uplink{Payload: []byte(agroscopeCases[0].uplink)}
	check := func(p *packets.PublishPacket, duplicate bool) {
		t.Helper()
		if p.TopicName != agroscopeTestTopic || string(p.Payload) != agroscopeCases[0].want || p.Qos != 1 || p.Retain || p.Dup != duplicate {
			t.Errorf("PUBLISH = %v %s", p, p.Payload)
		}
	}
	if err := f.handle(t.Context(), uplink); err != nil {
		t.Fatal(err)
	}
	check(agroscopeReceive(t, broker.publishes, "PUBLISH"), false)
	broker.ack <- true

	// An unacknowledged message is sent again on the next connection.
	if err := f.handle(t.Context(), uplink); err != nil {
		t.Fatal(err)
	}
	check(agroscopeReceive(t, broker.publishes, "second PUBLISH"), false)
	broker.ack <- false
	agroscopeReceive(t, broker.connects, "second CONNECT")
	check(agroscopeReceive(t, broker.publishes, "PUBLISH sent again"), true)
	broker.ack <- true
}

func TestAgroscopeMQTTKeepsNothingWhileOffline(t *testing.T) {
	broker, address := newAgroscopeTestBroker(t)
	agroscopeTestEnv(t, "1", address)
	checked := make(chan struct{}, 4)
	f := newAgroscopeForward(t.Context(), func() error { checked <- struct{}{}; return errors.New("synthetic dial refusal") }, startAgroscopeMQTT)
	defer f.close()
	agroscopeReceive(t, checked, "dial check")
	if err := f.handle(t.Context(), ingest.Uplink{Payload: []byte(agroscopeCases[0].uplink)}); err != nil {
		t.Errorf("offline: %v", err)
	}
	if n := len(f.publisher.(*agroscopeMQTT).queue); n != 0 {
		t.Errorf("%d messages queued while offline", n)
	}
	if len(broker.connects) != 0 {
		t.Error("the broker was dialed past the dial check")
	}
}

type agroscopeOpenClient struct{ mqtt.Client }

func (agroscopeOpenClient) IsConnectionOpen() bool { return true }

// Nothing takes messages from the queue here, as when the socket is stalled.
func TestAgroscopeMQTTNeverWaitsForTheBroker(t *testing.T) {
	m := &agroscopeMQTT{client: agroscopeOpenClient{}, queue: make(chan agroscopeMessageOut, 2)}
	done := make(chan [3]error, 1)
	go func() {
		done <- [3]error{m.Publish("a", nil), m.Publish("b", nil), m.Publish("c", nil)}
	}()
	got := agroscopeReceive(t, done, "return from Publish")
	if got[0] != nil || got[1] != nil || got[2] == nil {
		t.Errorf("Publish = %v, want only the third refused", got)
	}
}
