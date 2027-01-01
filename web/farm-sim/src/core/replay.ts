import {sha256} from '@noble/hashes/sha256';
import {utf8ToBytes} from '@noble/hashes/utils';
import type {Command} from './commands';
import {BED_A_ZONE, FARM_SITES, maraSite, STORY_SITES} from './map';
import {GameLog} from './log';
import {FarmOsiAdapter} from './osi/adapter';
import type {PhoneWrite} from './osi/bridge';
import {PLANS_PATH, VALVE_EUI} from './osi/farm-builder';
import type {DemoResponse} from './osi/types';
import {playerAction, withinReach} from './player-actions';
import {bedtimeCard, openedValveRuns, sliceReport, type SliceReport} from './report';
import {scenarioById, STORY_CHAPTER, STORY_SCENARIO} from './scenario';
import {StoryMarket, type StoryMarketCommand} from './story-market';
import {STORY_KITS, type FailedInstallation} from './story-equipment';
import type {StoryBeat, StoryOpening, StoryPlace} from './story-scenes';
import {DAY_MS, HOUR_MS, localDayStart, sleepUntil} from './time';
import {Tutorial} from './tutorial';
import type {ReplayHeader, Run, Save, ViewModel, WorldDayView} from './types';
import {WATER} from './water';

export const TICK_MS = 50;
const MAX_TICKS = 8;
const CHECKPOINT_TICKS = 600;
const BASE64 = 'ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/';

function base64(bytes: Uint8Array): string {
  let result = '';
  for (let i = 0; i < bytes.length; i += 3) {
    const [a, b = 0, c = 0] = bytes.subarray(i, i + 3);
    result += BASE64[a >> 2] + BASE64[((a & 3) << 4) | (b >> 4)]
      + (i + 1 < bytes.length ? BASE64[((b & 15) << 2) | (c >> 6)] : '=')
      + (i + 2 < bytes.length ? BASE64[c & 63] : '=');
  }
  return result;
}

type PlayerCommand = Exclude<Command, {kind: 'phoneRequest'}>;

export class FarmRun implements Run {
  readonly header: Readonly<ReplayHeader>;
  private readonly adapter: FarmOsiAdapter;
  private readonly queue: Command[] = [];
  private readonly history: Save['log'] = [];
  private readonly checkpoints: Save['checkpoints'] = [];
  private readonly eventLog = new GameLog();
  private readonly tutorial: Tutorial;
  private readonly market?: StoryMarket;
  private readonly opening?: StoryOpening;
  private readonly storyRead = new Set<StoryBeat>();
  private readonly failedInstallations: FailedInstallation[] = [];
  private readonly replayFailures = new Map<number, FailedInstallation>();
  private readonly end: number;
  private frame?: Generator<void>;
  private slicingSleep = false;
  private tick = 0;
  private accumulator = 0;
  private completedDays = 0;
  private triggerAt = -Infinity;
  private readonly parsedTimes = new Map<string, number>();
  private cachedView: Readonly<ViewModel> | undefined;
  private notice: string | undefined;
  private bedtime: ReturnType<typeof bedtimeCard> | undefined;
  private sleepCount = 0;
  private report: SliceReport | undefined;
  private revision = 0;

  constructor(header: ReplayHeader) {
    const scenario = scenarioById(header.scenario);
    if (header.format !== 1 || typeof header.build !== 'string' || !scenario.tiers.includes(header.tier)
      || header.seed !== scenario.seed || header.start !== scenario.start || ![75, 150, 300].includes(header.pace)
      || (header.story !== undefined && (header.story !== STORY_CHAPTER || scenario !== STORY_SCENARIO || header.tier !== 0))
      || [header.hints, header.moistureLens, header.pauseWhilePhoneOpen].some(value => typeof value !== 'boolean')) {
      throw new RangeError('Invalid farm replay header');
    }
    this.header = Object.freeze({...header});
    if (header.story) {
      this.market = new StoryMarket(header.start);
      this.opening = {filled: false, watered: false, picked: false, visitedCounter: false, tendedSecondRow: false};
    }
    this.end = header.start + 14 * DAY_MS;
    this.tutorial = new Tutorial(header.start, header.hints && scenario.tutorial, header.tier);
    this.adapter = new FarmOsiAdapter({
      appointment: this.market && {
        next: () => this.market?.scheduledInstallation?.at,
        settle: at => this.installEquipment(at),
      },
      dispatcher: {
        dispatchQueued: () => this.dispatchQueued(),
        dispatchPhone: cmd => this.dispatchPhone(cmd),
      },
      logPhoneTraffic: ({type, ...payload}) => {
        if (type === 'api_read' && 'path' in payload) this.eventLog.append(this.now, type, {path: payload.path});
        if (type === 'phone_refused' && 'code' in payload) this.eventLog.append(this.now, type, payload);
      },
    });
    this.adapter.build(this.header, scenario);
    this.eventLog.append(this.now, 'session_start', this.header);
  }

