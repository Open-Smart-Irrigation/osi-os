import type {CSSProperties} from 'preact';
import {irrigationLiters} from '../core/report';
import type {ViewModel} from '../core/types';
import {basketTarget} from '../view/market-basket';

export function FieldBook({vm, icons, saved, message, keep, resume, close, rest, settings, sound, toggleSound,
  exportSave, load}: {
  vm: ViewModel; icons: Record<string, CSSProperties>; saved?: string; message?: string; sound: boolean;
  rest(): void; keep(): void; resume(): void; close(): void; settings(): void; toggleSound(): void; exportSave(): void; load(file: File): void;
}) {
  const grams = Math.round(vm.today.pickedKg * 1000), goal = basketTarget(vm);
  return <section class="game-panel floating field-book" role="dialog" aria-label="Field book">
    <header><h2>Field book</h2><button autoFocus onClick={close}>Back to farm</button></header>
    <div class="basket-page"><span class="tool-icon" style={icons.basket} />
      <strong>{grams >= goal ? 'Basket filled' : goal === 100 ? 'First basket' : 'Beat your best'}</strong>
      <b>{grams} / {goal} g</b>
      <progress value={grams} max={goal} aria-label="Today's basket" />
    </div>
    <p>Sweep across ripe tomatoes. Lift to pick the row.</p>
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
    {vm.sky.hour < vm.sky.sunsetHour && <button class="rest-button" onClick={rest}>Rest at home until dusk</button>}
    <footer><button aria-pressed={sound} onClick={toggleSound}>Chore sounds</button>
      <button onClick={settings}>Farm settings</button></footer>
  </section>;
}
