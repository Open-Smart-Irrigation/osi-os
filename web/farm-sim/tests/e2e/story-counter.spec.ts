import {expect, test, type Page} from '@playwright/test';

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
      await press('Field book');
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