  get now(): number { return this.adapter.now; }
  get complete(): boolean { return this.now === this.end; }
  get phoneRevision(): number { return this.revision + this.adapter.clockRevision; }
  get tier() { return this.adapter.tier; }
  get hasCommands() { return this.history.length > 0 || this.queue.length > 0; }

  isPhoneOpen(): boolean { return this.adapter.isPhoneOpen(); }
  phoneNow(): number {
    if (this.frame && this.isPhoneOpen()) this.finishFrame();
    return this.adapter.phoneNow();
  }
  request(method: string, path: string, body?: unknown): DemoResponse {
    // A synchronous phone write must see the same completed tick as it did before slicing.
    if (this.frame && (this.isPhoneOpen() || method.toUpperCase() !== 'GET')) this.finishFrame();
    return this.adapter.request(method, path, body);
  }

  apply(cmd: Command): void {
    if (cmd.kind === 'phoneRequest') throw new Error('Phone writes enter through the bridge');
    this.queue.push(structuredClone(cmd));
  }

  /**
   * `Date.parse` with a memo. Every tick re-reads the retained trigger evaluations (at most 100), and parsing their
   * timestamps took 3 % of a replay load; a timestamp is an immutable string, so the memo returns what parsing would.
   */
  private parseTime(text: string): number {
    let at = this.parsedTimes.get(text);
    if (at === undefined) this.parsedTimes.set(text, at = Date.parse(text));
    return at;
  }

  private dispatchQueued(): void {
    while (this.queue.length > 0) this.dispatch(this.queue.shift()!);
  }

  private dispatchPhone(cmd: PhoneWrite): DemoResponse {
    this.queue.push({...cmd, simNow: 0, seq: 0});
    return this.dispatch(this.queue.shift()!)!;
  }

  /** The interactive equivalent of queuing one sleep and stepping zero real milliseconds.
   * The game holds input and normal steps until every queued command finishes. */
  *sleepSteps(): Generator<void> {
    if (this.slicingSleep) throw new Error('Sleep is already in progress');
    this.finishFrame();
    this.slicingSleep = true;
    this.apply({kind: 'sleep'});
    while (this.queue.length) yield* this.dispatchSteps(this.queue.shift()!, true);
    this.slicingSleep = false;
  }

  private dispatch(input: Command): DemoResponse | undefined {
    const result = this.dispatchSteps(input, false).next();
    if (!result.done) throw new Error('Synchronous command dispatch yielded');
    return result.value;
  }

  private *dispatchSteps(input: Command, splitSleep: boolean): Generator<void, DemoResponse | undefined> {
    if (this.complete && !(input.kind === 'phoneClose' && this.isPhoneOpen())) {
      if (input.kind !== 'phoneRequest') return;
      // Plan 4.6 logs every refused write, never its body.
      const {method, path} = input;
      this.eventLog.append(this.now, 'phone_refused', {method, path, code: 'game_refused', simNow: this.now});
      return {status: 403, headers: {'content-type': 'application/json'}, data: {error: 'game_refused'}};
    }
    const at = this.now;
    const seq = this.history.length + 1;
    const cmd = input.kind === 'phoneRequest' ? {...input, simNow: at, seq} : input;
    const advanceTo = cmd.kind === 'sleep' ? this.sleepTarget() : null;
    let response;
    if (cmd.kind === 'phoneRequest') {
      response = this.adapter.executePhoneWrite(cmd);
      const {method, path, body, simNow} = cmd;
      this.eventLog.append(at, 'phone_request', {tick: this.tick, seq, method, path, body, simNow});
    } else {
      this.eventLog.append(at, 'command', {tick: this.tick, seq, cmd});
      this.dispatchPlayer(cmd, at, advanceTo);
    }
    this.history.push({tick: this.tick, seq, cmd});
    if (advanceTo !== null) {
      if (splitSleep) yield* this.adapter.sleepBoundaries(advanceTo);
      else this.adapter.advance(advanceTo);
    }
    this.adapter.drainNow();
    if (cmd.kind === 'phoneRequest' && response && response.status >= 200 && response.status < 300
      && cmd.path.startsWith(PLANS_PATH + '/schedules')) this.tutorial.planWritten(this.adapter);
    this.collectEvents();
    return response;
  }

