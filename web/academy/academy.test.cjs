// Run with Node and Playwright (Chromium installed).
const { chromium } = require('playwright');
const { pathToFileURL } = require('node:url');
const assert = require('node:assert/strict');
const url = pathToFileURL(process.argv[2] || __dirname + '/index.html').href;

(async () => {
  const browser = await chromium.launch({ executablePath: process.env.CHROME });
  try {
    // Each tab starts with an empty snapshot. Its next action must preserve other tabs’ changes.
    const context = await browser.newContext();
    const learner = await context.newPage();
    const reader = await context.newPage();
    await learner.goto(url + '#lesson/0');
    await reader.goto(url + '#article/2');
    await learner.locator('[data-choice="1"]').click();
    await reader.locator('[data-save]').click();
    await learner.locator('select').selectOption('1');
    await reader.goto(url + '#article/4');
    await reader.locator('[data-save]').click();
    await learner.goto(url + '#article/1');
    await learner.locator('[data-save]').click();
    await reader.goto(url + '#article/2');
    await reader.locator('[data-save]').click();
    await learner.reload();
    const state = await learner.evaluate(() => JSON.parse(localStorage.getItem('osi-academy')));
    assert.equal(state.level, 1);
    assert.deepEqual(state.saved.sort(), [1, 4]);
    assert.deepEqual(state.progress, [[0], [], []]);
    await context.close();

    // A learner who finished the 14-lesson edition should land on the first new topic.
    const returning = await browser.newPage();
    await returning.goto(url);
    await returning.evaluate(() => {
      const previous = Array.from({ length: 14 }, (_, id) => id);
      localStorage.setItem('osi-academy', JSON.stringify({
        level: 2, saved: [11, 13], progress: [[], [], previous],
      }));
    });
    await returning.reload();
    assert.equal(await returning.locator('.hero a').getAttribute('href'), '#lesson/14');
    assert.equal(await returning.locator('[data-progress]').innerText(), '78%');
    await returning.locator('nav a[href="#saved"]').click();
    for (const id of [11, 13]) await returning.locator('main a[href="#article/' + id + '"]').waitFor();
    await returning.close();

    const page = await browser.newPage({ reducedMotion: 'reduce' });
    const errors = [];
    page.on('pageerror', (e) => errors.push(e.message));
    page.setDefaultTimeout(3500);
    async function visit(route) {
      await page.goto(url + '#' + route);
      await page.waitForFunction(
        (hash) => document.querySelector('main')?.dataset.route === hash,
        route,
      );
      assert(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth), route);
    }
    for (const width of [320, 390, 768, 1280]) {
      await page.setViewportSize({ width, height: 800 });
      for (const route of [
        'learn',
        'wiki',
        'practice',
        'saved',
        'lesson/0',
        'article/3',
        'lesson/1',
        'lesson/11',
        'lesson/12',
        'lesson/13',
      ])
        await visit(route);
    }
    await page.setViewportSize({ width: 360, height: 740 });
    await visit('practice');
    // In the example soil the top 30 cm extends from the surface to the dashed line.
    async function checkWettingFront(fraction) {
      const wet = await page.locator('.wet').boundingBox();
      const line = await page.locator('.soil span').boundingBox();
      const expected = (line.y - wet.y) * fraction;
      assert(Math.abs(wet.height - expected) < 1, 'Wetting front at ' + fraction * 30 + ' cm');
    }
    await checkWettingFront(0.5);
    await page.locator('#water').fill('30');
    await checkWettingFront(1);
    await page.locator('#water').fill('60');
    await checkWettingFront(2);
    await page.locator('#water').fill('30');
    assert.match(await page.innerText('#depth'), /reached/);
    await page.locator('#duration').fill('100');
    assert.match(await page.innerText('#volume'), /On target/);
    for (const name of [
      'Water entering soil',
      'Water needed per 10 cm of soil',
      'Zone flow',
      'Time',
      'Covered patch',
    ]) {
      assert.equal(await page.getByRole('slider', { name, exact: true }).count(), 1, name);
    }
    await page.locator('[data-trial="1"]').click();
    assert.match(await page.innerText('#trial'), /22 kPa/);
    await page.locator('[data-trial="2"]').click();
    assert.equal((await page.innerText('#trial')).split('+16 kPa').length, 3);
    await page.locator('[data-trial="0"]').click();
    assert.match(await page.innerText('#trial'), /38 kPa/);
    const ring = page.locator('#infiltration');
    await ring.fill('15');
    assert.match(await page.innerText('#soak'), /100 mm/);
    await ring.fill('30');
    assert.match(await page.innerText('#soak'), /Equal rates/);
    assert.equal(await ring.getAttribute('aria-valuetext'), '30 min');
    await ring.fill('60');
    assert.match(await page.innerText('#soak'), /25 mm/);
    await page.locator('[data-site="1"]').click();
    assert.match(await page.innerText('#siteResult'), /Good spot/);
    const back = page.locator('[data-move="-1"]');
    const forward = page.locator('[data-move="1"]');
    const focused = (el) => el.evaluate((node) => node === document.activeElement);
    await forward.press('Enter');
    await forward.press('Enter');
    await back.press('Enter');
    assert(await focused(back));
    await back.press('Enter');
    assert(await back.isDisabled());
    assert(await focused(forward));
    for (let j = 1; j <= 5; j++) {
      await page.locator('[data-move="1"]').click();
      assert.equal(await page.locator('[data-frame]').getAttribute('data-frame'), String(j));
      await page.locator('[data-hint]').click();
      assert(await page.innerText('#help'));
      await page.locator('[data-step]').click();
    }
    assert.match(await page.innerText('#walk'), /one sensor/);
    const send = page.locator('[data-send]');
    await send.press('Enter');
    assert.equal(await send.getAttribute('aria-disabled'), 'true');
    assert(await focused(send));
    assert(await page.evaluate(() => {
      const pending = delivery;
      document.querySelector('[data-send]').click();
      return pending === delivery;
    }));
    await forward.focus();
    await page.waitForFunction(() =>
      document.querySelector('#arrival').textContent.includes('received'),
    );
    assert(await focused(forward));
    assert.equal(await send.getAttribute('aria-disabled'), null);
    const count = await page.evaluate(() => course.length);
    assert.equal(count, 18);
    const order = [0, 1, 2, 3, 4, 11, 5, 14, 6, 15, 7, 12, 16, 13, 8, 17, 9, 10];
    const drills = {
      1: [
        [1, 0],
        [0, 1],
        [1, 1],
      ],
      11: [
        [0, 1],
        [1, 0],
        [0, 0],
      ],
      12: [
        [1, 1],
        [1, 0],
        [0, 1],
      ],
    };
    const hints = new Set();
    const procedures = Array.from({ length: count }, () => new Set());
    for (let tier = 0; tier < 3; tier++) {
      await visit('learn');
      await page.locator('select').focus();
      await page.locator('select').selectOption(String(tier));
      assert(await page.locator('select').evaluate((el) => el === document.activeElement));
      assert.equal(await page.locator('[data-progress]').innerText(), '0%');
      await page.locator('.hero a').click();
      for (const i of order) {
        await page.waitForFunction(
          (i) => document.querySelector('main').dataset.route === 'lesson/' + i,
          i,
        );
        const first = page.locator('[data-choice]').first();
        if (drills[i]) {
          assert(await first.isDisabled());
          for (const answer of drills[i][tier]) {
            if (tier === 0) assert(await page.locator('[data-exercise] svg[role=img]').isVisible());
            await page
              .locator('[data-drill]')
              .nth(1 - answer)
              .click();
            assert(await first.isDisabled());
            assert(await page.innerText('[data-coach]'));
            await page.locator('[data-drill]').nth(answer).click();
          }
        }
        if (i === 1 && tier === 1) {
          assert.match(await page.innerText('article'), /Gateway time zone/);
          assert.match(await page.innerText('article'), /wider than 600 pixels/);
          await page.getByText('Alternative kit · RAK2287 SPI', { exact: true }).click();
          assert.match(await page.innerText('article'), /RAK - RAK2287/);
        }
        if (i === 4 && tier === 1)
          assert.match(await page.innerText('article'), /800 ÷ 10 = 80 L\/min/);
        if (i === 5 && tier === 1)
          assert.match(await page.innerText('article'), /30 days.*rain coverage stay unchanged/);
        if (i === 12 && tier === 1) {
          const text = await page.innerText('article');
          assert.match(text, /Watering preference → Custom/);
          assert.match(text, /06:00 in the saved Gateway time zone/);
          assert.match(text, /last recorded trigger was less than 12 hours/);
          assert.match(text, /choose Sensor 1 for a 20 cm decision depth/);
        }
        if (i === 13) {
          await page.locator('#run').fill('51');
          await page.locator('[data-check-plan]').click();
          assert.match(await page.innerText('#planResult'), /50/);
          await page.locator('#run').fill('15');
          assert(await first.isDisabled());
          await page.locator('[data-check-plan]').click();
          assert.match(await page.innerText('#planResult'), /overlap/i);
          await page.locator('#start').fill('06:40');
          await page.locator('#run').fill(String([10, 20, 40][tier]));
          await page.locator('[data-check-plan]').click();
          assert(await first.isDisabled());
          await page.locator('#weekly').check();
          await page.locator('[data-check-plan]').click();
          assert.match(await page.innerText('#planResult'), /Confirmed/);
          assert(await first.isEnabled());
          await page.locator('#start').fill('06:15');
          assert(await first.isDisabled());
          await page.locator('[data-check-plan]').click();
          assert.match(await page.innerText('#planResult'), /overlap/i);
          assert(await first.isDisabled());
          await page.locator('#start').fill('06:40');
          assert(await first.isDisabled());
          await page.locator('[data-check-plan]').click();
        }
        assert(await first.isEnabled());
        const background = (choice) => choice.evaluate((el) => getComputedStyle(el).backgroundColor);
        if (drills[i] || i === 13) assert.equal(await background(first), 'rgb(255, 255, 255)');
        const procedure = await page.locator('article > ol').innerText();
        assert(!procedures[i].has(procedure), 'Each level needs its own procedure for lesson ' + i);
        procedures[i].add(procedure);
        const correct = await page.evaluate((i) => course[i].cases[level].answer, i);
        await page
          .locator('[data-choice]')
          .nth((correct + 1) % 3)
          .click();
        assert.equal(await page.locator('[data-next]').count(), 0);
        if (drills[i] || i === 13)
          assert.equal(await background(page.locator('[data-choice].miss')), 'rgb(255, 242, 222)');
        const hint = await page.innerText('#feedback');
        assert.match(hint, /^Try again. .{20,}/);
        assert(!hints.has(hint), 'A hint should address this particular problem');
        hints.add(hint);
        await page.locator('[data-choice]').nth(correct).click();
        if (drills[i] || i === 13)
          assert.equal(await background(page.locator('[data-choice].good')), 'rgb(228, 246, 227)');
        assert(await page.locator('[data-next]').evaluate((el) => document.activeElement === el));
        await page.locator('[data-next]').click();
      }
      await visit('lesson/13');
      await page.locator('#run').fill('22');
      assert(await page.locator('[data-choice]').first().isEnabled());
      await visit('learn');
      await page.reload();
      assert.equal(await page.locator('[data-progress]').innerText(), '100%');
      await page.locator('.hero a').click();
      await page.locator('details[open] li').first().waitFor();
      assert.equal(await page.locator('details li a').count(), 4);
      assert.match(
        await page.innerText('details summary'),
        new RegExp(['Farmer', 'Technician', 'Professional'][tier]),
      );
    }
    await visit('wiki');
    await page.fill('input[type=search]', 'RAK2287');
    assert.equal(await page.locator('#results a.row[href="#article/1"]').count(), 1);
    for (const query of ['hotspot', 'IP address', 'chirpstack-aabbcc', 'DHCP leases', 'Huawei', 'Deco M5', 'Concentratord', 'Replace wireless configuration']) {
      await page.fill('input[type=search]', query);
      assert.equal(await page.locator('#results a.row[href="#article/1"]').count(), 1);
    }
    await page.locator('#results a.row[href="#article/1"]').click();
    await page.locator('.access summary').first().click();
    assert.match(await page.innerText('.access'), /chirpstack-aabbcc/);
    await checkSetup(page);
    assert.doesNotMatch(await page.locator('.access details').first().innerText(), /Network → Interfaces/);
    await page.locator('.access summary').filter({hasText: 'open the Pi’s settings'}).click();
    assert.match(await page.innerText('.access'), /Network → Interfaces/);
    assert.match(await page.innerText('.access'), /192\.168\.0\.1:1880\/gui/);
    await visit('wiki');
    for (const [id, query] of [[14, 'last report'], [15, 'emitter'], [16, 'effective rainfall'], [17, 'residue']]) {
      await page.fill('input[type=search]', query);
      await page.locator('#results a.row[href="#article/' + id + '"]').click();
      await page.locator('[data-case] summary').click();
      assert((await page.innerText('[data-case] details p')).length > 50);
      assert.equal(await page.locator('article a.row').count(), 2);
      await visit('wiki');
    }
    await page.fill('input[type=search]', 'clay loam');
    assert.equal(await page.locator('#results a.row[href="#article/12"]').count(), 1);
    await page.fill('input[type=search]', 'field capacity');
    assert.match(await page.innerText('#results'), /drain/);
    await page.fill('input[type=search]', 'deveui');
    await page.locator('main a[href^="#article"]').first().click();
    await page.locator('[data-save]').first().click();
    await visit('saved');
    assert.equal(await page.locator('main a[href^="#article"]').count(), 1);
    await page.reload();
    assert.equal(await page.locator('main a[href^="#article"]').count(), 1);
    await visit('wiki');
    await page.locator('[data-filter="3"]').click();
    assert.equal(await page.locator('main a.row[href^="#article"]').count(), 3);
    await page.addInitScript(() =>
      Object.defineProperty(window, 'localStorage', {
        get() {
          throw Error('disabled');
        },
      }),
    );
    await page.reload();
    assert.match(await page.innerText('#notice'), /Storage unavailable/);
    await visit('lesson/0');
    await page.locator('[data-choice="1"]').click();
    assert.equal(await page.locator('[data-next]').count(), 1);
    assert.deepEqual(errors, []);
    if (process.argv[2] || (await page.locator('#academy-license').count())) {
      await page.locator('footer summary').click();
      assert.match(
        await page.innerText('#academy-license'),
        /MIT License[\s\S]*SIL OPEN FONT LICENSE/,
      );
      const preview = await browser.newPage({
        javaScriptEnabled: false,
        viewport: { width: 320, height: 740 },
      });
      await preview.goto(url);
      assert.equal(await preview.locator('#field-guide > details').count(), 22);
      await preview.getByText('2 · Gateway assembly and local access', { exact: true }).click();
      assert.equal(await preview.locator('.access summary').count(), 9);
      await preview.locator('.access summary').first().click();
      assert.match(await preview.innerText('.access'), /chirpstack-aabbcc/);
      await checkSetup(preview);
      await preview.getByText('Installer guide for a fresh OSI image', { exact: true }).click();
      assert.match(await preview.innerText('main'), /Seeed - WM1302/);
      await preview.getByText('Alternative kit · RAK2287 SPI', { exact: true }).click();
      assert.match(await preview.innerText('main'), /RAK - RAK2287/);
      for (const item of await preview.locator('#field-guide > details').filter({has: preview.locator('[data-case]')}).all()) {
        await item.locator(':scope > summary').click();
        await item.locator('[data-case] summary').click();
        assert(await item.locator('[data-case] details p').isVisible());
      }
      assert.equal(await preview.locator('[data-case]').count(), 4);
      await preview.getByText('Field glossary', { exact: true }).click();
      assert.match(await preview.innerText('main'), /Volumetric water content/);
      await preview
        .getByText('12 · When to irrigate, field capacity and refill points', { exact: true })
        .click();
      await preview.getByText('How soil changes the refill point', { exact: true }).click();
      assert.match(await preview.innerText('main'), /Clay loam/);
      assert.match(await preview.innerText('main'), /paper record of the date, block/);
      for (const role of ['Technician', 'Professional']) {
        const section = preview.locator('#field-guide > details').filter({
          has: preview.getByText('2 · Gateway assembly and local access', { exact: true }),
        });
        const fold = section.locator(':scope > details').filter({
          has: preview.locator('summary').filter({ hasText: role + ' ·' }),
        });
        await fold.locator(':scope > summary').click();
        await fold.getByText('Review the field basics', { exact: true }).click();
        assert.match(await fold.innerText(), /No account/);
      }
      const refreshers = preview.locator('#field-guide a[href^="#topic-"]');
      assert.equal(await refreshers.count(), 12);
      assert(await refreshers.evaluateAll((links) => links.every((a) =>
        document.querySelector(a.hash + ' > summary')?.textContent.endsWith(' · ' + a.textContent),
      )));
      await preview.getByText('Farmer', { exact: true }).click();
      await refreshers.first().click();
      await preview.waitForURL('**#topic-4');
      const target = await preview.locator('#topic-4 > summary').boundingBox();
      assert(target.y >= 0 && target.y < 740);
      await preview.locator('footer summary').click();
      assert.match(await preview.innerText('#academy-license'), /SIL OPEN FONT LICENSE/);
      await preview.locator('.brand').click();
      await preview.waitForURL('**#learn', { timeout: 5000 });
      assert((await preview.locator('#learn').boundingBox()).y < 200);
      assert(!(await preview.locator('header select').isVisible()));
      assert(await preview.evaluate(() => document.documentElement.scrollWidth <= innerWidth));
      await preview.close();
    }
    console.log(
      'Academy passed: four viewport sizes, twelve practice tools, three paths, 54 checks, wiki, persistence and storage fallback.',
    );
  } finally {
    await browser.close();
  }
})();

async function checkSetup(tab) {
  const guide = tab.locator('.access');
  assert.match(await guide.innerText(), /192\.168\.1\.43:1880\/gui/);
  for (const [label, expected] of [
    ['device list', /Huawei[\s\S]*Deco M5[\s\S]*Assigned IP/],
    ['Enable the radio', /Enabled · ON[\s\S]*Seeed - WM1302[\s\S]*RAK - RAK2287[\s\S]*USB · OFF[\s\S]*tick Enabled/],
    ['needs to join', /Replace wireless configuration unticked[\s\S]*reconnect the cable/],
    ['no ID', /Could not read Gateway ID[\s\S]*new reading/],
  ]) {
    const toggle = guide.locator('summary').filter({hasText: label});
    await toggle.click();
    assert.match(await guide.innerText(), expected);
    assert(await tab.evaluate(() => document.documentElement.scrollWidth <= innerWidth));
    await toggle.click();
  }
}
