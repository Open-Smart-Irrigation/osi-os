import assert from 'node:assert/strict';
import test from 'node:test';
import {StoryMarket} from '../../src/core/story-market';
import {DAY_MS, HOUR_MS, localDayStart, SLICE_START} from '../../src/core/time';

function at(day: number, hour: number): number {
  return localDayStart(SLICE_START) + (day - 1) * DAY_MS + hour * HOUR_MS;
}

test('a first sale buys seedlings and a repeated checkout cannot debit again', () => {
  const market = new StoryMarket(SLICE_START);
  market.harvest(27, SLICE_START);
  const beforeSale = market.view();
  assert.equal(market.apply({kind: 'sellProduce', grams: 27, quote: beforeSale.quote}, SLICE_START).ok, true);
  const afterSale = market.view();
  assert.equal(afterSale.unsoldGrams, 0);
  assert.equal(afterSale.money, 270);
  assert.deepEqual(afterSale.lastSale, {at: SLICE_START, grams: 27, payment: 270, kitchen: false});

  const buy = {kind: 'buySeedlings', packs: 1, quote: afterSale.quote} as const;
  assert.equal(market.apply(buy, SLICE_START).ok, true);
  const afterPurchase = market.view();
  assert.equal(afterPurchase.money, 70);
  assert.equal(afterPurchase.seedlings, beforeSale.seedlings + 4);
  assert.equal(market.apply(buy, SLICE_START).ok, false);
  assert.deepEqual(market.view(), afterPurchase);
});

test('selling the oldest fruit first leaves only the unsold older lot to spoil', () => {
  const market = new StoryMarket(SLICE_START);
  market.harvest(27, at(1, 8));
  market.harvest(40, at(2, 8));
  assert.equal(market.apply({kind: 'sellProduce', grams: 12, quote: market.view().quote}, at(2, 9)).ok, true);
  assert.equal(market.view().unsoldGrams, 55);
  market.advance(at(4, 0) - 1);
  assert.equal(market.view().unsoldGrams, 55);
  market.advance(at(4, 0));
  assert.equal(market.view().unsoldGrams, 40);
  assert.equal(market.view().spoiledGrams, 15);
  assert.equal(market.view().money, 120);
});

test('bad quantities and unaffordable orders leave the wallet and stock intact', () => {
  const market = new StoryMarket(SLICE_START);
  market.harvest(27, SLICE_START);
  const before = market.view();
  assert.equal(market.apply({kind: 'buySeedlings', packs: 1, quote: before.quote}, SLICE_START).ok, false);
  for (const grams of [28, -1, 1.5, NaN]) {
    assert.equal(market.apply({kind: 'sellProduce', grams, quote: before.quote}, SLICE_START).ok, false);
  }
  assert.deepEqual(market.view(), before);
});

test('Deni accepts a revision after dusk and freezes the order at 20:00', () => {
  const market = new StoryMarket(SLICE_START);
  assert.equal(market.apply({kind: 'promiseDelivery', grams: 1500, quote: market.view().quote}, at(7, 6)).ok, true);
  assert.equal(market.apply({kind: 'promiseDelivery', grams: 1000, quote: market.view().quote}, at(13, 18)).ok, true);
  assert.equal(market.apply({kind: 'promiseDelivery', grams: 500, quote: market.view().quote}, at(13, 20)).ok, false);
  assert.equal(market.apply({kind: 'reportShortfall', quote: market.view().quote}, at(13, 20)).ok, true);
  assert.equal(market.apply({kind: 'reportShortfall', quote: market.view().quote}, at(13, 21)).ok, false);
  assert.equal(market.view().order.promisedGrams, 1000);
  assert.equal(market.view().order.booked, true);
  assert.equal(market.view().order.shortageReported, true);
});

test('partial deliveries share the trade stock and pay a single completion bonus', () => {
  const market = new StoryMarket(SLICE_START);
  market.apply({kind: 'promiseDelivery', grams: 1000, quote: market.view().quote}, at(7, 7));
  market.harvest(1200, at(14, 6));
  assert.equal(market.apply({kind: 'sellProduce', grams: 200, quote: market.view().quote}, at(14, 7)).ok, true);
  assert.equal(market.apply({kind: 'deliverProduce', grams: 400, quote: market.view().quote}, at(14, 7)).ok, true);
  assert.equal(market.view().order.deliveredGrams, 400);
  assert.equal(market.view().order.receipt, null);
  assert.equal(market.apply({kind: 'deliverProduce', grams: 600, quote: market.view().quote}, at(14, 8)).ok, true);
  assert.equal(market.view().unsoldGrams, 0);
  assert.equal(market.view().money, 12000);
  assert.equal(market.apply({kind: 'finishDelivery', quote: market.view().quote}, at(14, 8)).ok, true);
  const settled = market.view();
  assert.equal(settled.money, 13000);
  assert.equal(settled.order.receipt?.bonus, 1000);
  assert.equal(settled.order.receipt?.cause, 'finished');
  assert.equal(market.apply({kind: 'finishDelivery', quote: market.view().quote}, at(14, 9)).ok, false);
  market.advance(at(15, 5));
  assert.deepEqual(market.view(), settled);
});

test('advancing across the closed market settles the shortfall at the deadline', () => {
  const market = new StoryMarket(SLICE_START);
  market.apply({kind: 'promiseDelivery', grams: 1500, quote: market.view().quote}, at(10, 10));
  market.harvest(600, at(14, 7));
  market.apply({kind: 'deliverProduce', grams: 600, quote: market.view().quote}, at(14, 10));
  market.advance(at(15, 5.5));
  assert.equal(market.view().order.receipt?.at, at(14, 20));
  assert.equal(market.view().order.receipt?.status, 'short');
  assert.equal(market.view().order.receipt?.cause, 'deadline');
  assert.equal(market.view().order.receipt?.bonus, 0);
  assert.equal(market.view().money, 6000);
});

test('explicitly bringing nothing closes a promised crate without payment', () => {
  const market = new StoryMarket(SLICE_START);
  assert.equal(market.apply({kind: 'promiseDelivery', grams: 500, quote: market.view().quote}, at(7, 6)).ok, true);
  assert.equal(market.apply({kind: 'finishDelivery', quote: market.view().quote}, at(14, 9)).ok, true);
  assert.deepEqual(market.view().order.receipt, {
    at: at(14, 9), status: 'short', cause: 'nothing-today', promisedGrams: 500,
    deliveredGrams: 0, basePayment: 0, bonus: 0,
  });
  assert.equal(market.view().money, 0);
});
