package main

import (
	"context"
	"sync"

	"osi-edge/internal/jsvalue"
)

// valveWriters serializes work for one device in admission order. The mutex
// protects the queue tails only. Each channel is the completion signal from
// the preceding owner of that device, so waiting does not hold the mutex.
type valveWriters struct {
	mu    sync.Mutex
	tails map[string]chan struct{}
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

func (w *valveWriters) lock(eui, stimulus string) func() {
	key := valveWriterKey(eui)
	done := make(chan struct{})
	w.mu.Lock()
	if w.tails == nil {
		w.tails = make(map[string]chan struct{})
	}
	previous := w.tails[key]
	w.tails[key] = done
	w.mu.Unlock()
	if stimulus != "" {
		eventTrace("valve-writer-wait", stimulus)
	}
	if previous != nil {
		<-previous
	}
	if stimulus != "" {
		eventTrace("valve-writer-enter", stimulus)
	}
	return func() {
		w.mu.Lock()
		if w.tails[key] == done {
			delete(w.tails, key)
		}
		close(done)
		w.mu.Unlock()
	}
}

func valveWriterKey(eui string) string { return jsvalue.Upper(jsvalue.Trim(eui)) }

// A multi-valve policy write must reserve its whole device set at once. It
// waits with no reservation if any device is busy. A blocked A therefore
// cannot delay an unrelated close on B through a pending policy transaction.
func (w *valveWriters) lockPolicy(ctx context.Context, keys map[string]struct{}) (func(), error) {
	for {
		w.mu.Lock()
		var busy chan struct{}
		for key := range keys {
			if busy = w.tails[key]; busy != nil {
				break
			}
		}
		if busy == nil {
			if w.tails == nil {
				w.tails = make(map[string]chan struct{})
			}
			done := make(chan struct{})
			for key := range keys {
				w.tails[key] = done
			}
			w.mu.Unlock()
			return func() {
				w.mu.Lock()
				for key := range keys {
					if w.tails[key] == done {
						delete(w.tails, key)
					}
				}
				close(done)
				w.mu.Unlock()
			}, nil
		}
		w.mu.Unlock()
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-busy:
		}
	}
}
