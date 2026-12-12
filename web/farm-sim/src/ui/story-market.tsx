import {useEffect, useRef, useState} from 'preact/hooks';
import {STORY_MARKET, type OrderReceipt, type StoryMarket, type StoryMarketCommand} from '../core/story-market';
import {STORY_KITS, type StoryKit} from '../core/story-equipment';
import {DAY_MS, localDayStart, localHour} from '../core/time';
import {clockLabel} from './field-observations';

export function credits(minor: number) { return (minor / 100).toFixed(2); }
export function marketDayTime(start: number, at: number) {
  const day = 1 + (localDayStart(at) - localDayStart(start)) / DAY_MS;
  return `Day ${day} · ${clockLabel(localHour(at))}`;
}

const SHELF: Record<StoryKit, {name: string; description: string; deni: string}> = {
  soil: {name: 'Soil kit', description: 'Two-depth probe and gateway',
    deni: 'Hold it here. Leave the cable loose. You’ll get one reading near the top and one farther down. Both go to the phone.'},
  weather: {name: 'Rain and flow kit', description: 'Rain gauge, drip meter and modelled weather history',
    deni: 'That counts what goes through the drip line. The number of cans you carried can go in the field book. That’s a different number.'},
  valve: {name: 'Timed valve', description: 'Phone control and a soil-triggered schedule',
    deni: 'It can shut the tap while you’re here selling tomatoes. You still have to fill the tank.'},
};

export function kitName(kit: StoryKit) { return SHELF[kit].name; }

function closingLine(receipt: OrderReceipt) {
  if (receipt.status === 'fulfilled') return 'That’s what you put down. Same line next week?';
  if (receipt.cause === 'nothing-today') return 'I’ll call the kitchen. Come by when the next row is ready.';
  if (receipt.status === 'open') return receipt.deliveredGrams
    ? 'I can use these. Same arrangement next week?'
    : 'Bring what you pick next week. I can weigh it when you get here.';
  return receipt.deliveredGrams
    ? 'Here’s what these come to. I’ll see who still has some.'
    : 'The kitchen called at closing. I told them your crate hadn’t come in.';
}

