package main

// The 02:00 "Outbox Retention Tick" and its "Prune Sync Outbox" node, ported
// from the node's code in flows.json at 86d3e16c. Where its header comment
// reads differently, the code wins: over the row cap, telemetry is evicted
// even when the other rows alone are more than the cap.

import (
	"context"
	"errors"
	"log"
	"os"
	"time"

	"osi-edge/internal/jsdate"
)

// outboxRetentionCron is the inject node's id, the timer's name.
const outboxRetentionCron = "outbox-retention-tick"

func init() {
	registerCalendarTimer(outboxRetentionCron, func(after time.Time) time.Time {
		return cronosDailyNext(after, dailyScheduleLocation(), 2, 0)
	}, (*backend).outboxRetentionTick)
}

// Retention of rejected events and of delivered command ACKs is fixed;
// OSI_OUTBOX_RETENTION_DAYS covers delivered events only.
const (
	outboxRejectedRetentionDays   = 14
	outboxCommandAckRetentionDays = 14
	outboxEvictionBatch           = 1000
)

// outboxTelemetry is the only set the row cap evicts. Every other aggregate
// type, the node's protected ones and any it does not list, is counted and
// kept.
const outboxTelemetry = "'DEVICE_DATA','CHAMELEON_READING','DENDRO_READING','DENDRO_DAILY','ZONE_ENVIRONMENT','ZONE_RECOMMENDATION','ZONE_AGRONOMY'"

// outboxPrune is what one run removed and left.
type outboxPrune struct {
	delivered, rejected, commandAcks, evicted, total int64
	protectedOverCap                                 bool
}

func (b *backend) outboxRetentionTick(ctx context.Context) error {
	if b.db == nil {
		return nil
	}
	if _, err := b.pruneSyncOutbox(ctx, b.calendarNow()); err != nil {
		log.Printf("Prune Sync Outbox failed: %v", err)
	}
	return nil
}

// pruneSyncOutbox removes rows past their age, then evicts the oldest
// telemetry over the row cap, delivered first. Each statement commits on its
// own, as in the node, so a failed run keeps what it had removed.
func (b *backend) pruneSyncOutbox(ctx context.Context, now time.Time) (result outboxPrune, err error) {
	// The node's parseInt and fallback are healthRetentionDays's.
	retentionDays := healthRetentionDays(os.Getenv("OSI_OUTBOX_RETENTION_DAYS"), 30)
	maxRows := max(healthRetentionDays(os.Getenv("OSI_OUTBOX_MAX_ROWS"), 50000), 1000)
	cutoff := func(days float64) (string, error) {
		at, ok := jsdate.FromMilliseconds(float64(now.UnixMilli()) - days*86400000)
		if !ok {
			return "", errors.New("Invalid time value")
		}
		return jsdate.ISOString(at), nil
	}
	// The node computes every cutoff first: one out of range removes nothing.
	delivered, err := cutoff(retentionDays)
	if err != nil {
		return result, err
	}
	commandAck, err := cutoff(outboxCommandAckRetentionDays)
	if err != nil {
		return result, err
	}
	rejected, err := cutoff(outboxRejectedRetentionDays)
	if err != nil {
		return result, err
	}

	count := func(query string, args ...any) (n int64, err error) {
		err = b.db.QueryRowContext(ctx, query, args...).Scan(&n)
		return n, err
	}
	prune := func(expired, before string) (int64, error) {
		n, err := count("SELECT COUNT(*) AS count FROM "+expired, before)
		if err != nil || n == 0 {
			return 0, err
		}
		if _, err := b.db.ExecContext(ctx, "DELETE FROM "+expired, before); err != nil {
			return 0, err
		}
		return n, nil
	}
	if result.delivered, err = prune("sync_outbox WHERE delivered_at IS NOT NULL AND delivered_at < ?", delivered); err != nil {
		return result, err
	}
	if result.rejected, err = prune("sync_outbox WHERE rejected_at IS NOT NULL AND rejected_at < ?", rejected); err != nil {
		return result, err
	}
	if result.commandAcks, err = prune("command_ack_outbox WHERE delivered_at IS NOT NULL AND delivered_at < ?", commandAck); err != nil {
		return result, err
	}

	total, err := count("SELECT COUNT(*) AS n FROM sync_outbox")
	if err != nil {
		return result, err
	}
	if float64(total) > maxRows {
		limit := int64(maxRows)
		evictable, err := count("SELECT COUNT(*) AS n FROM sync_outbox WHERE aggregate_type IN (" + outboxTelemetry + ")")
		if err != nil {
			return result, err
		}
		for remaining := min(total-limit, evictable); remaining > 0; {
			batch := min(remaining, outboxEvictionBatch)
			if _, err := b.db.ExecContext(ctx, "DELETE FROM sync_outbox WHERE event_uuid IN (SELECT event_uuid FROM sync_outbox WHERE aggregate_type IN ("+
				outboxTelemetry+") ORDER BY (delivered_at IS NULL), occurred_at LIMIT ?)", batch); err != nil {
				return result, err
			}
			result.evicted += batch
			remaining -= batch
		}
		if protected := total - evictable; protected > limit {
			result.protectedOverCap = true
			log.Printf("Prune Sync Outbox: outbox size cap exceeded by protected rows: %d protected > cap %d", protected, limit)
		}
	}

	if result.delivered > 0 || result.evicted > 0 || result.commandAcks > 0 || result.rejected > 0 {
		if _, err := b.db.ExecContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE)"); err != nil {
			log.Printf("Prune Sync Outbox checkpoint failed: %v", err)
		}
	}
	result.total, err = count("SELECT COUNT(*) AS n FROM sync_outbox")
	return result, err
}
