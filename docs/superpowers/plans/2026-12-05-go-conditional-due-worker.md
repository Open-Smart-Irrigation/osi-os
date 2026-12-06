# Go conditional irrigation due worker

This plan specifies the smallest dormant Go due worker and the loopback trace that must stay red until that worker exists. Risk class is actuator commands. Independent plan review comes before any product Go source.

Rebound on 2026-12-06 from `588b1aaefae9a587736f226eb6c2d3a6adfee003` onto the landed writer merge. The rebind changed four files: this plan and the three harness files. The earlier writer sections described a global mutex and the separate `0b4885681a503be50990b7a38a0d56abbf851ac1` branch. Both descriptions were stale and are replaced below.

## Source pins

| Pin | Value |
| --- | --- |
| Base | `edge/rewrite` at `c34d2c9cd0cb5d82eda2e356e71ec6275fdd807a`, tree `b61f8c2671edb8b57f5b6d0f901fc7ccbeedd2e9`, ahead and behind `origin/edge/rewrite` 0 and 0 |
| Verbatim carry | `95992611` adds the four prep files unchanged. Its tree `572c21dcc1aab4bd68460df91459f0dec65181dc` equals the custody trial tree. The rebind commit follows it. |
| Go tree | `edge/go` is `aa535125d1ebb92ac80ba6d0f035444a9bb305a6` at the base and at the rebind head |
| Writer blobs | `timers.go` `c31bd2df`, `valve_plan_runtime.go` `f1a225cf`, `valve_writer.go` `c0266a9d`, as in the custody `writer-blobs.txt` |
| Oracle | `7f6fd15b9257faf396e1a50ef006e90b20a284d3`. Flows, `worker.js` and `dispatch.js` blobs `17995f87`, `7526c3ae` and `23ee75f4` are unchanged at the base. |
| Oracle drift | One payload file differs from the oracle: `usr/libexec/osi-identityd.sh`. No harness, preload or release-smoke file loads it, and no flow node or payload module runs the script; payload modules name only the `osi-identityd` service, in recovery and installation paths the due trace does not reach. The driver accepts exactly this one path and records its blob. |
| Instructions | AGENTS blob `24f6d8f369052b13f7f0d13a6eb24189e9cc9195` |

Readiness against `origin/main` returns MISMATCH (STALE_BASE, 24 behind; INSTRUCTIONS_STALE). That is expected for `edge/rewrite` work. With `--intended-base origin/edge/rewrite --offline` the verdict is WARN: REMOTE_UNKNOWN because no remote was contacted, and DIRTY_WORKTREE because the carried files were still uncommitted.

Ancestry changed with the merge. `2ca4b2e9`, the event harness `87e6fc07`, the per-device writer `0b488568` and the old merge base `15535a52` are now ancestors of the base. The dormant runtime chain through `19528df3144ab059872a888e5f9d117a36e3c6bf` is still outside it, and the worker uses none of its source.

## Evidence that stays on its original pins

None of these results was re-run at the base. Each stays attached to the pin it was measured on.

| Evidence | Pin | Status here |
| --- | --- | --- |
| Prep plan and fail-first harness | `588b1aae` on `2ca4b2e9` | Source carried; no capture at the base |
| Local Node-RED author run: lockfile SHA-256 `9758786024931e89c61978d1ba629ab426aaaf4f87f6febe0984c9b56bd64161`, native addon SHA-256 `c9bd0419f77efb3b5d3a691fda04e265f740ad8dc195f0b56003cdeac92e9a34` | Exact CTO event-trace rerun dependency tree | Driver still asserts the addon hash; not re-run |
| CTO receipt `/home/phil/builds/cto-verify-eventtrace-20261204/art2/exact/paired/receipt.json`, exit 1, G2 open | `87e6fc07` | Not reused as a verdict |
| A2/A8 two-valve 15/15 runs and both forced tie orders ([checkpoint](/home/phil/builds/edge-a2-a8-offslot-20261206.RXmu2WGY/CHECKPOINT.md)) | Archived A8 pins | Separate proof; this plan uses none of it |