  private sleepTarget(): number | null {
    const world = this.adapter.world;
    if (!world.canSleep(this.now) || this.isPhoneOpen() || !withinReach(world.playerTile, FARM_SITES.houseDoor)) return null;
    return Math.min(this.end, sleepUntil(this.now)!);
  }

  private dispatchPlayer(cmd: PlayerCommand, at: number, sleepTarget: number | null): void {
    const world = this.adapter.world;
    switch (cmd.kind) {
      case 'move': world.move(at, cmd.dx, cmd.dy); break;
      case 'interact':
      case 'useTool': {
        if (cmd.kind === 'interact' && this.opening) {
          const mara = maraSite(this.header.start, at);
          if (cmd.tile.x === mara.x && cmd.tile.y === mara.y) {
            if (withinReach(world.playerTile, mara) && !world.isBusy(at) && !this.isPhoneOpen()) {
              this.notice = undefined;
              this.eventLog.append(at, 'story_mara', {});
            }
            break;
          }
        }
        if (cmd.kind === 'interact' && this.opening && world.tileAt(cmd.tile)?.feature === 'market') {
          if (!withinReach(world.playerTile, cmd.tile) || world.isBusy(at) || this.isPhoneOpen()) break;
          this.eventLog.append(at, 'story_counter', {firstVisit: !this.opening.visitedCounter});
          this.opening.visitedCounter = true;
          this.notice = undefined;
          break;
        }
        if (cmd.kind === 'useTool' && cmd.tool === 'seedling' && this.market && !this.market.canPlant) {
          this.notice = 'Buy more seedlings at Deni’s counter.';
          break;
        }
        const result = playerAction(world, at, this.tier, cmd);
        this.notice = result.text;
        this.tutorial.action(result, at);
        if (this.opening && cmd.kind === 'useTool' && cmd.tool === 'can') {
          if (result.collectedLiters) this.opening.filled = true;
          if (result.decision === 'can' && cmd.tile.x === STORY_SITES.transplant.x
            && cmd.tile.y === STORY_SITES.transplant.y) this.opening.watered = true;
          if (result.decision === 'can' && cmd.tile.x === STORY_SITES.nextTransplant.x
            && cmd.tile.y === STORY_SITES.nextTransplant.y && world.hasCrop(cmd.tile)) this.opening.tendedSecondRow = true;
        }
        if (result.pickedKg) {
          if (this.opening) this.opening.picked = true;
          this.market?.harvest(Math.round(result.pickedKg * 1000), at);
          this.eventLog.append(at, 'harvest', {tile: cmd.tile, kg: result.pickedKg});
        }
        if (result.decision === 'plant') this.market?.planted();
        break;
      }
      case 'sellProduce':
      case 'buySeedlings':
      case 'buyKit':
      case 'retryKit':
      case 'promiseDelivery':
      case 'deliverProduce':
      case 'finishDelivery':
      case 'reportShortfall':
        this.trade(cmd, at);
        break;
      case 'storyRead':
        if (this.storyBeat(cmd.place) === cmd.beat) {
          this.storyRead.add(cmd.beat);
          this.eventLog.append(at, 'story_read', {beat: cmd.beat});
        }
        break;
      case 'phoneOpen': this.adapter.setPhoneOpen(true); break;
      case 'phoneClose': this.adapter.setPhoneOpen(false); break;
      case 'sleep':
        if (sleepTarget === null) {
          this.notice = 'Sleep at the house after 18:00.';
          break;
        }
        this.bedtime = bedtimeCard(world.dayAt(at), world.energyLeft);
        this.sleepCount++;
        this.notice = undefined;
        this.revision++;
        break;
    }
  }

  private trade(cmd: StoryMarketCommand, at: number): void {
    if (!this.market || !withinReach(this.adapter.world.playerTile, STORY_SITES.market) || this.isPhoneOpen()) {
      this.notice = 'Go to Deni’s counter to trade.';
      return;
    }
    const result = this.market.apply(cmd, at);
    if (result.ok) {
      this.notice = undefined;
      this.eventLog.append(at, 'story_market', {action: cmd.kind, market: this.market.view()});
      return;
    }
    this.notice = {
      stale: 'The quote changed. Check the total and try again.',
      quantity: 'Choose a valid amount.',
      stock: 'You have fewer tomatoes available.',
      funds: 'You need more money for this purchase.',
      closed: 'That order window is closed.',
      invalid: 'Choose a trade at the counter.',
      prerequisite: 'Install the earlier kits first.',
      owned: 'This kit is already yours.',
    }[result.reason];
  }

