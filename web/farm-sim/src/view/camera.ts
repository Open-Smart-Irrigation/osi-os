import type {ViewModel} from './view-model';

export const TILE_SIZE = 16;

/** A logical view size in pixels. */
export type ViewSize = Readonly<{width: number; height: number}>;
/** The landscape and desktop view (plan D8). Portrait gets a taller, narrower one (portraitViewport). */
export const LANDSCAPE_VIEW: ViewSize = Object.freeze({width: 480, height: 270});

// The pointer mapping defaults to the renderer's last logical view and device scale.
let fittedViewport = {view: LANDSCAPE_VIEW, scale: 1};
export const currentViewport = () => fittedViewport;
export function setCurrentViewport(view: ViewSize, scale: number) {
  fittedViewport = {view, scale};
}

export const cameraShift = (remainder: number, scale: number) => Math.floor(remainder * scale);

export function tileFoot(at: ViewModel['player']['at']) {
  return {x: (at.x + .5) * TILE_SIZE, y: (at.y + .5) * TILE_SIZE};
}

function followAxis(focus: number, length: number, viewport: number) {
  const clamped = Math.max(0, Math.min(length * TILE_SIZE - viewport, focus - viewport / 2));
  const pixel = Math.floor(clamped);
  return {pixel, remainder: clamped - pixel};
}

// The landscape view is the default for callers that render only that view.
export function followCamera(map: ViewModel['map'], player: ViewModel['player']['at'], view: ViewSize = LANDSCAPE_VIEW) {
  const foot = tileFoot(player);
  // On the narrow route from the house to bed A, frame the farmer left of centre.
  // The same projection drives the cursor and returns to centre in the bed.
  const narrow = view.height > view.width && view.width < 218;
  const lookEast = narrow ? Math.max(0, Math.min(2.5, 12 - player.x, player.x - 3)) : 0;
  const x = followAxis(foot.x + lookEast * TILE_SIZE, map.width, view.width);
  const y = followAxis(foot.y, map.height, view.height);
  return {x: x.pixel, y: y.pixel, subX: x.remainder, subY: y.remainder};
}

// Landscape and desktop: the 480 x 270 view takes the largest whole-number scale that fits the
// mount, at least 1, centred.
export function fitViewport(deviceWidth: number, deviceHeight: number) {
  const fit = Math.min(deviceWidth / LANDSCAPE_VIEW.width, deviceHeight / LANDSCAPE_VIEW.height);
  const scale = Math.max(1, Math.floor(fit));
  const width = LANDSCAPE_VIEW.width * scale;
  const height = LANDSCAPE_VIEW.height * scale;
  return {scale, width, height, left: Math.floor((deviceWidth - width) / 2), top: Math.floor((deviceHeight - height) / 2)};
}

/** Fill the playable landscape pane at the smallest integer zoom that covers it.
 * With the phone raised, keep enough columns for both beds, even on a short split screen. */
export function landscapeViewport(deviceWidth: number, deviceHeight: number, map: ViewSize, overviewWidth = 0) {
  const cover = Math.ceil(Math.max(deviceWidth / map.width, deviceHeight / map.height));
  const scale = Math.max(1, Math.min(cover, overviewWidth ? Math.floor(deviceWidth / overviewWidth) : Infinity));
  const view = {
    width: Math.max(1, Math.min(map.width, Math.floor(deviceWidth / scale))),
    height: Math.max(1, Math.min(map.height, Math.floor(deviceHeight / scale))),
  };
  const width = view.width * scale;
  const height = view.height * scale;
  return {scale, view, width, height, left: Math.floor((deviceWidth - width) / 2), top: Math.floor((deviceHeight - height) / 2)};
}

export function bedOverview(map: ViewModel['map']) {
  let west = map.width, east = -1, north = map.height, south = -1;
  for (const {bed, at} of map.tiles) {
    if (!bed) continue;
    west = Math.min(west, at.x);
    east = Math.max(east, at.x);
    north = Math.min(north, at.y);
    south = Math.max(south, at.y);
  }
  if (east < west) return undefined;
  return {focus: {x: (east + west) / 2, y: (north + south) / 2}, width: (east - west + 2) * TILE_SIZE};
}

// Least number of whole tiles across a portrait view [tune].
const PORTRAIT_TILES = 15;

// Portrait (the layout in farm-ui.css): the largest whole-number scale at which PORTRAIT_TILES
// tiles fit across the mount; at that scale the view is as wide and as tall as the mount, no
// taller than the map and at least a tile each way, centred across the top of the mount.
export function portraitViewport(deviceWidth: number, deviceHeight: number, mapHeight = Infinity) {
  const scale = Math.max(1, Math.floor(deviceWidth / (PORTRAIT_TILES * TILE_SIZE)));
  const view: ViewSize = {
    width: Math.max(TILE_SIZE, Math.floor(deviceWidth / scale)),
    height: Math.max(TILE_SIZE, Math.min(mapHeight, Math.floor(deviceHeight / scale))),
  };
  const width = view.width * scale;
  return {scale, width, height: view.height * scale, left: Math.max(0, Math.floor((deviceWidth - width) / 2)), top: 0, view};
}