The 1,000 ms loopback host bound in `edge/go/VALVE-WRITER.md` is a host bound. It says nothing about the unmeasured device-interval field bound.

## Writer at the base

`b.valves.lock(ctx, eui, stimulus)` at `valve_writer.go:44` is the writer the worker uses. It appends to the device's FIFO under the map mutex, releases that mutex, then waits for its turn or for `ctx.Done()`. A cancelled waiter removes its own entry. A non-empty stimulus emits `valve-writer-wait` and `valve-writer-enter` in eventtrace builds. Another device's writer can enter while this one waits on the radio, which is the Node behaviour the trace needs for B.

`tick()` already holds `b.writes.RLock()` around every timer function (`timers.go:63`). The worker takes only the valve writer. The worklist is read completely before any writer is taken, as `valve_writer.go:25` requires for the single SQLite connection.

Node's key set depends on how a candidate was found. `worker.js:449` calls `withValveWriters(candidate.valve_euis)`. A calendar candidate carries the sorted set of every valve on its policy (`worker.js:277–307`), and `dispatch.js:688–690` acquires those keys one after another. A durable-only candidate carries just its own device (`worker.js:247`). When both paths find the same occurrence, the calendar entry wins (`worker.js:311–314`). The fixture puts only valve A on the policy, so every candidate in the trace holds exactly `[A]`.

The plan uses `lock(ctx, scheduleDevice, "conditional-due")`, as the handoff names. That matches Node for single-valve policies and for every durable-only replay. It diverges for a calendar candidate on a multi-valve policy, where Node also holds the policy's other valves. The parity alternative is sequential `lock` calls over the sorted set. Nobody has yet checked that no Go caller holds one valve writer while waiting for another, so the alternative needs that audit first. Reviewers decide, and a multi-valve choice needs a two-valve-policy trace before promotion.

## Go seams for the dormant worker

`P = conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red`, `G = edge/go/cmd/osi-edge`. All writes use existing tables and columns: `irrigation_policies`, `valve_schedules`, `irrigation_occurrences`, `valve_actuation_expectations`, `valve_settings`, `valve_schedule_pushes`, `zone_daily_recommendations` and `irrigation_runtime_state`.

