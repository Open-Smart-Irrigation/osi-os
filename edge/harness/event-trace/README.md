# Paired valve event trace

`verify.sh` builds the host harness from the checkout's committed HEAD and runs the same valve histories on the pinned Node-RED oracle and Go. It creates a detached source worktree under a new evidence directory. The source worktree starts without dependencies. Keep the evidence directory and worktree together so another reviewer can inspect the exact sources, setup log and raw traces.

## Offline verification

Use a Linux x86_64 host with a Node 22 or newer driver, the repository's Go toolchain, a C compiler and the `sqlite3` CLI. Supply these inputs.

| Input | Contents |
| --- | --- |
| `OSI_TRACE_NPM_CACHE` | A directory with `_cacache` populated from `scripts/fixtures/release-smoke/package-lock.json`. Package archives must match the lockfile's integrity fields. |
| `OSI_TRACE_SQLITE_PREBUILD` | SQLite3 5.1.7 N-API v6 Linux x64 prebuild archive. The script extracts and hashes only `build/Release/node_sqlite3.node`, then checks SQLite 3.44.2 under Node 20.18.3. |
| `OSI_TRACE_ORACLE_NODE` | Absolute path to the Node 20.18.3 executable. |
| `GOMODCACHE` | Prepopulated Go modules for `edge/go/go.mod` and `go.sum`. |

With access to the public dependency sources, prepare the npm cache once in a separate directory using the locked release-smoke manifest and Node 20.18.3. A normal `npm ci --cache "$OSI_TRACE_NPM_CACHE" --prefix scripts/fixtures/release-smoke` also downloads the pinned SQLite prebuild into that cache's `_prebuilds` directory. Use that archive as the explicit native input. Run `go mod download` from `edge/go` to populate a new Go cache before going offline.

From the receiving filesystem, run the verifier through contained, background admission. The command below uses a Linux user and network namespace with only loopback up. Set `CHECKOUT` to the committed source checkout, `EVIDENCE` to a new absolute path under `/home`, and export the four input variables above.

```sh
"$HEAVY" wait --contain --priority background --need-gib 4 --timeout 600 -- \
  timeout --signal=TERM --kill-after=15s 1200s \
  unshare --user --map-root-user --net bash -euc 'ip link set lo up; exec bash "$@"' trace \
  "$CHECKOUT/edge/harness/event-trace/verify.sh" "$EVIDENCE"
```

The setup copies the npm cache into the evidence directory and runs `npm ci --offline --ignore-scripts` with empty npm config files. It verifies the native addon before loading it. Go runs with its proxy and checksum server disabled, then checks the local modules against their cached records and repository sums. `inputs.txt` identifies the inputs, toolchains and built binaries by version or SHA-256. Missing inputs, incomplete runs or failed harness controls return 2. Completed comparisons return 1 if any product effects differ, or 0 if they agree.

Pass case names after the evidence directory to split the job while preserving the same entry point. Select `scheduler-tie`, `scheduler-tie-open-first` and `scheduler-tie-clock-first` to observe the native race and force both delivery orders at 06:00. The overlap and recovery cases are `timer-cancel`, `ack-history`, `restart-open-young`, `restart-open-old`, `audit-hold`, `pre-reservation` and `post-ack-cancel`. The grace cases are `once-grace-expired-in-writer` `once-grace-still-inside` and `once-grace-after-previous-intent`. The route cases are `daily-save-writer` and `daily-policy-pause-writer`. The uplink probe is `uplink-behind-held-a`. The other two-valve cases are `two-valves-cancel-first`, `two-valves-open-first`, `two-valves-close-cancel-first`, `two-valves-close-open-first`, `two-valves-once-cancel` and `two-valves-blocking-control`. Each invocation runs the snapshot abort control. A history case also runs the causal audit hold. The driver alternates backend order and runs each case three times per side, one side at a time. Budget 10 to 15 minutes for the expanded matrix and a cold build, plus admission time. The native waits in `timer-cancel` account for over two minutes.

## Ruling verdict and regression controls

The verifier's exit code is the strict trace result. Run the in-tree checker on the same receipt after the run. This checks the actuation and scheduler rulings separately, so a known strict difference cannot decide whether a regression control worked.

```sh
node "$CHECKOUT/edge/harness/event-trace/verdict.js" "$EVIDENCE/paired/receipt.json" full "$HARNESS_HEAD"
```

The checker returns 0 when the named proof passes, 1 for a failed assertion and 2 for incomplete evidence. Its full profile checks all cases, both forced timer orders, the raw audit difference, mutation controls, and each command admission, receipt and latency test. It retains the strict exit and leaves G2 open.

For `once-grace-expired-in-writer`, `expired-once-pending-vs-close-202-observation` permits the adjacent PENDING insert and CLOSE 202 to swap in Go self-comparisons of the same unlinked fixture. The runtime must place the same CLOSE send before ONCE obtains the writer, and the detached read must return the accepted CLOSE owner and queue receipt. Require matching SKIPPED intent and schedule rows, exactly one durable missed record, and zero OPEN frames. Both raw positions remain in the receipt. A late OPEN, changed terminal schedule or substituted CLOSE owner or receipt must fail at the mutated event.

Use the same contained offline command and a new evidence directory for each control.

