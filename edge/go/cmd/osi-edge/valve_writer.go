package main

import (
	"container/list"
	"context"
	"errors"
	"sync"
	"time"

	"osi-edge/internal/jsvalue"
)

// valveWriters serializes work for one device in admission order. Its mutex
// protects only the queues, including removal of waiters that abandon them.
type valveWriters struct {
	mu     sync.Mutex
	queues map[string]*list.List
}

type valveWriterWaiter struct {
	ready chan struct{}
	done  chan struct{}
}

// Read the complete worklist before taking a valve writer or sending an RPC.
// Iterating a live cursor would pin the only SQLite connection while waiting.
func (b *backend) valveDeviceKeys(ctx context.Context, query string, args ...any) ([]storedValue, error) {
	rows, err := b.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var devices []storedValue
	for rows.Next() {
		var eui storedValue
		if err := rows.Scan(&eui); err != nil {
			return nil, err
		}
		devices = append(devices, eui)
	}
	return devices, rows.Err()
}

func (w *valveWriters) lock(ctx context.Context, eui, stimulus string) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	key := valveWriterKey(eui)
	w.mu.Lock()
	entry := w.append(key)
	w.mu.Unlock()
	if stimulus != "" {
		eventTrace("valve-writer-wait", stimulus)
	}

	select {
	case <-ctx.Done():
	case <-entry.Value.(valveWriterWaiter).ready:
	}
	release := func() {
		w.mu.Lock()
		defer w.mu.Unlock()
		w.remove(key, entry)
	}
	if err := ctx.Err(); err != nil {
		release()
		return nil, err
	}
	if stimulus != "" {
		eventTrace("valve-writer-enter", stimulus)
	}
	return release, nil
}

func (w *valveWriters) append(key string) *list.Element {
	if w.queues == nil {
		w.queues = make(map[string]*list.List)
	}
	q := w.queues[key]
	if q == nil {
		q = list.New()
		w.queues[key] = q
	}
	waiter := valveWriterWaiter{ready: make(chan struct{}), done: make(chan struct{})}
	if q.Len() == 0 {
		close(waiter.ready)
	}
	return q.PushBack(waiter)
}

func (w *valveWriters) remove(key string, entry *list.Element) {
	q := w.queues[key]
	wasHead := q.Front() == entry
	q.Remove(entry)
	close(entry.Value.(valveWriterWaiter).done)
	if q.Len() == 0 {
		delete(w.queues, key)
	} else if wasHead {
		close(q.Front().Value.(valveWriterWaiter).ready)
	}
}

func valveWriterKey(eui string) string { return jsvalue.Upper(jsvalue.Trim(eui)) }

const valvePolicyAttempts = 3
const valvePolicyWait = 3 * time.Second

var errValvePolicyBusy = errors.New("schedule writers are busy; retry the operation")

// Reserve the complete writer set or leave it untouched. The deadline bounds
// a single blocked wait; the attempt budget also bounds repeated contention.
func (w *valveWriters) lockPolicy(ctx context.Context, keys map[string]struct{}) (func(), error) {
	wait, cancel := context.WithTimeout(ctx, valvePolicyWait)
	defer cancel()
	for attempt := 0; attempt < valvePolicyAttempts; attempt++ {
		w.mu.Lock()
		if wait.Err() != nil {
			w.mu.Unlock()
			break
		}
		var busy <-chan struct{}
		for key := range keys {
			if q := w.queues[key]; q != nil {
				busy = q.Back().Value.(valveWriterWaiter).done
				break
			}
		}
		if busy == nil {
			entries := make(map[string]*list.Element, len(keys))
			for key := range keys {
				entries[key] = w.append(key)
			}
			w.mu.Unlock()
			return func() {
				w.mu.Lock()
				defer w.mu.Unlock()
				for key, entry := range entries {
					w.remove(key, entry)
				}
			}, nil
		}
		w.mu.Unlock()
		if attempt+1 < valvePolicyAttempts {
			select {
			case <-wait.Done():
			case <-busy:
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return nil, errValvePolicyBusy
}
