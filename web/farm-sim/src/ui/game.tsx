import {clockLabel, sampleTime, type RainChoice} from './field-observations';
import type {CSSProperties, TargetedPointerEvent} from 'preact';
import {useEffect, useRef, useState} from 'preact/hooks';
import type {Direction} from '../input/mapping';
import {isClose, stickDirection} from '../input/mapping';
import {pumpNote, waterTransfer, type MorningDecision} from './water-notes';
import {aimAt, houseSleepLabel, nearbySite} from './field-guide';
import type {RunFeedback} from '../core/replay';
import type {TileRef, ToolId, ViewModel} from '../core/types';

const TOOL_NAMES: Record<ToolId, string> = {
  hoe: 'Hoe', seedling: 'Seedling', can: 'Watering can', jerrycan: 'Jerrycan', basket: 'Basket',
};
/** Real time for `step`: none while a panel that blocks input (facilitator or About) or the sleep screen is up. */
export function frameDelta(realMs: number, panel: string | undefined, sleeping: boolean): number {
  return panel !== undefined || sleeping ? 0 : realMs;
}

export function FarmHud({vm, pickedKg, used, icons, about, book, paused, pickCredit}: {
  vm: ViewModel; pickedKg: number; used: number; icons: Record<string, CSSProperties>; paused?: boolean; pickCredit?: number; about(): void; book(): void;
}) {
  const {hour, day, sunriseHour, sunsetHour, raining} = vm.sky;
  const daylight = Math.max(0, Math.min(1, (hour - sunriseHour) / (sunsetHour - sunriseHour)));
  return <header class="farm-hud">
    <div class="clock-board">
      <div class="clock-face">
        <b><small class="game-label">game</small> Day {day} <span>/ 14</span></b>
        <time>{clockLabel(hour)}</time>
      </div>
      <div class="daylight" role="meter" aria-label="Daylight" aria-valuemin={0} aria-valuemax={100}
        aria-valuenow={Math.round(daylight * 100)} style={{'--sun': daylight * 100 + '%'}}>
        <i /><span>{paused ? 'Clock paused' : raining ? 'Rain' : vm.sky.season} · {vm.hud.canSleep ? 'Sleep ready' : hour < 18 ? 'Sleep 18:00' : 'Finish chore'}</span>
      </div>
    </div>
    <div class="farm-totals" aria-label="Farm totals">
      {([
        ['tomato', 'picked', pickedKg.toFixed(2), 'kg picked'],
        ['water', 'litres-used', used.toFixed(1), 'L gross this run'],
        ['can', 'tank-litres', vm.water.tankLiters.toFixed(0), 'L tank'],
      ] as const).map(([icon, id, value, label]) =>
        <div class={'tally' + (id === 'picked' && pickCredit !== undefined ? ' credited' : '')} key={id}><i aria-hidden="true" class="tool-icon" style={icons[icon]} />
          <span><strong data-testid={id}>{value}</strong>{id === 'picked' && pickCredit !== undefined ? <b role="status">+{Math.round(pickCredit * 1000)} g</b> : label}</span></div>)}
    </div>
    <button class="book-button" onClick={book}>Field book</button>
    <button class="about-button" onClick={about} aria-label="About this screen">?</button>
  </header>;
}

function Stick({onDirection}: {onDirection(direction: Direction): void}) {
  const [handle, setHandle] = useState({x: 0, y: 0});
  const active = useRef<number>(undefined);
  function move(event: TargetedPointerEvent<HTMLDivElement>) {
    if (active.current !== event.pointerId) return;
    const bounds = event.currentTarget.getBoundingClientRect();
    const x = event.clientX - bounds.left - bounds.width / 2;
    const y = event.clientY - bounds.top - bounds.height / 2;
    const scale = Math.min(1, 26 / Math.max(1, Math.hypot(x, y)));
    setHandle({x: x * scale, y: y * scale});
    onDirection(stickDirection(x, y));
  }
  return <div class="stick" aria-label="Movement stick"
    onPointerDown={event => {
      if (active.current !== undefined) return;
      active.current = event.pointerId;
      event.currentTarget.setPointerCapture(event.pointerId);
      move(event);
    }}
    onPointerMove={move}
    onLostPointerCapture={event => {
      if (event.pointerId !== active.current) return;
      active.current = undefined;
      setHandle({x: 0, y: 0});
      onDirection({dx: 0, dy: 0});
    }}>
    <span style={{transform: 'translate(' + handle.x + 'px,' + handle.y + 'px)'}} />
  </div>;
}

