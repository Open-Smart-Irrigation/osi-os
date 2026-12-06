# Go conditional irrigation due worker

This plan specifies the smallest Go due worker and the loopback trace that must stay red until that worker exists. Risk class is actuator commands.

Independent risk review on 2026-12-06 (Astra, against `7fe45af7`) conditionally approved private, off-slot staging of a single-valve worker and held production registration and promotion. The worker is staged in one eventtrace-only file, described in [Private single-valve slice](#private-single-valve-slice). Stock builds compile none of it.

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

The review settled the writer set for this slice. A calendar candidate is admitted only when its complete normalized policy valve set is exactly the scheduled valve, and the worker rechecks that set inside the admitted transaction before recovery or any mutation. A changed or larger set is deferred with no occurrence, expectation, radio effect or checkpoint advance. A durable-only replay takes its stored device's writer. The worker takes `lock(ctx, device, "conditional-due")` once and never `lockPolicy`. The landed `lockPolicy` reserves every key only when all are idle and can time out, so its admission order differs from Node's sorted FIFOs; multi-valve policies stay out of scope until a two-valve-policy trace exists.

## Go seams for the dormant worker

`P = conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red`, `G = edge/go/cmd/osi-edge`. All writes use existing tables and columns: `irrigation_policies`, `valve_schedules`, `irrigation_occurrences`, `valve_actuation_expectations`, `valve_settings`, `valve_schedule_pushes`, `zone_daily_recommendations` and `irrigation_runtime_state`.

| Step | Node-RED source | Go seam at the base | Worker change |
| --- | --- | --- | --- |
| Timer | `conditional-due-tick`, inject after 25 s, every 60 s | `G/timers.go:27` `registerTimer`. Only `valve-once-tick`, `valve-clock-tick` (`G/valve_timers.go:19–20`) and the calendar `daily-schedule-0600` are registered. | `registerTimer("conditional-due-tick", time.Minute, 25*time.Second, …)` in the eventtrace-only file, and only when `OSI_TRACE_CONDITIONAL_DUE=1` |
| Discovery | `P/osi-irrigation-policy/worker.js:41` and `:61`; `:258` durable owners in `PENDING`, `CLAIMED`, `RESERVED`, `ATTEMPTED`; `:269` calendar window from `occurrences.js` | No reader | Read active joins and durable rows into memory, close the cursor, order by due time, then schedule and policy UUID |
| Revalidate under the writer | `worker.js:449–556`: reread the occurrence, authority, revisions and clock bounds in one transaction | `G/valve_plan_conditional.go` reads `conditional_control_json` readiness for clear sends only | Same rereads in the due file; readiness through the existing push rows |
| Gate decisions | `worker.js:557–652`: window, readiness, skip-today, pause, VWC gate, incident, evaluation, qualification, duration, bounds, accounting, observation, conflict | `G/valve_effects.go:22` `conditionalValveHold` is the ordinary-candidate `findConflict` and omits ordinary owners and opaque entries | The slice ports the passing path and defers every refusal; the conditional conflict, accounting and observation rules are exact only for a valve with no other owner (below) |
| Reservation | `worker.js:653–677` and `dispatch.js:485–557`, one transaction; the five occurrence writes are listed below | `G/valve_transport.go:376` expectation INSERT and `:609` `valveEffectSnapshot` | The same five occurrence writes in the same order. Go writes no `RESERVED` occurrence today. |
| Attempt | `P/osi-valve-control/dispatch.js:1075` moves the occurrence to `ATTEMPTED` in the same transaction as the transport `ATTEMPTED` patch | `G/valve_transport.go:480` `claimValveAttempt` writes transport `INTENT` then `ATTEMPTED`; it never touches the occurrence | A due-only claim that adds the occurrence `RESERVED`→`ATTEMPTED` update to that transaction |
| Send | `worker.js:680–707` sends with `expiresAt` set to the occurrence expiry | `G/valve_transport.go:423` `enqueueValveFrame` omits `ExpiresAt` by design | A due-only enqueue that sets `ExpiresAt` and reuses the phase and receipt classification. Transport sharing goes through the Go lead. |
| Acceptance | `dispatch.js:906–914` and `:1123`: `ATTEMPTED`→`SENT` with `queue_id` and `sent_at` | `G/valve_transport.go:532` `recoverValveAcceptance` already writes this at `:576`, but only on the retry path | Write expectation `ACCEPTED` and occurrence `SENT` together; on write failure call the existing `retryValveAcceptance` (`:503`) |
| Owner replay | `worker.js:422` `recoverExistingOwner`; `dispatch.js:1344` `recoverValveCommand` | None for conditional rows | Select the owner with `SELECT * FROM valve_actuation_expectations WHERE command_id=? AND UPPER(device_eui)=UPPER(?) ORDER BY rowid DESC LIMIT 1`, the same row Node reads |
| Checkpoint | `worker.js:712–757`: `last_decided_due_at` after a send, `last_trusted_tick_at` only when every candidate settled | None | Same two writes to `irrigation_runtime_state` |
| Manual refusal | `dispatch.js` `findConflict` | `G/valve_commands.go:121` takes `lock`, then `dispatchValve` calls `conditionalValveHold` and answers `409 valve_busy` (`:347`) for any `RESERVED`, `ATTEMPTED`, `SENT` or `UNKNOWN` occurrence | No change |
| Dormancy | `effects.qualificationResult` refuses without a provider | Not present | The review rejected a production timer: it would consume eligible occurrences as `SKIPPED qualification_unavailable` and could advance the checkpoint. Timer and synthetic provider (`OSI_TRACE_CONDITIONAL_QUALIFIED`, one valve) exist only in the eventtrace build. |
| Test holds | Preload holds before `enqueueValveCommand` and inside `captureEffectSnapshotTx` | `G/event_trace.go:89` `eventTraceGate` with `hold-`/`release-` files | `conditional-before-reservation-commit` inside the reservation transaction and `conditional-before-attempt` after its commit, outside any transaction or cursor. Each gate gives up after 10 s. |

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

## Private single-valve slice

`edge/go/cmd/osi-edge/conditional_due_eventtrace.go` starts with `//go:build eventtrace`. With the one-line `manual-b` key in the eventtrace-only `event_trace.go`, it is the only Go change since `c34d2c9c`; `stockGoUnchanged()` in the driver and a static test refuse any other Go difference. Whole-file tagging is a reviewer decision: it keeps stock builds byte-identical to the base at the cost of a worker that no production binary can run.

The tick follows `runDue`. It reads the runtime row, refuses a clock behind `last_decided_due_at`, reads every discovery row into memory and closes each cursor, then handles each candidate under one valve writer. Calendar candidates take precedence over durable rows with the same key. The checkpoint `last_trusted_tick_at` advances only when every candidate settled without a deferral or error.

Inside the admitted transaction the worker rechecks the policy valve set, then reads the occurrence:

| Occurrence | Action |
| --- | --- |
| `ATTEMPTED` | Recovery before any authority check, as `worker.js:449–455` does. A stored `ACCEPTED` receipt with a queue ID repairs `SENT`; transport `INTENT` or `ATTEMPTED` becomes `UNKNOWN` on both rows; a transport already `UNKNOWN` moves its occurrence to `UNKNOWN`. None of these sends, so recovery runs for any calendar shape. |
| `SENT`, `SKIPPED`, `EXPIRED`, `UNKNOWN` | Replay, no write |
| `RESERVED` | Authority, then the live slice shape (policy and schedule in `UTC`, policy valve set exactly this valve) for calendar and durable owners alike, then revision and clock bounds, then the resume gates (readiness, skip-today, pause, incident). A failed gate expires the never-attempted reservation (`EXPIRED command_expired`, transport `enqueue_failed_before_acceptance`, expectation `CANCELLED`). A passing gate returns the stored frame and expiry for one send. A transport that already has a phase is replayed without a send. |
| none | The fresh path: the seven occurrence and expectation writes above, in Node order, then the pre-commit gate and commit |

The send is one claim transaction (transport `INTENT`, occurrence `ATTEMPTED`, transport `ATTEMPTED` with the attempt receipt), then one `Enqueue` with `ExpiresAt` set to the stored occurrence expiry and no SQLite connection held, then one settlement transaction. Acceptance writes `ACCEPTED` and `SENT` together and emits `conditional-due-sent` before the writer is released. A rejected enqueue expires the occurrence. Any other failure, including a deadline while the process lives, settles transport and occurrence `UNKNOWN` in one transaction. This is an intended difference: Node leaves that occurrence `ATTEMPTED`, and the comparator names it (`KNOWN_DIFFERENCES` in the driver) instead of letting a parity verdict absorb it. An expiry already passed at claim time expires the occurrence without a send. A changed qualification defers.

### Deferred classes

Anything the slice does not port exactly rolls the admitted transaction back: no row, no radio effect, no checkpoint advance, and a `conditional-due-deferred` trace event with the reason. Where Node would have written `SKIPPED`, `NOT_MET` or `UNKNOWN`, the Go slice writes nothing; that divergence is intended for this slice and leaves the occurrence to a later tick.

| Class | Reason |
| --- | --- |
| Policy valve set other than the scheduled valve, or changed under the writer | Review scope |
| Policy or schedule timezone other than `UTC` | Calendar and local-day conversion not ported |
| Condition other than `DENDRO` with `response_mode: fixed` | Soil evaluation and proportional duration not ported |
| Another enabled weekly schedule on the same valve | `nextDueForValve` across schedules not ported |
| Any expectation, command-bearing occurrence or opaque queue entry already on the valve | `findConflict`, `getDailyAccountingTx` and `hasBlockingObservation` read exactly these rows, so the empty case is exact; the general effect and accounting rules are not ported |
| Existing `PENDING` or `CLAIMED` row | Only written by a crashed separate transaction; not ported |
| Every Node refusal branch (missed start, not due, plan update pending, skip-today, pause, incident, condition not met or unknown, qualification unavailable, bounds failure, expiry passed, daily limit) | Deferred instead of skipped |
| Clock behind `last_decided_due_at` or a dendrometer sample, or a malformed bound | Node defers or errors without a write |

The Node-shaped JSON (decision evidence, effect snapshot, readiness) is rebuilt field by field in Node key order from the golden run. The comparator does not compare those bytes. The persisted readiness write uses the same guarded update as `push.js:330`.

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

B's acceptance is read inside each backend at the 202 header boundary, on a detached SQLite connection, with the landed `audit-visibility.sql`. Go reuses `eventTraceBeforeValveReply` (now also keyed for `manual-b`); Node's preload wraps `res.writeHead` the same way. The driver binds the read to B's acceptance journal row (`acceptedSeq <= journal_seq` at the read) and records a comparable `b-header-visibility` checkpoint, which ordered evidence requires. A 202 sent before the commit fails it, even when the commit lands before the client records the reply.

Writer-entry evidence comes from one ordered runtime stream per process. Node's preload records `enqueue-returned` while the worker still holds the writer; Go emits `conditional-due-sent` after the acceptance transaction and before unlock. The replay scenario requires that event before manual A's `writer-enter` in the same file.

### Scenarios and candidate mode

`runScenario` runs the same steps against either backend and builds a fresh fixture for each run, so the comparison drops `due_at` and keeps the expiry offset; `cutEvidence` pins every occurrence row to its run's fixture due time.

| Scenario | Cut | Required result |
| --- | --- | --- |
| `replay` | After the reservation commits, before the attempt | The seven ordered steps above |
| `precommit` | Inside the reservation transaction, before commit | A detached reader sees no occurrence or expectation before and after the cut; the next process reserves and sends once |
| `lost-reply` | After the attempt commits, with A's reply held at the stand-in | The next process moves both rows to `UNKNOWN` and sends nothing more |
| `ambiguous-reply` | None before return: a 3 s RPC deadline expires while A's reply is held and the process lives; then a restart | Transport `UNKNOWN`; occurrence `ATTEMPTED` on Node and `UNKNOWN` on Go (the one named difference); no second enqueue after restart |
| `durable-timezone-drift` | None; the fixture stores a valid, never-attempted `RESERVED` owner, then moves policy and schedule to Europe/Zurich | Go defers it (`timezone_not_ported`) with no write, enqueue or checkpoint advance. The Node outcome is recorded, not compared |

Every cut scenario requires one durable owner and exactly one A enqueue across both processes. `--candidate EVENTTRACE_BINARY --stock-red RECEIPT` runs all five scenarios on both backends. It exits 2 unless the stock red verifies from its own artifacts: both raw traces match the SHA-256 values in the receipt and reproduce its recorded first difference (index 0, `due-owner-missing-after-boot-window`) from their projections; the missing-worker trace holds the manual A 202 after exactly one A enqueue of the two-minute open; and the binary on disk keeps the recorded digest with `vcs.revision=c34d2c9c`, `vcs.modified=false` and no eventtrace tag. The candidate binary must carry the eventtrace tag, `vcs.revision` equal to the driver's head and `vcs.modified=false`. Exit 0 means every scenario matched the oracle; exit 1 records the first difference per scenario.



## Missing-worker red recipe

The base has no due timer and no Go code that writes a `RESERVED` or `ATTEMPTED` occurrence; the static tests in `conditional-due.test.js` read both facts from the source. The runtime red is pinned to these steps:

1. Build from a clean detached checkout of `c34d2c9cd0cb5d82eda2e356e71ec6275fdd807a`, not from the rebind head, so `vcs.revision` names the base. The two `edge/go` trees are identical, which the driver checks. From `edge/go`: `GOMAXPROCS=2 CGO_ENABLED=0 GOPROXY=off GOSUMDB=off go build -p=2 -trimpath -o /absolute/path/osi-edge ./cmd/osi-edge`.
2. The driver requires `go version -m` to show `vcs.revision=c34d2c9c…` and `vcs.modified=false` and no `eventtrace` tag. The production build is the negative control.
3. It writes `edge` to `OSI_EDGE_DATA_ROOT/etc/osi-backend` with an empty `OSI_EDGE_PROC_ROOT`. Those are the two inputs `backend_selection.go:21–65` reads. It records both.
4. From a clean checkout of the source head: `node edge/harness/event-trace/conditional-due.js NEW_OUTPUT_DIR --missing-go /absolute/path/osi-edge`. The receipt records `missingWorkerBinary` and `missingWorkerControl`, which candidate mode requires.

Expected red: exit 1, with `receipt.missingWorker.index` 0 and the first Go event `due-owner-missing-after-boot-window`. The Go process serves `/api/system/features` within 30 s, stays selected through a further 30 s window with no occurrence row and an empty A queue, then accepts a manual A open with 202 and one enqueue.

The driver pins the base `edge/go` tree and writer blob at `c34d2c9c`. Every later Go change must be an added eventtrace-only file, or a modification of a listed eventtrace-only file (`event_trace.go`, base blob `dc3ad876`) that stays tagged at both ends. The static Go tests read only files a stock build compiles, so they hold before and after the worker lands.

The stock red must be recorded before candidate green is accepted. Candidate recipe: from a clean checkout of the source commit, `GOMAXPROCS=2 CGO_ENABLED=0 GOPROXY=off GOSUMDB=off go build -tags eventtrace -p=2 -trimpath -o /absolute/path/osi-edge-candidate ./cmd/osi-edge`, then `node edge/harness/event-trace/conditional-due.js NEW_OUTPUT_DIR --candidate /absolute/path/osi-edge-candidate --stock-red STOCK_OUTPUT_DIR/receipt.json`.

Exit 2 means incomplete evidence, never red. Causes include oracle drift beyond the named file, a dirty tracked tree, a wrong revision or build tag, a readiness timeout, a Go `edge idle` log line, or any oracle step failing.

## Commands and test lane

Run the light checks with `node --test edge/harness/event-trace/{compare,conditional-due}.test.js`.

### Observed evidence (off-slot)

| Check | Result |
| --- | --- |
| Lightweight tests: comparator, ordered and cut evidence, B header visibility, the named ambiguous-reply difference, stock-red artifact custody (label-only, changed trace, unreproduced difference, extra enqueue, refused control, wrong frame, changed binary, tagged or foreign build), the drift fixture validated by the pinned Node `validateEffectSnapshot`, and static source controls | 53 pass |
| Stock guard on scratch commit objects (no refs): an untagged file change, and `event_trace.go` stripped of its tag | Both refused |
| Golden run of the pinned `worker.js` on a scratch seed (synthetic provider, stub transport, cut before enqueue) | Seven-write order, 31-minute expiry and resume sequence recorded |
| Every SQL literal in the Go file prepared against the shipped seed; Go statements replayed in Go order | 43 prepare; sequence matches the golden journal; both new `UNKNOWN` statements hit exactly one row |
| `gofmt -e` on both tagged Go files | Parses |

### Native gates (pending, not run)

Go compile, test and vet; the stock red from the clean untagged `c34d2c9c` binary; the eventtrace candidate build; all five scenarios on both backends, including the ambiguous-reply deadline path and the drift fixture; any Node-RED capture, including the new pre-header and `captureEffectSnapshotTx` preload hooks.

The pinned Linux x86-64 Node 20.18.3 oracle uses the accepted lockfile and SQLite 3.44.2 addon; Node 22 runs the driver. Budget one later contained normal slot of up to 240 s wall time, two CPUs and an offline Go module cache. That covers two Node boots of about 25 s each, one 30 s Go window and the clean base build. Candidate mode runs five scenarios on two backends, each with one or two boots; budget a second slot of about 25 minutes after the stock red, plus the eventtrace build. The numbers are estimates. The 0.9 and release gates take priority.

## Ownership and review

The manual actuator owner holds the writer and manual routes. The Go lead approves any edit to timers, transport or the shared writer. This branch owns the fixture, preload, trace and, after plan approval, one due-only Go file. The pending-command actuator author owns the cloud dispatch entry and must justify every physical send seam.

The review held production registration and promotion. Promotion needs the stock red, candidate green on all three scenarios at the exact source head, independent risk signoff on the slice, and a separate plan for production qualification before any untagged registration.
