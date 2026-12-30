# Default Chameleon calibration

Risk class: flows, actuation, field history. Owner decisions of 30 December 2026: a Chameleon without its calibration gets a default one, and automatic irrigation may use it.

## Problem

A Chameleon array without a row in `chameleon_calibrations` stores no soil tension. A gateway without a cloud link, or a sensor the VIA server does not know, therefore shows no value and never waters by it.

## Change

- `osi-chameleon-helper` holds one constant curve, the median of the eleven VIA calibrations we have. A healthy reading without a calibration is calculated with it and stored with the status `default`. A fault, a missing array ID or a failed lookup gives no value, as before.
- When the calibration arrives, `recalculateSwt()` replaces these values from the stored resistances, in one transaction, by row id. It runs after the sync worker's request, inside the transaction of the refresh button, and once per start of Node-RED.
- `osi-irrigation-policy` accepts the status `default`. The query of the daily check needs no change. Payload V3 stays refused in both.
- The page says "Estimated (default calibration)" on the zone card, the sensor card and the calibration section.

Simplest change that reuses what exists: a new value in an existing text column. No migration, index, setting, endpoint or payload version. The cloud stores the status as text of up to 16 characters.

## Checks

- Each fault case, and a lookup that fails, gives no value.
- An arriving calibration replaces the estimates and nothing else; the refresh button and the first look after a start do the same.
- The calibration arrives in the middle of a day, making the soil drier or wetter: the daily check and the conditional schedule open the valve once that day, and the next decision uses the real values.
- 50,000 readings are recalculated in 1.7 s on the build computer, with the sync triggers active.

## Known effects

- After the update, a zone with automatic irrigation whose Chameleon had no calibration can start to water. The release notes say so.
- The cloud shows an estimate without the word "estimated" until its own page knows the status.
