import type {RunFeedback} from '../core/replay';
import {sampleTime} from './field-observations';
import {DAY_THREE_HINT_DELAY_MS} from '../core/tutorial';
import {localDate} from '../core/time';
import {FARM_SITES} from '../core/map';
import {tileAt} from '../input/mapping';
import type {FieldMark} from './field-guide';
import type {TileRef, ViewModel} from '../core/types';

/**
 * Hints that ask for an action stop once the player has made that action, before or after the hint asked. Hints that
 * explain an observation (rolling, probe lag, the Water tab, the 06:00 decision, deep drying) are never skipped; only
 * the facilitator's hints switch turns them off (plan 7.4).
 */
export function tutorialAdvice(vm: ViewModel, feedback: RunFeedback, rolled: TileRef | undefined):
  string | {text: string; mark?: FieldMark} | undefined {
  const {practiced, valveUsed, observed, dripEnd, deepDrying} = feedback.tutorial;
  const {day} = vm.sky;
  if (day === 1) {
    if (vm.hud.canSleep) return {text: 'Click the farmhouse or choose Sleep to end the day.',
      mark: {tile: FARM_SITES.houseDoor, label: 'Home · Sleep', action: 'sleep'}};
    const ripe = !practiced.includes('pick') && (vm.plants.find(p => p.ripeKg > 0
      && p.at.x === FARM_SITES.firstBed.x && p.at.y === FARM_SITES.firstBed.y)
      ?? vm.plants.find(p => p.ripeKg > 0 && tileAt(vm.map, p.at)?.bed === 'A'));
    if (ripe) {
      return {text: 'Choose the basket and pick the marked tomato in bed A.', mark: {tile: ripe.at, label: 'A · Pick', action: 'basket'}};
    }
    const station = (tile: TileRef, label: string, text: string, action: FieldMark['action'] = 'interact') => ({text, mark: {tile, label, action}});
    if (!practiced.includes('feel')) return station(FARM_SITES.firstBed, 'A · Feel soil',
      'Feel the marked soil before watering. Press E facing the square or choose Feel soil.');
    if (!practiced.includes('can')) {
      if (vm.hud.canLiters > 0) return station(FARM_SITES.firstBed, 'A · Water',
        'Water the marked square. Compare its furrows with the square beside it.', 'can');
      if (vm.water.tankLiters > 0) return station(FARM_SITES.tank, 'Tank · Fill can', 'Fill the watering can at the tank.', 'can');
      if (vm.water.wellLiters > 0) return station(FARM_SITES.pump, 'Pump', 'The tank is empty. Pump water into it first.');
      const shared = vm.map.tiles.find(tile => tile.feature === 'shared-well');
      if (shared) return station(shared.at, 'Shared well · Fill can', 'Take the empty can east to the shared well.', 'can');
    }
    if (!practiced.includes('pump') && (vm.water.wellLiters > 0 || !practiced.includes('carry'))) {
      if (!vm.water.wellLiters) {
        const shared = vm.map.tiles.find(tile => tile.feature === 'shared-well');
        if (shared && !vm.hud.jerrycanLiters) return station(shared.at, 'Shared well · Fill jerrycan', 'Carry a jerrycan back from the shared well.', 'jerrycan');
        if (vm.hud.jerrycanLiters) return station(FARM_SITES.tank, 'Tank · Unload', 'Pour the jerrycan into the tank.', 'jerrycan');
      } else if (vm.water.tankLiters < vm.water.tankCapacityLiters) {
        return station(FARM_SITES.pump, 'Pump', 'Work the handle to lift well water into the tank.');
      }
    }
    if (vm.tier < 3 && !practiced.includes('tap')) return station(FARM_SITES.tank, 'Tank · Open tap',
      'Open the tank tap. Follow the pipe to the dripping rows in bed A.');
    if (vm.tier >= 3 && !valveUsed) return station(FARM_SITES.tank, 'Drip valve',
      'Raise the phone and open the valve for 10 minutes. Lower the phone so the valve can answer.');
    if (!practiced.includes('plant')) return transplantHint(vm);
    return 'Go to the house after 18:00 to sleep.';
  }
  if (day === 2) {
    if (!practiced.includes('plant')) return transplantHint(vm);
    if (rolled) {
      const plant = vm.plants.find(value => value.at.x === rolled.x && value.at.y === rolled.y);
      if (plant?.stress === 'rolling') {
        return {text: 'The marked transplant has rolled leaves. Its shallow roots reach soil that dries first. Check the same plant this evening.',
          mark: {tile: rolled, label: 'B · Observe'}};
      }
      if (plant) return {text: plant.stress === 'turgid' ? 'The leaves on the same bed B transplant have opened again.'
        : 'Check the leaf shape on the same bed B transplant.', mark: {tile: rolled, label: 'B · Observe'}};
    }
  }
  if (day === 3 && vm.tier >= 1) {
    if (observed) {
      const change = observed.changeKpa;
      const difference = change === 0 ? 'unchanged (0 kPa)' : (change < 0 ? 'down ' : 'up ') + Math.abs(change) + ' kPa';
      return '20 cm at ' + sampleTime(observed.sampledAt) + ' · ' + observed.beforeKpa + ' → ' + observed.afterKpa
        + ' kPa (' + difference + '). Check both depths this evening.';
    }
    // Tutorial.observe compares only after a run that delivered water, stops at midnight and skips the readings taken
    // during sleep: state the conditions, promise nothing.
    if (dripEnd !== null) {
      const eligible = dripEnd + DAY_THREE_HINT_DELAY_MS;
      if (localDate(eligible) !== vm.sky.date) return 'The two-hour wait ends after midnight. No day-three comparison is available.';
      return '20 cm · First awake sample at or after ' + sampleTime(eligible)
        + ', if the run delivered water and a reading arrives before midnight.';
    }
    return 'Locate the probe in bed A. Check the phone before the run and the 20 cm sample two hours after it ends.';
  }
  if (day === 4 && vm.tier >= 2) return 'On the phone, check rain in the next 24 h, rain measured today and crop demand in Water. '
    + (vm.tier === 2 ? 'Lower the phone to choose whether to open the tap or wait.' : 'Check the soil before choosing a dose.');
  if (day === 5 && vm.tier >= 3 && !practiced.includes('plan')) {
    return 'Set a weekly plan for 07:00 on the phone. Visit the shared well while the plan waters bed A.';
  }
  if (day === 6 && vm.tier === 4) return 'Set a soil threshold and watering duration on the phone. Sleep and watch the 06:00 decision.';
  if (deepDrying && day === deepDrying.day) {
    return 'The 40 cm reading went from ' + Math.round(deepDrying.deepBeforeKpa) + ' to ' + Math.round(deepDrying.deepKpa)
      + ' kPa in two days, while the 20 cm reading is under the trigger\'s ' + deepDrying.thresholdKpa + ' kPa threshold. '
      + 'The runs are too short to reach deep, and the trigger only knows the depth it reads. '
      + 'To lengthen each run, raise Duration (min) under Trigger-based irrigation on the phone, '
      + 'then compare the 40 cm reading on the morning after the trigger\'s next run with the one before it.';
  }
}

function transplantHint(vm: ViewModel) {
  const empty = vm.map.tiles.filter(tile => tile.bed === 'B' && tile.walkable
    && !vm.plants.some(p => p.at.x === tile.at.x && p.at.y === tile.at.y));
  const plot = empty.find(tile => tile.terrain === 'tilled') ?? empty[0];
  if (!plot) return;
  const ready = plot.terrain === 'tilled';
  return {text: ready ? 'Use a seedling on the marked square in bed B.' : 'Till the marked square in bed B with the hoe.',
    mark: {tile: plot.at, action: ready ? 'seedling' as const : 'hoe' as const, label: ready ? 'B · Plant' : 'B · Till'}};
}

export function tutorialHint(vm: ViewModel, feedback: RunFeedback, rolled?: TileRef) {
  const advice = tutorialAdvice(vm, feedback, rolled);
  return typeof advice === 'string' ? advice : advice?.text;
}
