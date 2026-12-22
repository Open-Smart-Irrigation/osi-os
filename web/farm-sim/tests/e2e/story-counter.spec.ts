import {expect, test, type Page} from '@playwright/test';
import {execFileSync} from 'node:child_process';
import {createHash} from 'node:crypto';
import {readFile} from 'node:fs/promises';
import {showZoneDevices} from './phone-fixture';

async function visibleField(page: Page) {
  return page.locator('.farm-canvas').evaluate(canvas => {
    const box = canvas.getBoundingClientRect();
    const width = innerWidth, height = innerHeight;
    if (Math.abs(box.width - width) > 4 || Math.abs(box.height - height) > 4) return 0;
    const covered = [...document.querySelectorAll(
      '#farm-ui > :not(.mobile-dock), .mobile-row > *, .field-mark > *, .pick-weight, .field-status > *',
    )]
      .filter(element => getComputedStyle(element).visibility === 'visible')
      .map(element => element.getBoundingClientRect())
      .filter(rect => rect.width > 0 && rect.height > 0);
    // Count the union of the visible controls, including captions and any new UI siblings.
    let area = 0;
    for (let y = 0; y < height; y++) {
      const row = covered.filter(rect => rect.top <= y && rect.bottom > y).sort((a, b) => a.left - b.left);
      let right = 0;
      for (const rect of row) {
        const end = Math.min(width, rect.right);
        area += Math.max(0, end - Math.max(right, rect.left));
        right = Math.max(right, end);
      }
    }
    return (box.width * box.height - area) / (width * height);
  });
}

async function farmPoint(page: Page, worldX: number, worldY: number) {
  return page.locator('.farm-canvas').evaluate((canvas: HTMLCanvasElement, [x, y]) => {
    const bounds = canvas.getBoundingClientRect();
    const [width, height] = canvas.dataset.view!.split('x').map(Number);
    const [cx, cy] = canvas.dataset.camera!.split(',').map(Number);
    return {x: bounds.left + (x - cx) * bounds.width / width,
      y: bounds.top + (y - cy) * bounds.height / height};
  }, [worldX, worldY]);
}

for (const mobile of [false, true]) {
  test.describe(mobile ? 'narrow touch market' : 'desktop market', () => {
    test.use(mobile
      ? {hasTouch: true, isMobile: true, deviceScaleFactor: 2, viewport: {width: 320, height: 568}}
      : {viewport: {width: 1280, height: 800}});

    test('follow Mara, weigh a sale and reload a purchased pack', async ({page}) => {
      const press = async (name: string | RegExp) => {
        const button = page.getByRole('button', {name});
        if (mobile) await button.tap();
        else await button.click();
      };
      await page.goto(mobile ? './index.html?android' : './index.html');
      await press('Start The Blue Crate');
      await expect(page.getByRole('dialog', {name: 'Mara'})).toBeVisible();
      await press('To the tank');
      if (!mobile) await expect(page.locator('.farm-canvas')).toBeFocused();
      const tank = await farmPoint(page, mobile ? 165 : 148, mobile ? 159 : 138);
      if (mobile) await page.touchscreen.tap(tank.x, tank.y);
      else await page.mouse.click(tank.x, tank.y);
      await press('Along the path');
      await expect(page.getByRole('button', {name: /Mara · Water seedling/})).toBeVisible();
      if (mobile) {
        for (const [width, height] of [[891, 412], [800, 1280], [390, 844], [320, 568]]) {
          await page.setViewportSize({width, height});
          await expect.poll(() => visibleField(page), {message: `${width}×${height} visible farm`}).toBeGreaterThan(.9);
          console.log(`${width}×${height}: ${(100 * await visibleField(page)).toFixed(1)}% visible farm`);
        }
      }
      await press(/Mara · Water seedling/);
      await press('Take the crate');
      if (mobile) await press('Tools');
      await expect(page.getByRole('button', {name: 'Basket', exact: true})).toHaveAttribute('aria-pressed', 'true');
      if (mobile) await press('Tools');
      for (const picked of [0, 27, 54, 81]) {
        await expect(page.getByRole('button', {name: /Mara · Pick tomatoes/})).toContainText(`${picked}/100 g`);
        await press(/Mara · Pick tomatoes/);
      }
      await press('Go on');
      await press(/Deni · Counter/);
      await press('Put it on the scale');
      const stall = page.getByRole('dialog', {name: 'Deni’s counter'});
      await expect(stall).toContainText('108 g tomatoes');
      const weight = stall.getByLabel('Tomatoes to weigh (g)');
      await weight.fill('');
      await expect(weight).toHaveValue('');
      await expect(stall.getByRole('button', {name: 'Weigh sale'})).toBeDisabled();
      await weight.fill('108');
      await press('Weigh sale');
      await expect(stall).toContainText('Sell 108 g for 10.80 credits');
      await press('Cancel');
      await expect(stall).toContainText('108 g tomatoes');
      await press('Weigh sale');
      await press('Confirm');
      await expect(stall).toContainText('10.80 credits');
      await expect(stall).toContainText('That’s a basket. The kitchen will need a crate soon.');
      await expect(stall).toContainText('0 g tomatoes');
      await press('Buy');
      await press('Review purchase');
      await press('Confirm');
      await expect(stall).toContainText('8.80 credits');
      await expect(stall).toContainText('8 seedlings on hand');

      await page.reload();
      await press(/Resume story/);
      await press('Field book');
      const book = page.getByRole('dialog', {name: 'Field book'});
      await expect(book).toContainText('8.80 credits · 0 g to sell · 8 seedlings');
      await press('Go to Deni’s counter');
      await expect(stall).toContainText('8.80 credits');
      await expect(stall.getByRole('button', {name: 'Weigh sale'})).toBeDisabled();
    });
  });
}

test('Deni accepts an early sale while the first basket is still short', async ({page}) => {
  await page.setViewportSize({width: 320, height: 568});
  await page.goto('./index.html?android');
  const press = (name: string | RegExp) => page.getByRole('button', {name, exact: typeof name === 'string'}).click();
  await press('Start The Blue Crate');
  await press('To the tank');
  await press(/Mara · Fill can/);
  await press('Along the path');
  await press(/Mara · Water seedling/);
  await press('Take the crate');
  await press(/Mara · Pick tomatoes/);
  await expect(page.getByRole('button', {name: /Mara · Pick tomatoes/})).toContainText('27/100 g');
  await press('Field book');
  await press('Go to Deni’s counter');
  await press('Put it on the scale');
  await press('Weigh sale');
  await press('Confirm');
  const stall = page.getByRole('dialog', {name: 'Deni’s counter'});
  await expect(stall).toContainText('2.70 credits');
  await expect(stall).toContainText('I’ll slice those for lunch. The kitchen will ask for a crate later.');
});

test('compact chores keep navigation in place and show water feedback on the field', async ({page}) => {
  await page.setViewportSize({width: 320, height: 568});
  await page.goto('./index.html?android&practice');
  const button = (name: string) => page.getByRole('button', {name, exact: true});
  await button('Actions').click();
  const routes = button('Go to…');
  await expect(routes).toBeVisible();
  const initial = await routes.boundingBox();
  await routes.click();
  await button('Pump').click();
  const notice = page.locator('.field-status').getByRole('status');
  await expect(notice).toHaveText('Pumping water into the tank.');
  await button('Actions').click();
  expect(await routes.boundingBox()).toEqual(initial);
  await expect(button('Open tap')).toBeHidden();
  await routes.click();
  await button('Open tap').click();
  const tap = page.locator('.tap-status');
  await expect(tap).toHaveText(/Tap open · \d+ L left/);
  await expect.poll(() => visibleField(page)).toBeGreaterThan(.9);
  await button('Actions').click();
  expect(await routes.boundingBox()).toEqual(initial);
  await routes.click();
  await button('Close tap').click();
  await expect(tap).toBeHidden();
  await expect(notice).toHaveText('Tap closed.');
  await button('Actions').click();
  await routes.click();
  await button('Feel soil').click();
  await expect(notice).toHaveText(/^The soil feels /);
});

