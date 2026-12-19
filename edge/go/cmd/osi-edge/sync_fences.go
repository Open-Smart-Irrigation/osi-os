package main

import (
	"sync"
	"sync/atomic"
)

// syncFences is the generation half of the old shared lease, without its
// 120-second window. Only the outbox keeps outboxDelivery's lease, as only
// sync-outbox-build and sync-outbox-mark read outboxFlushInFlightAt in 0.9.
//
// Each job has its own generation, bumped when a run starts. A later run of
// the same job (its timer, or a direct caller such as the explicit
// bootstrap) fences an older run's late result. Another job never does:
// a history batch and a manifest on the same peer both mark.
//
// account counts committed account changes. A result that outlives a
// relink is dropped even when the relinked peer reads the same. It is an
// atomic so the commit hook, which can run inside the account change's
// database transaction, never waits on a job's lock.
type syncFences struct {
	account atomic.Uint64
	mu      sync.Mutex
	jobs    map[string]uint64
}

type jobFence struct {
	f            *syncFences
	job          string
	gen, account uint64
}

// start begins a run of job and fences its older runs.
func (f *syncFences) start(job string) jobFence {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.jobs == nil {
		f.jobs = map[string]uint64{}
	}
	f.jobs[job]++
	return jobFence{f: f, job: job, gen: f.jobs[job], account: f.account.Load()}
}

// accountCommitted is called by the account change commit hook.
func (f *syncFences) accountCommitted() {
	f.account.Add(1)
}

// current reports that no newer run of the same job has started and no
// account change has committed since this run began. The zero fence, used
// outside a job, is always current.
func (j jobFence) current() bool {
	if j.f == nil {
		return true
	}
	if j.f.account.Load() != j.account {
		return false
	}
	j.f.mu.Lock()
	defer j.f.mu.Unlock()
	return j.f.jobs[j.job] == j.gen
}

// accountCurrent checks only the account generation: a dispatched command
// is not fenced by a later poll, only by an account change.
func (j jobFence) accountCurrent() bool {
	return j.f == nil || j.f.account.Load() == j.account
}
