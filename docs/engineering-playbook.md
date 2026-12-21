# OSI Engineering Playbook

How to work on OSI OS and OSI Server without breaking farms. Written by the outgoing
senior engineer for whoever comes next — human or agent. AGENTS.md tells you *what*
the system is; this document tells you *how to think* while changing it.

Everything here was paid for. Each rule traces to a real incident or a bug caught in
review. When a rule seems pedantic, assume it once cost a day of debugging or a night
of Ugandan sensor data.

---

## 1. Prime directives

1. **Live farms outrank everything.** A wrong chart annoys someone; a wiped
   `farming.db` destroys months of irreplaceable field data. Every decision inherits
   this asymmetry. Never reseed a provisioned Pi. Fail closed: when a guard cannot
   prove an operation is safe, the operation must not run.
2. **Evidence before assertions.** "It works" means: you ran the command, you read
   the output, and the output is in your report. A test you didn't run is a test that
   fails. A pipeline exit code can lie (`git push | tail -1` returns tail's status —
   a push once "succeeded" this way while GitHub was unreachable).
3. **Missing data must look missing.** Never substitute a plausible default for an
   absent measurement. We shipped `-42 kPa` and `rootVwcPct ?? 24` fallbacks; both
   looked like real agronomy and misled operators. Propagate `null` end to end and
   render an explicit unavailable state. Corollary: a rain day with zero *samples* is
   "no data", not "0.0 mm dry" — the ingest writes real zeros when it is dry.
4. **One source of truth per fact.** Two definitions of the same schema, depth, or
   contract WILL drift (deploy.sh vs runtime DDL did; selector vs save-path did).
   When you find duplication, either unify it or add a verifier that fails on
   divergence — never leave silent duplicates.

## 2. The working loop

Every change gets reality verification, proof of every behaviour change, review
by a non-author, and evidence in the PR. Do not skip review because a change
"looks small": the smallest diffs of 2026-07 (a one-line cap check, a URL guard)
were the ones reviews caught real bugs in. How much ceremony comes before the code
depends on the risk class.

**Risk classes** are changes whose diff or intent touches: schema or migrations
(ordered migrations, seed or bundled DBs, `lib/osi-migrate`, the `sync-init-fn` boot
node, osi-server Flyway); a non-trivial `flows.json` change; the sync contract (outbox/inbox/cursor, contract schemas,
pending commands, paired edge/cloud payloads); `deploy.sh`, deploy or repair
scripts, bootstrap or gateway identity; auth, tokens, redirects or secrets; actuator
commands; or anything that writes, prunes or deletes field history, on the edge
(`farming.db`, `device_data`) or in the cloud (retention jobs, `sensor_data`).
When unsure, it is a risk class.

```
Standard:   VERIFY REALITY → EXECUTE (TDD, smallest change) → NON-AUTHOR REVIEW
                  of the diff → SHIP (PR + evidence, gates re-run by CI) → RECORD
Risk class: VERIFY REALITY → PLAN (written) → ADVERSARIAL REVIEW → EXECUTE (TDD, exact)
                  → INDEPENDENT VERIFICATION → SHIP (PR + evidence) → RECORD
```

The standard loop's review is a cross-model reviewer looped until it approves the
current head (on the maintainer workstation: the user-level `sol-loop` skill). Risk
classes are reviewed by three models from different providers (`council`, capped at
five rounds), and they merge only after council approval and sign-off by an
independent lead architect, both given on the same current head: a new commit voids
both. A lead architect is independent when their thread did not write, plan, or review
the change in any capacity; when no lead is independent, the owner decides. Severity is impact times reachability, not frequency: retries, offline
recovery, restarts and interrupted migrations are ordinary paths on a gateway, so a
data-loss bug on one of them is a blocker, never a nit. The stages below describe the
full risk-class loop; the standard loop uses the ones it names.