test('Mara responds to a tank the player drained, and bedtime gives the next job', async ({page}) => {
  await page.setViewportSize({width: 1280, height: 800});
  await page.goto('./index.html');
  const replay = await storyReplay(page, [
    'run.apply({kind:"storyRead", beat:"tank", place:"farm"});',
    'queueWalk(run, START_TILE, {x:8,y:9});',
    'run.apply({kind:"interact", tile:{x:9,y:10}});',
    'advanceUntil(run, evening);',
    'run.apply({kind:"interact", tile:{x:9,y:10}});',
    'run.step(0);',
    'if (run.viewModel().water.tankLiters !== 0) throw new Error("Fixture did not drain the tank");',
  ]);
  const button = (name: string) => page.getByRole('button', {name, exact: true});
  await page.getByLabel('Load replay').setInputFiles(replay);
  await button('Field book').click();
  await button('Talk to Mara').click();
  await expect(page.getByRole('dialog', {name: 'Mara'})).toContainText('Tank’s empty. Check the well');
  await button('Back to the plot').click();
  await button('Sleep').click();
  const bedtime = page.getByRole('region', {name: 'Bedtime card'});
  await expect(bedtime).toContainText('The tank is empty. Work the pump before you water again.');
  await button('Wake at 05:50').click();
  await expect(page.locator('.clock-face b')).toContainText('Day 2');
});

test('a weighed harvest buys a soil probe and raises the OSI phone in the same chapter', async ({page}) => {
  await page.setViewportSize({width: 1280, height: 800});
  await page.goto('./index.html');
  const press = (name: string | RegExp) => page.getByRole('button', {name, exact: typeof name === 'string'}).click();
  await press('Start The Blue Crate');
  await press('To the tank');
  await press(/Basket/);
  const point = (x: number, y: number) => farmPoint(page, (x + .5) * 16, (y + .5) * 16);
  for (const [index, y] of [9, 8, 7].entries()) {
    const first = await point(12, y), last = await point(19, y);
    await page.mouse.move(first.x, first.y);
    await page.mouse.down();
    await page.mouse.move(last.x, last.y, {steps: 14});
    await page.mouse.up();
    await expect(page.getByTestId('picked')).toHaveText(((index + 1) * .216).toFixed(2), {timeout: 12000});
  }
  await press('Field book');
  await press('Go to Deni’s counter');
  await press('Put it on the scale');
  const stall = page.getByRole('dialog', {name: 'Deni’s counter'});
  await press('Weigh sale');
  await press('Confirm');
  await expect(stall).toContainText('64.80 credits');
  await press('Buy');
  await stall.getByText('Soil kit · 60.00 credits', {exact: true}).click();
  await press('Review soil kit');
  await press('Confirm');
  await expect(stall).toContainText('Installation');
  await expect(stall).toContainText('4.80 credits');
  await press('Back to farm');
  const raise = page.getByRole('dialog', {name: 'Mara'}).getByRole('button', {name: 'Raise the phone'});
  await expect(raise).toBeVisible({timeout: 20000});
  await raise.click();
  const phone = page.frameLocator('iframe[title="OSI OS phone"]');
  await expect(phone.getByRole('heading', {name: 'Tomato bed', exact: true})).toBeVisible();
  await showZoneDevices(phone, 'en');
  await expect(phone.getByText(/Bed soil probe/).first()).toBeVisible();
  await press('Lower phone');
  await expect(page.locator('iframe[title="OSI OS phone"]')).toBeHidden();
  await press('Go to…');
  await press('Locate probe');
  await expect(page.locator('.field-mark[aria-label="Bed A · Probe"]')).toBeVisible();
  await expect(page.getByRole('button', {name: 'Mara · Fill can'})).toBeHidden();
});

test('a narrow counter remembers the smaller promise and protects it from replay replacement', async ({page}) => {
  await page.setViewportSize({width: 320, height: 568});
  await page.goto('./index.html?android');
  const replay = await storyReplay(page, [
    'advanceUntil(run, run.marketHours().bookingOpen);',
  ]);
  const button = (name: string | RegExp) => page.getByRole('button', {name, exact: typeof name === 'string'});
  await page.getByLabel('Load replay').setInputFiles(replay);
  await button('Field book').click();
  await button('Go to Deni’s counter').click();
  await button('Put it on the scale').click();
  const promise = page.getByLabel('Promise for the kitchen (g)');
  await promise.fill('450');
  await button('Review promise').click();
  await button('Confirm').click();
  await expect(page.getByText('0 / 450 g delivered')).toBeVisible();
  await button('Back to farm').click();
  await button('Field book').click();
  const book = page.getByRole('dialog', {name: 'Field book'});
  await expect(book).toContainText('0 of 450 g delivered');
  await expect(book).toContainText('Promises close Day 13 · 20:00');
  await button('Go to Deni’s counter').click();
  await expect(promise).toHaveValue('450');
  await page.reload();
  await page.getByLabel('Load replay').setInputFiles(replay);
  await expect(page.getByRole('dialog', {name: 'Replace saved story'})).toBeVisible();
  await button('Keep saved story').click();
  await button(/Resume story/).click();
  await button('Field book').click();
  await expect(book).toContainText('0 of 450 g delivered');
  await button('Keep this place').click();
  await expect(book).toContainText('Saved on this device.');
  await page.getByLabel('Load replay').setInputFiles({
    name: 'broken.json', mimeType: 'application/json', buffer: Buffer.from('{"header":{"build":"foreign"}}'),
  });
  await expect(book).toContainText('This replay was made with a different game build.');
  await expect(book).not.toContainText('Saved on this device.');
  await button('Go to Deni’s counter').click();
  await button('Leave it open').click();
  await button('Confirm').click();
  await expect(promise).toHaveValue('');
  await expect(page.getByText(/I won’t put it on the kitchen’s sheet yet/)).toBeVisible();
});

test('practice autosave protects the earlier slot from fresh and imported runs', async ({page}) => {
  await page.goto('./index.html');
  const book = page.getByRole('dialog', {name: 'Field book'});
  const button = (name: string | RegExp) => page.getByRole('button', {name, exact: typeof name === 'string'});
  const readSlot = () => savedPlace(page, false);
  await button('Keep this place').click();
  await expect(book).toContainText('Saved on this device.');
  const previous = await readSlot();
  expect(previous).not.toBeNull();

  await page.reload();
  await button('Back to farm').click();
  await page.keyboard.down('ArrowRight');
  await page.waitForTimeout(250);
  await page.keyboard.up('ArrowRight');
  await page.evaluate(() => window.dispatchEvent(new Event('pagehide')));
  expect(await readSlot()).toBe(previous);
  await page.evaluate(() => window.dispatchEvent(new Event('farmback', {cancelable: true})));
  await expect(page.getByRole('dialog', {name: 'Replace saved practice farm?'})).toBeVisible();
  await button('Cancel').click();
  expect(await readSlot()).toBe(previous);

  await page.reload();
  const replay = JSON.parse(previous!).replay;
  replay.header.hints = false;
  replay.log = [{tick: 0, seq: 1, cmd: {kind: 'move', dx: 1, dy: 0}}];
  replay.cursor.seq = 1;
  await page.getByLabel('Load replay').setInputFiles({
    name: 'practice.json', mimeType: 'application/json', buffer: Buffer.from(JSON.stringify(replay)),
  });
  await expect(book).toBeHidden();
  await page.evaluate(() => window.dispatchEvent(new Event('pagehide')));
  expect(await readSlot()).toBe(previous);
  await button('Field book').click();
  await button('Keep this place').click();
  await expect(page.getByRole('dialog', {name: 'Replace saved practice farm?'})).toBeVisible();
  await button('Replace saved farm').click();
  await expect(book).toContainText('Saved on this device.');
  expect(await readSlot()).not.toBe(previous);
});

test('closing the book discards a delayed replay selection', async ({page}) => {
  await page.addInitScript(() => {
    File.prototype.text = () => new Promise(resolve => {
      window.addEventListener('finish-test-replay', () => resolve('{"header":{"build":"foreign"}}'), {once: true});
    });
  });
  await page.goto('./index.html');
  const book = page.getByRole('dialog', {name: 'Field book'});
  await page.getByLabel('Load replay').setInputFiles({
    name: 'delayed.json', mimeType: 'application/json', buffer: Buffer.from('{}'),
  });
  await book.getByRole('button', {name: 'Back to farm'}).click();
  await page.getByRole('button', {name: 'Field book', exact: true}).click();
  await page.evaluate(() => new Promise<void>(resolve => {
    window.dispatchEvent(new Event('finish-test-replay'));
    requestAnimationFrame(() => requestAnimationFrame(() => resolve()));
  }));
  await expect(book).not.toContainText('This replay was made with a different game build.');
  await expect(book.getByRole('status')).toHaveCount(0);
});

