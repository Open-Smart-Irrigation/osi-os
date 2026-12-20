package main

import (
	"context"
	"os"
	"time"
)

// support-delivery-tick is the 0.9 inject of the same id (OSI-Server Cloud
// Integration): Support Delivery Worker every 300 s, the first run one
// period after start (once: false).
//
// The worker keeps its retry map in flow context (support_delivery_retries),
// which lives in memory: a restart, and every link and unlink restarts,
// starts it empty. Here the map lives in cloudJobs for the life of the
// process. Only the running tick touches it; the timer's TryLock excludes a
// second one.
//
// No link check, as in 0.9: queued requests go to the resolved URL from an
// unlinked gateway too (users.server_url, then sync_state, then
// OSI_CLOUD_SERVER_URL, then the default). The gated transport leaves the
// support path open, as osi-cloud-http does.
func init() {
	registerTimer("support-delivery-tick", 300*time.Second, 0, (*backend).supportDeliveryTick)
	// The worker takes the write gate's read lock after its network call.
	timers["support-delivery-tick"].ownLocks = true
}

func (b *backend) supportDeliveryTick(ctx context.Context) error {
	j := b.cloudJobs
	if j == nil || j.transport == nil || b.db == nil {
		return nil
	}
	if j.supportRetries == nil {
		j.supportRetries = make(map[string]supportRetry)
	}
	return b.runSupportDelivery(ctx, supportDelivery{
		transport:     j.transport,
		now:           j.clock,
		syncState:     j.prior(),
		configuredURL: os.Getenv("OSI_CLOUD_SERVER_URL"),
		retries:       j.supportRetries,
	})
}
