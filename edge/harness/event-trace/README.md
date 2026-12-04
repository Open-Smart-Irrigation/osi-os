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

Pass case names after the evidence directory to split the job while preserving the same entry point. Select `scheduler-tie`, `scheduler-tie-open-first` and `scheduler-tie-clock-first` to observe the native race and force both delivery orders at 06:00. The overlap and recovery cases are `timer-cancel`, `ack-history`, `restart-open-young`, `restart-open-old`, `audit-hold`, `pre-reservation` and `post-ack-cancel`. The two-valve cases are `two-valves-cancel-first`, `two-valves-open-first`, `two-valves-close-cancel-first`, `two-valves-close-open-first`, `two-valves-once-cancel` and `two-valves-blocking-control`. Each invocation runs the snapshot abort control. A history case also runs the causal audit hold. The driver alternates backend order and runs each case three times per side, one side at a time. Budget about 7 minutes for the matrix, including over 2 minutes of native timer waits in `timer-cancel`. Allow additional time for admission and the first Go build.

## Evidence

Read `paired/receipt.json` for per-run diagnostics, every paired comparison and self-repeat, raw event addresses, applied exemptions and the mutated trace controls. An event address is a zero-based index in its trace file. A SQL event also has a journal sequence and the timestamp read by the product's SQLite connection. `node compare.js EXPECTED.json ACTUAL.json` reports all mismatches and exemptions for two saved traces from the same case.

The driver compares HTTP status, selected headers and body, radio requests and frames, local MQTT bytes and selected committed SQLite changes. Each backend generation also writes `runtime.jsonl` with its timer, ingress, writer and callback observations. SQL journal order is exact. SQL placement beside an HTTP reply is a drain-time observation. The detached pre-reply read establishes committed visibility, and the separate audit hold tests when the reply can leave. The scheduler outcome judgement is recorded alongside the primary event comparison. The receipt keeps G2 open.

The older `drive.js` H2 checkpoint remains available for historical acceptance-retry evidence. Its serial comparison uses the old clock normalization. The successor verifier uses `paired.js` and the rules in [the design](DESIGN.md).
