import {DAY_MS, HOUR_MS, localDayStart} from './time';
import {nextInstallAt, STORY_KITS, type StoryInstallation, type StoryKit} from './story-equipment';

export const STORY_MARKET = Object.freeze({
  crateGrams: 1500,
  pricePerGram: 10,
  orderBonusPerGram: 1,
  seedlingsPerPack: 4,
  seedlingPackPrice: 200,
  stockDays: 3,
});

export type OrderReceipt = Readonly<{
  at: number;
  status: 'open' | 'fulfilled' | 'short';
  cause: 'finished' | 'nothing-today' | 'deadline';
  promisedGrams: number;
  deliveredGrams: number;
  basePayment: number;
  bonus: number;
}>;

type MarketAction =
  | {kind: 'sellProduce' | 'promiseDelivery' | 'deliverProduce'; grams: number}
  | {kind: 'buySeedlings'; packs: number}
  | {kind: 'buyKit' | 'retryKit'; kit: StoryKit}
  | {kind: 'finishDelivery' | 'reportShortfall'};

export type StoryMarketCommand = MarketAction & {quote: number};

type Refusal = 'stale' | 'quantity' | 'stock' | 'funds' | 'closed' | 'invalid' | 'prerequisite' | 'owned';
type MarketResult = {ok: true} | {ok: false; reason: Refusal};
type Sale = Readonly<{at: number; grams: number; payment: number; kitchen: boolean}>;
type Lot = {expiresAt: number; grams: number};

function quantity(value: number, min: number, max: number): boolean {
  return Number.isSafeInteger(value) && value >= min && value <= max;
}

/** Weighed stock and payment belong to the story, separate from physical yield. */
export class StoryMarket {
  readonly bookingOpen: number;
  readonly bookingClose: number;
  readonly deliveryOpen: number;
  readonly deliveryClose: number;
  private lots: Lot[] = [];
  private unsoldGrams = 0;
  private spoiledGrams = 0;
  private money = 0;
  private seedlings = STORY_MARKET.seedlingsPerPack;
  private quote = 0;
  private booked = false;
  private promisedGrams = 0;
  private lastSale: Sale | null = null;
  private deliveredGrams = 0;
  private shortageReported = false;
  private receipt: OrderReceipt | null = null;
  private readonly installed: StoryKit[] = [];
  private installation: StoryInstallation | null = null;

  constructor(start: number) {
    const midnight = localDayStart(start);
    this.bookingOpen = midnight + 6 * DAY_MS + 6 * HOUR_MS;
    this.bookingClose = midnight + 12 * DAY_MS + 20 * HOUR_MS;
    this.deliveryOpen = midnight + 13 * DAY_MS + 6 * HOUR_MS;
    this.deliveryClose = midnight + 13 * DAY_MS + 20 * HOUR_MS;
  }

  harvest(grams: number, at: number): void {
    if (!Number.isSafeInteger(grams) || grams <= 0) throw new RangeError('Invalid harvest weight');
    const expiresAt = localDayStart(at) + STORY_MARKET.stockDays * DAY_MS;
    const previous = this.lots[this.lots.length - 1];
    if (previous?.expiresAt === expiresAt) previous.grams += grams;
    else this.lots.push({expiresAt, grams});
    this.unsoldGrams += grams;
    this.quote++;
  }

  advance(at: number) {
    let expired = 0;
    while (this.lots.length && this.lots[0].expiresAt <= at) expired += this.lots.shift()!.grams;
    if (expired) {
      this.unsoldGrams -= expired;
      this.spoiledGrams += expired;
      this.quote++;
    }
    const closed = !this.receipt && at >= this.deliveryClose;
    if (closed) {
      this.settle(this.deliveryClose, 'deadline');
      this.quote++;
    }
    return expired || closed ? {expired, closed} : undefined;
  }

  get canPlant(): boolean { return this.seedlings > 0; }

  planted(): void {
    if (!this.canPlant) throw new Error('No seedling left to plant');
    this.seedlings--;
    this.quote++;
  }