export function ToolBelt({vm, icons, selected, select}: {
  vm: ViewModel; icons: Record<string, CSSProperties>; selected: ToolId; select(tool: ToolId): void;
}) {
  return <div class="tool-belt" aria-label="Tools">
    {vm.hud.tools.map((tool, i) => <button key={tool} title={TOOL_NAMES[tool] + ' (' + (i + 1) + ')'}
      aria-label={TOOL_NAMES[tool]} aria-pressed={tool === selected} onClick={() => select(tool)}>
      <span aria-hidden="true" class="tool-icon" style={icons[tool]} />
      <span class="tool-name">{tool === 'can' ? 'Can' : TOOL_NAMES[tool]}</span>
      <small class={tool === 'can' || tool === 'jerrycan' ? 'volume' : 'shortcut'}>{tool === 'can' ? vm.hud.canLiters + ' L' : tool === 'jerrycan' ? vm.hud.jerrycanLiters + ' L' : i + 1}</small>
    </button>)}
    <div class="energy"><label htmlFor="energy">Energy {vm.player.energy}</label>
      <meter id="energy" min={0} max={vm.hud.maxEnergy} value={vm.player.energy} />
    </div>
  </div>;
}

export function GameControls({vm, feedback, hint, sites, target, openPhone, book, direction, selected, decision, compact,
  aimLabel, receipt, leaves, valve, locateProbe, forecast, deepCheck, tankDemand}: {
  vm: ViewModel; feedback: RunFeedback; selected: ToolId; hint?: string; aimLabel?: string; compact: boolean;
  decision?: MorningDecision; valve?: string; forecast?: RainChoice; deepCheck?: string; tankDemand?: string;
  receipt?(): void; locateProbe?(): void;
  leaves?: {rolledAt: string; openedAt?: string; icons: Record<string, CSSProperties>};
  sites: Readonly<Record<'houseDoor' | 'tank' | 'pump' | 'firstBed', TileRef>>;
  target(tile: TileRef, action: ToolId | 'interact' | 'sleep'): void;
  openPhone(): void; book(): void; direction(direction: Direction): void;
}) {
  const [showRoutes, setRoutes] = useState(false);
  const [waitDate, setWaitDate] = useState<string>();
  const actions = useRef<HTMLDivElement>(null);
  const routeButton = useRef<HTMLButtonElement>(null);
  useEffect(() => {
    if (!showRoutes) return;
    const dismiss = (event: PointerEvent) => {
      if (!actions.current?.contains(event.target as Node)) setRoutes(false);
    };
    const escape = (event: KeyboardEvent) => {
      if (event.key === 'Escape') { setRoutes(false); routeButton.current?.focus(); }
    };
    document.addEventListener('pointerdown', dismiss);
    document.addEventListener('keydown', escape);
    return () => {
      document.removeEventListener('pointerdown', dismiss);
      document.removeEventListener('keydown', escape);
    };
  }, [showRoutes]);

  const local = nearbySite(vm);
  const go = (tile: TileRef, action: ToolId | 'interact' | 'sleep') => {
    if (showRoutes) routeButton.current?.focus();
    setRoutes(false);
    target(tile, action);
  };
  const tapLabel = feedback.manualTapOpen ? 'Close tap' : 'Open tap';
  const atTank = local?.feature === 'tank';
  const tankInReach = isClose(vm.player.at, sites.tank);
  const atPump = isClose(vm.player.at, sites.pump) || local?.feature === 'well';
  const atWell = local?.feature === 'shared-well';
  const toolLabel = {can: 'Water tile', hoe: 'Till soil', seedling: 'Plant seedling', basket: 'Pick tomatoes', jerrycan: 'Jerrycan'};
  const container = selected === 'jerrycan' ? 'jerrycan' : 'can';
  const transfer = atTank || atWell ? waterTransfer(vm, atTank ? 'tank' : 'shared-well', container)
    : local?.bed && selected === 'can' ? waterTransfer(vm, 'bed', 'can') : undefined;
  return <>
    <Stick onDirection={direction} />
    <div class="action-area">
      {(valve || deepCheck || forecast || aimLabel || transfer || hint || feedback.notice || atPump || decision || vm.hud.moistureLens) &&
        <aside class="field-note" aria-label="Farm notes">
          {aimLabel && <p class="aim-caption">{aimLabel}</p>}
          {hint && !forecast && <p>{hint}</p>}
          {leaves && <p class="leaf-pair" aria-label="Observed bed B transplant"><b>game</b>
            <i class="tool-icon" style={leaves.icons.rolling} />{leaves.rolledAt} rolled
            {leaves.openedAt && <><i class="tool-icon" style={leaves.icons.turgid} />{leaves.openedAt} open</>}
          </p>}
          {transfer && <p><b>game</b> {transfer.reason && aimLabel?.endsWith(transfer.reason)
            ? transfer.stock : transfer.note}</p>}
          {atPump && <p>{pumpNote(vm)} {tankDemand}</p>}
          {deepCheck && <p><b>game</b> {deepCheck}</p>}
          {valve && <p role="status"><b>game</b> {valve}</p>}
          {forecast && <div class="rain-choice">
            <b>game</b> Phone at {sampleTime(forecast.at)}
            <dl>{([['Rain next 24 h', forecast.forecast], ['Rain today', forecast.rain], ['Crop use today', forecast.demand]] as const)
              .map(([label, value]) => <div key={label}><dt>{label}</dt><dd>{value === null ? 'Unavailable' : value + ' mm'}</dd></div>)}</dl>
            {waitDate === vm.sky.date && !feedback.manualTapOpen && <p>Waiting. After rain, check the phone and feel the soil.</p>}
            <button {...aimAt(sites.tank)} onClick={() => { setWaitDate(undefined); go(sites.tank, 'interact'); }}>{tapLabel}</button>
            {!feedback.manualTapOpen && <button onClick={() => setWaitDate(vm.sky.date)}>Wait</button>}
            <button {...aimAt(sites.firstBed)} onClick={() => go(sites.firstBed, 'interact')}>Recheck soil</button>
          </div>}
          {decision && <DecisionNote decision={decision} />}
          {feedback.notice && !(atPump && feedback.notice === 'Check the tank, well and your energy before pumping.') && <p role="status">{feedback.notice}</p>}
          {vm.hud.moistureLens && <p>Moisture lens · game · blue means wetter soil</p>}
        </aside>}
      <div class="farm-actions" aria-label="Farm actions" ref={actions}>
        <div class="farm-navigation">
          <button ref={routeButton} aria-expanded={showRoutes} aria-controls={showRoutes ? "farm-routes" : undefined}
            onClick={() => setRoutes(!showRoutes)}>Go to…</button>
          <button class={vm.hud.canSleep ? 'chore' : undefined} disabled={!vm.hud.canSleep}
            {...aimAt(sites.houseDoor)} onClick={() => go(sites.houseDoor, 'sleep')}>{houseSleepLabel(vm)}</button>
        </div>
        <button class="portrait-book" onClick={book}>Field book</button>
        {showRoutes ? <div class="route-list" id="farm-routes" role="group" aria-label="Go to a chore">
          <button {...aimAt(sites.firstBed)} onClick={() => go(sites.firstBed, 'interact')}>Feel soil</button>
          <button {...aimAt(sites.tank, 'can')} onClick={() => go(sites.tank, 'can')}>Fill can</button>
          <button {...aimAt(sites.pump)} onClick={() => go(sites.pump, 'interact')}>Pump</button>
          {vm.tier < 3 && <button {...aimAt(sites.tank)} onClick={() => go(sites.tank, 'interact')}>{tapLabel}</button>}
          {locateProbe && <button onClick={() => { setRoutes(false); locateProbe(); }}>Locate probe</button>}
        </div> : <>
          {local?.bed && <>
            {selected !== 'jerrycan' && <button class="chore" {...aimAt(local.at, selected)} onClick={() => go(local.at, selected)}>{toolLabel[selected]}</button>}
            <button {...aimAt(local.at)} onClick={() => go(local.at, 'interact')}>Feel soil</button>
          </>}
          {(atTank || atWell) && local && <button class="chore" {...aimAt(local.at, selected === 'jerrycan' ? 'jerrycan' : 'can')} onClick={() => go(local.at, selected === 'jerrycan' ? 'jerrycan' : 'can')}>
            {transfer?.label}
          </button>}
          {!compact && tankInReach && vm.tier < 3 && <button {...aimAt(sites.tank)} onClick={() => go(sites.tank, 'interact')}>{tapLabel}</button>}
          {(local?.feature === 'pump' || local?.feature === 'well') &&
            <button class="chore" {...aimAt(local.at)} onClick={() => go(local.at, 'interact')}>Pump</button>}
        </>}

        {receipt && <button onClick={receipt}>Last receipt</button>}
        {vm.hud.canUsePhone && <button class="raise-phone" onClick={openPhone}>Raise phone</button>}
      </div>
    </div>
    {selected === 'basket' && !hint?.startsWith('Sweep') && <p class="basket-hint">Sweep across ripe tomatoes. Lift to pick the row.</p>}
    <p class="keys-hint">Move WASD or arrows · E interact · Space use tool · Click a tile to approach it</p>
  </>;
}

function DecisionNote({decision}: {decision: MorningDecision}) {
  return <p class="trigger-note"><b>game</b> {decision.heading}<br />{decision.detail}</p>;
}

export function PhoneNotes({report, decision, valve}: {report: boolean; decision?: MorningDecision; valve?: string}) {
  return <>
    {(decision || valve) && <aside class="field-note" aria-label="Farm valve status">
      {decision && <DecisionNote decision={decision} />}{valve && <p role="status"><b>game</b> {valve}</p>}
    </aside>}
    {report && <div class="field-note phone-notice" role="status">
      game · Lower the phone to see the farm report.
    </div>}
  </>;
}