**Verify reality first.** Issues and docs go stale; code moves under you. Before
planning, prove the problem still exists on the current base: reproduce the failure,
grep for the claimed code, run the failing command. Recent examples: two issues were
already fixed on main (closed with evidence instead of re-fixed); an "add four
weather charts" issue was three-quarters shipped — the real gap was rain plus a
subtle aggregation bug nobody had reported.

**Plan in writing, with zero placeholders.** A plan an unfamiliar engineer cannot
execute verbatim is not a plan. Exact file paths, complete code in every step, exact
commands with expected output, and the commit sequence. "Add appropriate error
handling" is a planning failure. Commit the plan to `docs/superpowers/plans/` with
the work. While the work is active, the plan is its reviewable design record. When
the work is complete, the plan moves to the maintainers' archive under the
retention rules in `docs/superpowers/README.md`, and the definition of done (§8)
checks that move. Run output and receipts belong in the PR body. Do not commit them
as results or evidence JSON next to the plan.

**Adversarial review before execution.** A second mind (a fresh agent or colleague,
never the author) reads the plan with the mandate *hunt for flaws*, verifying every
claim against the code. This stage has caught: an open-redirect bypass class the
author's tests masked, a plan that would have re-broken the panel-overlap bug it was
fixing, a classification that told a live farm to "assign a device" it already had,
and a heartbeat tee that would have collided with a parallel workstream. Review
output is a list of REQUIRED changes (apply all, then re-check) and OPTIONAL ones
(apply the cheap ones). "Looks good" is not a review.

**Execute exactly; stop on divergence.** The executor follows the amended plan
step-by-step, TDD order: write the failing test, *watch it fail for the stated
reason*, implement, watch it pass. If actual output differs from the plan's
Expected, STOP and report — do not improvise a different fix mid-execution. (Trivial
line-number drift is fine; find code by content.)

**Prove every behaviour change, and keep only the tests that earn a place.** That
failing test proves the change. Keeping it as a permanent test is a separate
decision. A throwaway test or script that fails before the fix for the stated
reason and passes after it is valid proof. Keep it as a regression test only when
it guards a realistic failure that the existing checks miss. Always keep behaviour
tests for a risk class and tests of fail-closed guards. Before deleting a
throwaway test or script, include its full contents and the command to run it
in the PR, or give a self-contained command. Record the setup, input and output
for both revisions so a reviewer can reproduce the proof after cleanup.
If no test meets the retention rules, record `Tests kept: none`.

