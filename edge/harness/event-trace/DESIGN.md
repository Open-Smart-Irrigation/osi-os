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
| Two valves | Hold A's enqueue, admit two A waiters in both request orders, then exercise B's cancel or explicit `CLOSE`. An ONCE case starts A from the worker. B's operation must finish within 1,000 ms while A still holds its own receipt. |
| Audit hold | Pause the actual actuator log insert. Check the accepted queue receipt and target state, then observe whether the product sends 202 while the write is still held. |

## Comparison rules

The trace preserves raw event order and the SQLite journal sequence. A transaction that aborts leaves no committed journal row. The comparison aligns on equal events and reports every unmatched event with its location in the original trace. It preserves frame bytes, input MQTT bytes, array order, controlled timestamps and values without declared identity roles. Generated IDs are matched by their observed roles. A host uptime stamp in a receipt reflects the actual kernel clock and is normalized in the comparison. Its original value remains in the trace.

The reservation snapshot fold needs three facts. The fixture has no link or dirty-key effects, and the before/after fixture checks confirm that. The oracle records a successful BEGIN, INSERT, snapshot UPDATE and COMMIT on the same SQLite connection and transaction. Finally, a snapshot-trigger abort proves each product leaves zero expectation rows and sends no radio request. The fold merges only adjacent journal events for the same expectation when the entire row differs solely by addition of the snapshot JSON. Each use records the two raw locations, transaction evidence and the rollback control traces. An intervening event, distinct commit, linked fixture or another field change keeps both effects.

The independent sensor's inserts may cross the selected valve writes and HTTP reply after history writer release. The unlinked fixture makes those row sets disjoint and the valve route reads no sensor data. Preserve both streams' internal order. Every other effect fences the commutation. SQLite busy retries after release grant no FIFO guarantee.

`history-202-audit-after-visible-acceptance-and-open-target` allows the two adjacent audit and reply effects to exchange places in the history fixture. Before each backend writes the 202 headers, a detached read-only SQLite process takes a snapshot. The comparator requires the accepted queue ID and command ID from the response, the same valve's OPEN target, committed journal positions covered by that read and the matching radio reply. It retains the original order and the separate audit hold, where trigger backfill can miss the Node-RED row until a later pass.

`same-valve-0600-clock-and-daily-open-outcome` applies only to the proven boot at 05:58:30 and tie at 06:00:00 on the unlinked fixture. It compares the two actual radio frames, receipts and queue contents, the irrigation decision, durable daily and valve schedule rows, clock and actuation records, and both next-due readings. The two queue entries are matched by their frame roles. Raw queue order, callback order, SQLite sequence and the primary event comparison remain available for that ruling. Missing data is incomplete evidence. A different effect or durable outcome keeps the order ruling red.

The unforced run keeps the native race. Two further cases hold either the clock worker or the daily worker at delivery, after both native callbacks have fired. The driver waits for the first worker's radio result and committed state before releasing the other. Both backends must produce port 2 before port 12 in the open-first case and the reverse in the clock-first case. The receipt also compares every order to the open-first oracle.

## Controls and open rulings

The measured controls use captured traces. A legal sensor swap compares equal. An insert before writer release and an accepted receipt moved behind HTTP 202 must differ at the recorded targets. An intentionally widened window would accept the early insert. The proper rule rejects it. The audit controls remove the response-time read, change its receipt owner, hide the OPEN state or place its commit after the reader's snapshot. The tie controls remove a next due, change the valve's next run or change the irrigation decision. Moving the oracle's snapshot update past radio arrival defeats the fold. Restart controls remove the older attempt's UNKNOWN write or substitute a queue receipt on the younger attempt.

The latency probe uses the driver's monotonic clock for B's request, arrival and reply and the actual A barrier release. Both backends must reach the writer while A is held and receive the reply within the same bound. The probe verifies the scoped denial, A's still-pending receipt, the exact B queue effect and the reported OPEN state. This distinguishes command acceptance from physical closure. An additional case withholds B's own radio acknowledgment to check that the same probe measures the blocked response. The exact older Go binary is a separate regression control. A linked fixture must measure dirty-key writes and reader selection before any broader reservation equivalence decision.

G2 also needs the frozen oracle, additional boot and timer histories, linked valve uplink backpressure, the other dispatch cut points and lifecycle races, and the remaining auth, policy and sync workers.