- Set `OSI_TRACE_CANDIDATE_REF=79e1aefc1a00324de93bdd88ee78734fcf1f1f54` and select `once-grace-expired-in-writer once-grace-still-inside once-grace-after-previous-intent daily-save-writer daily-policy-pause-writer`. This rebuilds the exact parent Go code with the current harness. The `parent-c` profile requires the late OPEN and both early schedule writes, as well as the just-inside positive. The manifest and Go build metadata identify the candidate separately from the harness.
- Set `OSI_TRACE_CONTROL=shared-writer` and select the five `two-valves-*` progress cases, excluding the separate B-radio hold. The verifier changes one key assignment in a disposable candidate checkout and records the patch. The `global-control` profile requires the two targeted Go failures for each case while Node-RED still progresses. Both modes include the snapshot rollback probe.

## STREGA QoS 1 replay

Select `uplink-commit-failure uplink-commit-exhaustion uplink-crash-before-puback uplink-behind-held-a` for the focused ingest proof. Use the three runs per side in `paired/receipt.json`, their raw traces and the per-generation logs. The expected Node-RED acknowledgements after a failed write appear as a product difference in the strict comparison. Judge the failure and replay assertions separately from the strict exit and self-repeat gate.

- `uplink-commit-failure` installs a deferred foreign-key violation for A's history insert. Require an actual failed COMMIT, detached readback of unchanged A state and zero A history, and B CLOSED with its own one-row history while the fault is active. Record the first connection's PUBACKs and the resumed session. Go should withhold the failed packet and its suffix, then acknowledge both in order after broker replay. The oracle can acknowledge the failed report and consequently have zero history on A after reconnect.
- `uplink-commit-exhaustion` keeps the fault active for the original report key. Require three independent failed writes on Go, zero early PUBACKs, one error-level dead-letter event and one increment of the health count. Acknowledge A and B in receive order after the third failure. Send a fresh report for A while the fault remains armed and require that only this new report appears in A's history. The oracle observes its original failed write and PUBACK once.
- `uplink-crash-before-puback` cuts the process after B commits while A's radio RPC is still held. Require B's original row ID, key, timestamp and CLOSED state after broker replay, with one B history row. Record the first and second connection separately and keep A's radio receipt. The original held-A case independently checks A's accepted durable queue receipt and measures B against the 1,000 ms bound. Use that case with the sealed ingest parent and shared-writer control for red comparisons.
- Select `uplink-commit-failure` with `OSI_TRACE_CONTROL=ack-on-report-error` in a new evidence directory. The mutant restores PUBACK on a failed report. The Go assertion for the first connection's acknowledgement policy must fail and the raw first connection must show a PUBACK for A's failed packet. A crash, timeout, missing COMMIT fault or missing trace is incomplete evidence.

The broker fixture records the original Aedes flag and sets MQTT's DUP bit when forwarding an outstanding packet again. Go uses the packet ID and DUP bit to keep its retry count on the same logical delivery across reconnects. The first two failures request broker redelivery after 250 ms. The third failure emits the dead-letter error and its cumulative count before PUBACK. The test-only settle hook samples that count independently of the error log. See the production queue and transaction boundaries in [Valve writer and SQLite boundaries](../../go/VALVE-WRITER.md).

The packaged ChirpStack v4.12.1 MQTT integration publishes JSON at QoS 1. Its data-uplink path includes a UUID assigned to the deduplicated uplink set. Broker retransmission sends that publication again. Go uses the existing `strega` `uplink_key` with the device EUI, derived from `deduplicationId` or the existing frame identity, if available. The SQLite uniqueness check protects history and reported state through replay. If both identities are absent, the history key stays NULL. The gateway still records the report and a replay after commit can add a row. QoS 0 has no broker replay guarantee. [Package configuration](../../../feeds/chirpstack-openwrt-feed/chirpstack/chirpstack/files/chirpstack.init) [ChirpStack UUID assignment](https://github.com/chirpstack/chirpstack/blob/v4.12.1/chirpstack/src/uplink/mod.rs#L199-L212) [Uplink event construction](https://github.com/chirpstack/chirpstack/blob/v4.12.1/chirpstack/src/uplink/data.rs#L846-L874)

## Evidence

Read `paired/receipt.json` for per-run diagnostics, every paired comparison and self-repeat, raw event addresses, applied exemptions and the mutated trace controls. An event address is a zero-based index in its trace file. A SQL event also has a journal sequence and the timestamp read by the product's SQLite connection. `node compare.js EXPECTED.json ACTUAL.json` reports all mismatches and exemptions for two saved traces from the same case.

The driver compares HTTP status, selected headers and body, radio requests and frames, local MQTT bytes and selected committed SQLite changes. Each backend generation also writes `runtime.jsonl` with its timer, ingress, writer and callback observations. SQL journal order is exact. SQL placement beside an HTTP reply is a drain-time observation. The detached pre-reply read establishes committed visibility, and the separate audit hold tests when the reply can leave. The scheduler outcome judgement is recorded alongside the primary event comparison. The receipt keeps G2 open.

The older `drive.js` H2 checkpoint remains available for historical acceptance-retry evidence. Its serial comparison uses the old clock normalization. The successor verifier uses `paired.js` and the rules in [the design](DESIGN.md).
