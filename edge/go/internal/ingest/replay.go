package ingest

import (
	"errors"
	"log/slog"
	"sync"
	"time"
)

const maxReportAttempts = 3
const replayBackoff = 250 * time.Millisecond

var errReplay = errors.New("durable uplink needs broker redelivery")

type reportWriteError struct {
	error
	key string
}

func (e *reportWriteError) Unwrap() error     { return e.error }
func (e *reportWriteError) Is(err error) bool { return err == errReplay }

// ReplayOnError marks a failed durable effect and carries its existing key.
func ReplayOnError(err error, uplinkKey string) error {
	if err == nil {
		return nil
	}
	return &reportWriteError{error: err, key: uplinkKey}
}

// Only failed deliveries need a record after ordered completion. Keep their
// state until the broker reuses the packet ID for a fresh delivery, including
// when the last PUBACK was lost. The MQTT packet ID space bounds the records.
type reportAttempts struct {
	mu           sync.Mutex
	failures     int
	last         *reportWriteError
	device       string
	deadLettered bool
}

// WithDeviceReplay runs under the device writer. If a report still needs
// retry, the rest of that device's reports on this socket wait for replay.
// Other devices and ordered sensor handlers keep processing.
func (u Uplink) WithDeviceReplay(device string, write func() error) error {
	if u.replay == nil {
		return write()
	}
	c, report := u.replay, u.report
	c.mu.Lock()
	_, blocked := c.failedDevices[device]
	c.mu.Unlock()
	if blocked {
		return errReplay
	}
	report.mu.Lock()
	failures, last := report.failures, report.last
	report.mu.Unlock()
	if failures == maxReportAttempts {
		return errReplay
	}
	if failures > 0 && last == nil {
		return nil // Replayed after persistence succeeded but before its PUBACK arrived.
	}

	err := write()
	var failed *reportWriteError
	report.mu.Lock()
	report.last = nil
	if errors.As(err, &failed) {
		report.failures++
		report.last = failed
		report.device = device
	}
	failures = report.failures
	report.mu.Unlock()
	if failed != nil && failures < maxReportAttempts {
		c.mu.Lock()
		if c.failedDevices == nil {
			c.failedDevices = make(map[string]struct{})
		}
		c.failedDevices[device] = struct{}{}
		c.mu.Unlock()
		slog.Warn("STREGA report write will be retried", "device", device, "uplink_key", failed.key,
			"packet_id", u.packetID, "attempt", failures, "error", failed.error)
	}
	return err
}

func (s *Service) retryReport(u Uplink) bool {
	report := u.report
	report.mu.Lock()
	defer report.mu.Unlock()
	if report.failures < maxReportAttempts {
		return true
	}
	if !report.deadLettered {
		report.deadLettered = true
		total := s.deadLetters.Add(1)
		slog.Error("STREGA report dead letter", "device", report.device, "uplink_key", report.last.key,
			"packet_id", u.packetID, "attempt", report.failures, "error", report.last.error,
			"strega_report_dead_letters_total", total)
	}
	return false
}

func (s *Service) forgetSuccessfulReport(u Uplink) {
	if u.report == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	// An old completion must never remove a replacement socket's record.
	if s.conn == u.replay && s.reports[u.packetID] == u.report {
		u.report.mu.Lock()
		defer u.report.mu.Unlock()
		if u.report.failures == 0 {
			delete(s.reports, u.packetID)
		}
	}
}

// DeadLetters is the process lifetime count of STREGA reports retired after
// three failed writes. The error log publishes the same cumulative counter.
func (s *Service) DeadLetters() uint64 { return s.deadLetters.Load() }
