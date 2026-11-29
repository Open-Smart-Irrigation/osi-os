# Paired valve event trace

`drive.js` runs the same scoped timed-open and cancel history twice on each
host backend. It uses the release-smoke Node-RED oracle at payload commit
`7f6fd15b9257faf396e1a50ef006e90b20a284d3` and the supplied `osi-edge`
binary. Every run starts from a fresh copy of the same synthetic fixture.

Use Node 22 or newer for the driver, with the release-smoke dependencies
installed under Node 20.18.3. Set `OSI_ORACLE_NODE` if the Node 20.18.3
executable is outside the existing harness default. Build the host binary
from `edge/go` with `go build -trimpath -o /absolute/path/osi-edge ./cmd/osi-edge`.

```sh
node --test edge/harness/event-trace/compare.test.js
node edge/harness/event-trace/drive.js /absolute/path/new-run-dir /absolute/path/osi-edge
node edge/harness/event-trace/compare.js /absolute/path/new-run-dir/node-red-first/trace.json /absolute/path/new-run-dir/swapped.json
```

The driver writes `receipt.json` with the input hashes, first difference,
self-repeat checks, and reorder control. Exit 0 means the pair and both
self-repeats agree and the control diverged. Exit 1 means a completed trace
differs. Exit 2 means execution or evidence is incomplete. The standalone
comparator takes two trace files and exits 1 at the first mismatched event.

## Recorded history

1. `timed-open` reaches the ChirpStack stand-in's enqueue handler. The queue
   contains the frame, its response is held, and the committed expectation
   shows `ATTEMPTED`.
2. `concurrent-cancel` arrives at the loopback HTTP forwarder. Both requests
   have been forwarded and neither upstream response has completed when the
   driver records `forwarderOverlap` and releases the enqueue reply.
   Product ingress and writer admission require their own timestamps or
   trace events.
3. The fixture rejects any update that writes `ACCEPTED`. The existing
   radio fault injector rejects the first flush and leaves the frame queued.
   After both HTTP replies, the driver checks that the attempt is still
   `ATTEMPTED` and drops the SQL fault trigger.
4. Both backends' production acceptance-retry paths persist `ACCEPTED`
   with the same queue ID seen by that backend's fake transport.
   `cancel-after-recovery` flushes that frame. The driver checks the final
   `CANCELLED` row, empty queue, and single enqueue.

The trace preserves event and array order. The T1 normalizer masks wall-clock
values. Each side records two generated IDs by stable role at the held
timed-open checkpoint: the expectation and the queued receipt. The comparator
uses those roles across runs and keeps unanchored UUIDs and opaque hex IDs
literal. Standalone comparisons use the saved identity map. The negative
control exchanges the first enqueue and flush arrivals in a copy of the
oracle trace and requires a difference at the enqueue's position.

SQLite triggers journal projected writes to expectations, applied commands,
ACK outbox, irrigation events, and sync outbox in sequence. An aborted
transaction leaves no journal entries. A reader drains committed entries at
HTTP, radio, and driver boundaries. The trace can show the order of writes
inside a committed transaction and when those writes were visible to the
observer. It cannot establish the exact commit instant between boundaries.
The product HTTP forwarder records arrival and upstream response separately
from the stand-in's RPC arrivals, enqueue/flush effects, and barrier release.

## Worker coverage and integration points

Node-RED's release-smoke runtime leaves its startup injects live for 2.5
seconds, then pauses them before the history. The oracle preload records the
startup sends. Go uses the existing test-hook mode, which skips its periodic
workers. The one-shot production acceptance retry runs on both sides, as
shown by the post-response transition to `ACCEPTED` without another enqueue.

Internal timer wake, continuation, and admission order are absent. The
proposed test-only API is `emitTrace({ type, id, ...fields })`. Carry the
stimulus ID across the actual HTTP entrance and use stable timer and recovery
attempt IDs for callbacks. The shared harness can wire the emitter at these
points.

| Surface | Integration point |
| --- | --- |
| Fixture and radio barrier | Let `startNodeRed` pass a loopback radio override to `oracle-node-red.js` where it assigns `CHIRPSTACK_API_URL`. Let `chirpstack-standin.start` accept an optional queue RPC callback interceptor for held replies and effect observation. |
| Product HTTP ingress | Emit at Node-RED's `httpNodeMiddleware` and Go's `backend.ServeHTTP` before route dispatch. Forward the test stimulus header from `http-ingress.js` for these runs. |
| Production worker mode | Make the pause in `scripts/fixtures/release-smoke/runtime.js` selectable at `start()`. In Go, keep readiness and settle hooks available while `runActive` starts the real workers through `startTimers`. |
| Node-RED continuation and admission | Observe delivery/completion through the existing RED hooks. Instrument the enqueue await and recovery callback in `osi-valve-control/dispatch.js` and the point where `queueWriter` runs its callback. |
| Go continuation and admission | Emit before and after `valveWriter.Lock()` in `commandValve`, `cancelValve`, and `recoverValveAcceptance`. Record the wake in `retryValveAcceptance` and the return from `enqueueValveFrame`. |
| Periodic and calendar wake order | Observe inject sends and native callback starts on Node-RED. On Go, emit when `startTimers` consumes a timer or ticker value and at `calendarLoop.runCallback` before the callback starts. |

Upstream worker comparison needs the real worker modes and the internal
events on both sides. The current history is an observable-effects checkpoint
under overlapping HTTP traffic.
