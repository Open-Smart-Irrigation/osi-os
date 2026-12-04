//go:build eventtrace

package main

import (
	"context"
	"encoding/json"
	"log"
	"os"
	"path/filepath"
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
		WallMS int64  `json:"wallMs"`
		MonoMS int64  `json:"monoMs"`
	}{kind, key, eventTraceNow().UnixMilli(), traceHostMillis()}
	data, err := json.Marshal(row)
	if err != nil {
		log.Fatal(err)
	}
	if _, err := eventTraceFile.Write(append(data, '\n')); err != nil {
		log.Fatal(err)
	}
}

func eventTraceTimerAt(name string, at time.Time) {
	if eventTraceFile != nil {
		eventTrace("timer-registration", name+"="+at.UTC().Format(time.RFC3339Nano))
	}
}

func eventTraceGate(ctx context.Context, gate, key string) error {
	if eventTraceFile == nil {
		return nil
	}
	dir := filepath.Dir(eventTraceFile.Name())
	if _, err := os.Stat(filepath.Join(dir, "hold-"+gate)); os.IsNotExist(err) {
		return nil
	} else if err != nil {
		return err
	}
	eventTrace(gate+"-wait", key)
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		if _, err := os.Stat(filepath.Join(dir, "release-"+gate)); err == nil {
			return nil
		} else if !os.IsNotExist(err) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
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
