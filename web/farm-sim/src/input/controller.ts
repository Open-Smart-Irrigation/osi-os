import {FARM_SITES, isFarmhouseTile} from '../core/map';
import type {Command} from '../core/commands';
import type {TileRef, ToolId, ViewModel} from '../core/types';
import {facingTile, isClose, isDirectionKey, keyboardDirection, routeStep, tileAt, toolForKey, type Direction} from './mapping';
import {atWeighTable} from '../view/market-basket';
import {traceRipe} from './picking';
import {pointerTile} from './pointer';

type Target = {tile: TileRef; action: 'walk' | 'sleep' | 'rest' | 'interact' | 'mara' | ToolId; keepOnBlur?: boolean};

interface Controls {
  view(): ViewModel;
  send(command: Command): void;
  isBlocked(): boolean;
  openPhone(): void;
  openBook(): void;
  rest(): void;
  sleep(): void;
  toggleFacilitator(): void;
}

const STEP_INTERVAL_MS = 105;

export function inputController(canvas: HTMLCanvasElement, controls: Controls) {
  const held = new Set<string>();
  let stick = {dx: 0, dy: 0};
  let lastMove = -Infinity;
  let destination: Target | undefined;
  let selected: ToolId = 'can';

  let stroke: {id: number; last: TileRef} | undefined;
  let picks: TileRef[] = [];
  let nextPick = 0;

  function stopPicking() {
    if (stroke && canvas.hasPointerCapture(stroke.id)) canvas.releasePointerCapture(stroke.id);
    stroke = undefined;
    picks = [];
  }

  function clear() {
    stopPicking();
    held.clear();
    stick = {dx: 0, dy: 0};
    destination = undefined;
  }

  function target(tile: TileRef, action: Target['action'], keepOnBlur = false) {
    stopPicking();
    destination = {tile, action, keepOnBlur};
  }

  function eventTile(event: PointerEvent, vm: ViewModel) {
    return pointerTile(vm, canvas.getBoundingClientRect(), event.clientX, event.clientY);
  }

  canvas.addEventListener('pointerdown', event => {
    if (controls.isBlocked() || !event.isPrimary || event.button !== 0) return;
    stopPicking();
    destination = undefined;
    if (selected !== 'basket' || event.shiftKey) return;
    const vm = controls.view();
    const tile = eventTile(event, vm);
    if (!tile) return;
    traceRipe(picks, tile, tile, vm.plants);
    if (picks.length) {
      stroke = {id: event.pointerId, last: tile};
      canvas.setPointerCapture(event.pointerId);
    }
  });
  function extend(event: PointerEvent) {
    if (stroke?.id !== event.pointerId || controls.isBlocked()) return;
    const vm = controls.view();
    const tile = eventTile(event, vm);
    if (tile) {
      traceRipe(picks, stroke.last, tile, vm.plants);
      stroke.last = tile;
    }
  }
  canvas.addEventListener('pointermove', extend);
  canvas.addEventListener('pointercancel', stopPicking);
  canvas.addEventListener('lostpointercapture', () => { if (stroke) stopPicking(); });

  function click(event: PointerEvent) {
    if (controls.isBlocked() || event.button !== 0 || !event.isPrimary) return;
    if (stroke?.id === event.pointerId) {
      extend(event);
      stroke = undefined;
      nextPick = 0;
      return;
    }
    const vm = controls.view();
    const tile = pointerTile(vm, canvas.getBoundingClientRect(), event.clientX, event.clientY,
      {tool: selected, interact: event.shiftKey});
    if (!tile) return;
    const cell = tileAt(vm.map, tile);
    if (vm.story?.mara.x === tile.x && vm.story.mara.y === tile.y) {
      target(tile, 'mara');
    } else if (atWeighTable(tile)) {
      controls.openBook();
    } else if (isFarmhouseTile(tile)) {
      target(FARM_SITES.houseDoor, 'sleep');
    } else if (cell?.feature === 'tank' || cell?.feature === 'shared-well') {
      const container = selected === 'can' || selected === 'jerrycan';
      target(tile, container && !event.shiftKey ? selected : 'interact');
    } else if (cell?.bed) {
      target(tile, event.shiftKey ? 'interact' : selected);
    } else if (cell?.feature === 'pump' || cell?.feature === 'well' || cell?.feature === 'nursery' || cell?.feature === 'market') {
      target(tile, 'interact');
    } else if (cell?.walkable) target(tile, 'walk');
  }

  function useSelected() {
    if (controls.isBlocked()) return;
    const vm = controls.view();
    controls.send({kind: 'useTool', tool: selected, tile: facingTile(vm.player)});
  }

  function keydown(event: KeyboardEvent) {
    if (event.target instanceof HTMLElement && event.target.closest('input,select,textarea,[contenteditable=true]')) return;
    if (event.code === 'KeyF' && event.shiftKey && !event.repeat) {
      controls.toggleFacilitator();
      event.preventDefault();
      return;
    }
    if (event.code === 'KeyP' && !event.repeat) {
      controls.openPhone();
      event.preventDefault();
      return;
    }
    if (controls.isBlocked() || event.altKey || event.ctrlKey || event.metaKey) return;
    if (isDirectionKey(event.code)) {
      stopPicking();
      held.add(event.code);
      destination = undefined;
      event.preventDefault();
      return;
    }
    if (event.repeat) return;
    const vm = controls.view();
    const tool = toolForKey(event.code, vm.hud.tools);
    if (tool || ['KeyB', 'KeyE', 'Space', 'Escape'].includes(event.code)) {
      stopPicking();
      destination = undefined;
    }
    if (tool) selected = tool;
    else if (event.code === 'KeyB') target(FARM_SITES.houseDoor, 'sleep');
    else if (event.code === 'KeyE') {
      const tile = facingTile(vm.player);
      if (atWeighTable(tile)) controls.openBook();
      else if (isFarmhouseTile(tile)) target(FARM_SITES.houseDoor, 'sleep');
      else controls.send({kind: 'interact', tile});
    }
    else if (event.code === 'Space' && !(event.target instanceof HTMLButtonElement)) {
      useSelected();
    } else return;
    event.preventDefault();
  }

  function keyup(event: KeyboardEvent) { held.delete(event.code); }

  window.addEventListener('keydown', keydown);
  window.addEventListener('keyup', keyup);
  window.addEventListener('blur', () => {
    const route = destination?.keepOnBlur ? destination : undefined;
    clear();
    destination = route;
  });
  canvas.addEventListener('pointerup', click);

  return {
    clear, target, useSelected,
    get selected() { return selected; },
    get pickingTiles(): readonly TileRef[] { return picks; },
    select(tool: ToolId) { clear(); selected = tool; },
    setStick(direction: Direction) {
      stick = direction;
      if ((stick.dx || stick.dy) && !destination?.keepOnBlur) { stopPicking(); destination = undefined; }
    },
    update(now: number, followTarget = false) {
      if ((!followTarget && controls.isBlocked()) || now - lastMove < STEP_INTERVAL_MS) return;
      const vm = controls.view();
      if (['pump', 'pour', 'carry'].includes(vm.player.activity)) return;
      const keyboard = keyboardDirection(held);
      const manual = keyboard.dx || keyboard.dy ? keyboard : stick;
      const move = (direction: Direction) => {
        controls.send({kind: 'move', ...direction});
        lastMove = now;
      };
      if (!followTarget && (manual.dx || manual.dy)) {
        move(manual);
        return;
      }
      if (!destination && !stroke && picks.length && now >= nextPick) {
        const tile = picks[0];
        if (vm.player.energy <= 0 || !vm.plants.some(p => p.at.x === tile.x && p.at.y === tile.y && p.ripeKg > 0)) {
          stopPicking();
          return;
        }
        destination = {tile, action: 'basket'};
      }
      if (!destination) return;
      const {action} = destination;
      const tile = action === 'mara' && vm.story ? vm.story.mara : destination.tile;
      const direction = routeStep(vm.map, vm.player.at, tile, action !== 'walk');
      if (direction) {
        move(direction);
        return;
      }
      destination = undefined;
      if (picks[0] === tile) {
        picks.shift();
        nextPick = now + 390;
      }
      if (!isClose(vm.player.at, tile)) return;
      if (action === 'rest') controls.rest();
      else if (action === 'sleep' && vm.hud.canSleep) controls.sleep();
      else if (action === 'interact' || action === 'sleep' || action === 'mara') controls.send({kind: 'interact', tile});
      else if (action !== 'walk') controls.send({kind: 'useTool', tool: action, tile});
    },
  };
}