**Independent verification, never by the author.** Before any PR: a verifier who did
not write the code re-runs every gate fresh, diffs the branch hunk-by-hunk against
the plan, and adversarially probes the semantics (not just "tests pass" — "what
input breaks this?"). The dot-segment `/.//evil.example` redirect survived the
author, the executor, and the tests; only the independent probe found it. GREEN from
this stage is the ship criterion; RED means fix and re-verify the fix.

**Ship with the evidence in the PR body.** Root cause, the fix, the deliberate
tradeoffs, the verification outputs, the reproducible proof, and which tests were
kept. A reviewer six months from now must be able to audit why without archaeology.

**Record.** Durable repo facts → AGENTS.md. Operational/cross-session context →
memory. Incidents → `docs/operations/`. If you learned it the hard way, write it
down where the next person will trip.

## 3. Thinking tools (use these before writing code)

- **Find the invariant, then enforce it.** The best fixes replace point-patches with
  a structural guarantee. "The probe selector must offer exactly what the save path
  accepts" turned three symptoms into one loop rebuilt around the shared resolver.
  If you can state the invariant in one sentence, you can usually test it in one.
- **Blast radius before edit.** Before touching a shared surface (`flows.json`
  heartbeat cluster, the frozen boot-DDL node, a record constructor, a pinned CSS
  grid), enumerate who else reads/writes it: `grep` the repo, check open plans and
  branches, check parallel workstreams. Prefer additive, self-contained designs
  (own inject + own node) over teeing into someone else's node — two plans then land
  in either order with at most adjacency conflicts.
- **Boundaries are exact complements.** When a read path says `expiresAt.isAfter(now)`,
  the eviction path must say `!expiresAt.isAfter(now)` — not `isBefore`. Off-by-one
  at boundaries is where cache and retention bugs live. Also hour-align time cutoffs:
  a mid-hour prune boundary silently degraded a re-aggregated rollup.
- **Validate with the parser that will consume the value.** String prefix checks on
  URLs are bypassable (WHATWG strips tab/LF/CR; dot-segments re-serialize to `//`).
  Parse with `new URL`, check the origin, then **re-check the serialized output** —
  and write bypass tests that assert on the *raw returned string*, because
  re-parsing in the test hides exactly the bug class you are hunting.
- **Concurrency: reason about the interleaving, not the happy path.** A cap checked
  before a `put` lets N concurrent misses all pass; enforce after the write. On
  ConcurrentHashMap, `entrySet().removeIf` is value-conditional and safe; `size()`
  is an estimate — design so slack is harmless.
- **When two subsystems disagree, find which one production trusts.** The upgrade
  test broke because it tested against `main`'s seed while production Pis upgrade
  from a *historical* schema — pin the baseline production actually has, not the
  moving target.

## 4. Avoiding issues in the first place

- **Schema changes:** ordered migrations only (`database/migrations/ordered/`,
  runner in `lib/osi-migrate`, risk class header). The boot-DDL node is FROZEN.
  Seed, bundled DBs, and runtime must stay in fingerprint parity — the verifiers
  exist because they have each caught a real drift.
- **Both Pi profiles, byte-identical.** Any payload edit under bcm2712 `files/`
  must be mirrored to bcm2709; `verify-profile-parity.js` enforces it.
- **`flows.json` is edited by script, never by hand.** One-shot Node editor in the
  scratchpad: parse → mutate → `JSON.stringify(flows, null, 2) + '\n'` → verify the
  no-op roundtrip is byte-identical first. Function nodes: bind guarded modules via
  `libs` + `global.get` locals, always `.close(` the DB handle (linted), wrap every
  sysfs/IO read in its own try/catch → null. A sampler must never crash the flow.
- **Guard tests pin contracts.** When a design decision matters (a node's wiring, a
  mobile grid, an auth block), write a static guard test that fails when someone
  changes it casually. When you *intend* the change, update the pin in the same
  commit with a message saying why.
- **One version per golden fixture, kept small.** When the expected output changes
  on purpose, update the fixture in place in the same commit and say why. Git keeps
  the old version. Do not add a write-once second fixture beside it, or a copy per
  runtime version that holds the same bytes. Prefer a few small cases a reviewer can
  read. When a check needs large expected output, generate it at test time from an
  independent oracle such as the legacy code path, a second implementation or a
  reference formula.
  No results or evidence JSON from a run (a test, harness or agent session) is
  committed; maintained reference datasets, such as
  docs/devices/sdi12-protocol-audit, stay and are corrected in place.
  The 0.9 daily-scheduler extraction committed 6.5 MB of recorded oracle output,
  including two byte-identical pairs of 1.3 MB and 1.6 MB files, one per
  Node-RED version.
- **A guard proves only what it scans — its scope silently becomes the fix's scope.**
  A page-shell guard that globbed `src/pages` went green while the reported defect
  was still live in `src/components`, because the page rendered a *second* viewport
  shell inside itself. After a guard passes, confirm the defect is gone in the
  rendered artifact, not just in the files the glob happened to reach. State a
  guard's blind spot in a comment next to its predicate.
- **Guards belong in the canonical repo first.** Three token guards lived only in the
  mirror (osi-server) while the thing they guard is authored in osi-os; porting them
  back surfaced 18 defects the mirror had already fixed, including two pages
  referencing a token that does not exist. Enforcement weaker at the source than
  downstream means the source can author defects and vendor them outward.
- **Audit the shared primitive, not only its callers.** Every consumer can be
  individually correct while the thing they all compose is wrong: one hardcoded
  `bg-white` in a shared form field made every input in both GUIs unreadable in dark
  theme. Sibling-grepping (§6) finds copies of a bug; it does not find the one place
  that makes all the correct copies wrong.
- **Never assert success on text you didn't produce.** Check exit codes directly;
  in pipelines the last command wins. In fish, `$status`; in scripts, `set -eu` and
  explicit `ls-remote --exit-code`-style confirmation for remote effects.
- **A verification command that can pass without examining anything is worse than
  none** — it manufactures confidence and survives review. Two in one slice: a
  "no mutating handlers changed" proof used bare `git diff` with no rev-range, which
  post-commit inspects zero lines and always passes; and `grep -coE` was used for a
  match count, where `-c` overrides `-o` and silently counts *lines*. Both exited 0.
  Before trusting a check, make it fail on purpose: run it against a known-bad input
  and confirm it goes red. If it cannot be made to fail, it is not a check.
- **A contrast ratio must be same-theme, and measured against the surface the thing
  actually renders on.** Both halves have been got wrong here, in one ruling: a
  *light* token hex was measured against the *dark* card (giving a token's opposite
  a fabricated 5.34 and its correct answer a fabricated 1.02), and the element turned
  out to render on `--surface`, not `--card`, because nobody walked the parent chain.
  A cross-theme figure is not an inaccurate number, it is a meaningless one — and it
  reads as authoritative. Read the token's value for the theme you are measuring, and
  `grep` the ancestors for the background that is really behind the pixel.
- **Stacked PRs:** merge the base *without* deleting its branch (GitHub auto-CLOSES
  children on base-branch deletion and they cannot be reopened) → rebase the child
  `--onto origin/main <old-base-sha>` → retarget the child to `main` → push with
  `--force-with-lease` → merge child → then delete the base branch. Retarget
  before the push. Every `pull_request` workflow in `.github/workflows/` filters
  on the base branch, and none of those filters names a feature branch. A push
  while the child still targets the old base therefore starts none of them. A
  retarget after the push sends an `edited` event, and of those workflows only
  `doc-hygiene.yml` runs on `edited`. The retarget alone does not start the full
  required suite on that head. After the push, confirm the checks ran on the
  pushed head.
- **Isolation:** feature work in worktrees; never switch a checkout a human is
  actively using; never branch from a local main that carries someone's unpushed
  commits — branch from `origin/main`.
- **Copy the working precedent.** Auth blocks, prune jobs, monitor modals, test
  fixtures: this repo has a proven pattern for almost everything. Diff your new code
  against the precedent (`byte-identical auth section` is a review check, not a
  metaphor). Novelty in infrastructure code is a cost, not a virtue.

## 5. Security posture

- Auth boilerplate is copied verbatim from the newest shipped endpoint, then diffed
  to prove it. HMAC verify with `timingSafeEqual`, expiry checked.
- SQL: bound parameters only. User-influenced values (even a timezone offset) never
  reach a query string by interpolation — clamp, then bind.
- Redirect/URL inputs: same-origin proof via the URL constructor *plus* serialized
  re-check (§3). Assume every query param is hostile.
- Secrets never enter the repo, docs, or memory — AppKeys, sync tokens, production
  SSH, test-account passwords. Production (`osicloud.ch`) and customer-hosted
  instances need the user to name the host in the current turn; a working key
  or an earlier grant is not consent (AGENTS.md, "Host access gate").
- Prefer reading sysfs to spawning subprocesses in long-running flows; prefer
  read-only DB access in observability paths.

## 6. When you are stuck or debugging

1. **Reproduce before theorizing.** Run the failing thing; capture exact output.
2. **Read the actual code, not your memory of it.** Line numbers move; claims rot.
3. **Bisect with history:** `git log -S "string"` finds when a behavior appeared;
   `git show <ref>:<path>` compares generations without switching branches.
4. **Test hypotheses empirically and cheaply:** a temp SQLite DB from the seed, a
   ten-line Node script in the scratchpad, one `curl`. Minutes, not arguments.
5. **Root cause, then fix.** A signal that pattern-matches a known failure may have
   a different cause (the "duplicate column" errors were blamed on the boot DDL in
   writing — the real cause was a stale test baseline; the misattribution itself had
   to be fixed later).
6. **Fix the class, not the instance,** and grep for siblings — the `-42 kPa`
   fallback had a `?? 24` sibling one line up. File issues for what you don't fix.
7. **If your fix fights the harness or the conventions, you misread the system.**
   Stop and re-read AGENTS.md and the nearest working precedent.

## 7. Orchestrating agents (and being one)

- **Separate the roles.** The author never reviews or verifies its own work. In the
  risk-class loop, author, adversarial reviewer, and post-execution verifier are
  three different contexts; in the standard loop, author and reviewer are two. Authors are systematically blind to their own
  assumptions; every serious bug this quarter that reached review was caught by a
  non-author.
- **Capability-match the stage.** Design, review, and verification need the
  strongest available model; faithful execution of a zero-placeholder plan is
  exactly what a sonnet-class agent does well. A weaker executor with a stronger
  plan beats the reverse.
- **The plan is the contract** (risk-class loop). Executors get fresh context and only the plan — if
  they need conversation history to succeed, the plan is incomplete. The
  stop-on-divergence rule is what makes delegation safe.
- **Verify agent reports.** Trust structure, not claims: clean tree, expected commit
  list, gates re-run by the verifier. Agents (and engineers) sincerely report
  successes that didn't happen — the report is a hypothesis, the repo is the truth.
  This includes *reviewers*: recompute any measured value before shipping it. A
  review supplied a contrast ratio as 5.57:1 that measured 2.77:1 — the implementer
  refused the instruction and reported, which is the behaviour to reward.
- **Reviewers who see one artifact cannot see relations between artifacts.** Diff
  review is blind to page-A-disagrees-with-page-B by construction, so eleven task
  reviews and a whole-branch review all missed defects the maintainer found by
  looking at the running app. Any property that lives *between* artifacts —
  cross-page cohesion, cross-repo parity, whole-surface accessibility — needs a
  review whose unit is the whole surface, scheduled as work, not as a final glance.
- **A self-contradicting plan is normal at scale; make reporting cheaper than
  forcing.** Ten instructions in one 12-task plan turned out to be wrong (a type
  required elsewhere marked for deletion, a prescribed enum value that does not
  compile, a test asserting on ordering rather than content). Every time, the
  implementer that stopped and reported was right. Say so in the brief explicitly —
  "if an instruction does not fit the code, report rather than force it" — and treat
  a documented deviation as a success, not a defect.
- **Expect interruption.** Quota walls and network flaps killed agents mid-write
  this month. Design work to be resumable: plans on disk, commits early, state in
  the branch — then inspect leftovers before resuming (the half-executed worktree
  was completed inline by diffing it against its plan).

## 8. Definition of done

A change is done when every item below holds.

- The issue's claim was re-verified against reality.
- For a risk class, the plan and its review were committed while the work was
  active.
- For a risk class, the PR that completes the work moves the plan and its review
  to the maintainers' archive, unless another file still refers to them or another
  retention rule in `docs/superpowers/README.md` keeps them.
- Every behaviour change has proof that failed before the change and passed after
  it, recorded in the PR so a reviewer can reproduce it.
- Risk-class behaviour tests, tests of fail-closed guards and regression tests for realistic
  failures the existing checks miss are kept.
- Disposable repro is deleted.
- No results or evidence JSON from a run (a test, harness or agent session) is
  committed; maintained reference datasets, such as
  docs/devices/sdi12-protocol-audit, stay and are corrected in place.
- Every gate is green *as re-run independently of the author* by CI, the local CI
  harness, or a non-author verifier.
- **A user can actually reach the behaviour.** A fully-tested component that
  nothing mounts is zero delivered capability, and its suite is green precisely
  because nothing exercises it.
- Both profiles and seeds are in parity where applicable.
- The PR body carries root cause, tradeoffs, and evidence.
- Stale docs and memory touched by the change are corrected.
- Follow-ups you chose not to do are filed as issues.

Anything less is work in progress wearing a green checkmark.