  apply(cmd: StoryMarketCommand, at: number): MarketResult {
    this.advance(at);
    if (cmd.quote !== this.quote) return {ok: false, reason: 'stale'};
    switch (cmd.kind) {
      case 'promiseDelivery':
        if (at < this.bookingOpen || at >= this.bookingClose) return {ok: false, reason: 'closed'};
        if (!quantity(cmd.grams, 0, STORY_MARKET.crateGrams)) return {ok: false, reason: 'quantity'};
        this.booked = true;
        this.promisedGrams = cmd.grams;
        break;
      case 'buySeedlings': {
        if (!quantity(cmd.packs, 1, Math.floor(Number.MAX_SAFE_INTEGER / STORY_MARKET.seedlingPackPrice))) {
          return {ok: false, reason: 'quantity'};
        }
        const cost = cmd.packs * STORY_MARKET.seedlingPackPrice;
        if (cost > this.money) return {ok: false, reason: 'funds'};
        this.money -= cost;
        this.seedlings += cmd.packs * STORY_MARKET.seedlingsPerPack;
        break;
      }
      case 'buyKit': {
        const next = STORY_KITS[this.installed.length];
        if (this.installed.includes(cmd.kit) || this.installation?.kit === cmd.kit) return {ok: false, reason: 'owned'};
        if (!next || next.id !== cmd.kit || this.installation) return {ok: false, reason: 'prerequisite'};
        if (this.money < next.price) return {ok: false, reason: 'funds'};
        this.money -= next.price;
        this.installation = Object.freeze({kit: cmd.kit, status: 'scheduled', at: nextInstallAt(at)});
        break;
      }
      case 'retryKit':
        if (this.installation?.kit !== cmd.kit || this.installation.status !== 'failed') return {ok: false, reason: 'closed'};
        this.installation = Object.freeze({kit: cmd.kit, status: 'scheduled', at: nextInstallAt(at)});
        break;
      case 'deliverProduce':
      case 'sellProduce':
        if (cmd.kind === 'deliverProduce' && !this.acceptsDelivery(at)) return {ok: false, reason: 'closed'};
        if (!Number.isSafeInteger(cmd.grams) || cmd.grams <= 0) return {ok: false, reason: 'quantity'};
        if (cmd.grams > this.unsoldGrams) return {ok: false, reason: 'stock'};
        this.sell(cmd.grams);
        this.lastSale = Object.freeze({at, grams: cmd.grams, payment: cmd.grams * STORY_MARKET.pricePerGram,
          kitchen: cmd.kind === 'deliverProduce'});
        if (cmd.kind === 'deliverProduce') this.deliveredGrams += cmd.grams;
        break;
      case 'finishDelivery':
        if (!this.acceptsDelivery(at)) return {ok: false, reason: 'closed'};
        this.settle(at, this.deliveredGrams ? 'finished' : 'nothing-today');
        break;
      case 'reportShortfall':
        if (at < this.bookingClose || at >= this.deliveryOpen || !this.promisedGrams || this.shortageReported) {
          return {ok: false, reason: 'closed'};
        }
        this.shortageReported = true;
        break;
      default:
        return {ok: false, reason: 'invalid'};
    }
    this.quote++;
    return {ok: true};
  }

  private acceptsDelivery(at: number): boolean {
    return !this.receipt && at >= this.deliveryOpen && at < this.deliveryClose;
  }

  get scheduledInstallation(): StoryInstallation | null {
    return this.installation?.status === 'scheduled' ? this.installation : null;
  }

  settleInstallation(at: number, installed: boolean): void {
    const due = this.scheduledInstallation;
    if (!due || due.at !== at) throw new Error('Installation settled outside its appointment');
    if (installed) this.installed.push(due.kit);
    this.installation = installed ? null : Object.freeze({kit: due.kit, status: 'failed', at});
    this.quote++;
  }

  private sell(grams: number): void {
    this.unsoldGrams -= grams;
    this.money += grams * STORY_MARKET.pricePerGram;
    let remaining = grams;
    while (remaining > 0) {
      const lot = this.lots[0];
      const sold = Math.min(remaining, lot.grams);
      remaining -= sold;
      lot.grams -= sold;
      if (lot.grams === 0) this.lots.shift();
    }
  }

  private settle(at: number, cause: OrderReceipt['cause']): void {
    const {promisedGrams, deliveredGrams} = this;
    const status = promisedGrams === 0 ? 'open' : deliveredGrams >= promisedGrams ? 'fulfilled' : 'short';
    const bonus = status === 'fulfilled' ? promisedGrams * STORY_MARKET.orderBonusPerGram : 0;
    this.money += bonus;
    this.receipt = Object.freeze({at, status, cause, promisedGrams, deliveredGrams, bonus,
      basePayment: deliveredGrams * STORY_MARKET.pricePerGram});
  }

  view() {
    const {unsoldGrams, spoiledGrams, money, seedlings, quote, promisedGrams, deliveredGrams, receipt} = this;
    return {unsoldGrams, spoiledGrams, money, seedlings, quote, lastSale: this.lastSale,
      oldestExpiry: this.lots[0]?.expiresAt,
      equipment: {installed: [...this.installed], installation: this.installation}, order: {
      booked: this.booked, promisedGrams, deliveredGrams, receipt, shortageReported: this.shortageReported,
    }};
  }

  snapshot() {
    return {...this.view(), lots: this.lots.map(lot => ({...lot}))};
  }
}
