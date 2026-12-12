import {FARM_SITES} from '../core/map';
import type {TileRef, ToolId, ViewModel} from '../core/types';
import {cameraShift, currentViewport, followCamera, tileFoot, TILE_SIZE} from '../view/camera';
import {tileAt} from './mapping';

export function pointerTile(vm: ViewModel, bounds: Pick<DOMRect, 'left' | 'top' | 'width' | 'height'>,
  clientX: number, clientY: number, options?: {tool: ToolId; interact: boolean},
  {view, scale} = currentViewport()): TileRef | null {
  const camera = followCamera(vm.map, vm.player.at, view);
  const x = (clientX - bounds.left) / bounds.width * view.width;
  const y = (clientY - bounds.top) / bounds.height * view.height;
  if (!(x >= 0 && x < view.width && y >= 0 && y < view.height)) return null;
  const worldX = camera.x + cameraShift(camera.subX, scale) / scale + x;
  const worldY = camera.y + cameraShift(camera.subY, scale) / scale + y;
  if (options?.tool === 'can' && !options.interact) {
    const foot = tileFoot(FARM_SITES.tank);
    const dx = worldX - foot.x, dy = worldY - foot.y;
    // The painted barrel and bent outlet sit above the stand's logical tile.
    const barrel = dx >= -14 && dx < 13 && dy >= -41 && dy < -15;
    const spout = dx >= 10 && dx < 15 && dy >= -20 && dy < -8;
    if (barrel || spout) return FARM_SITES.tank;
  }
  return tileAt(vm.map, {x: Math.floor(worldX / TILE_SIZE), y: Math.floor(worldY / TILE_SIZE)})?.at ?? null;
}
