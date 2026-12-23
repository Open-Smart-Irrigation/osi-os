package main

// The field tester reply of the flows' radio-capture-fn, with
// osi-radio-helper's fieldtester.js at f7466016. A RAK10701 shows what its
// last uplink reached, from a six-byte fPort 2 downlink. FPort 2 is also the
// STREGA timed-action port, so both the OSI device type and the ChirpStack
// application must name the tester before anything is sent.

import (
	"context"
	"errors"
	"log"
	"math"
	"os"
	"slices"
	"time"

	"github.com/chirpstack/chirpstack/api/go/v4/api"
	"google.golang.org/protobuf/types/known/timestamppb"

	"osi-edge/internal/ingest"
	"osi-edge/internal/jsnum"
	"osi-edge/internal/jsvalue"
)

const (
	fieldTesterReplyPort = 2
	// ChirpStack drops a reply that misses its uplink's downlink, so it cannot
	// answer the next uplink with an old sequence byte.
	fieldTesterReplyLifetime = 700 * time.Millisecond
	fieldTesterStepMetres    = 250
	fieldTesterMaxSteps      = 128 // 32 km
)

// fieldTesterDownlink queues one unconfirmed fPort 2 frame.
type fieldTesterDownlink interface {
	enqueue(ctx context.Context, eui string, frame []byte, expires time.Time) error
	close() error
}

type fieldTesterRadio struct{ radio *valveRadio }

func openFieldTesterRadio() (fieldTesterDownlink, error) {
	radio, err := openValveRadio()
	if err != nil {
		return nil, err
	}
	return fieldTesterRadio{radio}, nil
}

func (f fieldTesterRadio) close() error { return f.radio.conn.Close() }

// enqueue is cs.enqueueDownlink. The call ends when the reply expires: the
// history lane waits for it, and a later answer is about a dead queue item.
func (f fieldTesterRadio) enqueue(ctx context.Context, eui string, frame []byte, expires time.Time) error {
	if !radioCaptureEUI.MatchString(eui) {
		return errors.New("DevEUI must be a 16-character hexadecimal EUI")
	}
	ctx, cancel := context.WithDeadline(ctx, expires)
	defer cancel()
	callCtx, stop := f.radio.request(ctx)
	defer stop()
	reply, err := f.radio.Enqueue(callCtx, &api.EnqueueDeviceQueueItemRequest{
		QueueItem: &api.DeviceQueueItem{DevEui: eui, FPort: fieldTesterReplyPort, Data: frame, ExpiresAt: timestamppb.New(expires)},
	})
	if err != nil {
		return errors.New(valveRPCMessage(err))
	}
	if !valveQueueID.MatchString(jsvalue.Trim(reply.GetId())) {
		return errors.New("enqueue returned an invalid queue id")
	}
	return nil
}

// replyToFieldTester answers a registered tester's standard field-test frame.
// A failed reply is logged and never reaches the capture.
func (r *radioIngest) replyToFieldTester(b *backend, ctx context.Context, event jsvalue.Value, observation radioCaptureObservation) {
	app := jsvalue.Lower(jsvalue.Trim(os.Getenv("CHIRPSTACK_APP_FIELD_TESTER")))
	uplinkApp := jsvalue.Lower(jsvalue.Trim(event.Get("deviceInfo").Get("applicationId").OrEmpty().MustString()))
	if app == "" || uplinkApp != app {
		return
	}
	switch fieldTesterFrameKind(event.Get("fPort"), event.Get("data")) {
	case fieldTesterExtended:
		log.Print("ingest radio: field tester reply not queued: extended-format uplink (fPort 11) is not implemented")
	case fieldTesterStandard:
		if err := r.sendFieldTesterReply(b, ctx, event, observation); err != nil {
			log.Printf("ingest radio: field tester reply not queued: %v", err)
		}
	}
}

func (r *radioIngest) sendFieldTesterReply(b *backend, ctx context.Context, event jsvalue.Value, observation radioCaptureObservation) (err error) {
	defer jsvalue.CatchConversion(&err)
	frame := fieldTesterReply(event.Get("fCnt"), observation.receivers, observation.position)
	if frame == nil {
		return nil
	}
	if r.downlink == nil {
		open := r.openDownlink
		if open == nil {
			open = openFieldTesterRadio
		}
		if r.downlink, err = open(); err != nil {
			r.downlink = nil
			return err
		}
	}
	if err = r.enqueueReplyOnce(b, ctx, event, observation.deveui, frame); err != nil {
		// The next reply opens a new client, with a rotated API key for example.
		err = errors.Join(err, r.closeDownlink())
	}
	return err
}

