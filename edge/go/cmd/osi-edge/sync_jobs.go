package main

// The eight cloud timers of the 0.9 flows, with the inject nodes' first run
// and repeat (edge/harness/timers.json names them):
//
//	cloud-heartbeat        310dfe7cfe34a448              5 s, then 60 s
//	sync-bootstrap         sync-bootstrap-inject         8 s, then 21600 s
//	sync-outbox-flush      sync-outbox-inject           15 s, then 30 s
//	sync-pending-commands  sync-pending-inject          20 s, then 30 s
//	sync-history-batch     sync-history-inject          25 s, then 30 s
//	command-ack-flush      command-ack-flush-inject     30 s, then 30 s (no start-up run)
//	sync-history-manifest  sync-history-manifest-inject 35 s, then 300 s
//	sync-token-refresh     sync-refresh-inject          60 s, then 3600 s
//
// Each sync job is an existing worker: its own lease (the outbox keeps the
// delivery lease), the peer checks inside it, and its sync_state patch
// merged here as the flows'
// setSyncState does. The workers take the write gate's read lock after their
// network call, so these timers run without the tick's lock (ownLocks).
//
// Account changes: every committed link or unlink bumps epoch. A patch from
// a job that started before such a commit is dropped, as the restart that
// follows the commit drops flow context. The bump, the epoch a job starts
// from and the compare-and-merge of its patch share mu, so no commit falls
// between the check and the merge. mu guards memory only: no network call
// or database access runs under it. Every request the jobs send passes the
// gated transport, which refuses linked-only paths while an account change
// runs or its restart is pending (gatewayWorkBlocked).
//
// Follow-up: a delivery that found the lease taken asks for one more outbox
// flush. It runs after Coalesce Outbox Flush's debounce (200 ms, at least
// 750 ms after the previous follow-up), at most one waiting at a time. A
// follow-up asked for before an account change commits is dropped, before
// or after its wait; the flush it would start reads its peer afresh anyway.
//
// Limits kept from the approved scope:
//   - The pending-command poll records the poll and its count, then a
//     verified poll goes to dispatchPolled (sync_command_dispatch.go). Its
//     Chameleon calibration branch runs fetchPeerCalibrations.
//   - The ACK flush sends answers queued in command_ack_outbox for the
//     current peer only.
//   - Only the outbox holds the 120-second delivery lease, as only
//     sync-outbox-build and sync-outbox-mark read outboxFlushInFlightAt in
//     0.9. The other jobs take no lease: each timer's own TryLock excludes a
//     second run, and each rechecks its peer after the request and inside
//     its mark, so they run while a flush is out.
//   - Only bootstrap runs the gateway migration preflight (forcePreflight),
//     as Build Cloud Bootstrap does; the outbox and the poll honour a paused
//     migration in sync_state.

import (
	"context"
	"errors"
	"log"
	"net/http"
	"os"
	"sync"
	"time"

	"osi-edge/internal/jsvalue"
)

const (
	followDebounce = 200 * time.Millisecond // Coalesce Outbox Flush DEBOUNCE_MS
	followMinGap   = 750 * time.Millisecond // MIN_GAP_MS
)

// cloudJobs is the production state of the cloud timers: the gated cloud
// transport, the clock, flow sync_state and the heartbeat's memory. A
// backend without it (every disposable backend) runs none of them.
type cloudJobs struct {
	transport http.RoundTripper
	clock     func() time.Time
	// publish replaces the cloud MQTT client's QoS 1 publish; tests only.
	publish   func(topic string, payload []byte) error
	mu        sync.Mutex
	epoch     uint64 // committed account changes; under mu
	state     jsvalue.Value
	following bool
	followed  time.Time
	heartbeat heartbeatState
	// timers is the context of the running timers (startTimers), or nil
	// while none runs; the zone routes' outbox flush ping uses it.
	timers context.Context
	// supportRetries is the support worker's retry map, under
	// support-delivery-tick's TryLock (support_delivery_tick.go).
	supportRetries map[string]supportRetry
}

// begin is a copy of sync_state, so a worker never shares its fields, and
// the account epoch it belongs to.
func (j *cloudJobs) begin() (jsvalue.Value, uint64) {
	j.mu.Lock()
	defer j.mu.Unlock()
	return jsvalue.Obj(append([]jsvalue.Field(nil), j.state.Fields...)...), j.epoch
}

func (j *cloudJobs) prior() jsvalue.Value {
	state, _ := j.begin()
	return state
}

// mergeAt is setSyncState, Object.assign({}, current, patch), for a job
// that began at epoch. It merges nothing and reports false once an account
// change has committed since.
func (j *cloudJobs) mergeAt(epoch uint64, patch jsvalue.Value) bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.epoch != epoch {
		return false
	}
	if patch.Kind == jsvalue.Object {
		next := jsvalue.Obj(append([]jsvalue.Field(nil), j.state.Fields...)...)
		for _, field := range patch.Fields {
			next.Set(field)
		}
		j.state = next
	}
	return true
}

