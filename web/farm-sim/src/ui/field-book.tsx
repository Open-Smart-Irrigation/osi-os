import type {CSSProperties} from 'preact';
import {irrigationLiters} from '../core/report';
import type {ViewModel} from '../core/types';
import {basketTarget} from '../view/market-basket';
import {credits, kitName, marketDayTime} from './story-market';
import type {StoryMarket} from '../core/story-market';
import type {RecoveryReplay} from '../saved-place';

export function FieldBook({vm, icons, saved, message, keep, resume, close, rest, settings, sound, toggleSound,
  exportSave, load, story, counter, recovery}: {
  vm: ViewModel; icons: Record<string, CSSProperties>; saved?: string; message?: string; sound: boolean;
  rest(): void; keep(): void; resume(): void; close(): void; settings(): void; toggleSound(): void; exportSave(): void; load(file: File): void;
  story?: {saved?: string; start(): void; resume(): void};
  recovery?: {replays: readonly RecoveryReplay[]; exportReplay(replay: RecoveryReplay): void; discard(key: string): void};
  counter?: {market: ReturnType<StoryMarket['view']>;
    hours: Pick<StoryMarket, 'bookingOpen' | 'bookingClose' | 'deliveryOpen' | 'deliveryClose'>;
    start: number; mobile: boolean; visit(): void; mara(): void; pump(): void};
}) {
  const grams = Math.round(vm.today.pickedKg * 1000), goal = basketTarget(vm);
  return <section class="game-panel floating field-book" role="dialog" aria-label="Field book">
    <header><h2>Field book</h2><button autoFocus onClick={close}>Back to farm</button></header>
    {story && <div class="panel-actions">
      <button onClick={story.start}>Start The Blue Crate</button>
      {story.saved && <button onClick={story.resume}>Resume story <small>{story.saved}</small></button>}
    </div>}
    <div class="basket-page"><span class="tool-icon" style={icons.basket} />
      <strong>{grams >= goal ? 'Basket filled' : goal === 100 ? 'First basket' : 'Beat your best'}</strong>
      <b>{grams} / {goal} g</b>
      <progress value={grams} max={goal} aria-label="Today's basket" />
    </div>
    <p>Sweep across ripe tomatoes. Lift to pick the row.</p>
    {counter && <>
      <div class="panel-actions">
        <button onClick={counter.visit}>Go to Deni’s counter</button>
        <button onClick={counter.mara}>Talk to Mara</button>
        <button onClick={counter.pump}>Pump into the tank</button>
      </div>
      <StoryRecords {...counter} />
    </>}
    {vm.daily.length > 0 && <details class="harvest-ledger"><summary>Harvest ledger</summary>
      <table><thead><tr><th>Day</th><th>Picked</th><th>Water used</th></tr></thead>
        <tbody>{vm.daily.map((day, i) => <tr key={day.date}><th>{i + 1}</th>
          <td>{Math.round(day.pickedKg * 1000)} g</td><td>{irrigationLiters(day).toFixed(1)} L</td></tr>)}</tbody>
      </table></details>}
    <div class="book-save"><button onClick={keep}>Keep this place</button>
      <button disabled={!saved} onClick={resume}>Resume saved farm{saved && <small>{saved}</small>}</button></div>
    {message && <p role="status">{message}</p>}
    <div class="panel-actions"><button onClick={exportSave}>Save replay</button>
      <label class="book-import">Load replay<input type="file" accept=".json,application/json" onChange={e => {
        const file = e.currentTarget.files?.[0];
        if (file) load(file);
        e.currentTarget.value = '';
      }} /></label></div>
    {!!recovery?.replays.length && <fieldset aria-label="Recovery replays">
      <legend>Recovery replays</legend>
      {recovery.replays.map(replay => <div key={replay.key}>
        <p>{replay.story ? 'Story' : 'Practice'} · {replay.stamp}{replay.olderBuild ? ' · Older build' : ''}</p>
        <div class="panel-actions">
          <button onClick={() => recovery.exportReplay(replay)}>Export replay</button>
          <button onClick={() => recovery.discard(replay.key)}>Discard draft</button>
        </div>
      </div>)}
    </fieldset>}
    {vm.sky.hour < vm.sky.sunsetHour && <button class="rest-button" onClick={rest}>Rest at home until dusk</button>}
    <footer><button aria-pressed={sound} onClick={toggleSound}>Chore sounds</button>
      <button onClick={settings}>Farm settings</button></footer>
  </section>;
}

function StoryRecords({market, hours, mobile, start}: {
  market: ReturnType<StoryMarket['view']>;
  hours: Pick<StoryMarket, 'bookingOpen' | 'bookingClose' | 'deliveryOpen' | 'deliveryClose'>;
  start: number;
  mobile: boolean;
}) {
  const {order, equipment, lastSale, oldestExpiry} = market;
  const dayTime = (at: number) => marketDayTime(start, at);
  const job = equipment.installation;
  return <>
    <p>{credits(market.money)} credits · {market.unsoldGrams} g to sell · {market.seedlings} seedlings</p>
    {oldestExpiry !== undefined && <p>Oldest tomatoes keep until {dayTime(oldestExpiry)}.</p>}
    {market.spoiledGrams > 0 && <p>{market.spoiledGrams} g spoiled in storage this chapter.</p>}
    {lastSale && <p>Last {lastSale.kitchen ? 'delivery' : 'sale'} · {lastSale.grams} g for {credits(lastSale.payment)} credits</p>}
    <h3>Kitchen order</h3>
    <p>{order.promisedGrams ? `${order.deliveredGrams} of ${order.promisedGrams} g delivered`
      : order.booked ? 'Left open' : 'No promise recorded'}</p>
    {order.receipt ? <p>Order closed · {credits(order.receipt.bonus)} credits bonus</p> : <>
      <p>Promises close {dayTime(hours.bookingClose)}.</p>
      <p>Deliver {dayTime(hours.deliveryOpen)} to {dayTime(hours.deliveryClose)}.</p>
    </>}
    {job && <p>{kitName(job.kit)} · {job.status === 'scheduled' ? `Installation ${dayTime(job.at)}` : 'Paid. See Deni to retry.'}</p>}
    {equipment.installed.length > 0 && <p>Installed · {equipment.installed.map(kitName).join(', ')}</p>}
    <details class="farm-notes"><summary>Mara’s farm notes</summary>
      <p>{mobile ? 'Tap the ground to walk. Tap the tank with the can selected.' : 'Click the ground or use WASD to walk. Face the tank and press Space with the can selected.'}</p>
      <p>Give the seedling by the stake a drink. Pick the red tomatoes by the path and take them to Deni.</p>
      <p>Hoe a gap before planting. Pump into the tank while the well has water. Use the jerrycan at the shared well by the east hedge when the farm well runs low.</p>
    </details>
  </>;
}