// enqueueReplyOnce commits the uplink's radio-reply receipt before the network
// call, which holds no farming.db connection. A failed call releases the
// receipt for a redelivery. An uplink without an identity gets no receipt.
func (r *radioIngest) enqueueReplyOnce(b *backend, ctx context.Context, event jsvalue.Value, eui string, frame []byte) error {
	key := ingest.EventKey("radio-reply", event)
	if key != "" {
		claimed := false
		err := b.db.withImmediateTx(ctx, func(tx *farmConn) (err error) {
			claimed, err = sdi12Claim(ctx, tx, eui, key, "radio-reply")
			return err
		})
		if err != nil || !claimed {
			return err
		}
	}
	expires := time.UnixMilli(time.Now().Add(fieldTesterReplyLifetime).UnixMilli())
	err := r.downlink.enqueue(ctx, eui, frame, expires)
	if err != nil && key != "" {
		// Release the receipt on shutdown too.
		_, released := b.db.ExecContext(context.WithoutCancel(ctx),
			"DELETE FROM uplink_effect_receipts WHERE deveui=? AND uplink_key=? AND effect='radio-reply'", eui, key)
		err = errors.Join(err, released)
	}
	return err
}

func (r *radioIngest) closeDownlink() error {
	downlink := r.downlink
	r.downlink = nil
	if downlink == nil {
		return nil
	}
	return downlink.close()
}

type fieldTesterKind int

const (
	fieldTesterNone fieldTesterKind = iota
	fieldTesterStandard
	fieldTesterExtended // fPort 11, whose fPort 12 reply is not implemented
)

// fieldTesterFrameKind is classifyUplinkFrame. An answer to fPort 0 (LoRaWAN
// MAC commands) would make the tester send the next one, without end.
func fieldTesterFrameKind(port, data jsvalue.Value) fieldTesterKind {
	switch {
	case port.Kind != jsvalue.Number:
		return fieldTesterNone
	case port.Num == 11:
		return fieldTesterExtended
	case port.Num == 1 && data.Kind == jsvalue.String && len(loRainBase64(data.MustString())) == 10:
		return fieldTesterStandard
	}
	return fieldTesterNone
}

// fieldTesterReply is encodeFieldTesterReply: the frame counter's low byte,
// minimum and maximum RSSI plus 200, minimum and maximum distance in 250 m
// steps (0 when unknown) and the receiver count. No receivers give no frame.
func fieldTesterReply(count jsvalue.Value, receivers []radioCaptureReceiver, position jsvalue.Value) []byte {
	if len(receivers) == 0 {
		return nil
	}
	var signals, distances []float64
	for _, receiver := range receivers {
		if n := receiver.rssi; n.Kind == jsvalue.Number && !math.IsInf(n.Num, 0) && !math.IsNaN(n.Num) {
			signals = append(signals, n.Num)
		}
		if metres := fieldTesterDistance(position, receiver.receiverLocation); !math.IsInf(metres, 0) && !math.IsNaN(metres) {
			distances = append(distances, metres)
		}
	}
	frame := make([]byte, 6)
	if count.Truthy() {
		frame[0] = byte(count.MustInt32())
	}
	if len(signals) > 0 {
		frame[1], frame[2] = fieldTesterSignal(slices.Min(signals)), fieldTesterSignal(slices.Max(signals))
	}
	if len(distances) > 0 {
		frame[3], frame[4] = fieldTesterSteps(slices.Min(distances)), fieldTesterSteps(slices.Max(distances))
	}
	frame[5] = byte(min(255, len(receivers)))
	return frame
}

func fieldTesterSignal(dbm float64) byte {
	return byte(max(0, min(255, jsnum.Round(dbm)+200)))
}

func fieldTesterSteps(metres float64) byte {
	return byte(max(1, min(fieldTesterMaxSteps, jsnum.Round(metres/fieldTesterStepMetres))))
}

// fieldTesterDistance is haversineMetres, NaN without both positions. The
// conversions keep each product rounded before an addition.
func fieldTesterDistance(a, b jsvalue.Value) float64 {
	if !a.Truthy() || !b.Truthy() {
		return math.NaN()
	}
	radians := func(degrees float64) float64 { return degrees * math.Pi / 180 }
	fromLatitude, toLatitude := a.Get("latitude").MustNumber(), b.Get("latitude").MustNumber()
	latitude := math.Sin(radians(toLatitude-fromLatitude) / 2)
	longitude := math.Sin(radians(b.Get("longitude").MustNumber()-a.Get("longitude").MustNumber()) / 2)
	s := float64(latitude*latitude) +
		float64(math.Cos(radians(fromLatitude))*math.Cos(radians(toLatitude))*float64(longitude*longitude))
	return 2 * 6371000 * math.Asin(min(1, math.Sqrt(s)))
}