  private installEquipment(at: number): void {
    const market = this.market!;
    const {kit} = market.scheduledInstallation!;
    const failure = this.replayFailures.get(at);
    if (failure && failure.kit !== kit) throw new Error('Saved installation does not match the current kit');
    this.replayFailures.delete(at);
    const result = failure ? {ok: false as const, reason: failure.reason} : this.adapter.installKit(kit);
    market.settleInstallation(at, result.ok);
    if (!result.ok) this.failedInstallations.push({at, kit, reason: result.reason});
    this.notice = result.ok ? kit === 'valve'
      ? 'The manual tap is closed. The valve is ready on the phone.'
      : 'The kit is installed. Check the phone.' : 'Installation failed. Ask Deni to reschedule it.';
    this.revision++;
    this.eventLog.append(at, 'story_installation', {kit, installed: result.ok,
      ...(result.ok ? {} : {reason: result.reason})});
  }

  private collectEvents(): void {
    this.cachedView = undefined;
    const world = this.adapter.world;
    const irrigation = this.adapter.drain();
    const triggers = this.adapter.triggerEvaluations()
      .filter(row => this.parseTime(row.evaluatedAt) > this.triggerAt).reverse();
    let days: readonly WorldDayView[] = [];
    if (world.completedDayCount > this.completedDays) {
      days = world.dailyRecords().slice(this.completedDays);
      this.completedDays = world.completedDayCount;
    }
    const events = [
      ...irrigation.map(event => ({at: event.kind === 'cutoff' ? event.closedAt : event.at, event, type: 'irrigation' as const})),
      ...triggers.map(event => ({at: this.parseTime(event.evaluatedAt), event, type: 'trigger_evaluation' as const})),
      ...days.map(event => ({at: event.at, event, type: 'world_daily' as const})),
    ].sort((a, b) => a.at - b.at);
    for (const {at, event, type} of events) {
      if (type === 'irrigation') {
        if (event.kind === 'cutoff') this.eventLog.append(at, 'cutoff', event);
        else this.eventLog.append(at, type, event);
        this.tutorial.irrigation(event, this.adapter);
      } else if (type === 'trigger_evaluation') {
        this.eventLog.append(at, type, event);
        this.triggerAt = at;
      } else this.eventLog.append(at, type, event);
    }
    const marketAdvance = this.market?.advance(this.now);
    if (marketAdvance && this.market) {
      if (marketAdvance.expired) this.notice = marketAdvance.expired + ' g of tomatoes spoiled in storage.';
      this.eventLog.append(this.now, 'story_market', {action: 'advance', market: this.market.view()});
    }
    if (events.length > 0) this.revision++;
    this.tutorial.observe(this.adapter);
    if (this.complete && !this.report) {
      this.report = sliceReport(this.viewModel(), openedValveRuns(this.adapter.simulatorSnapshot().outcomes), this.header);
      this.eventLog.append(this.now, 'report', this.report);
    }
  }

  private get paused(): boolean {
    return this.header.pauseWhilePhoneOpen && this.isPhoneOpen();
  }

  private advanceTick(): void {
    if (this.advanceTickState()) this.checkpoints.push(this.hash());
  }

  private advanceTickState(): boolean {
    if (this.paused || this.complete) throw new Error('Replay attempted to advance a frozen run');
    this.adapter.advance(Math.min(this.end, this.now + TICK_MS * this.header.pace));
    this.tick++;
    this.collectEvents();
    return this.tick % CHECKPOINT_TICKS === 0;
  }

  private *interactiveTicks(ticks: number): Generator<void> {
    for (let i = 0; i < ticks && !this.complete; i++) {
      if (this.advanceTickState()) {
        const digest = sha256.create();
        yield;
        for (const part of this.checkpointJson()) {
          digest.update(utf8ToBytes(part));
          yield;
        }
        this.checkpoints.push(base64(digest.digest()));
      }
    }
  }

  get pendingWork(): 'checkpoint hash' | undefined { return this.frame ? 'checkpoint hash' : undefined; }

  /** Perform one piece of the same frame. The host schedules the next call. */
  resumeStep(): boolean {
    if (!this.frame) return true;
    if (!this.frame.next().done) return false;
    this.frame = undefined;
    return true;
  }

