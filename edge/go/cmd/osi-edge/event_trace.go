//go:build eventtrace

package main

import (
	"context"
	"encoding/json"
	"log"
	"os"
	"time"

	"osi-edge/internal/ingest"
)

var eventTraceFile = openEventTrace()

func openEventTrace() *os.File {
	path := os.Getenv("OSI_EDGE_EVENT_TRACE")
	if os.Getenv("OSI_EDGE_TEST_HOOKS") != "1" || path == "" {
		return nil
	}
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		log.Fatal(err)
	}
	return file
}

func eventTraceLiveTimers() bool { return eventTraceFile != nil }

func eventTrace(kind, key string) {
	if eventTraceFile == nil {
		return
	}
	row := struct {
		Kind   string `json:"kind"`
		Key    string `json:"key"`
		UnixUS int64  `json:"unixUs"`
	}{kind, key, time.Now().UnixMicro()}
	data, err := json.Marshal(row)
	if err != nil {
		log.Fatal(err)
	}
	if _, err := eventTraceFile.Write(append(data, '\n')); err != nil {
		log.Fatal(err)
	}
}

func eventTraceIngest(service *ingest.Service) {
	if eventTraceFile == nil {
		return
	}
	service.HandleOnReceipt("event trace receipt", func(_ context.Context, u ingest.Uplink) error {
		eventTrace("mqtt-receipt", u.Topic)
		return nil
	})
	service.Handle("event trace writer", func(_ context.Context, u ingest.Uplink) error {
		eventTrace("mqtt-writer", u.Topic)
		return nil
	})
}