| Step | Node-RED source | Go seam at the base | Worker change |
| --- | --- | --- | --- |
| Timer | `conditional-due-tick`, inject after 25 s, every 60 s | `G/timers.go:27` `registerTimer`. Only `valve-once-tick`, `valve-clock-tick` (`G/valve_timers.go:19–20`) and the calendar `daily-schedule-0600` are registered. | One `registerTimer("conditional-due-tick", time.Minute, 25*time.Second, …)` in a new due-only file |
| Discovery | `P/osi-irrigation-policy/worker.js:41` and `:61`; `:258` durable owners in `PENDING`, `CLAIMED`, `RESERVED`, `ATTEMPTED`; `:269` calendar window from `occurrences.js` | No reader | Read active joins and durable rows into memory, close the cursor, order by due time, then schedule and policy UUID |
| Revalidate under the writer | `worker.js:449–556`: reread the occurrence, authority, revisions and clock bounds in one transaction | `G/valve_plan_conditional.go` reads `conditional_control_json` readiness for clear sends only | Same rereads in the due file; readiness through the existing push rows |
| Gate decisions | `worker.js:557–652`: window, readiness, skip-today, pause, VWC gate, incident, evaluation, qualification, duration, bounds, accounting, observation, conflict | `G/valve_effects.go:22` `conditionalValveHold` is the ordinary-candidate `findConflict` | Port each gate in order. Conflict check for a conditional candidate is a review decision: `conditionalValveHold` covers only the ordinary case. |
| Reservation | `worker.js:653–677` and `dispatch.js:485–557`, one transaction; the five occurrence writes are listed below | `G/valve_transport.go:376` expectation INSERT and `:609` `valveEffectSnapshot` | The same five occurrence writes in the same order. Go writes no `RESERVED` occurrence today. |
| Attempt | `P/osi-valve-control/dispatch.js:1075` moves the occurrence to `ATTEMPTED` in the same transaction as the transport `ATTEMPTED` patch | `G/valve_transport.go:480` `claimValveAttempt` writes transport `INTENT` then `ATTEMPTED`; it never touches the occurrence | A due-only claim that adds the occurrence `RESERVED`→`ATTEMPTED` update to that transaction |
| Send | `worker.js:680–707` sends with `expiresAt` set to the occurrence expiry | `G/valve_transport.go:423` `enqueueValveFrame` omits `ExpiresAt` by design | A due-only enqueue that sets `ExpiresAt` and reuses the phase and receipt classification. Transport sharing goes through the Go lead. |
| Acceptance | `dispatch.js:906–914` and `:1123`: `ATTEMPTED`→`SENT` with `queue_id` and `sent_at` | `G/valve_transport.go:532` `recoverValveAcceptance` already writes this at `:576`, but only on the retry path | Write expectation `ACCEPTED` and occurrence `SENT` together; on write failure call the existing `retryValveAcceptance` (`:503`) |
| Owner replay | `worker.js:422` `recoverExistingOwner`; `dispatch.js:1344` `recoverValveCommand` | None for conditional rows | Select the owner with `SELECT * FROM valve_actuation_expectations WHERE command_id=? AND UPPER(device_eui)=UPPER(?) ORDER BY rowid DESC LIMIT 1`, the same row Node reads |
| Checkpoint | `worker.js:712–757`: `last_decided_due_at` after a send, `last_trusted_tick_at` only when every candidate settled | None | Same two writes to `irrigation_runtime_state` |
| Manual refusal | `dispatch.js` `findConflict` | `G/valve_commands.go:121` takes `lock`, then `dispatchValve` calls `conditionalValveHold` and answers `409 valve_busy` (`:347`) for any `RESERVED`, `ATTEMPTED`, `SENT` or `UNKNOWN` occurrence | No change |
| Dormancy | `effects.qualificationResult` refuses without a provider | Not present | No provider in production builds: every eligible candidate settles `SKIPPED qualification_unavailable` and nothing reaches the radio. The eventtrace build supplies the synthetic provider for valve A only, following `G/event_trace_disabled.go`. |
| Test hold | Preload hold before `enqueueValveCommand` | `G/event_trace.go:89` `eventTraceGate` with `hold-`/`release-` files, a no-op in production (`G/event_trace_disabled.go:19`) | One gate call before the attempt claim. The gate gives up after 10 s, so B and the cut must finish inside that window. |

### Occurrence writes in order

The comparator turns every `irrigation_occurrences` INSERT and UPDATE into a compared event with its operation, state, command ID, queue ID, reason and expiry offset. A Go worker that writes fewer rows diverges from the oracle, so it must issue these statements in this order. `<key>` is `schedule_uuid=? AND local_date=? AND local_time=?`. Each guarded UPDATE checks rows affected; zero rows means replay and no send.

