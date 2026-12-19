package main

import (
	"context"
	"testing"

	"osi-edge/internal/jsvalue"
)

// runUnclaimCommand hands finish the write gate and the valve writers the
// commit held. A second release does nothing; a panic in finish, or a
// refused commit, leaves nothing held.
func TestUnclaimHoldRelease(t *testing.T) {
	gateHeld := func(b *backend) bool {
		if b.writes.TryLock() {
			b.writes.Unlock()
			return false
		}
		return true
	}
	t.Run("twice", func(t *testing.T) {
		h := newUnclaimRig(t, true)
		cmd := flagsPoll(t, h.cycleRig, unclaimItem(91, unclaimValve))
		err := h.b.runUnclaimCommand(t.Context(), cmd, h.adapter, func(_ map[string]struct{}, _, ack jsvalue.Value, release func()) jsvalue.Value {
			if !gateHeld(h.b) || writerTail(&h.b.valves, membershipValve) == nil {
				t.Fatal("finish ran without the commit's writers")
			}
			release()
			h.unlocked()
			release()
			h.unlocked()
			return ack
		})
		if err != nil || len(h.acks) != 1 {
			t.Fatal(err, len(h.acks))
		}
		jwrWant(t, h.acks[0], `"APPLIED"`, "result")
	})
	t.Run("panic", func(t *testing.T) {
		h := newUnclaimRig(t, true)
		cmd := flagsPoll(t, h.cycleRig, unclaimItem(92, unclaimValve))
		func() {
			defer func() {
				if recover() != "synthetic" {
					t.Fatal("finish did not panic")
				}
			}()
			_ = h.b.runUnclaimCommand(t.Context(), cmd, h.adapter, func(map[string]struct{}, jsvalue.Value, jsvalue.Value, func()) jsvalue.Value {
				panic("synthetic")
			})
		}()
		h.unlocked()
	})
	t.Run("busy", func(t *testing.T) {
		h := newUnclaimRig(t, true)
		cmd := flagsPoll(t, h.cycleRig, unclaimItem(93, unclaimValve))
		unlock, err := h.b.valves.lockPolicy(context.Background(), map[string]struct{}{valveWriterKey(membershipValve): {}})
		if err != nil {
			t.Fatal(err)
		}
		defer unlock()
		mine := writerTail(&h.b.valves, membershipValve)
		var acks []jsvalue.Value
		a := h.adapter
		a.record = func(m jsvalue.Value) { acks = append(acks, m.Get("payload")) }
		err = h.b.runUnclaimCommand(t.Context(), cmd, a, func(map[string]struct{}, jsvalue.Value, jsvalue.Value, func()) jsvalue.Value {
			t.Fatal("finish after a refused commit")
			return jsvalue.Value{}
		})
		if gateHeld(h.b) || writerTail(&h.b.valves, membershipValve) != mine {
			t.Fatal("refused commit left the gate or a writer held")
		}
		if err != nil || len(acks) != 1 {
			t.Fatal(err, len(acks))
		}
		jwrWant(t, acks[0], `"FAILED_RETRYABLE"`, "result")
	})
}
