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
  await expect(page.getByRole('dialog', {name: 'Deni’s counter'})).toContainText('2.70 credits');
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

async function storyReplay(page: Page, actions: string[], practice = false) {
  const entry = await page.locator('script[type=module]').getAttribute('src');
  const build = entry!.split('/').pop()!;
  const buffer = execFileSync(process.execPath, ['--import', 'tsx', '--input-type=module', '-e', [
    'import {createRun} from "./src/core/replay.ts";',
    'import {defaultHeader, defaultStoryHeader} from "./src/core/scenario.ts";',
    'import {START_TILE, STORY_SITES} from "./src/core/map.ts";',
    'import {isClose, routeStep} from "./src/input/mapping.ts";',
    'import {DAY_MS} from "./src/core/time.ts";',
    'import {advanceUntil, evening, house, queueWalk} from "./tests/integration/run-replay-session.ts";',
    `const run = createRun({...${practice ? 'defaultHeader' : 'defaultStoryHeader'}(process.argv[1]), pace: 300});`,
    ...actions,
    'process.stdout.write(JSON.stringify(run.save()));',
  ].join(' '), build]);
  return {name: 'chapter.json', mimeType: 'application/json', buffer};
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
  await expect(counter).not.toContainText('Nothing today');
  await button('See Mara at her table').click();
  await expect(page.getByRole('dialog', {name: 'Mara'})).toContainText('I’ll put this bolt back in the tin.');
});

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
    await page.getByRole('button', {name: useFile ? 'Replace with this replay' : 'Start a new story'}).click();
    await expect(page.getByText('Could not save on this device.', {exact: false})).toBeVisible();
    expect(await savedPlace(page, true)).toBe(earlier);
    await page.evaluate(() => window.dispatchEvent(new Event('restore-test-storage')));
    if (useFile) {
      await book.getByRole('button', {name: 'Back to farm'}).click();
      await page.keyboard.down('ArrowRight');
      await page.waitForTimeout(200);
      await page.keyboard.up('ArrowRight');
    } else await page.getByRole('button', {name: 'To the tank'}).click();
    await page.evaluate(() => window.dispatchEvent(new Event('pagehide')));
    await expect.poll(() => savedPlace(page, true)).not.toBe(earlier);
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
      await tab.keyboard.down(direction);
      await tab.waitForTimeout(280);
      await tab.keyboard.up(direction);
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
      await expect.poll(() => page.evaluate(() =>
        Object.keys(localStorage).filter(key => key.startsWith('osi-farm.pending.')).length)).toBe(0);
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
  });
}

test.describe('compact phone save recovery', () => {
  test.use({hasTouch: true, isMobile: true, viewport: {width: 390, height: 844}});
  for (const route of ['hide', 'soil-phone'] as const) {
    for (const exit of ['button', 'Back'] as const) {
      test(`${exit} lowers the phone after a refused ${route} save`, async ({page}) => {
        await page.goto('./index.html?android');
        const button = (name: string) => page.getByRole('button', {name, exact: true});
        const replay = await storyReplay(page, [
          'run.apply({kind:"storyRead", place:"farm", beat:"tank"}); run.step(0);',
          'function approach(tile) { while (!isClose(run.viewModel().player.at,tile)) { const move = routeStep(run.viewModel().map,run.viewModel().player.at,tile,true); if (!move) throw Error("No route"); run.apply({kind:"move",...move}); run.step(0); } }',
          'for (const plant of run.viewModel().plants.filter(plant => plant.ripeKg > 0).slice(0,24)) { approach(plant.at); run.apply({kind:"useTool",tool:"basket",tile:plant.at}); run.step(0); }',
          'approach(STORY_SITES.market);',
          'run.apply({kind:"sellProduce",quote:run.marketView().quote,grams:run.marketView().unsoldGrams}); run.step(0);',
          'run.apply({kind:"buyKit",kit:"soil",quote:run.marketView().quote}); run.step(0);',
          'advanceUntil(run,run.marketView().equipment.installation.at);',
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

test('an unreadable story slot preserves the final report, export and retry', async ({page}) => {
  await page.goto('./index.html');
  const existing = await storyReplay(page, ['advanceUntil(run, run.header.start+12*DAY_MS);']);
  const finished = await storyReplay(page, ['advanceUntil(run, run.header.start+14*DAY_MS);']);
  const button = (name: string) => page.getByRole('button', {name, exact: true});
  const book = page.getByRole('dialog', {name: 'Field book'});
  await page.getByLabel('Load replay').setInputFiles(existing);
  await expect.poll(() => savedPlace(page, true)).not.toBeNull();
  const before = await savedPlace(page, true);
  await button('Field book').click();
  await page.getByLabel('Load replay').setInputFiles(finished);
  await expect(button('Replace with this replay')).toBeVisible();
  await denyPlaceWrites(page);
  await button('Replace with this replay').click();
  await expect(book).toContainText('Could not save on this device.');
  await button('Back to farm').click();
  await expect(button('Start again')).toBeVisible();
  await page.evaluate(() => {
    const get = IDBObjectStore.prototype.get;
    IDBObjectStore.prototype.get = function (key) {
      if (this.name === 'places' && String(key).endsWith('.blue-crate')) throw new DOMException('Read refused', 'SecurityError');
      return get.call(this, key);
    };
    window.addEventListener('restore-test-read', () => { IDBObjectStore.prototype.get = get; }, {once: true});
  });
  await button('Start again').click();
  await expect(page.getByRole('alert')).toHaveText('Could not read the saved story. Try again.');
  await expect(page.getByRole('heading', {name: /Farm report/})).toBeVisible();
  const download = page.waitForEvent('download');
  await button('Export log').click();
  expect((await download).suggestedFilename()).toBe('farm-log.jsonl');
  await page.evaluate(() => window.dispatchEvent(new Event('restore-test-read')));
  expect(await savedPlace(page, true)).toBe(before);
  await button('Start again').click();
  await expect(page.getByRole('dialog', {name: 'Replace saved story'})).toBeVisible();
});