export function DeniCounter({market, hours, now, start, notice, firstSale, trade, close, seeMara}: {
  market: ReturnType<StoryMarket['view']>;
  hours: Pick<StoryMarket, 'bookingOpen' | 'bookingClose' | 'deliveryOpen' | 'deliveryClose'>;
  now: number;
  start: number;
  notice?: string;
  firstSale?: string;
  trade(command: StoryMarketCommand): void;
  close(): void;
  seeMara?(): void;
}) {
  const [tab, setTab] = useState<'sell' | 'buy'>('sell');
  const [weight, setWeight] = useState(() => String(market.unsoldGrams || ''));
  const [editedPromise, setPromise] = useState<string>();
  const promiseDraft = editedPromise ?? String(market.order.promisedGrams || '');
  const promise = promiseDraft === '' ? NaN : Number(promiseDraft);
  const [pending, setPending] = useState<{command: StoryMarketCommand; label: string}>();
  const confirmButton = useRef<HTMLButtonElement>(null);
  useEffect(() => { confirmButton.current?.focus(); }, [pending]);
  const grams = Number(weight);
  const validWeight = Number.isSafeInteger(grams) && grams > 0 && grams <= market.unsoldGrams;
  const booking = now >= hours.bookingOpen && now < hours.bookingClose;
  const locked = now >= hours.bookingClose && now < hours.deliveryOpen;
  const delivery = !market.order.receipt && now >= hours.deliveryOpen && now < hours.deliveryClose;
  const dayTime = (at: number) => marketDayTime(start, at);
  const openOrder = delivery && market.order.promisedGrams === 0;
  const hasDelivery = delivery && market.order.promisedGrams > market.order.deliveredGrams;
  const amount = validWeight ? credits(grams * STORY_MARKET.pricePerGram) : undefined;

  return <section class="game-panel floating story-counter" role="dialog" aria-label="Deni’s counter">
    <header><h2>Deni’s counter</h2><button autoFocus onClick={close}>Back to farm</button></header>
    <p class="counter-totals"><b>{credits(market.money)} credits</b><span>{market.unsoldGrams} g tomatoes</span></p>
    <nav class="panel-actions" aria-label="Counter">
      <button aria-pressed={tab === 'sell'} onClick={() => { setPending(undefined); setTab('sell'); }}>Sell</button>
      <button aria-pressed={tab === 'buy'} onClick={() => { setPending(undefined); setTab('buy'); }}>Buy</button>
    </nav>
    {tab === 'sell' ? <>
      {firstSale && <p>“{firstSale}”</p>}
      <p>{credits(STORY_MARKET.pricePerGram * 100)} credits per 100 g</p>
      {now < hours.bookingOpen && <p>Kitchen promises open {dayTime(hours.bookingOpen)}.</p>}
      <label>Tomatoes to weigh (g)
        <input type="number" inputMode="numeric" min="1" max={market.unsoldGrams} value={weight}
          onInput={event => {setPending(undefined); setWeight(event.currentTarget.value);}} />
      </label>
      <div class="panel-actions">
        {delivery && <button disabled={!validWeight} onClick={() => setPending({
          command: {kind: 'deliverProduce', grams, quote: market.quote}, label: `Deliver ${grams} g for ${amount} credits`,
        })}>{openOrder ? 'Weigh for the kitchen' : 'Deliver to the kitchen'}</button>}
        {!openOrder && <button disabled={!validWeight} onClick={() => setPending({
          command: {kind: 'sellProduce', grams, quote: market.quote},
          label: hasDelivery ? `Sell ${grams} g outside the kitchen order for ${amount} credits` : `Sell ${grams} g for ${amount} credits`,
        })}>Weigh sale</button>}
      </div>
      {booking && <>
        <p>“{market.order.booked && !market.order.promisedGrams
          ? 'Bring what you pick. I won’t put it on the kitchen’s sheet yet.'
          : 'The kitchen asked for a full crate. Tell me what you can bring, and I’ll find the rest.'}”</p>
        <label>Promise for the kitchen (g)
          <input type="number" inputMode="numeric" min="0" max={STORY_MARKET.crateGrams}
            value={promiseDraft} placeholder={String(STORY_MARKET.crateGrams)} onInput={event => {
              setPending(undefined);
              setPromise(event.currentTarget.value);
            }} />
        </label>
        <p>Revise by {dayTime(hours.bookingClose)}. Delivery closes {dayTime(hours.deliveryClose)}.</p>
        <button disabled={!Number.isSafeInteger(promise) || promise < 0 || promise > STORY_MARKET.crateGrams} onClick={() =>
          setPending({command: {kind: 'promiseDelivery', grams: promise, quote: market.quote},
            label: promise ? `Promise ${promise} g` : 'Leave the order open'})}>Review promise</button>
        <button onClick={() => setPending({command: {kind: 'promiseDelivery', grams: 0, quote: market.quote},
          label: 'Leave the order open'})}>Leave it open</button>
      </>}
      {locked && market.order.promisedGrams > 0 && <div>
        <p>Order locked. Deliver from {dayTime(hours.deliveryOpen)}.</p>
        {market.order.shortageReported
          ? <p>“I told them I’d know by now. I’ll call again. Bring what you’ve got in the morning.”</p>
          : <button onClick={() => trade({kind: 'reportShortfall', quote: market.quote})}>Tell Deni you’ll be short</button>}
      </div>}
      {delivery && <div class="panel-actions"><button onClick={() => setPending({
        command: {kind: 'finishDelivery', quote: market.quote},
        label: market.order.deliveredGrams > 0 ? 'Finish this delivery' : 'Nothing today',
      })}>{market.order.deliveredGrams > 0 ? 'Finish delivery' : 'Nothing today'}</button></div>}
      {market.order.promisedGrams > 0 && <p>{market.order.deliveredGrams} / {market.order.promisedGrams} g delivered</p>}
      {market.order.receipt && <>
        <p>“{closingLine(market.order.receipt)}”</p>
        <p>{market.order.receipt.deliveredGrams} g to the kitchen · {credits(market.order.receipt.basePayment)} credits paid
          · {credits(market.order.receipt.bonus)} credits bonus</p>
        {seeMara && <button onClick={seeMara}>See Mara at her table</button>}
      </>}
    </> : <>
      <p>Four tomato seedlings · {credits(STORY_MARKET.seedlingPackPrice)} credits</p>
      <p>{market.seedlings} seedlings on hand</p>
      <button disabled={market.money < STORY_MARKET.seedlingPackPrice} onClick={() => setPending({
        command: {kind: 'buySeedlings', packs: 1, quote: market.quote},
        label: `Buy four seedlings for ${credits(STORY_MARKET.seedlingPackPrice)} credits`,
      })}>Review purchase</button>
      <h3>OSI equipment</h3>
      {STORY_KITS.map(({id, price}, index) => {
        const {name, description, deni} = SHELF[id];
        const installed = market.equipment.installed.includes(id);
        const job = market.equipment.installation?.kit === id ? market.equipment.installation : null;
        const previous = STORY_KITS[index - 1];
        const locked = previous && !market.equipment.installed.includes(previous.id);
        return <details class="counter-kit" key={id}>
          <summary>{name} · {installed ? 'Installed' : job ? 'Paid' : credits(price) + ' credits'}</summary>
          <p>{description}</p>
          <p>“{deni}”</p>
          {job?.status === 'scheduled' && <p>Installation {dayTime(job.at)}. Return to the farm to let time pass.</p>}
          {job?.status === 'failed' && <button onClick={() => setPending({
            command: {kind: 'retryKit', kit: id, quote: market.quote}, label: `Reschedule the ${name.toLowerCase()} at no cost`,
          })}>Reschedule {name.toLowerCase()}</button>}
          {!job && !installed && (locked ? <p>Install the {SHELF[previous.id].name.toLowerCase()} first.</p>
            : <button disabled={market.money < price} onClick={() => setPending({
              command: {kind: 'buyKit', kit: id, quote: market.quote},
              label: `Buy the ${name.toLowerCase()} for ${credits(price)} credits`,
            })}>Review {name.toLowerCase()}</button>)}
        </details>;
      })}
    </>}
    {pending && <div class="counter-confirm">
      <p>{pending.label}</p>
      <div class="panel-actions"><button ref={confirmButton} onClick={() => {
        trade(pending.command);
        setPending(undefined);
        if (pending.command.kind === 'promiseDelivery') setPromise(undefined);
        if (pending.command.kind === 'sellProduce' || pending.command.kind === 'deliverProduce') setWeight('');
      }}>Confirm</button><button onClick={() => setPending(undefined)}>Cancel</button></div>
    </div>}
    {notice && <p role="status">{notice}</p>}
  </section>;
}