const fixtureApproach = 'function approach(tile) { while (!isClose(run.viewModel().player.at,tile)) { const move = routeStep(run.viewModel().map,run.viewModel().player.at,tile,true); if (!move) throw Error("No route"); run.apply({kind:"move",...move}); run.step(0); } }';

async function storyReplay(page: Page, actions: string[], practice = false, pace = 300) {
  const entry = await page.locator('script[type=module]').getAttribute('src');
  const build = entry!.split('/').pop()!;
  const buffer = execFileSync(process.execPath, ['--import', 'tsx', '--input-type=module', '-e', [
    'import {createRun} from "./src/core/replay.ts";',
    'import {defaultHeader, defaultStoryHeader} from "./src/core/scenario.ts";',
    'import {FARM_SITES, START_TILE, STORY_SITES} from "./src/core/map.ts";',
    'import {isClose, routeStep} from "./src/input/mapping.ts";',
    'import {DAY_MS, HOUR_MS, localDayStart, MINUTE_MS} from "./src/core/time.ts";',
    'import {advanceUntil, evening, house, queueWalk} from "./tests/integration/run-replay-session.ts";',
    `const run = createRun({...${practice ? 'defaultHeader' : 'defaultStoryHeader'}(process.argv[1]), pace: ${pace}});`,
    ...actions,
    'process.stdout.write(JSON.stringify(run.save()));',
  ].join(' '), build]);
  return {name: 'chapter.json', mimeType: 'application/json', buffer};
}

for (const choice of ['Mara first', 'Fill first']) {
  test(`the shared well keeps the ${choice.toLowerCase()} choice through resume`, async ({page}) => {
    await page.setViewportSize({width: 360, height: 640});
    await page.goto('./index.html?android');
    const replay = await storyReplay(page, [
      'run.apply({kind:"storyRead",place:"farm",beat:"tank"}); run.step(0);',
      'advanceUntil(run, localDayStart(run.now) + 6*DAY_MS + 9*HOUR_MS + 52*MINUTE_MS);',
      'queueWalk(run, START_TILE, {x:39,y:13});',
      'run.step(0);',
    ], false, 75);
    const button = (name: string | RegExp) => page.getByRole('button', {name, exact: typeof name === 'string'});
    const talk = async () => {
      await button('Field book').click();
      await button('Talk to Mara').click();
      await expect(button(choice)).toBeVisible();
    };
    await page.getByLabel('Load replay').setInputFiles(replay);
    await talk();
    if (choice === 'Fill first') {
      await page.locator('#farm-scene canvas').evaluate((canvas: HTMLCanvasElement) => {
        const focus = canvas.focus.bind(canvas);
        canvas.focus = options => {
          focus(options);
          canvas.focus = focus;
          queueMicrotask(() => {
            window.dispatchEvent(new Event('blur'));
            document.body.dataset.wellBlur = 'delivered';
          });
        };
      });
    }
    await button(choice).click();
    if (choice === 'Mara first') {
      await expect(page.getByText('Waiting for Mara', {exact: true})).toBeVisible();
      await page.reload();
      await button(/Resume story/).click();
      await talk();
      await button(choice).click();
      await expect(page.getByText('Waiting for Mara', {exact: true})).toBeVisible();
      await expect(page.getByText('Waiting for Mara', {exact: true})).toBeHidden();
    } else {
      await expect(page.locator('body')).toHaveAttribute('data-well-blur', 'delivered');
      await expect(page.locator('.field-status').getByText('10 L collected.', {exact: true})).toBeVisible();
    }
    await expect.poll(async () => {
      const slot = JSON.parse((await savedPlace(page, true))!);
      return slot.replay.log.filter(({cmd}: {cmd: {kind: string; beat?: string}}) =>
        cmd.kind === 'storyRead' && cmd.beat === 'well').length;
    }).toBe(1);
    const slot = JSON.parse((await savedPlace(page, true))!);
    const record = slot.replay.log.find(({cmd}: {cmd: {beat?: string}}) => cmd.beat === 'well');
    if (choice === 'Mara first') {
      expect(slot.replay.cursor.tick - record.tick).toBe(80);
    } else {
      expect(slot.replay.log.at(-1).cmd).toMatchObject({kind: 'useTool', tool: 'can', tile: {x: 39, y: 12}});
    }
    await page.reload();
    await button(/Resume story/).click();
    await button('Field book').click();
    await button('Talk to Mara').click();
    await expect(page.getByRole('dialog', {name: 'Mara'})).toBeVisible();
    await expect(button(choice)).toBeHidden();
  });
}

test('an open order weighs available tomatoes and ends without an errand for the missing crate', async ({page}) => {
  await page.setViewportSize({width: 320, height: 568});
  await page.goto('./index.html?android');
  const replay = await storyReplay(page, [
    'advanceUntil(run, run.marketHours().deliveryOpen);',
    'queueWalk(run, START_TILE, {x:11,y:8});',
    'run.apply({kind:"useTool", tool:"basket", tile:{x:12,y:8}});',
    'run.step(0);',
  ]);
  const button = (name: string) => page.getByRole('button', {name, exact: true});
  await page.getByLabel('Load replay').setInputFiles(replay);
  await button('Field book').click();
  await button('Go to Deni’s counter').click();
  await button('Put it on the scale').click();
  const counter = page.getByRole('dialog', {name: 'Deni’s counter'});
  await expect(button('Weigh sale')).toHaveCount(0);
  await button('Weigh for the kitchen').click();
  await button('Confirm').click();
  await button('Finish delivery').click();
  await button('Confirm').click();
  await expect(counter).toContainText('I can use these. Same arrangement next week?');
  await expect(counter).not.toContainText('Good. I can use these today.');
  await expect(counter).not.toContainText('Nothing today');
  await button('See Mara at her table').click();
  await expect(page.getByRole('dialog', {name: 'Mara'})).toContainText('I’ll put this bolt back in the tin.');
});

for (const fullDelivery of [true, false]) {
  test(`the repaired handle is still in the ${fullDelivery ? 'fulfilled' : 'short'} order report after resume`, async ({page}) => {
    await page.goto('./index.html?android');
    const expected = fullDelivery ? 27 : 100;
    const replay = await storyReplay(page, [
      fixtureApproach,
      'run.apply({kind:"storyRead",place:"farm",beat:"tank"}); run.step(0);',
      'approach(FARM_SITES.tank); run.apply({kind:"useTool",tool:"can",tile:FARM_SITES.tank}); run.step(0);',
      'run.apply({kind:"storyRead",place:"farm",beat:"seedling"}); run.step(0);',
      'approach(STORY_SITES.transplant); run.apply({kind:"useTool",tool:"can",tile:STORY_SITES.transplant}); run.step(0);',
      'run.apply({kind:"storyRead",place:"farm",beat:"crate"}); run.step(0);',
      'if (!run.storyHasRead("crate")) throw Error("Crate setup failed");',
      'advanceUntil(run,run.marketHours().bookingOpen); approach(STORY_SITES.market);',
      `run.apply({kind:"promiseDelivery",grams:${expected},quote:run.marketView().quote}); run.step(0);`,
      'advanceUntil(run,run.marketHours().deliveryOpen);',
      'const ripe = run.viewModel().plants.find(plant => plant.ripeKg > 0); approach(ripe.at);',
      'run.apply({kind:"useTool",tool:"basket",tile:ripe.at}); run.step(0); approach(STORY_SITES.market);',
      'run.apply({kind:"deliverProduce",grams:27,quote:run.marketView().quote}); run.step(0);',
      'run.apply({kind:"finishDelivery",quote:run.marketView().quote}); run.step(0);',
      'approach(STORY_SITES.maraMarket); run.apply({kind:"storyRead",place:"mara",beat:"repair"}); run.step(0);',
      'advanceUntil(run,run.header.start+14*DAY_MS);',
    ]);
    const report = page.getByRole('region', {name: 'Slice report'});
    const checkReport = async () => {
      await expect(report).toContainText(`27 of ${expected} g delivered`);
      await expect(report).toContainText('Mara bolted the handle back onto the blue crate.');
    };
    await page.getByLabel('Load replay').setInputFiles(replay);
    await checkReport();
    await page.reload();
    await page.getByRole('button', {name: /Resume story/}).click();
    await checkReport();
  });
}