| # | Node source | Go statement |
| --- | --- | --- |
| 1 | `store.js:143` | `INSERT INTO irrigation_occurrences(<identity, policy, zone, device, due_at, revisions>) VALUES (…) ON CONFLICT(schedule_uuid,local_date,local_time) DO NOTHING`, state defaults to `PENDING` |
| 2 | `store.js:169` | `UPDATE … SET state='CLAIMED', claimed_at=?, updated_at=? WHERE <key> AND state='PENDING'` |
| 3 | `worker.js:667` | `UPDATE … SET expires_at=?, updated_at=? WHERE <key> AND state='CLAIMED'` |
| 4 | `dispatch.js:540` | `UPDATE … SET state='RESERVED', decision=?, decision_reason=?, decision_evidence_json=?, decision_at=?, command_id=?, expires_at=?, requested_duration_minutes=?, effective_duration_minutes=?, reservation_start_at=?, reservation_end_at=?, reserved_minutes=?, updated_at=? WHERE <key> AND state='CLAIMED' AND command_id IS NULL` |
| 5 | `dispatch.js:1022` | `UPDATE … SET decision_evidence_json=?, updated_at=? WHERE command_id=? AND state='RESERVED'`, adding `effect_snapshot` to the evidence |
| 6 | `dispatch.js:1075`, attempt transaction | `UPDATE … SET attempted_at=?, state='ATTEMPTED', updated_at=? WHERE <key> AND state='RESERVED' AND attempted_at IS NULL` |
| 7 | `dispatch.js:914` | The existing `valve_transport.go:576` form: `SET state='SENT', queue_id=?, sent_at=?, updated_at=? WHERE command_id=? AND device_eui=? AND state='ATTEMPTED'` |

Recovery adds `SET state='UNKNOWN' … WHERE command_id=? AND state IN ('ATTEMPTED','SENT')` (`dispatch.js:1361`) and `SET state='EXPIRED', decision_reason='command_expired' … WHERE <key> AND state='RESERVED'` (`worker.js:529`, `:699`). A resumed `RESERVED` owner writes no occurrence row before step 6.

The expectation row differs in shape. Node inserts it with `{explicit_expiry_at}` in `transport_json` (`dispatch.js:637`), then adds the snapshot in an UPDATE. The ordinary Go dispatch inserts the snapshot directly (`valve_transport.go:376`). The comparison scope covers occurrence writes only, but the journal keeps both shapes for review.

### Terminal cases

| Case | Node result | Trace |
| --- | --- | --- |
| Reserved, attempted, accepted | `RESERVED`→`ATTEMPTED`→`SENT`, one enqueue | Exercised |
| Resume a `RESERVED` owner after a cut, gates still pass | Same command, owner and snapshot; sends once | Exercised |
| Manual open on the same valve while the owner is unresolved | `409 valve_busy`, no enqueue | Exercised |
| Resume a `RESERVED` owner whose gate now fails | `EXPIRED command_expired`, expectation `CANCELLED`, nothing sent | Specification only |
| `RESERVED` with no effect snapshot | `dispatch_unknown`, nothing sent | Specification only |
| `ATTEMPTED` with transport `INTENT` or `ATTEMPTED` | Both rows `UNKNOWN`, never resent | Specification only |
| `ATTEMPTED` with transport `ACCEPTED` and a queue ID | Occurrence `SENT` | Specification only |
| Expiry passed at send | `EXPIRED command_expired` | Specification only |
| Clock untrusted or qualification revoked after commit | Deferred; checkpoint held | Specification only |
| Gate refusals: `missed_start`, `scope_lost`, `revision_conflict`, `plan_update_pending`, `skip_today`, `scheduler_paused`, `vwc_condition_disabled`, `unexpected_watering`, `NOT_MET`, `qualification_unavailable`, `recent_irrigation`, `daily_limit`, `valve_busy` | `SKIPPED`, `NOT_MET` or `UNKNOWN` with that reason | Specification only |
| Replay of `SENT`, `SKIPPED`, `EXPIRED` or `UNKNOWN` | No write, no send | Specification only |

## Fail-first trace

The driver `edge/harness/event-trace/conditional-due.js` records the Node-RED oracle, and with `--missing-go` the base Go binary. It uses the landed concurrent SQL journal, which records every occurrence and expectation column with its commit sequence. `orderedEvidence` requires these steps in this order over the raw journal:

