import {atWeighTable} from '../view/market-basket';
import {LABOUR} from '../core/labour';
import {FARM_SITES, isFarmhouseTile} from '../core/map';
import type {TileRef, ToolId, ViewModel} from '../core/types';
import {waterTransfer} from './water-notes';
import {facingTile, isClose, isDirectionKey, routeStep, tileAt} from '../input/mapping';
import {pointerTile} from '../input/pointer';

export type FieldMark = {tile: TileRef; label: string; caption?: string; action?: ToolId | 'sleep' | 'interact';
  invalid?: boolean; picked?: boolean; approaching?: boolean};
export function harvestAim(aim: FieldMark | undefined, pick?: {tile: TileRef; kg: number}): FieldMark | undefined {
  if (aim?.invalid && pick && aim.tile.x === pick.tile.x && aim.tile.y === pick.tile.y && aim.label.endsWith('No ripe fruit')) {
    return {tile: pick.tile, label: '+' + Math.round(pick.kg * 1000) + ' g'};
  }
  return aim;
}

const tools: Record<ToolId, string> = {hoe: 'Till', seedling: 'Transplant', basket: 'Pick', can: 'Water', jerrycan: 'Jerrycan'};

export function toolMark(vm: ViewModel, tile: TileRef, tool: ToolId): FieldMark {
  const cell = tileAt(vm.map, tile);
  if ((cell?.feature === 'tank' || cell?.feature === 'shared-well') && (tool === 'can' || tool === 'jerrycan')) {
    const transfer = waterTransfer(vm, cell.feature, tool);
    return transfer.reason ? {tile, label: transfer.reason, invalid: true} : {tile, label: transfer.label};
  }
  if (!cell?.bed || tool === 'jerrycan') return {tile, label: 'No tool action', invalid: true};
  if (['carry', 'pump', 'pour'].includes(vm.player.activity)) return {tile, label: 'Finish the current chore', invalid: true};
  const crop = vm.plants.find(p => p.at.x === tile.x && p.at.y === tile.y);
  if (tool === 'can' && !vm.hud.canLiters) return {tile, label: 'Can empty', invalid: true};
  if (tool === 'basket' && !crop?.ripeKg) return {tile, label: 'No ripe fruit', invalid: true};
  if (tool === 'hoe' && cell.terrain === 'tilled') return {tile, label: 'Already tilled', invalid: true};
  if (tool === 'seedling' && (crop || cell.terrain !== 'tilled')) {
    return {tile, label: crop ? 'Already planted' : 'Till first', invalid: true};
  }
  const cost = {hoe: LABOUR.tillEnergy, seedling: 0, basket: LABOUR.harvestEnergy, can: LABOUR.canPourEnergy}[tool];
  return vm.player.energy < cost ? {tile, label: 'Low energy', invalid: true} : {tile, label: tools[tool]};
}

export function houseSleepLabel(vm: ViewModel) {
  if (vm.hud.canSleep) return 'Sleep';
  return vm.sky.hour < vm.sky.sunsetHour ? 'Sleep at 18:00' : 'Finish chore to sleep';
}

/** Pointer clicks on any part of the house route to its door. A shifted bed click feels the soil. */
export function pointerMark(vm: ViewModel, tile: TileRef, tool: ToolId, shift: boolean): FieldMark {
  if (vm.story?.mara.x === tile.x && vm.story.mara.y === tile.y) return {tile, label: 'Talk to Mara'};
  if (atWeighTable(tile)) return {tile, label: 'Field book'};
  if (isFarmhouseTile(tile)) return {tile: FARM_SITES.houseDoor, label: houseSleepLabel(vm)};
  const cell = tileAt(vm.map, tile);
  if (cell?.bed) return shift ? {tile, label: 'Feel soil'} : toolMark(vm, tile, tool);
  if (cell?.feature === 'pump' || cell?.feature === 'well') return {tile, label: 'Pump'};
  if (cell?.feature === 'nursery') return {tile, label: 'Nursery'};
  if (cell?.feature === 'market') return {tile, label: 'Deni’s counter'};
  if (cell?.feature === 'tank' || cell?.feature === 'shared-well') {
    if (!shift && (tool === 'can' || tool === 'jerrycan')) return toolMark(vm, tile, tool);
    return {tile, label: cell.feature === 'tank' && vm.tier < 3 ? 'Toggle tap' : 'Inspect'};
  }
  return cell?.walkable ? {tile, label: 'Walk'} : {tile, label: 'Blocked', invalid: true};
}