  private finishFrame(): void {
    while (this.frame) this.resumeStep();
  }

  step(realMs: number, sliced = false): boolean {
    this.finishFrame();
    this.dispatchQueued();
    if (this.paused || this.complete) return true;
    if (!Number.isFinite(realMs) || realMs < 0) throw new RangeError('Invalid frame duration');
    this.accumulator += realMs;
    const ticks = Math.floor(this.accumulator / TICK_MS);
    this.accumulator -= ticks * TICK_MS;
    if (ticks > MAX_TICKS) this.eventLog.append(this.now, 'slow_frame', {dropped_ms: (ticks - MAX_TICKS) * TICK_MS});
    const count = Math.min(ticks, MAX_TICKS);
    if (sliced && count) {
      const frame = this.interactiveTicks(count);
      if (frame.next().done) return true;
      this.frame = frame;
      return false;
    }
    for (let i = 0; i < count && !this.complete; i++) this.advanceTick();
    return true;
  }

  viewModel(): Readonly<ViewModel> {
    return this.cachedView ??= this.adapter.viewModel();
  }

  feedback() {
    return {
      notice: this.notice, bedtime: this.bedtime, sleepCount: this.sleepCount,
      manualTapOpen: this.adapter.world.manualTapOpen, report: this.report,
      tutorial: this.tutorial.state(),
    };
  }

  eventsSince(seq: number) { return this.eventLog.since(seq); }
  marketView() { return this.market?.view(); }
  marketHours() {
    const market = this.market;
    return market && {
      bookingOpen: market.bookingOpen, bookingClose: market.bookingClose,
      deliveryOpen: market.deliveryOpen, deliveryClose: market.deliveryClose,
    };
  }
  storyDeepSoilKpa(): number | undefined {
    const kpa = this.adapter.latestProbeSample()?.values.swt_2;
    if (typeof kpa === 'number' && Number.isFinite(kpa)) return kpa;
  }

  nextSoilTriggerLiters(): number | undefined {
    if (!this.opening || this.tier < 4 || this.viewModel().valve !== 'closed') return;
    const schedule = this.adapter.zones().find(zone => zone.id === BED_A_ZONE)?.schedule;
    // The story's installer and phone already limit this schedule to soil readings.
    if (!schedule?.enabled || !schedule.duration_minutes) return;
    const today = localDayStart(this.now) + 6 * HOUR_MS;
    const next = today > this.now ? today : today + DAY_MS;
    if (next >= this.end) return;
    if (this.adapter.valvePlans().get(VALVE_EUI)?.some(plan => plan.enabled && !plan.deleted_at
      && (plan.kind === 'WEEKLY' || (plan.once_state === 'PENDING' && Date.parse(plan.fire_at ?? '') <= next)))) return;
    return schedule.duration_minutes * WATER.dripRateLpm;
  }

  storyOpening() { return this.opening && {...this.opening}; }
  storyHasRead(beat: StoryBeat): boolean { return this.storyRead.has(beat); }
  storyBeat(place: StoryPlace): StoryBeat | undefined {
    if (!this.opening || !this.market) return;
    const player = this.adapter.world.playerTile;
    if (place === 'counter' && withinReach(player, STORY_SITES.market)) {
      if (!this.storyHasRead('scale')) return 'scale';
    } else if (place === 'mara' && withinReach(player, maraSite(this.header.start, this.now))) {
      const dawn = localDayStart(this.now) + 6 * HOUR_MS;
      if (dawn === this.market.deliveryOpen && this.now >= dawn && this.now < dawn + 6 * HOUR_MS
        && !this.market.view().order.receipt
        && !this.storyHasRead('morning-started') && !this.storyHasRead('morning-skipped') && !this.storyHasRead('morning-hand')) {
        const evaluation = this.adapter.triggerEvaluations().find(row => this.parseTime(row.evaluatedAt) === dawn);
        if (evaluation?.status === 'started') return 'morning-started';
        if (evaluation?.status === 'skipped') return 'morning-skipped';
        if (this.viewModel().today.irrigationLiters.can > 0) return 'morning-hand';
      }
      if (this.market.view().order.receipt && !this.storyHasRead('repair')) return 'repair';
      if (maraSite(this.header.start, this.now) === STORY_SITES.maraWell && !this.storyHasRead('well')) return 'well';
      if (this.storyHasRead('soil-phone') && !this.storyHasRead('soil-follow-up')) return 'soil-follow-up';
      if (this.now < this.market.bookingClose && this.viewModel().sky.day > 1 && !this.storyHasRead('other-row')) return 'other-row';
    } else if (place === 'farm') {
      if (localDayStart(this.now) === localDayStart(this.header.start)) {
        if (!this.storyHasRead('tank')) return 'tank';
        if (this.opening.filled && !this.storyHasRead('seedling')) return 'seedling';
        if (this.opening.watered && !this.storyHasRead('crate')) return 'crate';
        if (this.opening.picked && !this.opening.visitedCounter && this.storyHasRead('crate') && !this.storyHasRead('route')) return 'route';
      }
      if (this.tier > 0 && this.adapter.latestProbeSample() && !this.storyHasRead('soil-phone')) return 'soil-phone';
    }
  }

