import type {CSSProperties} from 'preact';
import type {createFarmRenderer} from '../view/renderer';
import {FARM_SITES} from '../core/map';
import {TILE_SIZE, type ViewSize} from '../view/camera';
import type {TileRef} from '../core/types';
import type {FieldMark} from './field-guide';

type Cursors = Record<'ready' | 'blocked', CSSProperties>;

export function cursorStyles(renderer: Pick<Awaited<ReturnType<typeof createFarmRenderer>>, 'atlasRegion'>, base: URL): Cursors {
  function region(id: string) {
    const {image, frame, width, height} = renderer.atlasRegion(id);
    return {backgroundImage: 'url("' + new URL(image, base).href + '")',
      backgroundSize: `${100 * width / frame.width}% ${100 * height / frame.height}%`,
      backgroundPosition: `${100 * frame.x / (width - frame.width)}% ${100 * frame.y / (height - frame.height)}%`};
  }
  return {ready: region('ui.cursor.ready'), blocked: region('ui.cursor.blocked')};
}

type Frame = {view: ViewSize; originX: number; originY: number};

/** Positions are relative to the fitted canvas, including its device-pixel camera offset. */
export function FieldMarks({frame, canvas, aim, guides, cursors, picks, credit, follow, tapLiters, notice}: {
  follow?(mark: FieldMark): void;
  tapLiters?: number; notice?: string;
  picks?: readonly TileRef[]; credit?: {tile: TileRef; grams: number; filled: boolean};
  frame: Frame; cursors: Cursors; canvas: HTMLCanvasElement; aim?: FieldMark; guides: readonly FieldMark[];
}) {
  const {view, originX, originY} = frame;
  function mark(value: FieldMark, guide: boolean) {
    const x = (value.tile.x + .5) * TILE_SIZE - originX;
    const y = (value.tile.y + .5) * TILE_SIZE - originY;
    const horizontal = x < 0 ? '←' : x >= view.width ? '→' : '';
    const vertical = y < 0 ? '↑' : y >= view.height ? '↓' : '';
    const edge = horizontal || vertical;
    if (!guide && edge && !value.approaching) return null;
    const pin = guide || edge;
    const inset = TILE_SIZE / 2;
    const left = (pin ? Math.min(view.width - inset, Math.max(inset, x)) : x) * 100 / view.width;
    const top = (pin ? Math.min(view.height - inset, Math.max(inset, y)) : y) * 100 / view.height;
    // A guide one row below the aimed square would put its caption across the cursor.
    const fillAtTank = guide && value.action === 'can' && value.tile.x === FARM_SITES.tank.x && value.tile.y === FARM_SITES.tank.y;
    const captionBelow = fillAtTank || (guide && aim && aim.tile.y === value.tile.y - 1 && Math.abs(aim.tile.x - value.tile.x) < 4);
    const className = ['field-mark', guide ? 'guide' : 'aim', edge && 'edge', value.picked && 'picked',
      left < 25 && 'near-left', left > 75 && 'near-right', (top < 12 || captionBelow) && 'near-top', top > 88 && 'near-bottom'].filter(Boolean).join(' ');
    const cursor = value.picked || (!guide && !edge) ? cursors[value.invalid ? 'blocked' : 'ready'] : undefined;
    return <span key={guide ? value.label : 'aim'} class={className} aria-label={value.label} style={{...cursor, left: left + '%', top: top + '%',
      width: 100 * TILE_SIZE / view.width + '%', height: 100 * TILE_SIZE / view.height + '%'}}>
      {guide && follow && value.action ? <button class="guide-route" onClick={() => follow(value)}>
        {horizontal}{vertical} {value.label}{value.caption && <small>{value.caption}</small>}</button>
        : (edge || (guide && !value.picked)) && <span>{horizontal}{vertical} {value.label}</span>}
    </span>;
  }
  const {left, top, width, height} = canvas.style;
  return <div class="field-marks" style={{left, top, width, height}}>
    {(tapLiters !== undefined || notice) && <div class="field-status">
      {tapLiters !== undefined && <p class="tap-status">Tap open · {tapLiters} L left</p>}
      {notice && <p role="status">{notice}</p>}
    </div>}
    {picks?.map(tile => <i class="basket-pin" key={tile.x + ',' + tile.y} style={{
      left: ((tile.x + .5) * TILE_SIZE - originX) * 100 / view.width + '%',
      top: ((tile.y + .5) * TILE_SIZE - originY) * 100 / view.height + '%',
    }} />)}
    {credit && <span class="pick-weight" style={{
      left: ((credit.tile.x + .5) * TILE_SIZE - originX) * 100 / view.width + '%',
      top: (credit.tile.y * TILE_SIZE - originY) * 100 / view.height + '%',
    }}>{credit.filled && <b>Basket filled</b>}+{credit.grams} g</span>}
    {guides.map(g => mark(g, true))}{aim && mark(aim, false)}
  </div>;
}
