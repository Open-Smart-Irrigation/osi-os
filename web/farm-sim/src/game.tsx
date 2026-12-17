import {render} from 'preact';
import {basketTarget, FIRST_BASKET_GRAMS} from './view/market-basket';
import {FieldBook} from './ui/field-book';
import {DeniCounter} from './ui/story-market';
import {StoryDialogue} from './ui/story-dialogue';
import {setPolish} from './ui/language';
import {choreSound} from './view/chore-sound';
import {clockLabel} from './ui/field-observations';
import {FARM_SITES, STORY_SITES, BED_A_AREA_M2, isFarmhouseTile} from './core/map';
import {createRun, loadRun, TICK_MS, type FarmRun} from './core/replay';
import {defaultHeader, defaultStoryHeader, scenarioById, SCENARIOS} from './core/scenario';
import {irrigationLiters} from './core/report';
import {rollingTransplant} from './core/tutorial';
import type {ReplayHeader, TileRef, ViewModel} from './core/types';
import type {StoryBeat, StoryPlace} from './core/story-scenes';
import {inputController} from './input/controller';
import {facingTile, tileAt} from './input/mapping';
import {startLoop} from './loop';
import {createReplayFileLoader, type ReplaySource} from './replay-file';
import {browserPlaces, type PlaceVersion, type RecoveryReplay} from './saved-place';
import {SleepJump} from './sleep-jump';
import {completedChore, CUE_MS, type ChoreCue} from './view/chore-cue';
import {createFarmRenderer} from './view/renderer';
import {download, LogExport} from './ui/export';
import {deepComparison, observeLeaves, rainChoice, ValveNotes, type LeafChecks, type RainChoice} from './ui/field-observations';
import {DAY_MS, HOUR_MS, localDate, localDayStart, MINUTE_MS} from './core/time';
import {PROBE_EUI, ZONE_PATH} from './core/osi/farm-builder';
import {FarmHud, frameDelta, GameControls, PhoneNotes, ToolBelt} from './ui/game';
import {pointerTile} from './input/pointer';
import {fieldAim, harvestAim, pointerMark, toolMark, type FieldMark} from './ui/field-guide';
import {morningDecision, tankDemandNote, type MorningDecision} from './ui/water-notes';
import {cursorStyles, FieldMarks} from './ui/field-marks';
import {tutorialAdvice} from './ui/hints';
import {About, Bedtime, Facilitator, Report} from './ui/overlays';
import {createPhoneHost, type PhoneHost} from './phone-host';

const BUILD = import.meta.env.PROD ? new URL(import.meta.url).pathname.split('/').pop()! : 'm1-dev';
type DialogueBeat = StoryBeat | 'greeting';
type Panel = 'facilitator' | 'about' | 'receipt' | 'book' | 'story' | 'market' | 'replace-story' | 'replace-place';
const newWriter = () => Array.from(crypto.getRandomValues(new Uint32Array(4))).join('-');
const unsavedStory = 'This story is not saved on this device. Export a replay to keep a copy.';

function ownTransplant(vm: ViewModel) {
  const {x, y} = STORY_SITES.nextTransplant;
  return vm.plants.find(plant => plant.at.x === x && plant.at.y === y && plant.stage === 'transplant');
}

function maraReaction(vm: ViewModel, tapOpen: boolean) {
  if (!vm.story) return;
  if (vm.water.tankLiters === 0 && (vm.today.irrigationLiters.tap > 0 || (vm.daily.at(-1)?.irrigationLiters.tap ?? 0) > 0)) {
    return tapOpen ? 'Tank’s empty. Close the tap before you put any more water in.'
      : 'Tank’s empty. Check the well before you open that tap again.';
  }
}

function transplantReply(vm: ViewModel) {
  const plant = ownTransplant(vm);
  if (!plant) return 'That gap you left is still empty.';
  if (plant.stress === 'dead') return 'The seedling in the gap didn’t make it.';
  if (plant.stress === 'rolling') return 'The leaves are rolled up tight.';
  if (plant.stress !== 'turgid') return 'The little one’s drooping again.';
  return 'The little one beside yours is standing up straight.';
}

function bedtimeFollowUp(run: FarmRun, vm: ViewModel, tapOpen: boolean) {
  if (!vm.story) return;
  const order = run.marketView()?.order;
  const hours = run.marketHours();
  if (order?.promisedGrams && !order.receipt && hours && localDate(hours.deliveryOpen) === vm.sky.date) {
    return `Deni’s expecting ${order.promisedGrams} g for the kitchen. Take the crate to his counter after six.`;
  }
  if (vm.water.tankLiters === 0) {
    if (tapOpen) return 'The tank is empty. Close the tap before refilling it.';
    return vm.water.wellLiters > 0 ? 'The tank is empty. Work the pump before you water again.'
      : 'The tank and the farm well are empty. Bring the jerrycan to the well by the east hedge.';
  }
  const plant = ownTransplant(vm);
  if (plant && plant.stress !== 'dead') return 'Check the seedling you planted beside Mara’s before the sun gets high.';
}