// inEpoch reports that no account change has committed since epoch.
func (j *cloudJobs) inEpoch(epoch uint64) bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.epoch == epoch
}

// merge is setSyncState outside a job, in the current epoch.
func (j *cloudJobs) merge(patch jsvalue.Value) {
	j.mu.Lock()
	epoch := j.epoch
	j.mu.Unlock()
	j.mergeAt(epoch, patch)
}

// accountCommitted fences the jobs that run across an account change. The
// commit hook calls it, possibly inside the account change's locks; it
// takes mu only, which never waits on them.
func (j *cloudJobs) accountCommitted() {
	j.mu.Lock()
	j.epoch++
	j.mu.Unlock()
}

// syncJob runs one worker with a copy of sync_state and merges its patch
// unless an account change committed meanwhile. It reports whether the
// worker asked for an outbox follow-up and the epoch that request belongs
// to.
func (b *backend) syncJob(run func(j *cloudJobs, prior jsvalue.Value) (outboxResult, error)) (bool, uint64, error) {
	j := b.cloudJobs
	if j == nil || j.transport == nil || b.db == nil {
		return false, 0, nil
	}
	prior, epoch := j.begin()
	result, err := run(j, prior)
	if !j.mergeAt(epoch, result.patch) {
		return false, epoch, err
	}
	return result.followUp, epoch, err
}

// followUpWait is Coalesce Outbox Flush for a follow-up asked for at epoch:
// false when one is already waiting, ctx ends or an account change commits
// before or during the wait, otherwise true after the debounce.
func (b *backend) followUpWait(ctx context.Context, epoch uint64) bool {
	j := b.cloudJobs
	j.mu.Lock()
	if j.following || j.epoch != epoch {
		j.mu.Unlock()
		return false
	}
	wait := min(followMinGap, max(followDebounce, time.Until(j.followed.Add(followMinGap))))
	j.following = true
	j.mu.Unlock()
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-ctx.Done():
	case <-timer.C:
	}
	j.mu.Lock()
	j.following, j.followed = false, time.Now()
	current := j.epoch == epoch
	j.mu.Unlock()
	return current && ctx.Err() == nil
}

// syncTick runs a job and then the outbox follow-up it asked for.
func (b *backend) syncTick(ctx context.Context, run func(j *cloudJobs, prior jsvalue.Value) (outboxResult, error)) error {
	follow, epoch, err := b.syncJob(run)
	if follow && b.followUpWait(ctx, epoch) {
		err = errors.Join(err, b.tick(ctx, "sync-outbox-flush"))
	}
	return err
}

func (b *backend) syncBootstrapTick(ctx context.Context) error {
	return b.syncTick(ctx, func(j *cloudJobs, prior jsvalue.Value) (outboxResult, error) {
		return b.runTimerBootstrap(ctx, j.transport, j.clock, prior)
	})
}

// syncOutboxTick holds the outbox timer while it runs its own follow-ups.
func (b *backend) syncOutboxTick(ctx context.Context) error {
	for {
		follow, epoch, err := b.syncJob(func(j *cloudJobs, prior jsvalue.Value) (outboxResult, error) {
			return b.runOutboxCycle(ctx, j.transport, j.clock, prior, prior.Get("gatewayMigrationPaused").Truthy())
		})
		if !follow || !b.followUpWait(ctx, epoch) {
			return err
		}
		if err != nil {
			log.Printf("timer sync-outbox-flush: %v", err)
		}
	}
}

// syncPendingTick polls, then hands a verified poll to dispatchPolled: only
// a poll that set its peer, and only while no account change has committed
// since the tick began. sync-pending-inject also starts the calibration
// lookup; its failure is logged, never sync state.
func (b *backend) syncPendingTick(ctx context.Context) error {
	var polled commandPollResult
	follow, epoch, err := b.syncJob(func(j *cloudJobs, prior jsvalue.Value) (outboxResult, error) {
		var e error
		polled, e = b.runCommandPoll(ctx, j.transport, j.clock, prior)
		return polled.outboxResult, e
	})
	if err == nil && polled.peer.gateway != "" && b.cloudJobs.inEpoch(epoch) {
		err = b.dispatchPolled(ctx, polled, b.cloudJobs.clock)
	}
	if follow && b.followUpWait(ctx, epoch) {
		err = errors.Join(err, b.tick(ctx, "sync-outbox-flush"))
	}
	if j := b.cloudJobs; j != nil && j.transport != nil && b.db != nil {
		if lookup := b.fetchPeerCalibrations(ctx, j.transport, j.clock); lookup != nil {
			log.Print(lookup)
		}
	}
	return err
}

func (b *backend) syncHistoryTick(ctx context.Context) error {
	return b.syncTick(ctx, func(j *cloudJobs, prior jsvalue.Value) (outboxResult, error) {
		return b.runSyncHistory(ctx, j.transport, j.clock, prior, false)
	})
}