export function nearbySite(vm: ViewModel) {
  const faced = tileAt(vm.map, facingTile(vm.player));
  const here = tileAt(vm.map, vm.player.at);
  const actionable = (tile: typeof faced) => tile?.bed || tile?.feature === 'pump' || tile?.feature === 'well'
    || tile?.feature === 'shared-well' || tile?.feature === 'tank';
  if (actionable(faced)) return faced;
  if (actionable(here)) return here;
  for (let dy = -1; dy <= 1; dy++) {
    for (let dx = -1; dx <= 1; dx++) {
      const tile = tileAt(vm.map, {x: vm.player.at.x + dx, y: vm.player.at.y + dy});
      if (actionable(tile)) return tile;
    }
  }
}

/** Track the input being aimed. All commands still enter through the input controller. */
export function fieldAim(canvas: HTMLCanvasElement) {
  let mode: 'keyboard' | 'pointer' | 'context' = matchMedia('(pointer: coarse)').matches ? 'context' : 'keyboard';
  let x = 0, y = 0, shift = false;
  let route: FieldMark | undefined;
  let button: HTMLElement | undefined;
  const point = (event: PointerEvent) => {
    if (!event.isPrimary) return;
    mode = 'pointer';
    x = event.clientX;
    y = event.clientY;
    shift = event.shiftKey;
  };
  canvas.addEventListener('pointermove', point);
  canvas.addEventListener('pointerdown', point);
  canvas.addEventListener('pointerleave', event => { mode = event.pointerType === 'touch' ? 'context' : 'keyboard'; });
  window.addEventListener('keydown', event => {
    shift = event.shiftKey;
    if (isDirectionKey(event.code)) route = undefined;
    if ((event.code === 'Space' || event.key === 'Enter') && event.target instanceof HTMLButtonElement) {
      button = event.target;
      mode = 'context';
    } else if (event.key !== 'Shift' && event.key !== 'Tab') mode = 'keyboard';
  });
  window.addEventListener('keyup', event => { shift = event.shiftKey; });
  const context = (event: Event) => {
    const el = event.target instanceof Element ? event.target : undefined;
    button = el?.closest<HTMLElement>('[data-aim-x]') ?? undefined;
    if (button || el?.closest('.stick, .tool-belt')) mode = 'context';
  };
  window.addEventListener('pointerover', context);
  window.addEventListener('pointerdown', context);
  window.addEventListener('focusin', context);

  function read(vm: ViewModel, tool: ToolId): FieldMark | undefined {
    if (route) {
      const reached = route.label === 'Walk' ? vm.player.at.x === route.tile.x && vm.player.at.y === route.tile.y
        : isClose(vm.player.at, route.tile);
      if (!reached) return {...route, approaching: true, label: 'Approach · ' + route.label};
      if (route.label !== 'Walk' && !(route.label === 'Sleep' && !vm.hud.canSleep)) return route;
      route = undefined;
    }
    if (mode === 'pointer') {
      const tile = pointerTile(vm, canvas.getBoundingClientRect(), x, y, {tool, interact: shift});
      return tile ? pointerMark(vm, tile, tool, shift) : undefined;
    }
    if (mode === 'context') {
      if (button?.isConnected && button.dataset.aimX !== undefined) {
        const tile = {x: Number(button.dataset.aimX), y: Number(button.dataset.aimY)};
        return button.dataset.aimTool ? toolMark(vm, tile, button.dataset.aimTool as ToolId)
          : {tile, label: button.textContent?.trim() ?? 'Interact'};
      }
      const site = nearbySite(vm);
      if (site?.bed) return tool === 'jerrycan' ? {tile: site.at, label: 'Feel soil'} : toolMark(vm, site.at, tool);
      if (site?.feature === 'well' || site?.feature === 'pump') return {tile: site.at, label: 'Pump'};
      if (site) return toolMark(vm, site.at, tool === 'jerrycan' ? tool : 'can');
      return undefined;
    }
    const tile = facingTile(vm.player);
    const use = toolMark(vm, tile, tool);
    const feature = tileAt(vm.map, tile)?.feature;
    if (use.invalid && (feature === 'pump' || feature === 'well')) return {tile, label: 'E · Pump'};
    if (use.invalid && feature === 'tank') return {tile, label: vm.tier < 3 ? 'E · Toggle tap' : 'E · Inspect'};
    if (use.label === 'No tool action' && !tileAt(vm.map, tile)?.bed) return undefined;
    return {...use, label: 'Space · ' + use.label};
  }
  return Object.assign(read, {
    clear() { route = undefined; },
    approach(vm: ViewModel, mark: FieldMark) {
      const adjacent = mark.label !== 'Walk';
      const reached = adjacent ? isClose(vm.player.at, mark.tile) : vm.player.at.x === mark.tile.x && vm.player.at.y === mark.tile.y;
      route = reached || routeStep(vm.map, vm.player.at, mark.tile, adjacent) ? mark : undefined;
    },
  });
}

export const aimAt = (tile: TileRef, tool?: ToolId) => ({
  'data-aim-x': tile.x, 'data-aim-y': tile.y, 'data-aim-tool': tool,
});