export async function bootGame(root: HTMLElement, facilitator: boolean) {
  const query = new URLSearchParams(location.search);
  const language = query.get('lang') ?? 'en';
  if (language === 'pl') await setPolish();
  const compact = query.get('hud') !== 'full' && (query.has('android') || matchMedia('(pointer: coarse)').matches);
  root.classList.toggle('farm-compact', compact);
  const sounds = choreSound();
  root.addEventListener('pointerdown', sounds.unlock);
  window.addEventListener('keydown', sounds.unlock);
  let tray: 'tools' | 'actions' | undefined;
  const slot = 'osi-farm.place.' + BUILD;
  const storySlot = slot + '.blue-crate';
  const native = (window as Window & {FarmFiles?: {
    loadPlace?(key: string): string | null;
    keepPlace?(key: string, value: string): boolean;
    finishFarm?(): void;
  }}).FarmFiles;
  let saved: string | undefined;
  let storySaved: string | undefined;
  let recoveryReplays: RecoveryReplay[] = [];
  const places = native?.loadPlace && native.keepPlace ? undefined : browserPlaces([slot, storySlot], key => {
    void refreshPlace(key);
    refreshRecoveryReplays();
  });
  function refreshRecoveryReplays() {
    recoveryReplays = places?.drafts() ?? [];
  }
  const readNativePlace = (key: string) => native?.loadPlace?.(key) ?? localStorage.getItem(key);
  const readPlace = (key: string) => places ? places.read(key) : readNativePlace(key);
  function describePlace(key: string, value: PlaceVersion) {
    let stamp: string | undefined;
    try { stamp = JSON.parse(value ?? 'null')?.stamp; } catch { /* Preserve unreadable saved bytes. */ }
    if (key === storySlot) storySaved = stamp;
    else saved = stamp;
  }
  async function refreshPlace(key: string): Promise<PlaceVersion | undefined> {
    try {
      const version = await readPlace(key);
      describePlace(key, version);
      return version;
    } catch {
      return undefined;
    }
  }
  await places?.recover();
  refreshRecoveryReplays();
  const [practiceVersion] = await Promise.all([refreshPlace(slot), refreshPlace(storySlot)]);
  const scene = document.createElement('div');
  scene.id = 'farm-scene';
  const phone = document.createElement('div');
  phone.id = 'farm-phone';
  phone.hidden = true;
  const ui = document.createElement('div');
  ui.id = 'farm-ui';
  root.append(scene, phone, ui);
  const generated = new URL('generated/', document.baseURI);
  const renderer = await createFarmRenderer(scene, generated);
  renderer.canvas.tabIndex = -1;
  const marks = scene.appendChild(document.createElement('div'));
  const cursors = cursorStyles(renderer, generated);
  const aim = fieldAim(renderer.canvas);
  // ?perf loads the section 12 probe for tests/e2e/perf.spec.ts; without it nothing extra loads.
  if (new URLSearchParams(location.search).has('perf')) (await import('./render-review')).installPerfProbe(renderer);
  const reducedMotion = matchMedia('(prefers-reduced-motion: reduce)');
  const toolIcon = Object.fromEntries(['hoe', 'seedling', 'can', 'jerrycan', 'basket', 'tomato', 'water', 'report', 'rolling', 'turgid'].map(tool => {
    const {frame, image, width, height} = renderer.atlasRegion(tool === 'rolling' || tool === 'turgid' ? 'crop.tomato.transplant.' + tool + '.0' : 'icon.' + tool);
    return [tool, {
      backgroundImage: 'url("' + new URL(image, generated).href + '")',
      backgroundPosition: `-${frame.x * 2}px -${frame.y * 2}px`,
      backgroundSize: `${width * 2}px ${height * 2}px`,
    }] as const;
  }));

  let run: FarmRun;
  let host: PhoneHost;
  let eventExport: LogExport;
  let panel: Panel | undefined = facilitator ? 'facilitator' : query.has('practice') && !saved && !storySaved ? undefined : 'book';
  let problem: string | undefined;
  let saveProblem: string | undefined;
  let soldProduce = false;
  let firstSale: string | undefined;
  let wellChoice: 'preparing' | 'waiting' | 'filling' | 'settling' | undefined;
  let wellSaveFailed = false;
  let guestWarningUntil = 0;
  let pendingStory: {version: PlaceVersion | undefined; replay?: FarmRun; stillSelected?: () => boolean;
    allowUnsaved: boolean} | undefined;
  let savingStory = false;
  let recoverOnExit = false;
  let pendingPlace: {version: PlaceVersion | undefined; back: Panel | undefined; proceed?: () => void} | undefined;
  let ownedVersion: PlaceVersion | undefined;
  let writer: string;
  let checkpointSequence: number;
  let settledSequence: number;
  const changedPlace = 'The saved place changed. Review it again before replacing it.';
  let dialogue: {beat: DialogueBeat; place: StoryPlace} | undefined;
  let sleep: {until: number; expectedCount: number; dispatched: boolean; saving: boolean; saveFailed: boolean; jump?: SleepJump} | undefined;
  let decision: MorningDecision | undefined;
  let valves: ValveNotes;
  let forecast: RainChoice | undefined;
  let deepReading: string | undefined;
  let historyReadAt = -Infinity;
  let probeUntil = 0;
  let roll: TileRef | undefined;
  let leaves: LeafChecks | undefined;
  let pick: {tile: TileRef; kg: number; until: number; filled: boolean} | undefined;
  let fieldNotice: {text: string; until: number} | undefined;
  let revision: number;
  let session = 0;
  function setPanel(next: Panel | undefined) {
    if (panel !== next) {
      if (panel === 'market') firstSale = undefined;
      if (panel === 'replace-story') pendingStory = undefined;
      if (panel === 'replace-place') pendingPlace = undefined;
      panel = next;
      session++;
      if (next === 'book') refreshRecoveryReplays();
    }
  }
  let lastView: ReturnType<FarmRun['viewModel']>;
  let lastTap = false;
  let cue: ChoreCue | undefined;
  let restUntil = 0;
  let workingTile: TileRef | undefined;
  let returnUntil = 0;
  const togglePhone = () => {
    const phoneOpen = run.isPhoneOpen();
    if (!phoneOpen && (panel || sleep || wellChoice || restUntil || run.complete || run.tier === 0)) return;
    tray = undefined;
    input.clear();
    run.apply({kind: phoneOpen ? 'phoneClose' : 'phoneOpen'});
  };
  const controls = () => !!run.pendingWork || !!wellChoice || restUntil !== 0 || panel !== undefined || sleep !== undefined || run.isPhoneOpen() || run.complete;
  const input = inputController(renderer.canvas, {
    view: () => run.viewModel(), send: cmd => run.apply(cmd), isBlocked: controls, openPhone: togglePhone, openBook: () => openBook(),
    rest() {
      const vm = run.viewModel();
      if (vm.sky.hour >= vm.sky.sunsetHour) return;
      input.clear();
      restUntil = localDayStart(vm.simNow) + vm.sky.sunsetHour * HOUR_MS;
    },
    sleep() {
      if (!run.viewModel().hud.canSleep) return;
      input.clear();
      sleep = {until: performance.now() + 220, expectedCount: run.feedback().sleepCount + 1,
        dispatched: false, saving: false, saveFailed: false};
      const bed = sleep;
      void keepActive().then(saved => { if (sleep === bed && !bed.dispatched) bed.saveFailed = !saved; });
    },
    toggleFacilitator() {
      if (savingStory || wellChoice || run.pendingWork || sleep || restUntil || run.isPhoneOpen()) return;
      input.clear();
      problem = undefined;
      setPanel(panel === 'facilitator' ? undefined : 'facilitator');
    },
  });

  renderer.canvas.addEventListener('pointerup', event => {
    if (controls() || event.button !== 0 || !event.isPrimary) return;
    const vm = run.viewModel();
    const tile = pointerTile(vm, renderer.canvas.getBoundingClientRect(), event.clientX, event.clientY,
      {tool: input.selected, interact: event.shiftKey});
    if (!tile) return;
    const mark = pointerMark(vm, tile, input.selected, event.shiftKey);
    if (mark.label !== 'Blocked') aim.approach(vm, mark);
  });
  window.addEventListener('keydown', event => {
    if (!event.defaultPrevented || controls() || (event.code !== 'KeyB' && event.code !== 'KeyE')) return;
    const vm = run.viewModel();
    if (event.code === 'KeyB' || isFarmhouseTile(facingTile(vm.player))) {
      aim.approach(vm, pointerMark(vm, FARM_SITES.houseDoor, input.selected, false));
    }
  });
  window.addEventListener('blur', () => aim.clear());

  const activePlace = () => run.header.story ? storySlot : slot;
  function start(next: FarmRun, acceptedVersion?: PlaceVersion, checkpoint?: {writer: string; sequence: number}) {
    host?.dispose();
    input.clear();
    aim.clear();
    input.select(next.header.hints && next.viewModel().sky.day === 1 ? 'basket' : 'can');
    restUntil = 0;
    wellChoice = undefined;
    wellSaveFailed = false;
    guestWarningUntil = 0;
    soldProduce = false;
    firstSale = undefined;
    workingTile = undefined;
    returnUntil = 0;
    tray = undefined;
    run = next;
    ownedVersion = acceptedVersion;
    writer = checkpoint?.writer ?? newWriter();
    checkpointSequence = settledSequence = checkpoint?.sequence ?? 0;
    recoverOnExit = false;
    lastView = run.viewModel();
    lastTap = run.feedback().manualTapOpen;
    cue = undefined;
    decision = undefined;
    eventExport = new LogExport(run.header, performance.now());
    valves = new ValveNotes();
    forecast = undefined;
    deepReading = undefined;
    historyReadAt = -Infinity;
    probeUntil = 0;
    host = createPhoneHost(phone, {
      isPhoneOpen: () => next.isPhoneOpen(), phoneNow: () => next.phoneNow(),
      request(method, path, body) {
        const response = next.request(method, path, body);
        if ((next.tier === 2 || (next.header.story && next.tier >= 2))
          && method.toUpperCase() === 'GET' && path.split('?')[0] === ZONE_PATH + '/environment-summary') {
          forecast = response.status === 200 ? rainChoice(response.data, localDate(next.now)) : undefined;
        }
        return response;
      },
    }, {onLower: togglePhone, language});
    roll = undefined;
    leaves = undefined;
    pick = undefined;
    fieldNotice = undefined;
    sleep = undefined;
    revision = run.phoneRevision;
    problem = undefined;
    saveProblem = undefined;
    dialogue = undefined;
    pendingStory = undefined;
    pendingPlace = undefined;
    session++;
  }

  start(createRun(defaultHeader(BUILD)), practiceVersion === null ? null : undefined);
  const close = () => {
    if (savingStory || wellChoice === 'preparing') return;
    if (panel === 'replace-place' || panel === 'replace-story') {
      problem = undefined;
      setPanel(panel === 'replace-place' ? pendingPlace?.back : run.complete ? undefined : 'book');
      return;
    }
    const next = panel === 'story' ? dialogue : undefined;
    if (next && next.beat !== 'greeting' && next.beat !== 'well') {
      run.apply({kind: 'storyRead', beat: next.beat, place: next.place});
      if (next.beat === 'crate') input.select('basket');
    }
    dialogue = undefined;
    setPanel(next?.place === 'counter' ? 'market' : undefined);
    problem = undefined;
    if (!panel) renderer.canvas.focus({preventScroll: true});
  };
  function showDialogue(place: StoryPlace, firstBasket?: TileRef) {
    const beat = run.storyBeat(place) ?? (place === 'mara' ? 'greeting' : undefined);
    if (!beat) return false;
    if (beat === 'route' && (firstBasket || input.pickingTiles.length > 0)) return false;
    input.clear();
    dialogue = {beat, place};
    setPanel('story');
    return true;
  }
  async function chooseWell(choice: 'waiting' | 'filling') {
    if (wellChoice || dialogue?.beat !== 'well') return;
    wellChoice = 'preparing';
    // Keep the encounter available if the page leaves before the turn finishes.
    wellSaveFailed = !await keepActive(true);
    wellChoice = choice;
    close();
    run.apply({kind: 'storyRead', beat: 'well', place: 'mara'});
    if (choice === 'waiting') restUntil = run.now + 5 * MINUTE_MS;
    else {
      const tool = input.selected === 'can' ? 'can' : 'jerrycan';
      input.select(tool);
      input.target(FARM_SITES.sharedWell, tool, true);
    }
  }
  const openBook = () => {
    if (controls()) return;
    input.clear();
    setPanel('book');
    problem = undefined;
    tray = undefined;
  };
  renderer.canvas.addEventListener('pointerdown', () => { tray = undefined; returnUntil = 0; });
  function dismissBedtime() {
    const saveFailed = sleep?.saveFailed;
    sleep = undefined;
    if (saveFailed) setPanel('book');
  }
  window.addEventListener('farmback', event => {
    if (run.isPhoneOpen()) togglePhone();
    else if (panel) close();
    else if (restUntil) restUntil = 0;
    else if (tray) tray = undefined;
    else if (sleep?.dispatched && !sleep.saving) dismissBedtime();
    else if (!sleep && !wellChoice) {
      if (ownedVersion === undefined && !run.hasCommands) return;
      void leaveRun(() => native?.finishFarm?.());
    }
    event.preventDefault();
  });

  function capturePlace(target: FarmRun, writer: string, sequence: number) {
    const replay = target.save();
    const vm = target.viewModel();
    const stamp = 'D' + vm.sky.day + ' · ' + clockLabel(vm.sky.hour) + ' · ' + Math.round(vm.today.pickedKg * 1000) + ' g';
    return {slot: target.header.story ? storySlot : slot, writer, sequence,
      value: JSON.stringify({stamp, replay, version: writer + ':' + sequence})};
  }

  function writePlace(checkpoint: ReturnType<typeof capturePlace>, expected: PlaceVersion, atExit = false) {
    return places ? places.write({...checkpoint, expected}, atExit)
      : writeNativePlace(checkpoint.slot, expected, checkpoint.value);
  }

  async function keep(report = true, atExit = false): Promise<boolean> {
    const target = run;
    const expected = ownedVersion;
    if (expected === undefined) return false;
    const sequence = ++checkpointSequence;
    try {
      const checkpoint = capturePlace(target, writer, sequence);
      const {slot: key, value} = checkpoint;
      const result = await writePlace(checkpoint, expected, atExit);
      if (run !== target || settledSequence > sequence) return result.saved;
      if (atExit && checkpointSequence > sequence) return true;
      settledSequence = sequence;
      if (!result.saved) {
        describePlace(key, result.current);
        ownedVersion = undefined;
        recoverOnExit = true;
        problem = undefined;
        saveProblem = changedPlace;
        return false;
      }
      describePlace(key, value);
      ownedVersion = value;
      recoverOnExit = false;
      saveProblem = undefined;
      if (report) problem = 'Saved on this device.';
      return true;
    } catch {
      if (run === target && atExit && checkpointSequence > sequence) return true;
      if (run === target && settledSequence <= sequence) {
        settledSequence = sequence;
        problem = undefined;
        saveProblem = 'Could not save on this device. Use Save replay to keep a copy.';
      }
      return false;
    }
  }

  function writeNativePlace(key: string, expected: PlaceVersion, value: string) {
    const current = readNativePlace(key);
    if (current !== expected) return {saved: false, current};
    if (!native?.keepPlace?.(key, value)) throw new Error('Android save failed');
    return {saved: true, current};
  }

  async function keepFromBook() {
    const opened = session;
    if (ownedVersion !== undefined && await keep()) return;
    if (opened === session && ownedVersion === undefined) await reviewPlace();
  }
  async function keepActive(atExit = false) {
    if (ownedVersion !== undefined) return (!run.hasCommands && !saveProblem) || keep(false, atExit);
    if (atExit && recoverOnExit && places) {
      try {
        places.stage(capturePlace(run, writer, ++checkpointSequence));
      } catch {
        saveProblem = 'Could not keep a recovery copy. Use Save replay to keep this chapter.';
        return false;
      }
    }
    return true;
  }
  async function reviewPlace(proceed?: () => void, stillSelected?: () => boolean) {
    const opened = session;
    const version = await refreshPlace(activePlace());
    if (opened !== session || stillSelected?.() === false) return;
    problem = undefined;
    pendingPlace = {version, back: panel, proceed};
    setPanel('replace-place');
  }
  async function acceptedPlace(key: string, pending: {version: PlaceVersion | undefined}) {
    const opened = session;
    const version = await refreshPlace(key);
    if (opened !== session) return undefined;
    if (version === pending.version && version !== undefined) return version;
    pending.version = version;
    problem = version === undefined ? 'Could not read the saved place. Try again.' : changedPlace;
    return undefined;
  }
  async function finishPlaceReview(save: boolean) {
    const pending = pendingPlace;
    if (!pending) return;
    if (save) {
      const version = await acceptedPlace(activePlace(), pending);
      if (version === undefined || pending !== pendingPlace) return;
      const target = run;
      ownedVersion = version;
      if (!await keep(true)) { if (run === target) ownedVersion = undefined; return; }
      if (pending !== pendingPlace) return;
    }
    setPanel(pending.back);
    pending.proceed?.();
  }
  async function leaveRun(proceed: () => void, stillSelected?: () => boolean, saveFailed?: () => void) {
    if (ownedVersion === undefined && run.hasCommands) return reviewPlace(proceed, stillSelected);
    const opened = session;
    const saved = await keepActive();
    if (opened !== session || stillSelected?.() === false) return;
    if (saved) return proceed();
    if (ownedVersion === undefined) return reviewPlace(proceed, stillSelected);
    if (saveFailed) return saveFailed();
    setPanel('book');
  }
  function saveOnHide() {
    if (savingStory || wellChoice || sleep && !sleep.dispatched) return;
    const target = run;
    void keepActive(true).then(saved => { if (!saved && target === run && !panel) setPanel('book'); });
  }
  document.addEventListener('visibilitychange', () => { if (document.hidden) saveOnHide(); });
  window.addEventListener('pagehide', saveOnHide);

  function offerUnsavedStory(replay?: FarmRun, stillSelected?: () => boolean) {
    pendingStory = {version: undefined, replay, stillSelected, allowUnsaved: true};
    setPanel('replace-story');
  }

  function showNewStory(next: FarmRun, imported: boolean, checkpoint?: ReturnType<typeof capturePlace>) {
    if (imported) openReplay(next, checkpoint?.value, checkpoint);
    else {
      start(next, checkpoint?.value, checkpoint);
      input.select('can');
      setPanel(undefined);
      showDialogue('farm');
    }
    if (!checkpoint) {
      recoverOnExit = true;
      saveProblem = unsavedStory;
      if (imported) guestWarningUntil = performance.now() + 4500;
    }
  }

  async function persistStory(pending: NonNullable<typeof pendingStory>, expected: PlaceVersion) {
    if (pending !== pendingStory || pending.stillSelected?.() === false) return;
    try {
      const next = pending.replay ?? createRun(defaultStoryHeader(BUILD));
      const checkpoint = capturePlace(next, newWriter(), 1);
      const result = await writePlace(checkpoint, expected);
      if (!result.saved) {
        pending.version = result.current;
        describePlace(storySlot, result.current);
        problem = changedPlace;
        return;
      }
      describePlace(storySlot, checkpoint.value);
      showNewStory(next, !!pending.replay, checkpoint);
    } catch {
      problem = 'Could not save on this device. Try again or export the current replay.';
      pending.allowUnsaved = !run.complete;
    }
  }

  function playUnsavedStory() {
    const pending = pendingStory;
    if (!pending?.allowUnsaved || savingStory || pending.stillSelected?.() === false) return;
    try {
      places?.preserveDrafts(activePlace(), writer);
    } catch {
      problem = 'Could not preserve the outgoing recovery replay. Save a replay or try again.';
      return;
    }
    showNewStory(pending.replay ?? createRun(defaultStoryHeader(BUILD)), !!pending.replay);
  }

  async function reviewStory(replay?: FarmRun, stillSelected?: () => boolean) {
    const opened = session;
    problem = undefined;
    const version = await refreshPlace(storySlot);
    if (opened !== session || stillSelected?.() === false) return;
    if (version === undefined) {
      problem = 'Could not read the saved story. Try again.';
      if (!run.complete) offerUnsavedStory(replay, stillSelected);
    } else {
      const pending = {version, replay, stillSelected, allowUnsaved: false};
      pendingStory = pending;
      setPanel('replace-story');
      if (version === null) {
        savingStory = true;
        try { await persistStory(pending, version); } finally { savingStory = false; }
      }
    }
  }
  async function replaceStory() {
    const pending = pendingStory;
    if (!pending || savingStory || pending.stillSelected?.() === false) return;
    savingStory = true;
    try {
      const version = await acceptedPlace(storySlot, pending);
      if (version !== undefined) await persistStory(pending, version);
    } finally { savingStory = false; }
  }
  const restart = () => {
    if (run.header.story) {
      void reviewStory();
      return;
    }
    void leaveRun(() => startPractice(run.header));
  };
  const exportLog = () => download('farm-log.jsonl', eventExport.jsonl(), 'application/x-ndjson');
  const exportSave = () => download('farm-replay.json', JSON.stringify(run.save()), 'application/json');
  async function startPractice(header: ReplayHeader) {
    const opened = session;
    const version = await refreshPlace(slot);
    if (opened !== session) return;
    start(createRun(header), version === null ? null : undefined);
    close();
  }
  async function adoptReplay(next: FarmRun, version?: PlaceVersion, stillSelected?: () => boolean) {
    if (version === undefined) {
      const opened = session;
      const existing = await refreshPlace(slot);
      if (opened !== session) return;
      if (existing === null) version = null;
    }
    if (stillSelected?.() === false) return;
    openReplay(next, version);
  }
  function openReplay(next: FarmRun, version?: PlaceVersion, checkpoint?: ReturnType<typeof capturePlace>) {
    start(next, version, checkpoint);
    const history = run.eventsSince(0);
    soldProduce = history.some(event => event.type === 'story_market' && event.payload.action === 'sellProduce');
    valves.receive(history, run.feedback().tutorial.deepDrying?.sampledAt);
    if (run.tier === 4) decision = morningDecision(history);
    eventExport.replayLoad(history, run.now, performance.now());
    setPanel(undefined);
  }
  const load = createReplayFileLoader({
    build: BUILD,
    session: () => session,
    load(save, source: ReplaySource, isLatest) {
      const next = loadRun(save);
      const loadNext = () => {
        if (!isLatest()) return;
        return source === 'file' && next.header.story ? reviewStory(next, isLatest)
          : adoptReplay(next, source === 'file' ? undefined : source.savedPlace, isLatest);
      };
      if (source !== 'file' && run.header.story === next.header.story) return loadNext();
      return leaveRun(loadNext, isLatest, source === 'file' && next.header.story ? () => {
        problem = saveProblem;
        offerUnsavedStory(next, isLatest);
      } : undefined);
    },
    fail(message) { problem = message; },
  });
  function resume(key: string) {
    const source = {savedPlace: ''};
    void load({async text() {
      try {
        const savedPlace = await readPlace(key);
        if (savedPlace === null) throw new Error('Saved farm unavailable.');
        const {replay} = JSON.parse(savedPlace);
        source.savedPlace = savedPlace;
        return JSON.stringify(replay);
      } catch { throw new Error('Could not open the saved place.'); }
    }}, source);
  }

  // Resume behind the last complete view. Posted messages give each slice its own browser task
  // without waiting a display frame per batch of readings.
  const continuation = new MessageChannel();
  function advanceSleep() {
    if (!sleep?.jump) return;
    if (sleep.jump.advance()) {
      sleep.dispatched = true;
      if (run.feedback().sleepCount === sleep.expectedCount) {
        const bed = sleep;
        bed.saving = true;
        void keepActive().then(saved => {
          if (sleep !== bed) return;
          bed.saveFailed = !saved || (bed.saveFailed && !!saveProblem);
          bed.saving = false;
        });
      } else sleep = undefined;
    } else continuation.port2.postMessage(null);
  }
  continuation.port1.onmessage = () => {
    if (sleep?.jump && !sleep.dispatched) {
      advanceSleep();
      return;
    }
    const deadline = performance.now() + 3;
    for (let chunk = 0; chunk < 4; chunk++) {
      if (run.resumeStep()) return;
      if (performance.now() >= deadline) break;
    }
    continuation.port2.postMessage(null);
  };
  let deferredMs = 0;
  startLoop((now, delta, elapsed, quality) => {
    if (run.pendingWork) {
      deferredMs += delta;
      return;
    }
    if (sleep && !sleep.dispatched && now >= sleep.until) {
      if (!sleep.jump) {
        sleep.jump = new SleepJump(run);
        advanceSleep();
      }
      // Keep the last complete view on screen until the posted sleep tasks reach wake-up.
      return;
    }
    input.update(now, wellChoice === 'filling');
    const realMs = frameDelta(delta + deferredMs, panel, sleep !== undefined);
    deferredMs = 0;
    // The porch changes wall-clock pacing only. Run ordinary ticks, with the normal checkpoint yields.
    if (restUntil && wellChoice !== 'waiting') {
      const deadline = performance.now() + 4;
      for (let batch = 0; batch < 5 && performance.now() < deadline && run.now < restUntil && !run.complete; batch++) {
        const real = Math.min(400, Math.ceil((restUntil - run.now) / (TICK_MS * run.header.pace)) * TICK_MS);
        if (!run.step(real, true)) { continuation.port2.postMessage(null); return; }
      }
    } else {
      const waitMs = restUntil && wellChoice === 'waiting'
        ? Math.ceil((restUntil - run.now) / (TICK_MS * run.header.pace)) * TICK_MS : realMs;
      if (!run.step(Math.min(realMs, Math.max(0, waitMs)), true)) {
        continuation.port2.postMessage(null);
        return;
      }
    }
    if (restUntil && (run.now >= restUntil || run.complete)) restUntil = 0;
    const feedback = run.feedback();
    const events = run.eventsSince(eventExport.sequence);
    eventExport.receive(events, now);
    const vm = run.viewModel();
    const tankDemand = tankDemandNote(run.nextSoilTriggerLiters());
    if (wellChoice === 'filling' && events.some(event => {
      if (event.type !== 'command' || event.payload.cmd.kind !== 'useTool') return false;
      const {tile} = event.payload.cmd;
      return tile.x === FARM_SITES.sharedWell.x && tile.y === FARM_SITES.sharedWell.y;
    })) wellChoice = 'settling';
    const wellFinished = (wellChoice === 'waiting' && restUntil === 0)
      || (wellChoice === 'settling' && vm.player.activity !== 'carry');
    const reportWellSaveFailure = wellFinished && wellSaveFailed;
    if (wellFinished) {
      const outcome = wellChoice === 'waiting' ? 'You let Mara go first.' : feedback.notice;
      if (outcome) fieldNotice = {text: outcome, until: elapsed + 4500};
      wellChoice = undefined;
      wellSaveFailed = false;
    }
    const storyCheckpoint = wellFinished || (!wellChoice && run.header.story && events.some(event => event.type === 'story_market'
      || event.type === 'story_read'
      || event.type === 'story_installation'));
    if (storyCheckpoint) {
      const target = run;
      void keepActive().then(saved => {
        if ((!saved || (reportWellSaveFailure && saveProblem)) && target === run && !panel && !sleep && !run.complete) setPanel('book');
      });
    }
    if (run.tier === 4 && events.length) decision = morningDecision(events) ?? decision;
    valves.receive(events, feedback.tutorial.deepDrying?.sampledAt);
    const {valve, morning} = valves.notes(vm, decision);
    const deepRun = valves.deepRunAt;
    const tomorrow = deepRun === undefined ? undefined : localDayStart(deepRun) + DAY_MS;
    if (deepRun !== undefined && tomorrow !== undefined && vm.phoneOpen && vm.simNow >= tomorrow + 5 * HOUR_MS && !deepReading
      && vm.simNow - historyReadAt >= HOUR_MS / 2) {
      historyReadAt = vm.simNow;
      const response = run.request('GET', '/api/devices/' + PROBE_EUI + '/sensor-history?field=swt_2&hours=168');
      if (response.status === 200) deepReading = deepComparison(response.data, deepRun);
    }
    const deepCheck = deepReading ? '40 cm · ' + deepReading : tomorrow === undefined ? undefined
      : vm.simNow < tomorrow ? '40 cm · Compare the next morning’s probe reading on ' + localDate(tomorrow) + '.'
      : historyReadAt >= tomorrow ? '40 cm · No paired phone readings yet for the run and the morning of ' + localDate(tomorrow) + '.'
      : '40 cm · Raise the phone to check the morning samples for ' + localDate(tomorrow) + '.';
    const lowered = host.isOpen() && !vm.phoneOpen;
    if (vm.phoneOpen && !host.isOpen()) host.raise();
    if (lowered) { host.lower(); returnUntil = elapsed + 3500; }
    if (revision !== run.phoneRevision) host.notify(sleep?.dispatched);
    revision = run.phoneRevision;
    const stroke = events.length ? completedChore(lastView, vm, events, lastTap !== feedback.manualTapOpen, elapsed) : undefined;
    let filled = false;
    if (stroke) {
      cue = stroke;
      workingTile = stroke.target;
      const goal = basketTarget(vm);
      filled = stroke.kind === 'harvest' && Math.round(lastView.today.pickedKg * 1000) < goal && Math.round(vm.today.pickedKg * 1000) >= goal;
      sounds.play(stroke.kind, filled);
    }
    if (cue && (elapsed - cue.started >= CUE_MS || controls())) cue = undefined;
    if (compact && feedback.notice && events.some(event => event.type === 'command'
      && event.payload.cmd.kind === 'interact' && event.sim_time >= lastView.simNow)
      && /^(The soil feels |Pumping water |Check the tank, well |Tap opened\.|Tap closed\.)/.test(feedback.notice)) {
      const pumping = /^(Pumping water |Check the tank, well )/.test(feedback.notice);
      fieldNotice = {text: pumping && tankDemand ? feedback.notice + ' ' + tankDemand : feedback.notice, until: elapsed + 4500};
    }
    lastView = vm;
    lastTap = feedback.manualTapOpen;
    for (const event of events) {
      if (!soldProduce && event.type === 'story_market' && event.payload.action === 'sellProduce') {
        soldProduce = true;
        const grams = event.payload.market.lastSale?.grams ?? 0;
        const bookingOpen = run.marketHours()!.bookingOpen;
        firstSale = event.sim_time < bookingOpen
          ? (grams < FIRST_BASKET_GRAMS ? 'I’ll slice those for lunch. The kitchen will ask for a crate later.'
            : 'That’s a basket. The kitchen will need a crate soon.')
          : 'Good. I can use these today.';
      }
      if (event.type === 'story_counter') {
        input.clear();
        setPanel('market');
        showDialogue('counter');
        problem = undefined;
      }
      if (event.type === 'story_mara') showDialogue('mara');
      if (event.type === 'harvest') pick = {...event.payload, until: elapsed + 1800, filled};
      if (event.type === 'command' && ['interact', 'useTool', 'sleep'].includes(event.payload.cmd.kind)) {
        aim.clear();
        if (event.payload.cmd.kind === 'interact') workingTile = event.payload.cmd.tile;
        pick = undefined;
      }
    }
    const opening = run.storyOpening();
    const firstBasketGrams = Math.round(vm.today.pickedKg * 1000);
    const firstBasket = vm.sky.day === 1 && opening?.watered && !opening.visitedCounter && !run.storyHasRead('route')
      && firstBasketGrams < FIRST_BASKET_GRAMS
      ? (vm.plants.find(plant => plant.at.y === FARM_SITES.firstBed.y && plant.ripeKg > 0)
        ?? vm.plants.find(plant => plant.ripeKg > 0))?.at : undefined;
    if (!controls() && vm.story && vm.player.activity === 'idle') showDialogue('farm', firstBasket);
    if (pick && (elapsed >= pick.until || controls())) pick = undefined;
    renderer.render(vm, elapsed, quality, undefined, reducedMotion.matches ? undefined : cue);

    if (vm.sky.day === 2 && !controls() && run.header.hints && feedback.tutorial.enabled) {
      roll ??= rollingTransplant(vm);
      if (roll) leaves = observeLeaves(vm, roll, renderer.fieldFrame, leaves);
    }
    const advice = vm.hud.sliceComplete || !run.header.hints || !feedback.tutorial.enabled
      ? undefined : tutorialAdvice(vm, feedback, roll);
    const hints = pick ? undefined : typeof advice === 'object' && advice.mark?.action === 'basket' && input.selected === 'basket'
      ? 'Sweep across ripe tomatoes. Lift to pick the row.' : typeof advice === 'string' ? advice : advice?.text;
    const guides: FieldMark[] = [];
    if (!controls()) {
      const locatingProbe = now < probeUntil;
      const probe = vm.tier >= 1 && (locatingProbe || (hints && vm.sky.day === 3) || deepCheck)
        ? vm.map.tiles.find(tile => tile.feature === 'probe') : undefined;
      const openingToday = vm.sky.day === 1 && opening;
      if (probe && locatingProbe) guides.push({tile: probe.at, label: 'Bed A · Probe'});
      else if ((lowered || elapsed < returnUntil) && workingTile) {
        guides.push({tile: workingTile, label: 'Last worked here'});
      } else if (vm.story && vm.hud.canSleep) {
        guides.push({tile: FARM_SITES.houseDoor, label: 'Home · Sleep', action: 'sleep'});
      } else if (vm.story && run.storyHasRead('soil-phone') && !run.storyHasRead('soil-follow-up')) {
        guides.push({tile: vm.story.mara, label: 'Talk to Mara', action: 'interact'});
      } else if (openingToday && !opening.watered) {
        const filled = vm.hud.canLiters > 0;
        guides.push({tile: filled ? STORY_SITES.transplant : FARM_SITES.tank,
          label: filled ? 'Mara · Water seedling' : 'Mara · Fill can', action: 'can'});
      } else if (firstBasket) guides.push({tile: firstBasket, label: 'Mara · Pick tomatoes',
        caption: `${firstBasketGrams}/${FIRST_BASKET_GRAMS} g`, action: 'basket'});
      else if (openingToday && !opening.visitedCounter) guides.push({tile: STORY_SITES.market, label: 'Deni · Counter', action: 'interact'});
      else if (vm.story && vm.sky.day === 2 && !run.storyHasRead('other-row')) {
        guides.push({tile: vm.story.mara, label: 'Talk to Mara', action: 'interact'});
      } else if (opening && run.storyHasRead('other-row') && !opening.tendedSecondRow && vm.sky.day < 7) {
        const tile = STORY_SITES.nextTransplant;
        const planted = vm.plants.some(plant => plant.at.x === tile.x && plant.at.y === tile.y);
        const tilled = tileAt(vm.map, tile)?.terrain === 'tilled';
        const action = planted ? 'can' : tilled ? 'seedling' : 'hoe';
        const label = planted ? 'Water seedling' : tilled ? 'Plant a seedling' : 'Hoe the gap';
        guides.push({tile: planted && vm.hud.canLiters === 0 ? FARM_SITES.tank : tile,
          label: planted && vm.hud.canLiters === 0 ? 'Fill can' : label, action});
      } else if (probe) guides.push({tile: probe.at, label: 'Bed A · Probe'});
      else if (pick) guides.push({tile: pick.tile, label: '+' + Math.round(pick.kg * 1000) + ' g', picked: true});
      else if (vm.hud.canSleep && vm.sky.day === 1) guides.push({tile: FARM_SITES.houseDoor, label: 'Home · Sleep', action: 'sleep'});
      else if (typeof advice === 'object' && advice.mark) guides.push(advice.mark);
      else if (vm.hud.canSleep) guides.push({tile: FARM_SITES.houseDoor, label: 'Home · Sleep', action: 'sleep'});
    }
    if (vm.phoneOpen) guides.push({tile: FARM_SITES.tank, label: 'Tank'});
    if (controls()) aim.clear();
    const targetMark = controls() ? undefined : harvestAim(aim(vm, input.selected), pick);
    const pickedKg = vm.daily.reduce((value, day) => value + day.pickedKg, vm.today.pickedKg);
    const used = vm.daily.reduce((value, day) => value + irrigationLiters(day), irrigationLiters(vm.today));
    const market = panel === 'market' ? run.marketView() : undefined;
    const bookMarket = panel === 'book' ? run.marketView() : undefined;
    const hours = (market || bookMarket) && run.marketHours();
    const storySaveNotice = run.header.story ? saveProblem : undefined;
    render(<>
      <FarmHud vm={vm} pickedKg={pickedKg} pickCredit={pick?.kg} used={used} icons={toolIcon} book={openBook} paused={!!panel || !!sleep || (vm.phoneOpen && run.header.pauseWhilePhoneOpen)} about={() => {
        if (!controls()) { input.clear(); setPanel('about'); }
      }} />
      {!controls() && <>
        {compact && <div class="mobile-dock" data-tray={tray}>
          <div class="mobile-row"><span class="mobile-chip">Day {vm.sky.day} · {clockLabel(vm.sky.hour)}</span>
            <button aria-label="Field book" onClick={openBook}><span class="tool-icon" style={toolIcon.report}/></button></div>
          <div class="mobile-row"><button aria-label="Tools" aria-expanded={tray === 'tools'} onClick={() => { tray = tray === 'tools' ? undefined : 'tools'; }}>
            <span class="tool-icon" style={toolIcon[input.selected]}/></button>
            <button class="mobile-actions" aria-label="Actions" aria-expanded={tray === 'actions'} onClick={() => { tray = tray === 'actions' ? undefined : 'actions'; }}>⋯</button></div>
        </div>}
        <ToolBelt vm={vm} icons={toolIcon} selected={input.selected} select={tool => { input.select(tool); tray = undefined; }} />
        <GameControls vm={vm} feedback={feedback} hint={hints} decision={morning} valve={valve} book={openBook} compact={compact}
          deepCheck={deepCheck} tankDemand={tankDemand} locateProbe={vm.tier >= 1 ? () => {probeUntil = performance.now() + 12000;} : undefined}
          forecast={hints && vm.sky.day === 4 && forecast && localDate(forecast.at) === vm.sky.date ? forecast : undefined}
          sites={FARM_SITES} leaves={vm.sky.day === 2 && leaves ? {...leaves, icons: toolIcon} : undefined}
          receipt={feedback.bedtime ? () => { input.clear(); setPanel('receipt'); } : undefined}
          aimLabel={targetMark?.label} target={(tile, action) => {
            const mark = action === 'interact' || action === 'sleep' ? pointerMark(vm, tile, input.selected, true) : toolMark(vm, tile, action);
            tray = undefined;
            aim.approach(vm, mark);
            input.target(tile, action);
          }}
          openPhone={togglePhone} direction={direction => { if (direction.dx || direction.dy) aim.clear(); input.setStick(direction); }} selected={input.selected} />
      </>}
      {!!restUntil && <div class="porch"><b>{wellChoice === 'waiting' ? 'Waiting for Mara' : 'Resting on the step'}</b>
        <time>{clockLabel(vm.sky.hour)}</time>
        <button onClick={() => { restUntil = 0; }}>{wellChoice === 'waiting' ? 'Stop waiting' : 'Stand up'}</button></div>}
      {panel === 'book' && <FieldBook vm={vm} icons={toolIcon} saved={run.header.story ? storySaved : saved}
        message={problem ?? saveProblem} keep={keepFromBook} resume={() => resume(run.header.story ? storySlot : slot)}
        close={close} rest={() => { close(); input.target(FARM_SITES.houseDoor, 'rest'); }} settings={() => { problem = undefined; setPanel('facilitator'); }}
        sound={sounds.enabled} toggleSound={sounds.toggle} exportSave={exportSave} load={load}
        recovery={places && {replays: recoveryReplays, exportReplay: draft => {
          download('farm-recovery-replay.json', draft.replay, 'application/json');
        }, discard: key => {
          try { places.discard(key); refreshRecoveryReplays(); }
          catch { problem = 'Could not discard the recovery replay.'; }
        }}}
        counter={bookMarket && hours && {market: bookMarket, hours, start: run.header.start, mobile: compact, visit: () => {
          close();
          input.target(STORY_SITES.market, 'interact');
        }, mara: () => {
          close();
          input.target(vm.story!.mara, 'mara');
        }, pump: () => {
          close();
          input.target(FARM_SITES.pump, 'interact');
        }}}
        story={run.header.story ? undefined : {saved: storySaved, start: () => leaveRun(() => reviewStory(), undefined, () => {
          problem = saveProblem;
          offerUnsavedStory();
        }),
          resume: () => resume(storySlot)}} />}
      {panel === 'replace-story' && pendingStory && <section class="game-panel floating" role="dialog" aria-label="Replace saved story">
        <header><h2>{pendingStory.version === undefined ? 'Story storage unavailable' : 'Replace saved story?'}</h2></header>
        {pendingStory.version !== undefined && <p>{pendingStory.replay ? 'Loading this replay replaces the story saved on this device.'
          : 'Starting a new chapter replaces the story saved on this device.'}</p>}
        {storySaved && <p>Saved story · {storySaved}</p>}
        {(problem || saveProblem) && <p role="alert">{problem ?? saveProblem}</p>}
        <div class="panel-actions"><button disabled={savingStory} onClick={replaceStory}>
          {pendingStory.version === undefined ? 'Try again' : pendingStory.replay ? 'Replace with this replay' : 'Start a new story'}</button>
          {pendingStory.allowUnsaved && <button disabled={savingStory} onClick={playUnsavedStory}>Play without saving</button>}
          {(pendingStory.allowUnsaved || run.complete) &&
            <button disabled={savingStory} onClick={exportSave}>Save replay</button>}
          <button autoFocus disabled={savingStory} onClick={close}>Keep saved story</button></div>
      </section>}
      {panel === 'replace-place' && pendingPlace && <section class="game-panel floating" role="dialog"
        aria-label={run.header.story ? 'Replace saved story?' : 'Replace saved practice farm?'}>
        <header><h2>{run.header.story ? 'Replace saved story?' : 'Replace saved practice farm?'}</h2></header>
        <p>Saving this run replaces the place saved on this device.</p>
        {(run.header.story ? storySaved : saved) && <p>Saved place · {run.header.story ? storySaved : saved}</p>}
        {(problem || saveProblem) && <p role="alert">{problem ?? saveProblem}</p>}
        <div class="panel-actions">
          <button onClick={() => finishPlaceReview(true)}>Replace saved farm</button>
          {pendingPlace.proceed && <button onClick={() => finishPlaceReview(false)}>Continue without saving</button>}
          <button autoFocus onClick={close}>Cancel</button>
        </div>
      </section>}
      {panel === 'story' && dialogue && <StoryDialogue key={dialogue.beat} beat={dialogue.beat} mobile={compact}
        crate={run.storyHasRead('crate')} moved={!!vm.story?.tableAtMarket}
        atWell={vm.story?.mara === STORY_SITES.maraWell} notice={saveProblem}
        reaction={maraReaction(vm, feedback.manualTapOpen)}
        transplant={run.storyHasRead('other-row') ? transplantReply(vm) : undefined}
        deepKpa={dialogue.beat === 'soil-follow-up' ? run.storyDeepSoilKpa() : undefined}
        chooseWell={chooseWell}
        morning={morning && localDate(morning.at) === vm.sky.date ? morning : undefined}
        close={() => {
          const raise = dialogue?.beat === 'soil-phone';
          close();
          if (raise) togglePhone();
        }} />}
      {market && hours && <DeniCounter market={market} hours={hours} now={run.now} start={run.header.start}
        firstSale={firstSale} notice={problem ?? feedback.notice ?? saveProblem}
        trade={command => { problem = undefined; firstSale = undefined; run.apply(command); }} close={close}
        seeMara={vm.story && market.order.receipt && !run.storyHasRead('repair') ? () => {
          close();
          input.target(vm.story!.mara, 'mara');
        } : undefined} />}
      {panel === 'receipt' && feedback.bedtime && <div class="sleep-screen">
        <Bedtime card={feedback.bedtime} recall close={close} /></div>}
      {panel === 'about' && <About tier={vm.tier} area={BED_A_AREA_M2} close={close} />}
      {panel === 'facilitator' && <Facilitator key={session} header={run.header} scenarios={SCENARIOS}
        close={close} exportLog={exportLog} exportSave={exportSave} load={file => { void load(file); }} problem={problem ?? saveProblem}
        start={draft => { void leaveRun(() => {
          const header: ReplayHeader = {...defaultHeader(BUILD, scenarioById(draft.scenario), draft.tier),
            pace: draft.pace, hints: draft.hints, pauseWhilePhoneOpen: draft.pauseWhilePhoneOpen, moistureLens: draft.moistureLens};
          return startPractice(header);
        }); }} />}
      {sleep && <div class="sleep-screen">{sleep.dispatched && !sleep.saving && feedback.bedtime
        ? <Bedtime card={feedback.bedtime} nextGoal={basketTarget(vm)}
          followUp={bedtimeFollowUp(run, vm, feedback.manualTapOpen)} tankDemand={tankDemand}
          saveNotice={storySaveNotice} exportReplay={storySaveNotice ? exportSave : undefined} close={dismissBedtime} />
        : <p class="game-panel" role="status">Sleeping…</p>}</div>}
      {feedback.report && !sleep && !panel && !vm.phoneOpen && <Report report={feedback.report}
        order={run.marketView()?.order.receipt ?? undefined}
        repairedCrate={run.storyHasRead('crate') && run.storyHasRead('repair')} message={problem}
        saveNotice={storySaveNotice} exportReplay={run.header.story ? exportSave : undefined} restart={restart} exportLog={exportLog} />}
    </>, ui);
    if (lowered) ui.querySelector<HTMLButtonElement>(compact ? '.mobile-actions' : '.raise-phone')?.focus({preventScroll: true});
    if (vm.phoneOpen) {
      host.updateClock();
      render(<PhoneNotes decision={morning} valve={valve} report={!!feedback.report} />, host.notes);
    }
    render(<FieldMarks cursors={cursors} frame={renderer.fieldFrame} canvas={renderer.canvas}
      tapLiters={!controls() && feedback.manualTapOpen ? Math.round(vm.water.tankLiters) : undefined}
      notice={controls() ? undefined : fieldNotice && elapsed < fieldNotice.until ? fieldNotice.text
        : now < guestWarningUntil ? storySaveNotice : undefined}
      follow={(compact || !!opening) && !controls() ? mark => {
        if (!mark.action || controls()) return;
        tray = undefined;
        if (mark.action !== 'interact' && mark.action !== 'sleep') input.select(mark.action);
        aim.approach(vm, mark);
        input.target(mark.tile, mark.action);
      } : undefined} picks={input.pickingTiles} credit={pick && {tile: pick.tile, grams: Math.round(pick.kg * 1000), filled: pick.filled}} guides={guides} aim={targetMark} />, marks);
  });
}