1. Held A. The `RESERVED` occurrence commits, then the preload holds A before enqueue. The driver selects the owner row with the query above, requires exactly one, and sees no A enqueue.
2. Manual A arrives and waits on A's writer.
3. B committed progress. B's `ACCEPTED` expectation commits and its HTTP 202 arrives while A is still held.
4. Pre-enqueue cut. The driver kills the process. No A radio arrival and no A `ATTEMPTED` row exist before the cut.
5. Owner replay. A fresh process resumes the same command. `ATTEMPTED` commits before A's only radio arrival, and the snapshot, port, bytes and expiry match the reservation.
6. Same-device refusal. A manual A request waits on the replay writer and gets `409 valve_busy`.
7. `SENT` commits and both receipts are recorded. Every occurrence write across both processes carries one command ID.

`orderControl` swaps the `ATTEMPTED` commit with A's radio arrival and requires the comparator to reject the result even though the final rows match. The comparator tests also reject B committing after the cut, an A send before the cut, a late attempt, a second A enqueue, an admitted manual A and a new occurrence owner.

## Missing-worker red recipe

The base has no due timer and no Go code that writes a `RESERVED` or `ATTEMPTED` occurrence; the static tests in `conditional-due.test.js` read both facts from the source. The runtime red is pinned to these steps:

1. Build from a clean detached checkout of `c34d2c9cd0cb5d82eda2e356e71ec6275fdd807a`, not from the rebind head, so `vcs.revision` names the base. The two `edge/go` trees are identical, which the driver checks. From `edge/go`: `GOMAXPROCS=2 CGO_ENABLED=0 GOPROXY=off GOSUMDB=off go build -p=2 -trimpath -o /absolute/path/osi-edge ./cmd/osi-edge`.
2. The driver requires `go version -m` to show `vcs.revision=c34d2c9c…` and `vcs.modified=false` and no `eventtrace` tag. The production build is the negative control.
3. It writes `edge` to `OSI_EDGE_DATA_ROOT/etc/osi-backend` with an empty `OSI_EDGE_PROC_ROOT`. Those are the two inputs `backend_selection.go:21–65` reads. It records both.
4. From a clean checkout of the rebind head: `node edge/harness/event-trace/conditional-due.js NEW_OUTPUT_DIR --missing-go /absolute/path/osi-edge`.

Expected red: exit 1, with `receipt.missingWorker.index` 0 and the first Go event `due-owner-missing-after-boot-window`. The Go process serves `/api/system/features` within 30 s, stays selected through a further 30 s window with no occurrence row and an empty A queue, then accepts a manual A open with 202 and one enqueue.

The base pins in the driver (`goTree`, `writerBlob`) and the two static Go tests in `conditional-due.test.js` describe the worker-less base. They are meant to go red when the due file lands; the worker commit moves them to `--missing-go` only or inverts them.

Exit 2 means incomplete evidence, never red. Causes include oracle drift beyond the named file, a dirty tracked tree, a wrong revision or build tag, a readiness timeout, a Go `edge idle` log line, or any oracle step failing.

## Commands and test lane

Run the light checks with `node --test edge/harness/event-trace/{compare,conditional-due}.test.js`. At the rebind head 27 tests pass. They cover syntax, the comparator, the ordered-evidence negatives and the static source controls. The rebind ran nothing else: no Node-RED capture, Go build, Go test or paired run.

The pinned Linux x86-64 Node 20.18.3 oracle uses the accepted lockfile and SQLite 3.44.2 addon; Node 22 runs the driver. Budget one later contained normal slot of up to 240 s wall time, two CPUs and an offline Go module cache. That covers two Node boots of about 25 s each, one 30 s Go window and the clean base build. The number is an estimate. The 0.9 and release gates take priority.

## Ownership and review

The manual actuator owner holds the writer and manual routes. The Go lead approves any edit to timers, transport or the shared writer. This branch owns the fixture, preload, trace and, after plan approval, one due-only Go file. The pending-command actuator author owns the cloud dispatch entry and must justify every physical send seam.

Independent plan review decides the writer set and the conditional conflict check before product staging. Promotion requires independent risk signoff and an exact-head rerun of this trace against the implemented worker.