const savedPlace = (page: Page, story: boolean) => page.evaluate(isStory => new Promise<string | null>((resolve, reject) => {
  const build = (document.querySelector('script[type=module]') as HTMLScriptElement).src.split('/').pop();
  const slot = 'osi-farm.place.' + build + (isStory ? '.blue-crate' : '');
  const open = indexedDB.open('osi-farm', 1);
  open.onerror = () => reject(open.error);
  open.onsuccess = () => {
    const db = open.result;
    const query = db.transaction('places').objectStore('places').get(slot);
    query.onerror = () => { db.close(); reject(query.error); };
    query.onsuccess = () => { db.close(); resolve(query.result?.value ?? null); };
  };
}), story);

async function denyPlaceWrites(page: Page) {
  await page.evaluate(() => {
    const write = IDBObjectStore.prototype.put;
    IDBObjectStore.prototype.put = function (value, key) {
      if (this.name === 'places') throw new DOMException('Test quota failure', 'QuotaExceededError');
      return write.call(this, value, key);
    };
    window.addEventListener('restore-test-storage', () => { IDBObjectStore.prototype.put = write; }, {once: true});
  });
}

async function denyStoryReads(page: Page) {
  await page.evaluate(() => {
    const get = IDBObjectStore.prototype.get;
    IDBObjectStore.prototype.get = function (key) {
      if (this.name === 'places' && String(key).endsWith('.blue-crate')) {
        throw new DOMException('Read refused', 'SecurityError');
      }
      return get.call(this, key);
    };
    window.addEventListener('restore-test-read', () => { IDBObjectStore.prototype.get = get; }, {once: true});
  });
}

async function moveFarm(page: Page, direction: 'ArrowLeft' | 'ArrowRight' | 'ArrowDown') {
  const book = page.getByRole('dialog', {name: 'Field book'});
  const fieldBook = page.getByRole('button', {name: 'Field book', exact: true});
  const [dx, dy] = {ArrowLeft: [-1, 0], ArrowRight: [1, 0], ArrowDown: [0, 1]}[direction];
  // Read the replay before provoking a save. The second tab's animation frames
  // can be throttled, so elapsed wall time alone cannot prove it sent a move.
  await expect.poll(async () => {
    await page.keyboard.down(direction);
    try {
      await page.evaluate(() => new Promise<void>(resolve => {
        const started = performance.now();
        const tick = () => performance.now() - started >= 220 ? resolve() : requestAnimationFrame(tick);
        requestAnimationFrame(tick);
      }));
    } finally {
      await page.keyboard.up(direction);
    }
    await fieldBook.click();
    const download = page.waitForEvent('download');
    await book.getByRole('button', {name: 'Save replay'}).click();
    const replay = JSON.parse(await readFile((await (await download).path())!, 'utf8'));
    await book.getByRole('button', {name: 'Back to farm'}).click();
    return replay.log.at(-1)?.cmd;
  }).toMatchObject({kind: 'move', dx, dy});
}

for (const loserLeavesFirst of [true, false]) {
  test(`a departed story tab can export its latest move after losing the slot (${loserLeavesFirst ? 'loser first' : 'winner first'})`, async ({page, context}) => {
    const fieldBook = (tab: Page) => tab.getByRole('button', {name: 'Field book', exact: true});
    const book = (tab: Page) => tab.getByRole('dialog', {name: 'Field book'});
    const winner = await context.newPage();
    await winner.goto('./index.html');
    const initial = await storyReplay(winner, ['advanceUntil(run, run.header.start+DAY_MS);']);
    await winner.getByLabel('Load replay').setInputFiles(initial);
    await expect(book(winner)).toBeHidden();
    await expect.poll(() => savedPlace(winner, true)).not.toBeNull();

    await page.goto('./index.html');
    await page.getByRole('button', {name: /Resume story/}).click();
    await expect(book(page)).toBeHidden();

    await moveFarm(winner, 'ArrowRight');
    await fieldBook(winner).click();
    await book(winner).getByRole('button', {name: 'Keep this place'}).click();
    await expect(book(winner).getByRole('status')).toHaveText('Saved on this device.');
    const before = (await savedPlace(winner, true))!;
    expect(JSON.parse(before).replay.log.at(-1).cmd).toMatchObject({kind: 'move', dx: 1, dy: 0});

    await moveFarm(page, 'ArrowDown');
    await page.evaluate(() => {
      Object.defineProperty(document, 'hidden', {value: true, configurable: true});
      document.dispatchEvent(new Event('visibilitychange'));
    });
    await expect(book(page).getByRole('status')).toContainText('The saved place changed');
    await book(page).getByRole('button', {name: 'Back to farm'}).click();
    await moveFarm(page, 'ArrowLeft');

    const observer = await context.newPage();
    await observer.goto('./index.html');
    for (const tab of loserLeavesFirst ? [page, winner] : [winner, page]) await tab.goto('about:blank');
    await expect.poll(() => savedPlace(observer, true)).not.toBe(before);
    const saved = (await savedPlace(observer, true))!;
    expect(JSON.parse(saved).replay.log.at(-1).cmd).toMatchObject({kind: 'move', dx: 1, dy: 0});
    await observer.close();
    const recovered = await context.newPage();
    await recovered.goto('./index.html');
    await recovered.getByRole('button', {name: /Resume story/}).click();
    await fieldBook(recovered).click();
    const drafts = book(recovered).getByRole('group', {name: 'Recovery replays'});
    const exportDraft = drafts.getByRole('button', {name: 'Export replay', exact: true});
    await expect(exportDraft).toHaveCount(1);
    const download = recovered.waitForEvent('download');
    await exportDraft.click();
    const replay = JSON.parse(await readFile((await (await download).path())!, 'utf8'));
    expect(replay.log.at(-1).cmd).toMatchObject({kind: 'move', dx: -1, dy: 0});
    expect(await savedPlace(recovered, true)).toBe(saved);
  });
}

async function holdNextStoryRead(page: Page) {
  await page.evaluate(() => {
    const get = IDBObjectStore.prototype.get;
    IDBObjectStore.prototype.get = function (key) {
      const request = get.call(this, key);
      if (this.name !== 'places' || this.transaction.mode !== 'readonly' || !String(key).endsWith('.blue-crate')) return request;
      IDBObjectStore.prototype.get = get;
      Object.defineProperty(request, 'onsuccess', {set(handler: (e: Event) => void) {
        request.addEventListener('success', event => {
          document.body.dataset.readHeld = 'true';
          window.addEventListener('release-story-read', () => handler.call(request, event), {once: true});
        }, {once: true});
      }});
      return request;
    };
  });
}

test('a replacement race leaves the finished story and the competing save intact', async ({page, context}) => {
  await page.goto('./index.html');
  const completed = await storyReplay(page, ['advanceUntil(run, run.header.start+14*DAY_MS);']);
  await page.getByLabel('Load replay').setInputFiles(completed);
  const report = page.getByRole('heading', {name: /Farm report/});
  await expect(report).toBeVisible();
  await expect.poll(() => savedPlace(page, true)).not.toBeNull();
  const next = await storyReplay(page, ['advanceUntil(run, run.header.start+DAY_MS);']);

  await page.getByRole('button', {name: 'Start again'}).click();
  const replace = page.getByRole('dialog', {name: 'Replace saved story'});
  await expect(replace).toBeVisible();
  await holdNextStoryRead(page);
  await replace.getByRole('button', {name: 'Start a new story'}).click();
  await expect(page.locator('body')).toHaveAttribute('data-read-held', 'true');
  const rival = await context.newPage();
  await rival.goto('./index.html');
  await rival.getByLabel('Load replay').setInputFiles(next);
  await rival.getByRole('button', {name: 'Replace with this replay'}).click();
  await expect.poll(async () => JSON.parse((await savedPlace(rival, true))!).stamp).toMatch(/^D2\b/);
  const competing = await savedPlace(rival, true);
  await page.evaluate(() => window.dispatchEvent(new Event('release-story-read')));

  await expect(page.getByRole('alert')).toContainText('saved place changed');
  expect(await savedPlace(rival, true)).toBe(competing);
  await replace.getByRole('button', {name: 'Keep saved story'}).click();
  await expect(report).toBeVisible();
  const log = page.waitForEvent('download');
  await page.getByRole('button', {name: 'Export log'}).click();
  expect((await log).suggestedFilename()).toBe('farm-log.jsonl');
});

