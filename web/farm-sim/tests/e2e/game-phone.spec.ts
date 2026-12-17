import {expect, type Page} from '@playwright/test';
import {join} from 'node:path';
import {PHONE_FRAME, selectEnvironmentTab, showZoneDevices, startTimedDrip, test} from './phone-fixture';

test.use({viewport: {width: 1280, height: 900}});

async function raiseGamePhone(page: Page, tier: '2' | '3') {
  await page.goto('./index.html?facilitator');
  const panel = page.getByRole('region', {name: 'Facilitator'});
  await panel.getByLabel('Tier').selectOption(tier);
  await panel.getByRole('button', {name: 'Start new run'}).click();
  await expect(page.locator(PHONE_FRAME)).toHaveCount(0);
  await page.getByRole('button', {name: 'Raise phone'}).click();
  await expect(page.getByText('Phone starting…', {exact: true})).toBeVisible();
  const phone = page.frameLocator(PHONE_FRAME);
  await expect(phone.getByRole('heading', {name: 'Tomato bed', exact: true})).toBeVisible();
  return phone;
}

test('the built game runs the drip line after a timed open in the T3 phone', async ({page}, testInfo) => {
  const capture = (name: string) => page.screenshot({
    path: process.env.FARM_SIM_E2E_ARTIFACTS ? join(process.env.FARM_SIM_E2E_ARTIFACTS, name) : testInfo.outputPath(name),
  });

  const t2 = await raiseGamePhone(page, '2');
  await selectEnvironmentTab(t2, 'en', 'water');
  await expect(t2.getByTestId('water-action-tile')).toBeVisible();
  await capture('game-phone-t2.png');

  const t3 = await raiseGamePhone(page, '3');
  await showZoneDevices(t3, 'en');
  await expect(t3.locator('input[id^="strega-duration-"]')).toBeVisible();
  const farmBox = await page.getByLabel('Farm view').boundingBox();
  const phoneBox = await page.locator(PHONE_FRAME).boundingBox();
  if (!farmBox || !phoneBox) throw new Error('Farm and raised phone must both have a viewport.');
  expect(farmBox.x + farmBox.width).toBeLessThanOrEqual(phoneBox.x);
  const pane = await page.locator('#farm-scene').boundingBox();
  if (!pane) throw new Error('Farm pane unavailable');
  expect(pane.width - farmBox.width).toBeLessThan(3);
  expect(pane.height - farmBox.height).toBeLessThan(3);
  await capture('game-phone-t3.png');
  const farm = page.getByLabel('Farm view');
  await expect(farm).toHaveAttribute('aria-description', 'Drip line idle');
  await startTimedDrip(t3, '10');
  await expect(farm).toHaveAttribute('aria-description', 'Drip line idle');
  await page.getByRole('button', {name: 'Lower phone'}).click();
  await expect(page.locator(PHONE_FRAME)).toBeHidden();
  await expect(farm).toHaveAttribute('aria-description', 'Drip line running');
  await capture('desktop-field.png');
});

for (const [width, height] of [[1920, 1080], [1280, 800], [390, 844]]) {
  test(`raised phone fits the ${width}×${height} viewport`, async ({page}, testInfo) => {
    await page.setViewportSize({width, height});
    const app = await raiseGamePhone(page, '2');
    const frame = page.locator(PHONE_FRAME);
    const device = page.locator('.phone-case');
    const screen = page.locator('.phone-screen');
    const home = page.getByRole('button', {name: 'Lower phone'});
    const bounds = await device.boundingBox();
    const glass = await screen.boundingBox();
    const content = await frame.boundingBox();
    const button = await home.boundingBox();
    if (!bounds || !glass || !content || !button) throw new Error('Phone geometry unavailable');
    expect(button.y).toBeGreaterThanOrEqual(content.y + content.height - 1);
    expect(button.y + button.height).toBeLessThanOrEqual(height);
    await expect(page.locator('.phone-clock')).toHaveText(/^\d{2}:\d{2}$/);
    if (width === 390) {
      expect(bounds).toEqual({x: 0, y: 0, width, height});
      expect(content.width).toBeGreaterThanOrEqual(width - 16);
      expect(button.height).toBeGreaterThanOrEqual(44);
    } else {
      expect(await app.locator('html').evaluate(() => innerWidth)).toBe(390);
      expect(glass.width / glass.height).toBeCloseTo(390 / 844, 5);
      expect(bounds.y).toBeGreaterThanOrEqual(0);
      expect(bounds.y + bounds.height).toBeLessThanOrEqual(height);
      if (height === 1080) expect([glass.width, glass.height]).toEqual([390, 844]);
      else expect(glass.height).toBeLessThan(844);
    }
    const name = `game-phone-${width}x${height}.png`;
    await page.screenshot({path: process.env.FARM_SIM_E2E_ARTIFACTS
      ? join(process.env.FARM_SIM_E2E_ARTIFACTS, name) : testInfo.outputPath(name)});
    await home.click();
    await expect(frame).toBeHidden();
    const raise = page.getByRole('button', {name: 'Raise phone'});
    await expect(raise).toBeFocused();
    await page.keyboard.press('p');
    await expect(home).toBeFocused();
    await page.keyboard.press('p');
    await expect(raise).toBeFocused();
  });
}
