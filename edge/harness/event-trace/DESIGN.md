# Paired valve event-trace design

The verifier runs the pinned Node-RED payload and the tagged Go backend against the same unlinked synthetic fixture. Each run owns its SQLite database and loopback MQTT and ChirpStack peers. A process cut preserves the database and radio queue in that run. Three repetitions per backend alternate which side runs first.

## Stimuli and clocks

The driver releases work at observable checkpoints and bounds the waits using real monotonic time. The product wall clock is shared with SQLite within each run. Node-RED reads it through a preload for Date and the pinned native SQLite VFS. In Go, a tagged clock supplies the exercised valve and calendar paths and the pinned SQLite VFS realtime callback. Traces carry both timing observations and exact controlled wall timestamps for persisted fields.

The normal cases start at a fixed UTC anchor. The restart cases keep that anchor across process boot and set the clock after readiness to the recorded attempt time plus 250 ms or 1,750 ms. The test checks SQLite's observed write time and whether the dispatch intent reached UNKNOWN. This gives the same branch input to both products. The dispatch recovery proof and queue receipt writes stay in the comparison.

The timer tie starts both schedulers at 05:58:30 UTC, with virtual uptime zero. The driver advances uptime through the ONCE boot, dendro cron rearm and ONCE repeat. It checks that the two target callbacks are still pending at 89,999 ms, then releases both at 90,000 ms. Node's own timer lists and `processTimers` choose which callback runs first. For Go, the fixture advances the calendar loop's clock and releases the interval workers' wait channels. The workers still race for writer admission. The case requires registrations for the same deadline, both wakes at 06:00:00 and product SQLite writes on the same clock. It records the STREGA clock frame and timed open order on one valve.

| Case | Admission evidence |
| --- | --- |
| Timer cancel | Live ONCE wake, attempted open committed, enqueue reply held, and cancel joined the product's writer queue. |
| History acknowledgement | The SQLite writer is held while eight uplinks reach the product, then the gRPC callback runs. Eight more uplinks reach the product before writer release. |
| Reservation and post-ack probes | Cancel enters while the reservation insert is held, or after the enqueue callback while accepted state is still waiting on SQLite. |
| Two valves | With A's enqueue held, cancel B with B's own queued open. Then admit two A waiters in both request orders. Record B's progress and the actual writer admission order on A. |
| Audit hold | Pause the actual actuator log insert. Check the accepted queue receipt and target state, then observe whether the product sends 202 while the write is still held. |

## Comparison rules

The trace preserves raw event order and the SQLite journal sequence. A transaction that aborts leaves no committed journal row. The comparison aligns on equal events and reports every unmatched event with its location in the original trace. It preserves frame bytes, input MQTT bytes, array order, controlled timestamps and values without declared identity roles. Generated IDs are matched by their observed roles. A host uptime stamp in a receipt reflects the actual kernel clock and is normalized in the comparison. Its original value remains in the trace.

The reservation snapshot fold needs three facts. The fixture has no link or dirty-key effects, and the before/after fixture checks confirm that. The oracle records a successful BEGIN, INSERT, snapshot UPDATE and COMMIT on the same SQLite connection and transaction. Finally, a snapshot-trigger abort proves each product leaves zero expectation rows and sends no radio request. The fold merges only adjacent journal events for the same expectation when the entire row differs solely by addition of the snapshot JSON. Each use records the two raw locations, transaction evidence and the rollback control traces. An intervening event, distinct commit, linked fixture or another field change keeps both effects.

The independent sensor's inserts may cross the selected valve writes and HTTP reply after history writer release. The unlinked fixture makes those row sets disjoint and the valve route reads no sensor data. Preserve both streams' internal order. Every other effect fences the commutation. SQLite busy retries after release grant no FIFO guarantee. The 202 and actuator log stay ordered against each other. Where process boundaries make adjacent SQL and wire events ambiguous, the raw trace carries that ambiguity and the audit hold gives a separate causal observation.

## Controls and open rulings

The measured controls use captured traces. A legal sensor swap compares equal. An insert before writer release and an accepted receipt moved behind HTTP 202 must differ at the recorded targets. An intentionally widened window would accept the early insert. The proper rule rejects it. Moving the oracle's snapshot update past radio arrival defeats the fold. Restart controls remove the older attempt's UNKNOWN write or substitute a queue receipt on the younger attempt.

The receipt keeps the ordering ruling on HTTP 202 and `actuator_log` open. The audit hold tests visibility after acceptance and target-state persistence. The Node-RED trigger-backfill worker can read `actuator_log` to label expectations, so the order also determines when that worker can see a row. A linked fixture must measure dirty-key writes and reader selection before any broader reservation equivalence decision.

G2 also needs the frozen oracle, additional boot and timer histories, linked valve uplink backpressure, the other dispatch cut points and lifecycle races, and the remaining auth, policy and sync workers.