for (const initiallyEmpty of [false, true]) {
  test(`the ${initiallyEmpty ? 'first story save' : 'story replay import'} can retry after a competing tab writes`, async ({page, context}) => {
    await page.goto('./index.html');
    const fixture = (days: number) => storyReplay(page, [`advanceUntil(run, run.header.start+${days}*DAY_MS);`]);
    const replace = page.getByRole('dialog', {name: 'Replace saved story'});
    const rival = await context.newPage();
    if (!initiallyEmpty) {
      await page.getByLabel('Load replay').setInputFiles(await fixture(1));
      await expect.poll(() => savedPlace(page, true)).not.toBeNull();
      await page.getByRole('button', {name: 'Field book', exact: true}).click();
      await page.getByLabel('Load replay').setInputFiles(await fixture(3));
      await expect(replace).toBeVisible();
    }
    const rivalReplay = await fixture(2);
    const action = initiallyEmpty ? 'Start a new story' : 'Replace with this replay';
    await holdNextStoryRead(page);
    await (initiallyEmpty ? page.getByRole('button', {name: 'Start The Blue Crate'})
      : replace.getByRole('button', {name: action, exact: true})).click();
    await expect(page.locator('body')).toHaveAttribute('data-read-held', 'true');

    await rival.goto('./index.html');
    await rival.getByLabel('Load replay').setInputFiles(rivalReplay);
    if (!initiallyEmpty) await rival.getByRole('button', {name: 'Replace with this replay'}).click();
    await expect.poll(async () => JSON.parse((await savedPlace(rival, true))!).stamp).toMatch(/^D3\b/);
    const competing = await savedPlace(rival, true);
    await page.evaluate(() => window.dispatchEvent(new Event('release-story-read')));
    await expect(replace.getByRole('alert')).toContainText('saved place changed');
    expect(await savedPlace(rival, true)).toBe(competing);
    await replace.getByRole('button', {name: action, exact: true}).click();
    await expect(replace).toBeHidden();
    await expect.poll(async () => JSON.parse((await savedPlace(rival, true))!).stamp)
      .toMatch(initiallyEmpty ? /^D1\b/ : /^D4\b/);
  });
}

test('an active story can explicitly import without saving when its outgoing checkpoint fails', async ({page}) => {
  await page.goto('./index.html');
  const dayTwo = await storyReplay(page, ['advanceUntil(run, run.header.start+DAY_MS);']);
  await page.getByLabel('Load replay').setInputFiles(dayTwo);
  const book = page.getByRole('dialog', {name: 'Field book'});
  await expect(book).toBeHidden();
  await expect.poll(() => savedPlace(page, true)).not.toBeNull();
  const saved = await savedPlace(page, true);
  await moveFarm(page, 'ArrowRight');
  await page.getByRole('button', {name: 'Field book', exact: true}).click();
  const later = await storyReplay(page, [
    'advanceUntil(run, evening+2*DAY_MS);',
    'queueWalk(run, START_TILE, house); run.step(0);',
  ]);
  await denyStoryReads(page);
  await page.getByLabel('Load replay').setInputFiles(later);
  const offer = page.getByRole('dialog', {name: 'Replace saved story'});
  await expect(offer.getByRole('button', {name: 'Save replay'})).toBeVisible();
  await offer.getByRole('button', {name: 'Play without saving'}).click();
  await expect(book).toBeHidden();
  await expect(offer).toBeHidden();
  await page.evaluate(() => window.dispatchEvent(new Event('restore-test-read')));
  await page.getByRole('button', {name: 'Sleep', exact: true}).click();
  const bedtime = page.getByRole('region', {name: 'Bedtime card'});
  await expect(bedtime).toContainText('not saved on this device');
  const viewport = page.viewportSize()!;
  await page.setViewportSize({width: 740, height: 320});
  const bedtimeDownload = page.waitForEvent('download');
  await bedtime.getByRole('button', {name: 'Save replay'}).click();
  const exported = await bedtimeDownload;
  expect(exported.suggestedFilename()).toBe('farm-replay.json');
  const sleepReplay = JSON.parse(await readFile((await exported.path())!, 'utf8'));
  expect(sleepReplay.log.at(-1).cmd.kind).toBe('sleep');
  const wake = bedtime.getByRole('button', {name: 'Wake at 05:50'});
  await wake.scrollIntoViewIfNeeded();
  await expect(wake).toBeInViewport();
  await wake.click();
  await page.setViewportSize(viewport);
  await page.getByRole('button', {name: 'Field book', exact: true}).click();
  await expect(book.getByRole('status')).toContainText('not saved on this device');
  const download = page.waitForEvent('download');
  await book.getByRole('button', {name: 'Save replay'}).click();
  const replay = JSON.parse(await readFile((await (await download).path())!, 'utf8'));
  expect(replay.cursor.simNow - replay.header.start).toBeGreaterThan(2 * 86_400_000);
  await page.evaluate(() => window.dispatchEvent(new Event('pagehide')));
  expect(await savedPlace(page, true)).toBe(saved);
});

for (const denyDraftAccess of [true, false]) {
  test(`play without saving exports the outgoing checkpoint without replacing the slot (${denyDraftAccess ? 'draft access denied' : 'writable draft'})`, async ({page, context}) => {
    await page.goto('./index.html');
    await page.getByLabel('Load replay').setInputFiles(await storyReplay(page, [
      'advanceUntil(run, run.header.start+DAY_MS);',
    ]));
    const book = page.getByRole('dialog', {name: 'Field book'});
    await expect(book).toBeHidden();
    const before = await savedPlace(page, true);
    expect(before).not.toBeNull();
    await moveFarm(page, 'ArrowRight');
    await page.getByRole('button', {name: 'Field book', exact: true}).click();
    const later = await storyReplay(page, ['advanceUntil(run, run.header.start+2*DAY_MS);']);
    await denyPlaceWrites(page);
    await page.evaluate(() => window.dispatchEvent(new Event('pagehide')));
    await expect(book.getByRole('status')).toContainText('Could not save on this device');
    await page.getByLabel('Load replay').setInputFiles(later);
    const confirm = page.getByRole('dialog', {name: 'Replace saved story'});
    const play = confirm.getByRole('button', {name: 'Play without saving'});
    if (denyDraftAccess) await page.evaluate(() => {
      const descriptor = Object.getOwnPropertyDescriptor(window, 'localStorage')!;
      Object.defineProperty(window, 'localStorage', {configurable: true, get() {
        throw new DOMException('Site storage unavailable', 'SecurityError');
      }});
      window.addEventListener('restore-test-drafts', () => {
        Object.defineProperty(window, 'localStorage', descriptor);
      }, {once: true});
    });
    await play.click();
    if (denyDraftAccess) {
      await expect(confirm.getByRole('alert')).toContainText('Could not preserve the outgoing recovery replay');
      const offered = page.waitForEvent('download');
      await confirm.getByRole('button', {name: 'Save replay'}).click();
      const outgoing = JSON.parse(await readFile((await (await offered).path())!, 'utf8'));
      expect(outgoing.log.at(-1).cmd).toMatchObject({kind: 'move', dx: 1, dy: 0});
      await page.evaluate(() => window.dispatchEvent(new Event('restore-test-drafts')));
      await play.click();
    }
    await expect(book).toBeHidden();
    await expect(confirm).toBeHidden();
    await page.evaluate(() => window.dispatchEvent(new Event('restore-test-storage')));

    const recovered = await context.newPage();
    await recovered.goto('./index.html');
    const drafts = recovered.getByRole('group', {name: 'Recovery replays'});
    const exportDraft = drafts.getByRole('button', {name: 'Export replay', exact: true});
    await expect(recovered.getByRole('button', {name: /Resume story/})).toBeVisible();
    expect(await savedPlace(recovered, true)).toBe(before);
    await expect(exportDraft).toHaveCount(1);
    const download = recovered.waitForEvent('download');
    await exportDraft.click();
    const replay = JSON.parse(await readFile((await (await download).path())!, 'utf8'));
    expect(replay.log.at(-1).cmd).toMatchObject({kind: 'move', dx: 1, dy: 0});
  });
}

