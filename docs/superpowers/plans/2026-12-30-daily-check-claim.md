# Daily check: save the watering before the command

Status: implemented for 0.9.1, on top of
[the clock correction](2026-12-23-daily-check-clock-correction-890.md). Risk
class (actuator commands), so `docs/engineering-playbook.md` §2 applies.

## Problem

`decide` returned the open command and the update of `last_triggered_at` as two
outputs. The command left at once. The update went through the shared database
connection with `synchronous=NORMAL`, so a power cut in the next seconds could
lose it. After the restart the same morning looked unwatered.

Two more gaps belong to the same rule, "once per schedule and date":

- "Already watered today" compared UTC dates. In a zone far from UTC, 06:00
  today and a watering of yesterday evening can share a UTC date.
- Dendrometer schedules had no check for a clock behind its own evidence.

## Change

Simplest change that reuses what exists: the wrapper in
`osi-daily-scheduler/index.js` takes the update that `decide` already builds and
runs it itself, through `isolatedFarmingTransaction` of `osi-db-helper` (own
connection, `synchronous=FULL`). No migration, no new table, no `flows.json`
change.

1. A result without a command passes through unchanged.
2. With a command, read `last_triggered_at` in the transaction. It must equal the
   value the decision used. Then run the update. The third output becomes `null`.
3. A changed value, a schedule or zone switched off or deleted, or a failed write
   gives no output and one log line.
4. The claims run one after the other in a queue. In a trial with the real
   driver, eight parallel claims took all four worker threads, and four of them
   failed with `SQLITE_BUSY` after 15 s. With the queue, 20 zones took 18 ms.
5. The date test uses the time zone of the check.
6. DENDRO: with a clock that is not confirmed and more than 5 s behind the
   recommendation or the last watering, write a `SKIP` row and send no command.
7. A watering without a confirmed clock leaves one log line, not a new field.
8. A zone watered by a check waits 12 hours of process uptime before the next
   check may water it, also after a zone change. The time is kept in memory only.

## Tests

`scripts/test-daily-check-claim.js` runs both profiles on SQLite: saved before
the command, failed write, second check, deleted schedule, dates in several
zones, the queue, the log line and the DENDRO rule. The runtime tests in
`scripts/run-tz1-runtime-tests.js` cover the wiring in the real Node-RED.

## Limits

- A power cut after the save and before the valve opens loses that watering.
- The save says that the command left the check. It does not say that the valve
  opened.
