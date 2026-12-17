import {Container, Sprite} from 'pixi.js';
import type {FarmAtlas} from './atlas';
import {CUE_MS, type ChoreCue} from './chore-cue';
import {TILE_SIZE, tileFoot, type followCamera, type ViewSize} from './camera';
import {tileAt} from './terrain';
import type {ViewModel} from './view-model';

type Camera = ReturnType<typeof followCamera>;
type Point = {x: number; y: number};

function sample(index: number, salt: number) {
  // Avalanche the index and stream separately so X and Y do not march together.
  let value = index ^ Math.imul(salt, 0x9e3779b9);
  value = Math.imul(value ^ (value >>> 16), 0x85ebca6b);
  value = Math.imul(value ^ (value >>> 13), 0xc2b2ae35);
  return ((value ^ (value >>> 16)) >>> 0) / 0x100000000;
}

function wrap(value: number, size: number) {
  return ((value % size) + size) % size;
}

export class Particles {
  readonly container = new Container();
  private readonly pool: Sprite[] = [];
  private used = 0;

  constructor(private readonly atlas: FarmAtlas) {}

  private emit(id: string, x: number, y: number, alpha: number) {
    const sprite = this.pool[this.used++] ??= this.container.addChild(new Sprite());
    sprite.texture = this.atlas.texture('effect.' + id);
    sprite.position.set(Math.floor(x), Math.floor(y));
    sprite.alpha = alpha;
    sprite.visible = true;
  }

  private chore(cue: ChoreCue, ms: number) {
    const t = (ms - cue.started) / CUE_MS;
    if (t < 0 || t >= 1) return;
    const target = tileFoot(cue.target);
    const hand = tileFoot(cue.player);
    hand.y -= 8;
    const alpha = Math.min(1, (1 - t) * 4);
    switch (cue.kind) {
      case 'harvest': {
        // The picked fruit lifts clear of its stake and arcs into the farmer's basket.
        const travel = Math.max(0, (t - .18) / .82);
        this.emit('tomato', target.x + (hand.x - target.x) * travel - 3,
          (target.y - 10) * (1 - travel) + hand.y * travel - 18 * Math.sin(Math.PI * t), alpha);
        break;
      }
      case 'pour':
        hand.x += 5 * Math.sign(target.x - hand.x);
        target.y += 4;
        for (let i = 0; i < 3; i++) {
          const drop = t * 1.7 - i * .19;
          if (drop < 0 || drop >= 1) continue;
          this.emit('pour-bead', hand.x + (target.x - hand.x) * drop,
            hand.y + (target.y - hand.y) * drop - 13 * drop * (1 - drop), alpha);
        }
        if (t > .55) this.emit('splash.' + Math.min(3, Math.floor((t - .55) * 9)), target.x - 2, target.y, alpha);
        break;
      case 'pump':
        this.emit('splash.' + Math.floor(t * 4), target.x - 4, target.y - 4, alpha);
        break;
      case 'tap':
        // A mechanical click at the tank outlet, including when the tank is dry.
        this.emit('click', target.x + 13, target.y - 11 - 3 * t, alpha);
        break;
    }
  }

  sync(vm: ViewModel, camera: Camera, view: ViewSize, ms: number, limit: number, wetEmitters: readonly Point[], cue?: ChoreCue) {
    const previous = this.used;
    this.used = 0;
    const width = view.width + TILE_SIZE;
    const height = view.height + TILE_SIZE;
    if (cue) this.chore(cue, ms);
    // A glint travels along each running lateral, then a bead falls from a real emitter.
    if (wetEmitters.length) {
      for (const segment of vm.dripLine) {
        if (!segment.wet || !(segment.connections & 8) || this.used >= limit) continue;
        const {x, y} = segment.at;
        const offset = wrap(Math.floor(ms / 65) + y * 7 - x * TILE_SIZE, 64);
        if (offset >= TILE_SIZE || (segment.connections === 8 && offset > 8)) continue;
        if (tileAt(vm.map, x, y)?.bed !== 'A') continue;
        this.emit('sheen.1', x * TILE_SIZE + offset, y * TILE_SIZE + 8, .85);
      }
    }
    for (let i = 0; i < wetEmitters.length && this.used < limit; i++) {
      const {x, y} = wetEmitters[i];
      if (x < camera.x - 4 || y < camera.y - 4 || x > camera.x + width || y > camera.y + height) continue;
      const phase = (Math.floor(ms / 90) + Math.floor(sample(i, 852) * 9)) % 9;
      if (phase < 3) this.emit('drip.' + phase, x, y + 1 + phase, .94);
      else if (phase === 3) this.emit('landing', x - 2, y + 4, .9);
    }

    if (vm.sky.raining) {
      // Streaks lean with the wind: they drift west as they fall, along their own slant.
      const intensity = Math.min(1, vm.sky.rainMmPerHour / 12);
      const count = Math.round(limit * (.50 + intensity * .30));
      const fall = .30 + intensity * .10;
      for (let i = 0; i < count && this.used < limit; i++) {
        const drop = ms * fall + sample(i, 3227) * height;
        const x = camera.x + wrap(sample(i, 429) * width - drop * .34, width);
        const y = camera.y + wrap(drop, height);
        this.emit('rain.' + (i % 3), x, y, .55 + intensity * .30);
      }
      // Small crowns on the ground; each lives four frames at a new place.
      const splashes = Math.round(count / 4);
      for (let i = 0; i < splashes && this.used < limit; i++) {
        const frame = Math.floor(ms / 70 + sample(i, 18) * 12);
        const location = i + 79 * Math.floor(frame / 4);
        this.emit('splash.' + frame % 4, camera.x + sample(location, 884) * width,
          camera.y + sample(location, 483) * height, .8);
      }
    }

    const {at, activity} = vm.player;
    const ground = tileAt(vm.map, Math.floor(at.x), Math.floor(at.y));
    if (!vm.sky.raining && activity === 'walk' && ground && (ground.surfaceBand === 'very-dry'
      || ground.surfaceBand === 'dry' || (ground.surfaceBand === null && ground.terrain !== 'grass'))) {
      const foot = tileFoot(at);
      for (let i = 0; i < 5 && this.used < limit; i++) {
        const age = (ms + i * 87) % 440 / 440;
        const drift = (sample(i, 844) - .5) * 20;
        this.emit('dust.' + Number(age > .4), foot.x + drift * age, foot.y + 3 - age * 5, (1 - age) * .56);
      }
    }

    for (let i = this.used; i < previous; i++) this.pool[i].visible = false;
  }
}