test('a checkpoint already committed by recovery keeps the originating tab in charge of its slot', async ({page}) => {
  await page.goto('./index.html');
  const book = page.getByRole('dialog', {name: 'Field book'});
  const openBook = () => page.getByRole('button', {name: 'Field book', exact: true}).click();
  await page.getByLabel('Load replay').setInputFiles(await storyReplay(page, [
    'advanceUntil(run, run.header.start+DAY_MS);',
  ]));
  await expect(book).toBeHidden();
  const before = await savedPlace(page, true);
  await moveFarm(page, 'ArrowRight');

  await page.evaluate(async () => {
    const db = await new Promise<IDBDatabase>((resolve, reject) => {
      const open = indexedDB.open('osi-farm', 1);
      open.onsuccess = () => resolve(open.result);
      open.onerror = () => reject(open.error);
    });
    const setItem = Storage.prototype.setItem;
    Storage.prototype.setItem = function (key, value) {
      setItem.call(this, key, value);
      if (!key.startsWith('osi-farm.pending.') || !key.includes('.blue-crate:')) return;
      Storage.prototype.setItem = setItem;
      const {slot, expected, writer, sequence, value: checkpoint} = JSON.parse(value);
      // Put peer recovery ahead of the originating transaction and retire the draft key.
      const tx = db.transaction('places', 'readwrite');
      const store = tx.objectStore('places');
      const request = store.get(slot);
      request.onsuccess = () => {
        if (request.result?.value !== expected) tx.abort();
        else store.put({writer, sequence, value: checkpoint}, slot);
      };
      tx.oncomplete = () => db.close();
      this.removeItem(key);
    };
    window.dispatchEvent(new Event('pagehide'));
  });

  await expect.poll(() => savedPlace(page, true)).not.toBe(before);
  if (await book.isHidden()) await openBook();
  await book.getByRole('button', {name: 'Keep this place'}).click();
  await expect(book.getByRole('status')).toHaveText('Saved on this device.');
});

test('the compact guest report exports a replay containing the final morning pump action', async ({page}) => {
  await page.setViewportSize({width: 360, height: 640});
  await page.goto('./index.html?android');
  const opening = await storyReplay(page, ['advanceUntil(run, run.header.start+DAY_MS);']);
  await page.getByLabel('Load replay').setInputFiles(opening);
  const book = page.getByRole('dialog', {name: 'Field book'});
  await expect(book).toBeHidden();
  const before = await savedPlace(page, true);
  const finished = await storyReplay(page, [
    fixtureApproach,
    'advanceUntil(run, run.header.start+13*DAY_MS+22*HOUR_MS);',
    'approach(FARM_SITES.pump); run.apply({kind:"interact",tile:FARM_SITES.pump}); run.step(0);',
    'advanceUntil(run, run.header.start+14*DAY_MS);',
  ]);
  await page.getByRole('button', {name: 'Field book', exact: true}).click();
  await denyStoryReads(page);
  await page.getByLabel('Load replay').setInputFiles(finished);
  await page.getByRole('button', {name: 'Play without saving', exact: true}).click();
  const report = page.getByRole('region', {name: 'Slice report'});
  await expect(report.getByRole('alert')).toContainText('not saved on this device');
  const download = page.waitForEvent('download');
  await report.getByRole('button', {name: 'Save replay'}).click();
  const replay = JSON.parse(await readFile((await (await download).path())!, 'utf8'));
  expect(replay).toEqual(JSON.parse(finished.buffer.toString()));
  expect(replay.log.at(-1).cmd.kind).toBe('interact');
  await page.evaluate(() => window.dispatchEvent(new Event('restore-test-read')));
  expect(await savedPlace(page, true)).toBe(before);
});

test('the field book lists and discards each recovery replay without changing either save slot', async ({page}) => {
  await page.goto('./index.html');
  const fixture = await storyReplay(page, []);
  await page.evaluate(replay => {
    const build = replay.header.build;
    for (const [currentBuild, writer] of [[build, 'current'], ['earlier-build.js', 'earlier']]) {
      const slot = 'osi-farm.place.' + currentBuild + '.blue-crate';
      const value = JSON.stringify({stamp: 'D1 · 06:30 · 0 g', replay: {...replay, header: {...replay.header, build: currentBuild}},
        version: writer + ':1'});
      localStorage.setItem('osi-farm.pending.' + slot + ':' + writer + '.1', JSON.stringify({value, writer, sequence: 1, slot}));
    }
  }, JSON.parse(fixture.buffer.toString()));
  await page.reload();
  const drafts = page.getByRole('group', {name: 'Recovery replays'});
  const exports = drafts.getByRole('button', {name: 'Export replay', exact: true});
  await expect(exports).toHaveCount(2);
  await expect(drafts.getByText(/Older build/)).toHaveCount(1);
  const builds = new Set<string>();
  for (const button of await exports.all()) {
    const downloaded = page.waitForEvent('download');
    await button.click();
    const replay = JSON.parse(await readFile((await (await downloaded).path())!, 'utf8'));
    builds.add(replay.header.build);
  }
  expect(builds).toContain('earlier-build.js');
  expect(builds.size).toBe(2);
  await page.getByRole('button', {name: 'Keep this place'}).click();
  await expect(page.getByRole('status')).toHaveText('Saved on this device.');
  const practice = await savedPlace(page, false);
  expect(practice).not.toBeNull();
  const discard = drafts.getByRole('button', {name: 'Discard draft'});
  await discard.first().click();
  await expect(exports).toHaveCount(1);
  await discard.click();
  await expect(drafts).toBeHidden();
  expect(await savedPlace(page, true)).toBeNull();
  expect(await savedPlace(page, false)).toBe(practice);
});

test('a stale tab preserves newer practice and story saves in another tab', async ({page, context}) => {
  const newer = await context.newPage();
  for (const tab of [page, newer]) await tab.goto('./index.html');
  await newer.getByRole('button', {name: 'Keep this place'}).click();
  await expect(newer.getByRole('status')).toHaveText('Saved on this device.');
  const practice = await savedPlace(newer, false);
  expect(practice).not.toBeNull();
  await page.getByRole('button', {name: 'Back to farm', exact: true}).click();
  await page.keyboard.down('ArrowRight');
  await page.waitForTimeout(200);
  await page.keyboard.up('ArrowRight');
  await page.evaluate(() => window.dispatchEvent(new Event('pagehide')));
  expect(await savedPlace(newer, false)).toBe(practice);

  const replay = await storyReplay(newer, ['advanceUntil(run, run.marketHours().bookingOpen);']);
  await newer.getByLabel('Load replay').setInputFiles(replay);
  await expect(newer.getByRole('dialog', {name: 'Field book'})).toBeHidden();
  await expect.poll(() => savedPlace(newer, true)).not.toBeNull();
  const story = await savedPlace(newer, true);
  expect(story).not.toBeNull();

  const book = page.getByRole('dialog', {name: 'Field book'});
  if (!await book.isVisible()) await page.getByRole('button', {name: 'Field book', exact: true}).click();
  await page.getByRole('button', {name: 'Start The Blue Crate', exact: true}).click();
  const confirm = page.getByRole('dialog', {name: 'Replace saved story'});
  const keepPractice = page.getByRole('button', {name: 'Continue without saving'});
  await expect(confirm.or(keepPractice)).toBeVisible();
  if (await keepPractice.isVisible()) await keepPractice.click();
  await expect(confirm).toBeVisible();
  expect(await savedPlace(newer, true)).toBe(story);
  await newer.keyboard.down('ArrowRight');
  await newer.waitForTimeout(200);
  await newer.keyboard.up('ArrowRight');
  await newer.getByRole('button', {name: 'Field book', exact: true}).click();
  await newer.getByRole('button', {name: 'Keep this place'}).click();
  await expect(newer.getByRole('status')).toHaveText('Saved on this device.');
  const updated = await savedPlace(newer, true);
  expect(updated).not.toBe(story);
  await confirm.getByRole('button', {name: 'Start a new story'}).click();
  await expect(confirm.getByRole('alert')).toContainText('saved place changed');
  expect(await savedPlace(newer, true)).toBe(updated);
  await newer.close();
});