  private checkpointHeader() {
    return {
      header: this.header, tick: this.tick, seq: this.history.length, now: this.now,
      phoneOpen: this.isPhoneOpen(), phoneNow: this.adapter.phoneNow(),
      tutorial: this.tutorial.state(),
      ...(this.market ? {storyMarket: this.market.snapshot(), storyOpening: {...this.opening}, storyRead: [...this.storyRead], failedInstallations: this.failedInstallations} : {}),
    };
  }

  private *checkpointJson(): Generator<string> {
    yield JSON.stringify(this.checkpointHeader()).slice(0, -1);
    yield ',"world":' + JSON.stringify(this.adapter.world.snapshot());
    yield ',"water":' + JSON.stringify(this.adapter.waterSnapshot());
    yield ',"simulator":';
    yield* this.adapter.digestJson();
    yield '}';
  }

  hash(): string {
    this.finishFrame();
    const snapshot = {...this.checkpointHeader(), world: this.adapter.world.snapshot(),
      water: this.adapter.waterSnapshot(), simulator: this.adapter.simulatorDigestInputs()};
    return base64(sha256(utf8ToBytes(JSON.stringify(snapshot))));
  }

  save(): Save {
    if (this.slicingSleep) throw new Error('Cannot save during sleep');
    this.finishFrame();
    this.dispatchQueued();
    return structuredClone({
      header: this.header, log: this.history, checkpoints: this.checkpoints,
      cursor: {tick: this.tick, seq: this.history.length, simNow: this.now},
      ...(this.failedInstallations.length ? {failedInstallations: this.failedInstallations} : {}),
    });
  }

  static load(save: Save): FarmRun {
    const run = createRun(save.header);
    const {tick, seq, simNow} = save.cursor;
    if (save.failedInstallations !== undefined) {
      if (!run.market || !Array.isArray(save.failedInstallations)) throw new Error('Invalid saved installations');
      for (const failure of save.failedInstallations) {
        if (!failure || !Number.isSafeInteger(failure.at) || failure.at <= run.now || failure.at > simNow
          || typeof failure.reason !== 'string' || !STORY_KITS.some(item => item.id === failure.kit)
          || run.replayFailures.has(failure.at)) throw new Error('Invalid saved installation');
        run.replayFailures.set(failure.at, failure);
      }
    }
    if (!Number.isSafeInteger(tick) || tick < 0 || tick > Math.ceil((run.end - run.now) / (TICK_MS * run.header.pace))
      || !Number.isSafeInteger(seq) || seq < 0 || seq > save.log.length) throw new Error('Invalid replay cursor');
    for (let index = 0; index < seq; index++) {
      const row = save.log[index];
      if (row.seq !== index + 1 || !Number.isInteger(row.tick) || row.tick < run.tick || row.tick > tick) {
        throw new Error('Invalid replay command order');
      }
      while (run.tick < row.tick) run.advanceTick();
      if (row.cmd.kind === 'phoneRequest' && (row.cmd.simNow !== run.now || row.cmd.seq !== row.seq)) {
        throw new Error('Invalid replay phone write instant');
      }
      run.dispatch(structuredClone(row.cmd));
    }
    while (run.tick < tick) run.advanceTick();
    if (run.replayFailures.size || run.history.length !== seq || run.now !== simNow || run.checkpoints.length !== save.checkpoints.length
      || run.checkpoints.some((hash, index) => hash !== save.checkpoints[index])) {
      throw new Error('Replay does not match its cursor or checkpoints');
    }
    return run;
  }
}

export type RunFeedback = ReturnType<FarmRun['feedback']>;
export function createRun(header: ReplayHeader): FarmRun { return new FarmRun(header); }
export function loadRun(save: Save): FarmRun { return FarmRun.load(save); }
