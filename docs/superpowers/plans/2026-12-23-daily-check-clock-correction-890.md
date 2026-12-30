# Daily irrigation check after a clock correction

Status: implemented for 0.9.1. Written against
`4dc64871b89bf213dc827e747bbc731168ed5262`. Risk class (actuator commands), so
`docs/engineering-playbook.md` §2 applies.

[Issue #890](https://github.com/Open-Smart-Irrigation/osi-os/issues/890): a
gateway without a battery-backed clock can start with an old time and correct it
minutes later. The daily check can then run at the wrong moment, or a soil
decision can use readings that lie in the gateway's future.

Simplest change that reuses what exists: keep the timer, the mean query, the
trust marker and the event table. Compare wall time with process uptime in the
scheduler module, and add one upper bound to the existing query. No NTP
requirement, flag, service, table, wire field or `flows.json` change.

## Timer (`osi-daily-scheduler/index.js`)

1. Pair `Date.now()` with `performance.now()` when the timer takes ownership.
   A difference in elapsed time of more than 5000 ms, in either direction, is a
   correction. Exactly 5000 ms is not.
2. Compare against that same pair after the two settings reads, on each 60 s
   poll (before the overlap guard) and before either send.
3. On a correction, drop the target, stop the old task, take a new pair and arm
   the next 06:00 strictly after the corrected time, in the zone in use. This
   goes through `armAsync` with its settings reads skipped. A check refused
   inside the shared cron callback re-arms from `setImmediate`, and the late-run
   target is cleared at once, because `start()` can run that callback itself. A
   failed re-arm is retried once per poll, before the overlap guard.
4. A callback from a replaced task does nothing (`_task !== task`).
5. Keep a pending zone edit for the next check that runs. If the dropped target
   was the first check in a new zone, the next target takes over that role and is
   stored. Once the first check has run, its flag is spent.
6. A slow read across 06:00 with a steady clock still runs the check once.

## Soil decision (`queries.js`, `decision.js`, `osi-scheduler-mean-query`)

1. `buildMeanQuery` puts the clock pair on the soil message. DENDRO messages are
   unchanged.
2. `buildSwtMeanQuery` takes an optional upper bound, the query time plus 5 s.
   Rows from the query time minus 60 min to the bound, both included, give the
   mean. Later contributing rows are counted in `future_points` and left out.
   Source, channel and WATERMARK exclusions apply to both.
3. `decide` refuses the soil decision when the clock was corrected since the
   query, or when the query time or the reading times are missing, malformed, out
   of order or outside the window.
4. The same-UTC-day guard always applies, whether or not the clock is trusted.
   A last watering it covers needs no clock check and is not reported as ignored.
5. With a future reading, or a last watering that no guard covers and that lies
   more than 5000 ms after the query time, `decide` calls the pure `clockStatus` with `readRuntimeClock` and the
   current wall time, without bounds. `runtimeClockStatus` and `openClockStatus`
   are not used, because they write or clear the worker's rejection record.
   - Trusted: warn, use the remaining readings and ignore the future watering. No
     remaining readings gives the existing `no_data_last_hour`.
   - Not trusted, or unreadable: refuse the whole decision.
6. Each refusal warns and writes one `irrigation_events` SKIP row through the
   normal output, with no command and no `last_triggered_at` update. The row is
   synced, so the clock evidence goes to the local log and not into its payload.

| Reason | Cause |
|---|---|
| `clock_corrected_during_check` | wall time and uptime diverged since the query |
| `clock_behind_soil_data` | untrusted clock and a future contributing reading |
| `clock_behind_last_watering` | untrusted clock and a future last watering |
| `soil_data_time_invalid` | query time or reading times unusable |

The first check after a zone change keeps its 12-hour rule, which covers past
waterings only. A last watering up to 5000 ms ahead does not hold that check, as
before; one further ahead is ignored or refused by step 5.

## Tests

- `scripts/test-tz1-s1-clock.js`: the real Node-RED cron runtime under a fake
  clock whose uptime and wall time move separately.
- `scripts/test-daily-soil-clock.js`: the shipped query and decision of both
  profiles on SQLite, with the real `clockStatus` and synthetic marker files.
- `scripts/test-tz1-s3-live.js`: the shipped inject, timer, SQLite and decision
  nodes in one runtime. A check waters at 06:00:15, the clock is set back to 05:50
  with a valid marker, and the second 06:00 stores a SKIP and sends nothing.
- The frozen legacy oracles stay unchanged. The parity runners supply the clock
  pair and reading times, and take exactly these additions out again before they
  compare with the legacy output (`legacyView` in the harness).
- Two cases in `scripts/test-tz1-s1-changeover.js` required the timer to keep its
  old behaviour over a clock step. They contradict this design and are replaced
  by the new clock cases. The late-start cases now hold up the process instead
  of moving the clock.
- `scripts/test-tz1-s1-controls.js` gains one negative control per clock check.

Order: failing tests, module change in `bcm2712`, byte copy to `bcm2709`, focused
suites, parity and sync verification, then independent review.

## Limits

- A correction past 06:00 skips that day's check. One watering can be missed.
- Small steps in the same direction add up, so if their sum passes 5 s in the last
  minute before 06:00, that day's check can be skipped.
- A steady but wrong clock with only plausible times cannot be detected.
- Without a trusted clock, a sensor that writes future times stops soil watering
  in its zone until those times have passed.
- DENDRO schedules get the timer correction only. The [claim before the water command](2026-12-30-daily-check-claim.md) adds the clock check for them.