for (const practice of [false, true]) {
  test(`${practice ? 'practice' : 'story'} can sleep when storage refuses a write`, async ({page}) => {
    await page.goto('./index.html');
    const replay = await storyReplay(page, [
      ...(practice ? [] : ['run.apply({kind:"storyRead", place:"farm", beat:"tank"}); run.step(0);']),
      'queueWalk(run, START_TILE, house);',
      'advanceUntil(run, evening);',
    ], practice);
    await page.getByLabel('Load replay').setInputFiles(replay);
    const fieldBook = page.getByRole('dialog', {name: 'Field book'});
    await expect(fieldBook).toBeHidden();
    await page.getByRole('button', {name: 'Field book', exact: true}).click();
    await fieldBook.getByRole('button', {name: 'Keep this place'}).click();
    await expect(fieldBook.getByRole('status')).toHaveText('Saved on this device.');
    const before = await savedPlace(page, !practice);
    await denyPlaceWrites(page);
    await fieldBook.getByRole('button', {name: 'Back to farm'}).click();
    await page.getByRole('button', {name: 'Sleep', exact: true}).click();
    await page.getByRole('button', {name: 'Wake at 05:50', exact: true}).click();
    await expect(fieldBook).toContainText('Could not save on this device.');
    await fieldBook.getByRole('button', {name: 'Back to farm'}).click();
    await expect(page.getByText(/Day 2/).first()).toBeVisible();
    expect(await savedPlace(page, !practice)).toBe(before);
  });
}

for (const useFile of [false, true]) {
  test(`confirmed story ${useFile ? 'import' : 'restart'} retries its first rejected save`, async ({page}) => {
    await page.goto('./index.html');
    const replay = await storyReplay(page, ['advanceUntil(run, run.marketHours().bookingOpen);']);
    await page.getByLabel('Load replay').setInputFiles(replay);
    const book = page.getByRole('dialog', {name: 'Field book'});
    await expect(book).toBeHidden();
    await expect.poll(() => savedPlace(page, true)).not.toBeNull();
    const earlier = await savedPlace(page, true);
    await page.reload();
    if (useFile) await page.getByLabel('Load replay').setInputFiles(replay);
    else await page.getByRole('button', {name: 'Start The Blue Crate'}).click();
    await denyPlaceWrites(page);
    const dialog = page.getByRole('dialog', {name: 'Replace saved story'});
    const confirm = dialog.getByRole('button', {name: useFile ? 'Replace with this replay' : 'Start a new story'});
    await confirm.click();
    await expect(dialog.getByRole('alert')).toContainText('Could not save on this device.');
    expect(await savedPlace(page, true)).toBe(earlier);
    await page.evaluate(() => window.dispatchEvent(new Event('restore-test-storage')));
    await confirm.click();
    await expect.poll(() => savedPlace(page, true)).not.toBe(earlier);
    await expect(dialog).toBeHidden();
  });
}

test('leaving a replay confirmation discards the file choice', async ({page}) => {
  await page.goto('./index.html');
  const replay = await storyReplay(page, ['advanceUntil(run, run.marketHours().bookingOpen);']);
  await page.getByLabel('Load replay').setInputFiles(replay);
  await expect(page.getByRole('dialog', {name: 'Field book'})).toBeHidden();
  await page.reload();
  await page.getByLabel('Load replay').setInputFiles(replay);
  await expect(page.getByRole('button', {name: 'Replace with this replay'})).toBeVisible();
  await page.keyboard.press('Shift+KeyF');
  await page.getByRole('button', {name: 'Close', exact: true}).click();
  await page.getByRole('button', {name: 'Field book', exact: true}).click();
  await page.getByRole('button', {name: 'Start The Blue Crate'}).click();
  await expect(page.getByRole('button', {name: 'Start a new story', exact: true})).toBeVisible();
});

for (const exit of ['keep', 'unload'] as const) {
  test(`simultaneous ${exit} commits only one writer for a saved farm`, async ({page, context}) => {
    const button = (tab: Page, name: string | RegExp) => tab.getByRole('button', {name, exact: typeof name === 'string'});
    await page.goto('./index.html');
    await button(page, 'Keep this place').click();
    await expect(page.getByText('Saved on this device.', {exact: true})).toBeVisible();
    const before = await savedPlace(page, false);
    const tabs = [await context.newPage(), await context.newPage()];
    for (const [i, tab] of tabs.entries()) {
      await tab.goto('./index.html');
      await button(tab, /Resume saved farm/).click();
      await button(tab, 'Field book').waitFor();
      const direction = i === 0 ? 'ArrowRight' : 'ArrowDown';
      await moveFarm(tab, direction);
      await button(tab, 'Field book').click();
      await expect(button(tab, 'Keep this place')).toBeVisible();
      const download = tab.waitForEvent('download');
      await button(tab, 'Save replay').click();
      const file = await (await download).path();
      const replay = JSON.parse(await readFile(file!, 'utf8'));
      expect(replay.log.some(({cmd}: {cmd: {kind: string; dx?: number; dy?: number}}) =>
        cmd.kind === 'move' && cmd.dx === (i === 0 ? 1 : 0) && cmd.dy === (i === 0 ? 0 : 1))).toBe(true);
    }
    expect(await savedPlace(page, false)).toBe(before);
    await page.evaluate(() => {
      const notices = new BroadcastChannel('osi-farm.saved-places');
      const writers = new Set<string>();
      const drafts = new Set<string>();
      notices.onmessage = event => { if (event.data.slot?.startsWith('osi-farm.place.')) writers.add(event.data.writer); };
      window.addEventListener('storage', event => {
        if (event.key?.startsWith('osi-farm.pending.') && event.newValue) drafts.add(JSON.parse(event.newValue).writer);
      });
      Object.assign(window, {noticeWriters: writers, draftWriters: drafts});
    });
    await Promise.all(tabs.map((tab, index) => tab.evaluate(({mode, index}) => {
      window.addEventListener('pagehide', event => {
        if (event.isTrusted) localStorage.setItem('test.saved-place.pagehide.' + index, 'navigation');
      });
      const trigger = new BroadcastChannel('test-save-competition');
      trigger.onmessage = () => {
        trigger.close();
        if (mode === 'unload') location.replace('about:blank');
        else [...document.querySelectorAll('button')].find(node => node.textContent === 'Keep this place')!.click();
      };
    }, {mode: exit, index})));
    await page.evaluate(() => {
      const trigger = new BroadcastChannel('test-save-competition');
      trigger.postMessage('save');
      trigger.close();
    });
    if (exit === 'unload') {
      await Promise.all(tabs.map(tab => tab.waitForURL('about:blank')));
      await expect.poll(() => page.evaluate(() =>
        Object.keys(localStorage).filter(key => key.startsWith('test.saved-place.pagehide.')).length)).toBe(2);
      // A tab can already lose a visibility checkpoint before its pagehide is dispatched.
      await expect.poll(() => page.evaluate(() => Reflect.get(window, 'draftWriters').size)).toBeGreaterThanOrEqual(1);
    } else {
      const winner = () => Promise.all(tabs.map(tab => tab.getByText('Saved on this device.', {exact: true}).isVisible()));
      await expect.poll(async () => (await winner()).filter(Boolean)).toHaveLength(1);
      const [first] = await winner();
      const loser = tabs[first ? 1 : 0];
      const replace = loser.getByRole('dialog', {name: 'Replace saved practice farm?'});
      await expect(replace).toBeVisible();
      await replace.getByRole('button', {name: 'Cancel'}).click();
      const download = loser.waitForEvent('download');
      await button(loser, 'Save replay').click();
      expect((await download).suggestedFilename()).toBe('farm-replay.json');
    }
    await expect.poll(() => savedPlace(page, false)).not.toBe(before);
    const committed = await savedPlace(page, false);
    expect(committed).not.toBeNull();
    expect(JSON.parse(committed!).replay.log.at(-1).cmd.kind).toBe('move');
    // A background tab can complete a draft after the originating tab navigates away.
    const version = JSON.parse(committed!).version as string;
    const writer = version.split(':')[0];
    await expect.poll(() => page.evaluate(() => [...Reflect.get(window, 'noticeWriters')])).toEqual([writer]);
    const receipt = {event: exit, writer, version,
      valueSha256: createHash('sha256').update(committed!).digest('hex')};
    await test.info().attach('save-commit.json', {body: JSON.stringify(receipt), contentType: 'application/json'});
    await page.reload();
    await expect(page.getByRole('button', {name: /Resume saved farm/})).toBeVisible();
    expect(await savedPlace(page, false)).toBe(committed);
    if (exit === 'unload') {
      const drafts = page.getByRole('group', {name: 'Recovery replays'});
      const exportDraft = drafts.getByRole('button', {name: 'Export replay', exact: true});
      await expect(exportDraft).toHaveCount(1);
      const download = page.waitForEvent('download');
      await exportDraft.click();
      const recovered = JSON.parse(await readFile((await (await download).path())!, 'utf8'));
      const winningMove = JSON.parse(committed!).replay.log.at(-1).cmd;
      expect(recovered.log.at(-1).cmd).toMatchObject({kind: 'move', dx: winningMove.dy, dy: winningMove.dx});
    }
  });
}

