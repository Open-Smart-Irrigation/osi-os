# Daily irrigation check time zone (F-TZ-1)

With this change the 06:00 irrigation check follows the saved gateway time zone. Read this before the first upgrade to a build that carries it, and before rolling that build back.

This page is written from the code, its automated tests and calendar arithmetic. None of the commands or cases below has been run on gateway hardware.

## What the gateway does

- The zone is the **Gateway time zone** saved in the gateway settings (`app_settings.gateway_timezone`). The per-zone time zone of an irrigation zone never moves the check. With nothing saved, the check stays at 06:00 in the Node-RED process time zone.
- A zone edit changes nothing until the next check has run at the old time. The check after that is the first 06:00 in the new zone. An edit saved within a minute before a check may take effect one check later.
- At that first new-zone check only, a zone watered less than 12 hours earlier is skipped, with reason `zone_change_recent_watering`. A missing, unreadable or future `last_triggered_at` does not cause a skip.
- The gateway records the zone in use in `app_settings.daily_irrigation_tick`, so a restart keeps it.
- The other scheduled jobs keep their process-time schedules.

The bcm2712 and bcm2709 profiles carry the change. bcm2708 is unchanged.

## Step 1 (blocking): read both zones

Do this on every gateway before its first upgrade, after the owner of the host has approved the access. These commands only read.

```sh
sqlite3 -readonly /data/db/farming.db "SELECT value FROM app_settings WHERE key='gateway_timezone';"
pid=$(pgrep -f '[n]ode-red' | head -n 1)
tr '\0' '\n' < /proc/$pid/environ | grep '^TZ=' || echo 'TZ not set'
( unset TZ; node -e "console.log(Intl.DateTimeFormat().resolvedOptions().timeZone, new Date(2027,0,15,6).toISOString(), new Date(2027,6,15,6).toISOString())" )
```

The last line prints the process zone, then 06:00 process time in January and in July, written in UTC. If the third command printed a `TZ=` value, replace `unset TZ` with `export TZ='<value>'`. Read the saved zone from the table: the settings page shows `UTC` when nothing is saved, and saving it as shown stores `UTC`.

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

A working start logs `F-TZ-1: armed, next check <UTC time>`, newer than the last Node-RED start. On the first start after the upgrade that time is 06:00 in the **process** zone even when a different zone is saved. The change to the saved zone happens when that check runs, and logs no new armed line. After it, this query shows the zone in use and the first check in it (no output when no zone is saved):

```sh
sqlite3 -readonly /data/db/farming.db "SELECT value FROM app_settings WHERE key='daily_irrigation_tick';"
```

Without an armed line, no daily check is scheduled. Deploy the same release again. If the line is still missing, roll back.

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

- **Gateway off at the first new-zone check.** That check is lost. Moving from UTC to the Zurich or Kampala zones, the two checks that do run are then 45 to 47 h apart. The worst zone pair calculated gives 50 h.
- **Restart before the new zone was stored** (a failed write or a power cut). The change happens a second time, which can cost one check or allow one extra watering.
- **The check fails to arm.** One error is logged and no check runs. Some failures retry every 60 s; a failure to find the inject or the Node-RED runtime needs a redeploy or restart. Step 4 is how you notice.
- **The watering command failed or was never sent** before a skip. The skip relies on the gateway's record of the decision to water.

## Rollback

1. Keep to the window in step 2.
2. Deploy the previous build as a whole, flow and modules together. F-TZ-1 adds no database migration, but its release may carry others: check that release's notes and the `osi-live-ops-runbook` skill before deploying an older one.
3. Leave the `daily_irrigation_tick` row in place. The old build ignores it.
4. Confirm the old schedule is back. This prints `[ '00 06 * * *' ]`:

   ```sh
   node -e "console.log(require('/srv/node-red/flows.json').filter(n=>n.type==='inject'&&n.name==='Schedule time').map(n=>n.crontab))"
   ```

An automatic rollback by `deploy.sh` restores flow and modules together; run the command in point 4 after it. To upgrade again, repeat steps 1 to 4. The kept row makes the new build start in the zone it last used.