func (b *backend) commandAckTick(ctx context.Context) error {
	return b.syncTick(ctx, func(j *cloudJobs, prior jsvalue.Value) (outboxResult, error) {
		return b.runCommandAcks(ctx, j.transport, j.clock, prior)
	})
}

func (b *backend) syncManifestTick(ctx context.Context) error {
	return b.syncTick(ctx, func(j *cloudJobs, prior jsvalue.Value) (outboxResult, error) {
		return b.runSyncHistory(ctx, j.transport, j.clock, prior, true)
	})
}

func (b *backend) syncRefreshTick(ctx context.Context) error {
	return b.syncTick(ctx, func(j *cloudJobs, prior jsvalue.Value) (outboxResult, error) {
		return b.runSyncTokenRefresh(ctx, j.transport, j.clock, prior)
	})
}

// diagnostics lays sync_state over the sync diagnostics as Build Sync State
// reads flow sync_state, with its defaults.
func (j *cloudJobs) diagnostics(state *jsvalue.Value) {
	s := j.prior()
	p := jsvalue.Property
	or := func(key string, fallback jsvalue.Value) jsvalue.Value {
		if v := s.Get(key); v.Truthy() {
			return v
		}
		return fallback
	}
	list := func(key string) jsvalue.Value {
		if v := s.Get(key); v.Kind == jsvalue.Array {
			return v
		}
		return jsvalue.Arr()
	}
	identity := state.Get("gatewayIdentity")
	if identity.Kind == jsvalue.Object {
		identity.Set(p("migrationPending", jsvalue.Bool(s.Get("gatewayMigrationPendingBootstrap").Truthy())))
		identity.Set(p("migrationInProgress", jsvalue.Bool(s.Get("gatewayMigrationInProgress").Truthy())))
		identity.Set(p("migrationPaused", jsvalue.Bool(s.Get("gatewayMigrationPaused").Truthy())))
		identity.Set(p("previousGatewayDeviceEuis", list("gatewayMigrationPreviousGatewayDeviceEuis")))
		identity.Set(p("lastMigratedFrom", or("gatewayMigrationLastFrom", jsvalue.Nil())))
		identity.Set(p("lastMigratedTo", or("gatewayMigrationLastTo", jsvalue.Nil())))
		identity.Set(p("lastMigrationResult", or("gatewayMigrationLastResult", jsvalue.Nil())))
		state.Set(p("gatewayIdentity", identity))
	}
	state.Set(p("lastOutboxDeliverySuccessAt", or("lastOutboxDeliverySuccessAt", jsvalue.Nil())))
	state.Set(p("lastOutboxBatchCount", or("lastOutboxBatchCount", jsvalue.Num(0))))
	state.Set(p("lastPendingCommandPollSuccessAt", or("lastPendingCommandPollSuccessAt", jsvalue.Nil())))
	state.Set(p("lastPendingCommandCount", or("lastPendingCommandCount", jsvalue.Num(0))))
	state.Set(p("lastError", or("lastError", jsvalue.Nil())))
	state.Set(p("migrationCandidateSources", list("gatewayMigrationCandidateSources")))
	state.Set(p("rejectedMigrationCandidates", list("gatewayMigrationRejectedCandidates")))
	state.Set(p("updatedAt", or("updatedAt", jsvalue.Nil())))
}

// cloudTimers take the write gate themselves; see ownLocks.
var cloudTimers = []string{"cloud-heartbeat", "sync-bootstrap", "sync-outbox-flush", "sync-pending-commands",
	"sync-history-batch", "command-ack-flush", "sync-history-manifest", "sync-token-refresh"}

func init() {
	registerTimer("cloud-heartbeat", 60*time.Second, 5*time.Second, (*backend).cloudHeartbeatTick)
	registerTimer("sync-bootstrap", 21600*time.Second, 8*time.Second, (*backend).syncBootstrapTick)
	registerTimer("sync-outbox-flush", 30*time.Second, 15*time.Second, (*backend).syncOutboxTick)
	registerTimer("sync-pending-commands", 30*time.Second, 20*time.Second, (*backend).syncPendingTick)
	registerTimer("sync-history-batch", 30*time.Second, 25*time.Second, (*backend).syncHistoryTick)
	// once: false. The first flush is one period after start.
	registerTimer("command-ack-flush", 30*time.Second, 0, (*backend).commandAckTick)
	registerTimer("sync-history-manifest", 300*time.Second, 35*time.Second, (*backend).syncManifestTick)
	registerTimer("sync-token-refresh", 3600*time.Second, 60*time.Second, (*backend).syncRefreshTick)
	for _, name := range cloudTimers {
		timers[name].ownLocks = true
	}
}

// MQTT follows accountCloudMessage. HTTP sync checks the database peer separately.
func (b *backend) cloudLinked() bool {
	return jsvalue.Trim(os.Getenv("DEVICE_MQTT_PASSWORD")) != "" &&
		(b.accountChanges == nil || !b.accountChanges.active.Load()) && !diagnosticRestartPending()
}