const soilKitStory = [
  'run.apply({kind:"storyRead", place:"farm", beat:"tank"}); run.step(0);',
  fixtureApproach,
  'for (const plant of run.viewModel().plants.filter(plant => plant.ripeKg > 0).slice(0,24)) { approach(plant.at); run.apply({kind:"useTool",tool:"basket",tile:plant.at}); run.step(0); }',
  'approach(STORY_SITES.market);',
  'run.apply({kind:"sellProduce",quote:run.marketView().quote,grams:run.marketView().unsoldGrams}); run.step(0);',
  'run.apply({kind:"buyKit",kit:"soil",quote:run.marketView().quote}); run.step(0);',
  'advanceUntil(run,run.marketView().equipment.installation.at);',
];

test('Mara reads the deep probe after the player backs out of the phone invitation', async ({page}) => {
  await page.setViewportSize({width: 360, height: 640});
  await page.goto('./index.html?android');
  const replay = await storyReplay(page, soilKitStory);
  const button = (name: string | RegExp) => page.getByRole('button', {name, exact: typeof name === 'string'});
  await page.getByLabel('Load replay').setInputFiles(replay);
  await expect(button('Raise the phone')).toBeVisible();
  await page.evaluate(() => window.dispatchEvent(new Event('farmback', {cancelable: true})));
  await expect.poll(async () => !!JSON.parse((await savedPlace(page, true))!).replay.log
    .find(({cmd}: {cmd: {beat?: string}}) => cmd.beat === 'soil-phone')).toBe(true);
  await page.reload();
  await button(/Resume story/).click();
  await button('Field book').click();
  await button('Talk to Mara').click();
  const mara = page.getByRole('dialog', {name: 'Mara'});
  await expect(mara).toContainText(/40 cm · \d+\.\d kPa · (wet|moist|dry)/);
  await expect(page.locator('iframe[title="OSI OS phone"]')).toBeHidden();
  await button('I’ll wait').click();
  await button('Back to the farm').click();
  await expect(mara).toBeHidden();
  await expect.poll(async () => !!JSON.parse((await savedPlace(page, true))!).replay.log
    .find(({cmd}: {cmd: {beat?: string}}) => cmd.beat === 'soil-follow-up')).toBe(true);
});

test.describe('compact phone save recovery', () => {
  test.use({hasTouch: true, isMobile: true, viewport: {width: 390, height: 844}});
  for (const route of ['hide', 'soil-phone'] as const) {
    for (const exit of ['button', 'Back'] as const) {
      test(`${exit} lowers the phone after a refused ${route} save`, async ({page}) => {
        await page.goto('./index.html?android');
        const button = (name: string) => page.getByRole('button', {name, exact: true});
        const replay = await storyReplay(page, [
          ...soilKitStory,
          ...(route === 'hide' ? ['run.apply({kind:"storyRead",place:"farm",beat:"soil-phone"}); run.step(0);'] : []),
        ]);
        await page.getByLabel('Load replay').setInputFiles(replay);
        await expect.poll(() => savedPlace(page, true)).not.toBeNull();
        await denyPlaceWrites(page);
        if (route === 'hide') {
          await button('Actions').tap();
          await button('Raise phone').tap();
          await expect(button('Lower phone')).toBeVisible();
          await page.evaluate(() => window.dispatchEvent(new Event('pagehide')));
        } else await button('Raise the phone').tap();
        const book = page.getByRole('dialog', {name: 'Field book'});
        await expect(book).toContainText('Could not save on this device.');
        if (exit === 'button') await button('Lower phone').tap();
        else await page.evaluate(() => window.dispatchEvent(new Event('farmback', {cancelable: true})));
        await expect(button('Lower phone')).toBeHidden();
        const download = page.waitForEvent('download');
        await button('Save replay').tap();
        expect((await download).suggestedFilename()).toBe('farm-replay.json');
      });
    }
  }
});

for (const storage of ['read', 'write'] as const) {
  test(`a refused restart ${storage} preserves the final story replay and saved slot`, async ({page}) => {
    await page.setViewportSize({width: 360, height: 640});
    await page.goto('./index.html?android');
    const morning = await storyReplay(page, [
      fixtureApproach,
      'advanceUntil(run, run.header.start+14*DAY_MS-30*MINUTE_MS);',
      'approach(FARM_SITES.pump);',
    ]);
    const button = (name: string) => page.getByRole('button', {name, exact: true});
    await page.getByLabel('Load replay').setInputFiles(morning);
    await expect.poll(() => savedPlace(page, true)).not.toBeNull();
    const before = await savedPlace(page, true);
    await button('Field book').click();
    await button('Pump into the tank').click();
    const report = page.getByRole('region', {name: 'Slice report'});
    await expect(report).toBeVisible({timeout: 18000});

    if (storage === 'read') await denyStoryReads(page);
    else await denyPlaceWrites(page);
    await button('Start again').click();
    const review = page.getByRole('dialog', {name: 'Replace saved story'});
    if (storage === 'read') {
      await expect(report.getByRole('alert')).toHaveText('Could not read the saved story. Try again.');
    } else {
      await review.getByRole('button', {name: 'Start a new story'}).click();
      await expect(review.getByRole('alert')).toContainText('export the current replay');
      await page.evaluate(() => {
        Object.defineProperty(document, 'hidden', {value: true, configurable: true});
        document.dispatchEvent(new Event('visibilitychange'));
        Reflect.deleteProperty(document, 'hidden');
      });
      await expect(review.getByRole('alert')).toHaveText('Could not save on this device. Use Save replay to keep a copy.');
    }
    const exportFrom = storage === 'read' ? report : review;
    const download = page.waitForEvent('download');
    await exportFrom.getByRole('button', {name: 'Save replay'}).click();
    const exported = await download;
    expect(exported.suggestedFilename()).toBe('farm-replay.json');
    const replay = JSON.parse(await readFile((await exported.path())!, 'utf8'));
    expect(replay.log.length).toBeGreaterThan(JSON.parse(morning.buffer.toString()).log.length);
    expect(replay.log.at(-1).cmd).toEqual({kind: 'interact', tile: {x: 8, y: 11}});
    if (storage === 'write') await review.getByRole('button', {name: 'Keep saved story'}).click();
    await expect(report.getByRole('button', {name: 'Save replay'})).toBeVisible();
    await page.evaluate(mode => window.dispatchEvent(new Event(mode === 'read' ? 'restore-test-read' : 'restore-test-storage')), storage);
    expect(await savedPlace(page, true)).toBe(before);
    await button('Start again').click();
    await expect(review).toBeVisible();
  });
}
