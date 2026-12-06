//go:build eventtrace

package main

import (
	"context"
	"encoding/json"
	"log"
	"os"
	"os/exec"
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
	eventTraceDetail(kind, key, nil)
}

func eventTraceDetail(kind, key string, evidence any) {
	if eventTraceFile == nil {
		return
	}
	row := struct {
		Kind     string `json:"kind"`
		Key      string `json:"key"`
		WallMS   int64  `json:"wallMs"`
		MonoMS   int64  `json:"monoMs"`
		Evidence any    `json:"evidence,omitempty"`
	}{kind, key, eventTraceNow().UnixMilli(), traceHostMillis(), evidence}
	data, err := json.Marshal(row)
	if err != nil {
		log.Fatal(err)
	}
	if _, err := eventTraceFile.Write(append(data, '\n')); err != nil {
		log.Fatal(err)
	}
}

// The detached reader can only see committed state. Record it synchronously
// before writing the headers, with a deadline independent of the test clock.
// manual-b is the conditional due trace's independent-valve open; its
// committed acceptance must be visible before the 202 headers.
func eventTraceBeforeValveReply(ctx context.Context, key, db string) {
	if eventTraceFile == nil || key != "history-open" && key != "manual-b" {
		return
	}
	query, err := os.Open(filepath.Join(filepath.Dir(eventTraceFile.Name()), "audit-visibility.sql"))
	if os.IsNotExist(err) {
		return
	}
	if err == nil {
		defer query.Close()
		ctx, cancel := context.WithTimeout(ctx, time.Second)
		defer cancel()
		command := exec.CommandContext(ctx, "sqlite3", "-readonly", "-json", db)
		command.Stdin = query
		var out []byte
		out, err = command.Output()
		if err == nil && json.Valid(out) {
			eventTraceDetail("http-202-visible", key, json.RawMessage(out))
			return
		}
	}
	eventTrace("http-202-visibility-failed", key)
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
