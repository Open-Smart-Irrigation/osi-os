import {expect, test, type Page} from '@playwright/test';
import {mkdir} from 'node:fs/promises';
import {join} from 'node:path';

async function tile(page: Page, x: number, y: number) {
  return page.locator('canvas.farm-canvas').evaluate((canvas: HTMLCanvasElement, [x, y]) => {
    const box = canvas.getBoundingClientRect();
    const [w, h] = canvas.dataset.view!.split('x').map(Number);
    const [cx, cy] = canvas.dataset.camera!.split(',').map(Number);
    return {x: box.left + ((x + .5) * 16 - cx) / w * box.width, y: box.top + ((y + .5) * 16 - cy) / h * box.height};
  }, [x, y]);
}

const capture = async (page: Page, dir: string, name: string) => {
  await mkdir(dir, {recursive: true});
  await page.screenshot({path: join(dir, name + '.png')});
};

test('a basket sweep, porch evening and next-day save survive a cold reload', async ({page}, info) => {
  const dir = process.env.FARM_SIM_E2E_ARTIFACTS ?? info.outputPath('screenshots');
  await page.setViewportSize({width: 1280, height: 800});
  await page.goto('./index.html?practice');
  await expect(page.locator('canvas')).toHaveAttribute('data-camera', /,/);
  await capture(page, dir, 'harvest-opening');
  const start = await tile(page, 13, 6), end = await tile(page, 16, 6);
  await page.mouse.move(start.x, start.y);
  await page.mouse.down();
  await page.mouse.move(end.x, end.y, {steps: 10});
  await expect(page.locator('.basket-pin')).toHaveCount(4);
  await capture(page, dir, 'marked-row');
  await page.mouse.up();
  await expect(page.locator('.pick-weight')).toContainText('Basket filled', {timeout: 8000});
  await expect(page.getByTestId('picked')).toHaveText('0.11');
  await capture(page, dir, 'filled-basket');

  const routes = page.getByRole('button', {name: 'Go to…'});
  await routes.click();
  await page.getByRole('button', {name: 'Fill can', exact: true}).click();
  const can = page.getByRole('button', {name: 'Watering can'});
  await expect(can).toContainText('10 L');
  await can.click();
  const bed = await tile(page, 12, 10);
  await page.mouse.click(bed.x, bed.y);
  await expect(page.getByTestId('litres-used')).toHaveText('2.0');
  await capture(page, dir, 'watered-square');

  await page.getByRole('button', {name: 'Field book'}).click();
  const book = page.getByRole('dialog', {name: 'Field book'});
  await expect(book).toContainText('108 / 100 g');
  await book.getByRole('button', {name: 'Keep this place'}).click();
  await expect(book.getByRole('status')).toHaveText('Saved on this device.');
  await capture(page, dir, 'field-book');
  await book.getByRole('button', {name: 'Rest at home until dusk'}).click();
  const stand = page.getByRole('button', {name: 'Stand up'});
  await expect(stand).toBeVisible();
  await capture(page, dir, 'porch');
  await expect(stand).toBeHidden({timeout: 45_000});
  await page.getByRole('button', {name: 'Sleep', exact: true}).click();
  await expect(page.getByRole('region', {name: 'Bedtime card'})).toContainText('0.108');
  await page.getByRole('button', {name: 'Wake at 05:50'}).click();
  await page.getByRole('button', {name: 'Field book'}).click();
  await expect(book).toContainText('0 / 109 g');
  await book.getByText('Harvest ledger').click();
  await expect(book.locator('tbody tr')).toHaveText('1108 g2.0 L');
  await book.getByRole('button', {name: 'Keep this place'}).click();
  await page.reload();
  await book.getByRole('button', {name: /Resume saved farm/}).click();
  await expect(page.getByText('Day 2', {exact: false}).first()).toBeVisible();
  await expect(page.getByTestId('picked')).toHaveText('0.11');
  await expect(page.getByTestId('litres-used')).toHaveText('2.0');
});

test.describe('compact field controls', () => {
  test.use({hasTouch: true, isMobile: true, deviceScaleFactor: 2});
  test('Polish field, watering guides and raised phone work across rotation', async ({page}, info) => {
    const dir = process.env.FARM_SIM_E2E_ARTIFACTS ?? info.outputPath('screenshots');
    await page.goto('./index.html?practice&lang=pl&android');
    for (const [width, height] of [[320,568], [891,412], [800,1280], [390,844]]) {
      await page.setViewportSize({width, height});
      const area = () => page.locator('canvas.farm-canvas').evaluate(canvas => {
        const box = canvas.getBoundingClientRect();
        if (Math.abs(box.width - innerWidth) > 4 || Math.abs(box.height - innerHeight) > 4) return 0;
        const obscured = [...document.querySelectorAll('.mobile-dock button, .mobile-chip, .guide-route')].reduce((sum, el) => {
          const r = el.getBoundingClientRect();
          return sum + r.width * r.height;
        }, 0);
        return (box.width * box.height - obscured) / (innerWidth * innerHeight);
      });
      await expect.poll(area).toBeGreaterThan(.9);
      console.log(width + '×' + height + ' free field ' + (100 * await area()).toFixed(1) + '%');
      for (const [x, y] of [[7, 8], [12, 10]]) {
        const point = await tile(page, x, y);
        expect(point.x).toBeGreaterThan(0);
        expect(point.x).toBeLessThan(width);
        expect(point.y).toBeGreaterThan(0);
        expect(point.y).toBeLessThan(height);
      }
      await capture(page, dir, 'touch-' + width + 'x' + height);
    }
    await page.getByRole('button', {name: /A · Zbiór/}).tap();
    await expect(page.locator('.pick-weight')).toContainText('27 g');
    await page.getByRole('button', {name: /A · Sprawdź glebę/}).tap();
    await page.getByRole('button', {name: /Napełnij konewkę/}).tap();
    await page.getByRole('button', {name: /A · Podlej/}).tap();
    await expect(page.getByTestId('litres-used')).toHaveText('2.0');
    await page.getByRole('button', {name: 'Dziennik polowy'}).tap();
    await page.getByRole('button', {name: 'Ustawienia gospodarstwa'}).tap();
    await page.locator('.facilitator select').nth(1).selectOption('3');
    await page.getByRole('button', {name: 'Rozpocznij nową grę'}).tap();
    await page.setViewportSize({width: 891, height: 412});
    await page.getByRole('button', {name: /A · Zbiór/}).tap();
    await expect(page.locator('.pick-weight')).toContainText('27 g');
    await page.getByRole('button', {name: 'Czynności', exact: true}).tap();
    await page.getByRole('button', {name: 'Podnieś telefon'}).tap();
    await expect(page.frameLocator('iframe').getByRole('heading', {name: 'Tomato bed', exact: true})).toBeVisible();
    await capture(page, dir, 'touch-phone-landscape');
    await page.getByRole('button', {name: 'Odłóż telefon'}).tap();
    await expect(page.locator('.field-mark.guide')).toHaveAttribute('aria-label', 'Ostatnie miejsce pracy');
    await expect(page.getByRole('button', {name: 'Czynności', exact: true})).toBeFocused();
  });
});
