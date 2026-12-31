# Daily irrigation check time zone (F-TZ-1)

On bcm2712 and bcm2709, the 06:00 irrigation check follows the saved gateway time zone. Read this before the first upgrade to a build that carries it, and before rolling that build back.

This page is written from the code, its automated tests and calendar arithmetic. None of the commands or cases below has been run on gateway hardware.

## What the gateway does

- The zone is the **Gateway time zone** saved in the gateway settings (`app_settings.gateway_timezone`). The per-zone time zone of an irrigation zone never moves the check. With nothing saved, the check stays at 06:00 in the Node-RED process time zone.
- A zone edit changes nothing until the next check has run at the old time. The check after that is the first 06:00 in the new zone. An edit saved within a minute before a check may take effect one check later. If startup reads run past 06:00, the scheduler makes up the missed check once. That late check leaves a pending edit in place until the next scheduled check at the old time.
- At that first new-zone check only, a zone watered less than 12 hours earlier is skipped, with reason `zone_change_recent_watering`. A missing, unreadable or future `last_triggered_at` does not trigger this rule. A future one is handled as described in [clock corrections](#clock-corrections).
- On restart the gateway tries to read the last zone it stored in `app_settings.daily_irrigation_tick`. If the read still fails after 60 seconds, it starts in the process zone.
- The other scheduled jobs keep their process-time schedules.

**Scope:** Follow the upgrade, armed-line and rollback steps only on bcm2712 and bcm2709. The unchanged bcm2708 profile emits no armed line. Its absence there is no reason to roll back.

## Clock corrections

A gateway without a battery-backed clock can start with an old time and correct it minutes later. The scheduler compares the clock with the process uptime before each check and every 60 seconds. If they differ by more than 5 seconds since the timer was armed or last corrected, the clock was corrected.

- The check that was due is dropped, and the next one is the first 06:00 after the corrected time. The log shows `F-TZ-1: gateway clock corrected by <seconds> s, next check moves to the next 06:00`, then a new armed line.
- A correction that passes 06:00 skips the check at 06:00. So does one after the last of these comparisons before 06:00, forward or back. It can be [made up](#the-check-is-made-up-until-0800) before 08:00.
- Small corrections in the same direction add up until their sum passes 5 seconds.
- A process that was held up over 06:00 while the clock stayed right still makes up the check once.
- If the dropped check was the first in a new zone, the next check at 06:00 takes its place and the 12-hour rule applies there.

A soil check uses readings from the 60 minutes before its query up to 5 seconds after it. It writes a `SKIP` row in irrigation history and sends no command in these cases. The times behind the decision are in the local Node-RED log only.

| Reason | Meaning |
|---|---|
| `clock_corrected_during_check` | The clock was corrected between the soil query and the decision. |
| `clock_behind_soil_data` | A soil reading is more than 5 seconds in the future and the clock is not confirmed for this boot. |
| `clock_behind_last_watering` | The last watering is more than 5 seconds in the future and the clock is not confirmed for this boot. |
| `soil_data_time_invalid` | The query time or the reading times are missing, malformed or outside the window. |

A dendrometer check compares the time of its recommendation and of the last watering with the clock in the same way. The reasons there are `clock_behind_dendro_data` and `clock_behind_last_watering`. A recommendation that came from OSI Server carries the server's time and is not compared.

If none of these reasons stops the check first, a zone already watered on the same date is skipped with `clock_jump_backward_suppressed`, even if a corrected clock now puts that watering in the future. The date is the one in the time zone of the check. The first check after a zone change uses its 12-hour rule instead, and a last watering up to 5 seconds in the future does not hold it.

A check on a wrong clock can water a few hours before the corrected 06:00. So a zone watered by a check is also skipped with that reason until the gateway has run for 12 more hours, whatever the clock says. The first check after a zone change waits as well, with its own reason `zone_change_recent_watering`. A restart of Node-RED ends this wait early. The wait does not cost a normal day: the check runs at 06:00 local time, which cannot be changed, so after a check that ran as late as 11:00 the next one is still 19 hours away.

With a confirmed clock, future soil readings and a last watering on a later date are ignored with a warning, and the check goes on with the remaining readings. A dendrometer check then waters by its recommendation even if the time of that recommendation or a last watering on a later date lies in the future, and it gives no warning. Internet time is not required: without it, a check whose times are plausible runs as before. If it waters, the log shows `daily check: zone <id> waters by the saved time, time not confirmed by the internet`.

Some limits remain. A clock that is wrong but steady looks correct to the scheduler if no reading or watering lies in its future. Without a confirmed clock, a sensor that stores future times stops soil watering in its zone until those times have passed. One stored reading far in the future is enough; internet time ends it, and so does taking the sensor out of the zone. After a power cut the clock goes on from the last saved time, so without internet time the readings from before the cut count as newer than they are.

## The check is made up until 08:00

The check of 06:00 runs once more if it did not run since Node-RED started (loading the flows again counts as a start), or if a watering of that check could not be saved. It runs once, at least 30 minutes after the start, the last clock correction or the failed save, and before 08:00 local time. So a gateway that starts or corrects its clock at 07:30 or later waits until the next morning. The 30 minutes are for soil checks: they use the mean of the last hour, and older readings may still carry the time from before the correction. The log shows `F-TZ-1: the check of <UTC time> is made up now`.

All rules of the ordinary check apply, so a zone that was watered today is skipped. A zone whose valve was opened in the 21 hours before 06:00 is left out too, by an order or at the valve itself; in a zone with several valves only the one that the check opens counts. That is since 09:00 the day before, or 08:00 or 10:00 when the clocks have changed in between. The log then says `or the valve was opened after <UTC time>`. The limit is that early because an opening can be stored with the time of a clock that was behind. If corrections moved the clock forward by more than 21 hours since the last check, the limit lies as far before 06:00 as the clock moved; the next check or a restart of Node-RED ends that. So after a long power cut a zone that was watered shortly before the cut waits for the next 06:00.

Node-RED does not remember over a restart that the check ran. If Node-RED restarts after 06:00 and before 07:30, for example by an update, the check is made up although it ran before. A zone that has become dry since then can be watered.

## The watering is saved before the command

When a check decides to water, the gateway first writes the time to `irrigation_schedules.last_triggered_at` and waits until it is on the disk. Only then does the open command leave. The zones of one check are saved one after the other.

- If the time cannot be saved, the zone is not watered. The log shows `daily check: zone <id> not watered, the watering could not be saved: <error>`.
- If the stored time has changed since the check read it, or the schedule or its zone was switched off or deleted, the zone is not watered. The log shows `daily check: zone <id> not watered, another check has watered or the schedule was switched off`.
- If the power fails after the save and before the valve opens, that day's watering is lost. Without the save first, a restart could water twice.

## Step 1 (blocking): read both zones

Do this on each affected gateway before its first upgrade, after the owner of the host has approved the access. These commands only read.

```sh
(
  set -e
  db=/data/db/farming.db
  has_settings=$(sqlite3 -readonly "$db" "SELECT count(*) FROM sqlite_master WHERE type='table' AND name='app_settings';")
  case "$has_settings" in
    0) echo 'No settings table. No zone saved.' ;;
    1) sqlite3 -readonly "$db" "SELECT value FROM app_settings WHERE key='gateway_timezone';" ;;
    *) exit 1 ;;
  esac
)
```

**Stop if the database command fails.** Gateways predating migration 0023 can lack the table. A confirmed absent table or an absent key means no saved zone. In both cases continue with the process check.

```sh
pid=$(ubus call service list '{"name":"node-red"}' | jsonfilter -e '@["node-red"].instances.*.pid')
node - "$pid" <<'JS'
const pid = process.argv[2];
if (!/^[1-9][0-9]*$/.test(pid)) throw Error('Expected one running Node-RED instance');
const tz = require('fs').readFileSync('/proc/' + pid + '/environ', 'utf8')
  .split('\0').find(entry => entry.startsWith('TZ='));
if (tz === undefined) delete process.env.TZ;
else process.env.TZ = tz.slice(3);
console.log(Intl.DateTimeFormat().resolvedOptions().timeZone,
  new Date(2027, 0, 15, 6).toISOString(), new Date(2027, 6, 15, 6).toISOString());
JS
```

Stop if the process check fails. The Node command prints the process zone and the UTC times for 06:00 in January and July. Use the database result for the saved zone. The settings page shows `UTC` when nothing is saved, and saving it as shown stores `UTC`.

| Saved zone | Process zone | Action |
|---|---|---|
| `UTC` | not UTC | **Do not upgrade** until the owner's zone is confirmed. The upgrade would move the daily check to 06:00 UTC for good. |
| none | any | The check keeps its current time. Saving a zone later is a separate decision that moves it. |
| any other value | any | Confirm it is the owner's zone. The check will move to 06:00 there. |

## Step 2: choose the time

Do not start an upgrade, rollback or re-upgrade, or leave one running, between **02:30 and 06:30 UTC**.

The window was calculated for gateways whose process zone is UTC and whose saved zone lies between UTC and UTC+3. For those, an operation outside it leaves at most 24 h between checks on a re-upgrade and 27 h on a rollback. A rollback or re-upgrade between 03:00 and 06:00 UTC can leave 45 to 47 h. Any other site needs its own calculation before the upgrade: from UTC−7, 31 h is possible even outside the window.

## Step 3: install the packaged flow

Upgrade with the normal deploy path, which switches `flows.json` and the helper modules together. A new flow on an old scheduler module evaluates irrigation at every Node-RED start and never at 06:00, so never copy either one alone.

**Warning:** do not re-save the **Schedule time** inject in the Node-RED editor. The editor may store its `dailyTick` object as a string, and a string never arms the check. If that inject was saved in the editor, deploy the packaged flow again and repeat step 4.

## Step 4: check the armed line

After every upgrade and every redeploy, wait two minutes and read the log:

```sh
logread | grep 'F-TZ-1' | tail -n 5
grep 'F-TZ-1' /data/log/osi-system.log | tail -n 5
```

Find `F-TZ-1: armed, next check <UTC time>` from the latest Node-RED start. Check the same startup logs for `F-TZ-1: db read failed on arm`. Then read the stored schedule.

```sh
sqlite3 -readonly /data/db/farming.db "SELECT value FROM app_settings WHERE key='daily_irrigation_tick';"
```

Compare the logged UTC time with the expected next check at startup.

- **No stored zone.** Expect 06:00 in the process zone, even if a different gateway zone is saved. This is normal before the first switch.
- **Valid stored zone.** Expect 06:00 in that zone. This includes a re-upgrade after rollback. For example, with a stored `Europe/Zurich` zone in July, expect 04:00 UTC even if the process uses UTC.
- **Read error at startup.** Treat the live zone as unconfirmed. The first failure logs the error even if a retry succeeds. If all retries fail over 60 seconds, the scheduler starts in the process zone and the old row can still show Zurich. Check the logged time against both zones and confirm the next check in irrigation history before declaring success.

The query shows only the last stored zone and first check in it. A scheduled switch logs no new armed line. After a failed write the live zone may differ. If the row is stale or missing after an expected switch, wait for the next 60-second retry and query again. If it still disagrees, check the gateway log and irrigation history with the operator before restarting or redeploying. Do not edit the row. A restart can repeat the transition.

If the armed line is missing on bcm2712 or bcm2709, treat the schedule as unconfirmed. Check the window in step 2 before deploying the same release again. If the line is still missing, roll back.

## The transition: accepted behaviour

On a running gateway with a stable clock, the old-time check and the first new-zone check are at most 25 h apart (26 h for `Antarctica/Troll`). Examples, computed for summer 2026:

| Change | Between those two checks | First new-zone check |
|---|---|---|
| UTC to Europe/Zurich | 22 h | waters if the zone needs it |
| UTC to Africa/Kampala | 21 h | waters if the zone needs it |
| Africa/Kampala to Europe/Zurich | 1 h | skips a zone watered at the old-time check; next check 24 h later |
| Africa/Kampala to Pacific/Kiritimati | 13 h | waters again if the zone needs it, 13 h after the last one |

A skip can stretch the time between two waterings to about 37 h (38 h with `Antarctica/Troll`). When the two checks fall exactly 12 h apart, run delay decides between skip and water.

These cases were also accepted:

- **Gateway off at the first new-zone check.** If it is back before 07:30 local time, that check is made up, but a zone whose valve was opened since the limit in the section above is left out. Otherwise that check is lost. Moving from UTC to the Zurich or Kampala zones, the two checks at 06:00 are then 45 to 47 h apart. The worst zone pair calculated gives 50 h.
- **Restart before the new zone was stored** (a failed write or a power cut). The change can happen a second time, costing one check or allowing one extra watering. For example, in July a gateway moving from Zurich to Kampala checks at 04:00 UTC. If it keeps the Zurich row and is off from 02:30 to 05:00 UTC the next day, it misses both 03:00 and 04:00. Its next check at 06:00 local time is at 04:00 UTC the following day, a 48-hour gap; the missed one can be made up at 05:30 UTC. The previous build running in UTC would have checked at 06:00 on the day of the outage.
- **The check fails to arm.** One error is logged and no check runs. Some failures retry every 60 s; a failure to find the inject or the Node-RED runtime needs a redeploy or restart. Step 4 is how you notice.
- **The watering command failed or was never sent** before a skip. The skip relies on the gateway's record of the decision to water.

## Rollback on bcm2712 and bcm2709

1. Keep to the window in step 2.
2. Deploy the previous build as a whole, flow and modules together. F-TZ-1 adds no database migration, but its release may carry others: check that release's notes and the `osi-live-ops-runbook` skill before deploying an older one.
3. Leave the `daily_irrigation_tick` row in place. The old build ignores it.
4. Confirm the old schedule is back. This prints `[ '00 06 * * *' ]`:

   ```sh
   node -e "console.log(require('/srv/node-red/flows.json').filter(n=>n.type==='inject'&&n.name==='Schedule time').map(n=>n.crontab))"
   ```

An automatic rollback by `deploy.sh` restores flow and modules together. Run the command in point 4 after it. To upgrade again, repeat steps 1 to 4. In step 4, use the retained zone if the scheduler could read it and follow the read-error instructions if startup logged a failure.
