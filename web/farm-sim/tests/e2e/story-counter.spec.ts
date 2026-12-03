import {expect, test, type Page} from '@playwright/test';
import {execFileSync} from 'node:child_process';
import {showZoneDevices} from './phone-fixture';

async function visibleField(page: Page) {
  return page.locator('.farm-canvas').evaluate(canvas => {
    const box = canvas.getBoundingClientRect();
    const width = innerWidth, height = innerHeight;
    if (Math.abs(box.width - width) > 4 || Math.abs(box.height - height) > 4) return 0;
    const covered = [...document.querySelectorAll(
      '#farm-ui > :not(.mobile-dock), .mobile-row > *, .field-mark > *, .pick-weight',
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
      await press(/Mara · Fill can/);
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
      await expect(page.getByRole('button', {name: /Mara · Pick tomatoes/})).toBeVisible();
      await press(/Mara · Pick tomatoes/);
      await press('Go on');
      await press(/Deni · Counter/);
      await press('Put it on the scale');
      const stall = page.getByRole('dialog', {name: 'Deni’s counter'});
      await expect(stall).toContainText('27 g tomatoes');
      const weight = stall.getByLabel('Tomatoes to weigh (g)');
      await weight.fill('');
      await expect(weight).toHaveValue('');
      await expect(stall.getByRole('button', {name: 'Weigh sale'})).toBeDisabled();
      await weight.fill('27');
      await press('Weigh sale');
      await expect(stall).toContainText('Sell 27 g for 2.70 credits');
      await press('Cancel');
      await expect(stall).toContainText('27 g tomatoes');
      await press('Weigh sale');
      await press('Confirm');
      await expect(stall).toContainText('2.70 credits');
      await expect(stall).toContainText('0 g tomatoes');
      await press('Buy');
      await press('Review purchase');
      await press('Confirm');
      await expect(stall).toContainText('0.70 credits');
      await expect(stall).toContainText('8 seedlings on hand');

      await page.reload();
      await press(/Resume story/);
      await press('Field book');
      const book = page.getByRole('dialog', {name: 'Field book'});
      await expect(book).toContainText('0.70 credits · 0 g to sell · 8 seedlings');
      await press('Go to Deni’s counter');
      await expect(stall).toContainText('0.70 credits');
      await expect(stall.getByRole('button', {name: 'Weigh sale'})).toBeDisabled();
    });
  });
}

test('a weighed harvest buys a soil probe and raises the OSI phone in the same chapter', async ({page}) => {
  await page.setViewportSize({width: 1280, height: 800});
  await page.goto('./index.html');
  const press = (name: string | RegExp) => page.getByRole('button', {name, exact: typeof name === 'string'}).click();
  await press('Start The Blue Crate');
  await press('To the tank');
  await press(/Basket/);
  const point = (x: number, y: number) => page.locator('.farm-canvas').evaluate((canvas: HTMLCanvasElement, [x, y]) => {
    const bounds = canvas.getBoundingClientRect();
    const [width, height] = canvas.dataset.view!.split('x').map(Number);
    const [cx, cy] = canvas.dataset.camera!.split(',').map(Number);
    return {x: bounds.left + ((x + .5) * 16 - cx) * bounds.width / width,
      y: bounds.top + ((y + .5) * 16 - cy) * bounds.height / height};
  }, [x, y]);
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
  const readSlot = () => page.evaluate(() => {
    const key = Object.keys(localStorage).find(key => key.startsWith('osi-farm.place.') && !key.endsWith('.blue-crate'));
    return key ? localStorage.getItem(key) : null;
  });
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
    'import {START_TILE} from "./src/core/map.ts";',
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

const savedPlace = (page: Page, story: boolean) => page.evaluate(findStory => {
  const key = Object.keys(localStorage).find(key =>
    key.startsWith('osi-farm.place.') && key.endsWith('.blue-crate') === findStory);
  return key ? localStorage.getItem(key) : null;
}, story);

async function denyPlaceWrites(page: Page) {
  await page.evaluate(() => {
    const write = Storage.prototype.setItem;
    Storage.prototype.setItem = function (key, value) {
      if (key.startsWith('osi-farm.place.')) throw new DOMException('Test quota failure', 'QuotaExceededError');
      return write.call(this, key, value);
    };
    window.addEventListener('restore-test-storage', () => { Storage.prototype.setItem = write; }, {once: true});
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
