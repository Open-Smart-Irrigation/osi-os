import {defaultHeader, TUTORIAL_SCENARIO} from './core/scenario';
import {World} from './core/world';
import {createFarmRenderer} from './view/renderer';
import {FrameQuality, frameSlot} from './view/quality';

function startAnimation(draw: (elapsed: number, tier: FrameQuality['current']) => void) {
  const memory = (navigator as Navigator & {deviceMemory?: number}).deviceMemory;
  const quality = new FrameQuality(memory);
  let start: number | undefined;
  let lastSlot = -1;
  function frame(now: number) {
    start ??= now;
    const elapsed = now - start;
    const slot = frameSlot(elapsed, quality.current);
    if (slot > lastSlot) {
      const before = performance.now();
      const tier = quality.current;
      draw(elapsed, tier);
      quality.observe(now, performance.now() - before);
      lastSlot = frameSlot(elapsed, quality.current);
    }
    requestAnimationFrame(frame);
  }
  requestAnimationFrame(frame);
}

export async function bootDemo(mount: HTMLElement) {
  const params = new URLSearchParams(location.search);
  const reviewPhone = params.has('render-review') && params.has('phone');
  const scene = reviewPhone ? mount.appendChild(document.createElement('div')) : mount;
  if (reviewPhone) scene.id = 'farm-scene';
  const renderer = await createFarmRenderer(scene, new URL('generated/', document.baseURI));
  const header = defaultHeader('wp7');
  if (params.has('render-review')) {
    const {makeReview} = await import('./render-review');
    window.farmRenderReview = makeReview(renderer, header);
    if (reviewPhone) {
      const {createPhoneFrame} = await import('./ui/phone-frame');
      const slot = mount.appendChild(document.createElement('div'));
      slot.id = 'farm-phone';
      const phone = createPhoneFrame(slot, () => { slot.hidden = true; });
      const sample = window.farmRenderReview.frame('t1-noon');
      phone.updateClock(sample.now);
      const placeholder = phone.app.appendChild(document.createElement('p'));
      placeholder.className = 'phone-starting';
      placeholder.textContent = 'Phone pane reserved';
    }
    return;
  }
  const world = new World(header, TUTORIAL_SCENARIO);
  const baseline = world.viewModel(header.start);
  startAnimation((elapsed, tier) => renderer.render(baseline, elapsed, tier));
}
