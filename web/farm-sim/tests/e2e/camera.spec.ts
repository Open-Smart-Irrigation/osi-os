import {expect, test} from '@playwright/test';

test.use({viewport: {width: 1280, height: 730}});

test('clicking to walk keeps the farm pane and drawing buffer at a steady size', async ({page}) => {
  await page.goto('./index.html?practice');
  const farm = page.getByLabel('Farm view');
  await expect(farm).toHaveAttribute('data-camera', /,/);

  const drawingBuffer = await farm.evaluateHandle((canvas: HTMLCanvasElement) => {
    const attributes = ['width', 'height', 'data-view'];
    const changes: (string | null)[] = [];
    const record = (records: MutationRecord[]) => changes.push(...records.map(row => row.attributeName));
    const observer = new MutationObserver(record);
    observer.observe(canvas, {attributes: true, attributeFilter: attributes});
    return {
      paneHeight: canvas.parentElement!.clientHeight,
      changes() {
        record(observer.takeRecords());
        observer.disconnect();
        return changes;
      },
    };
  });

  for (const [x, y] of [[14, 12], [5, 12]]) {
    const point = await farm.evaluate((canvas: HTMLCanvasElement, [x, y]) => {
      const {left, top, width, height} = canvas.getBoundingClientRect();
      const [viewWidth, viewHeight] = canvas.dataset.view!.split('x').map(Number);
      const [cameraX, cameraY] = canvas.dataset.camera!.split(',').map(Number);
      return {
        x: left + ((x + .5) * 16 - cameraX) * width / viewWidth,
        y: top + ((y + .5) * 16 - cameraY) * height / viewHeight,
      };
    }, [x, y]);
    await page.mouse.click(point.x, point.y);
    const cue = page.locator('.aim-caption');
    await expect(cue).toContainText('Approach · Walk');
    await expect(cue).toHaveText('game Walk');
  }

  const paneHeight = await farm.evaluate(canvas => canvas.parentElement!.clientHeight);
  expect(paneHeight).toBe(await drawingBuffer.evaluate(buffer => buffer.paneHeight));
  expect(await drawingBuffer.evaluate(buffer => buffer.changes())).toEqual([]);
  await drawingBuffer.dispose();
});
