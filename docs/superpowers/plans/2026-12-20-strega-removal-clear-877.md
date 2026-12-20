# STREGA removal and clear recovery for 0.9.1

Status: active, approved plan (revision 3); work in progress until the
pull request that completes it lands. Code base:
`be9bf94cee23500cfcd57cede523ae077831bb2b`. Branch:
`fix/0.9.1-strega-removal-877`. Risk class (actuator commands), so
`docs/engineering-playbook.md` §2 applies.

[Issue #877](https://github.com/Open-Smart-Irrigation/osi-os/issues/877) and
the [owner's decision](https://github.com/Open-Smart-Irrigation/osi-os/issues/877#issuecomment-7883055181)
set the scope. Keep 0.9 and its release warning unchanged.

## Complete removal

Preserve a pending removal on duplicate unclaim. In 0.9 a duplicate could cancel the only scheduled clear.

1. In osi-irrigation-policy/lifecycle.js (377–391, 548–576), pass removal intent
   to prepareValveClearTx only for device_unclaim and only for the target STREGA
   valve. Cover local device deletion and cloud unclaim through that path. Other
   valves affected by the same policy keep their existing clear behaviour.
   Zone unassignment, zone deletion, schedule edits and policy retirement add
   no deactivate command.
2. In osi-valve-control/push.js (46–68, 240–259), prepend buildStatusPush('2')
   to the removal revision. Use the existing SCHEDULER_STATUS encoding on
   fPort 21 (ASCII 2, hex 32). Sending it first gives it a chance to arrive
   even if the later clears fail. Keep the seven Gen1 weekday clears or the
   single Gen2 daymask clear. Leave the shared clearPlanPushes builder alone.
   When no schedule rows exist, queue just the
   deactivate command. A valve may still hold a program. Preserve the check
   against clearing a newer live schedule.
3. Store the status row with the same revision marker and ordered required IDs
   in the removal transaction. Recover the intended frames from those rows.
   Never infer removal from an empty zone or add a status row to a legacy
   revision during recovery. Check readiness and acknowledgement handling
   for the status row and the plan rows separately. Keep the existing owner,
   observation and cancellation protections. The owner confirmed that the valve
   closes at the end of the window. Add no immediate CLOSE or running-window
   logic. Verify that a subsequent explicit schedule setup can activate the
   scheduler after reclaim.

## Retry and reporting

- In sendPreparedLifecycleClearLocked, check client availability before
  recording attempts, including when a protected queue skips the flush.
  Cover the lazy client and the cloud transport stub. Missing configuration
  before any RPC leaves the rows pending. A failed flush sends zero frames.
- Use dispatch.js transport evidence. Only an unattempted row or a proven
  pre-acceptance failure qualifies for automatic recovery. Keep ambiguous
  failures including RPC 14 as UNKNOWN. UNKNOWN alone never triggers a
  retry. An empty sendable set with unresolved
  rows must report uncertainty to resend callers. Never turn it into success.
- Reuse emitPendingClears and retryLifecycleClear (push.js 768–792, 1255–1312)
  with their existing delay and per-valve writer lock. On proven rejection
  before acceptance, keep the whole-revision rebuild. Derive the original
  frame set from the required rows, including deactivate first on removal
  and deactivate alone for a removal with no schedules. Preserve older
  revisions without a status frame. Recheck authority, binding and revision.
  Reclaim or supersession stops stale work.
- Known 0.9.1 limit. Preserve the existing rebuild trigger exactly. Any
  proven pre-acceptance failure triggers a full rebuild after backoff,
  even alongside UNKNOWN, in-flight or accepted frames. Repeating these
  idempotent clears and deactivations can cost extra airtime. Report any
  concrete harm with a failing test before adding machinery.
- Replace results.length on every lifecycle send exit, including early exits,
  with the number of newly accepted enqueues for this call. Propagate that
  count to clearing_downlinks_sent (lifecycle.js 1239–1258), including the
  deactivate frame. Keep attempts in diagnostics. Preserve may_still_hold_plan
  until device evidence supports confirmation. Check both API responses and
  operator wording for false claims of delivery.

## Duplicate responses and limits

- If the stored removal is pending, a duplicate or same-version replay
  reports clearing_scheduled, may_still_hold_plan true and zero new enqueues.
  It neither dispatches the original frames nor repeats cancellation.
- Normally the clear sender flushes the queue, removing a queued open.
  If the first cancellation fails and the clear flush fails or is skipped
  due to a conflict, pending observation or uncertain delivery, an earlier
  open can remain queued. A duplicate removal cannot cancel it.
- Gen1 status acknowledgements remain unverified. Gen2 readiness can remain
  pending when status is the only or last acknowledgement. This alone causes
  no retry. Queue acceptance does not confirm the valve is clear.

## Proof before landing

Start with failing tests on the 0.9.1 base. Use the offline #877 reproduction
with a temporary database, controlled time and a recording transport. Keep
these regression tests in both maintained profiles.

- Drive local delete and cloud unclaim for both generations. Assert exact
  ordering, bytes, target and accepted totals of eight and two on full
  success. Exercise no local schedule, duplicate requests, a second affected
  valve, zone-only changes and non-STREGA devices. Check for zero extra
  status frames and no direct actuation commands.
- Exercise idle, active-owner and pending-observation paths. Missing client
  and failed flush give zero accepted. Restore service and advance the tick.
  Prove recovery after restart and no repeat tick after acceptance.
  Check trusted rejection controls and RPC 14 after successful flush.
- Mix accepted, rejected and UNKNOWN rows. Check exact partial counts,
  whole-revision retry on any proven rejection, uncertainty on same-revision resend, late ACK,
  restart, repeated tick and reclaim before retry. Prove no stale send.
  Check older revisions without a status row and status-only recovery.
- Run lifecycle, dispatch, acknowledgement, device route and scheduler
  suites, profile parity, sync verification and both release smokes. Run
  scripts/test-valve-v081-equivalence.js and account for the intentional
  removal change without weakening unrelated assertions. The offline
  transport proves enqueue behaviour only.

## Review and landing

The maintainer reviewed and approved this plan with the whole-revision
retry (revision 3, 20 December 2026). Run the three-provider council on the
exact code head, independent verification, hosted CI and both release smokes.
Require the owner's sign-off on that head before merge. Keep Go parity
separate until the edge fix lands.
