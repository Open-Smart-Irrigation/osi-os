import type {Simulator} from '@osi-demo/model';
import type {ValvePlan} from '@osi-demo/model/plans';
import type {Command} from '../commands';
import type {OsiAdapter, ReplayHeader, Scenario, ToolId} from '../types';
import {STORY_KITS, type StoryKit} from '../story-equipment';
import type {WeatherSource} from '../weather';
import {WATER} from '../water';
import {BED_A_ZONE} from '../map';
import {World} from '../world';
import {checkWrite} from './allow-list';
import {PhoneBridge, type PhoneDispatcher, type PhoneTraffic} from './bridge';
import {buildFarm, METER_EUI, PROBE_EUI, VALVE_EUI} from './farm-builder';
import {createReadingSource} from './reading-source';
import {advanceOsi, drainNow, sleepBoundaries, type ClockAppointment} from './stepping';
import type {DemoResponse} from './types';
import {WaterTap} from './water-tap';
import {createWeatherSource} from './weather-source';

function* arrayContents(values: readonly unknown[], size: number): Generator<string> {
  for (let i = 0; i < values.length; i += size) {
    yield (i ? ',' : '') + JSON.stringify(values.slice(i, i + size)).slice(1, -1);
  }
}

interface AdapterOptions {
  dispatcher: PhoneDispatcher;
  weather?: WeatherSource;
  sensorNoise?: boolean;
  logPhoneTraffic?: (event: PhoneTraffic) => void;
  appointment?: ClockAppointment;
}

export class FarmOsiAdapter implements OsiAdapter {
  private farm?: {sim: Simulator; world: World; water: WaterTap; bridge: PhoneBridge; scenario: Scenario};

  constructor(private readonly options: AdapterOptions) {}

  private get built() {
    if (!this.farm) throw new Error('Build the farm before using the OSI adapter');
    return this.farm;
  }

  build(header: ReplayHeader, scenario: Scenario): void {
    const world = new World(header, scenario, this.options.weather);
    let water: WaterTap | undefined;
    const sim = buildFarm(header, scenario, {
      readingSource: createReadingSource(world, header.start, header.seed, this.options.sensorNoise ?? true),
      weatherSource: createWeatherSource(world.weather),
      deliveredValveLiters: header.story ? (id, from, to) => water?.deliveredFor(id, from, to) ?? 0 : undefined,
    });
    water = new WaterTap(sim, world, !!header.story);
    if (header.tier >= 3) world.attachValveTap(water);
    const bridge = new PhoneBridge(sim, () => world.tier, this.options.dispatcher, this.options.logPhoneTraffic);
    this.farm = {sim, world, water, bridge, scenario};
    this.drainNow();
  }

  get world(): World { return this.built.world; }
  get now(): number { return this.built.sim.now; }
  get clockRevision(): number { return this.built.sim.clock.revision; }
  get tier() { return this.built.world.tier; }

  advance(simMs: number): void {
    const {sim, world, water} = this.built;
    advanceOsi(sim, world, water, simMs, this.options.appointment);
  }

  sleepBoundaries(target: number): Generator<void> {
    const {sim, world, water} = this.built;
    return sleepBoundaries(sim, world, water, target, this.options.appointment);
  }

  installKit(kit: StoryKit): {ok: true} | {ok: false; reason: string} {
    const {sim, world, water, bridge, scenario} = this.built;
    const next = STORY_KITS.findIndex(item => item.id === kit);
    const target = STORY_KITS[next];
    if (!target || (STORY_KITS[next - 1]?.tier ?? 0) !== world.tier) throw new Error('Equipment order does not match the farm');
    const install = (device: Parameters<Simulator['provisionPublicDevice']>[0]) => {
      world.withEquipmentHandoff(sim.now, () => {
        sim.provisionPublicDevice(device, () => world.installKitAt(sim.now, target.tier, water));
      });
    };
    const common = {zone_id: BED_A_ZONE};
    try {
      if (kit === 'soil') {
        install({...common, deveui: PROBE_EUI, name: 'Bed soil probe', type_id: 'KIWI_SENSOR'});
      } else if (kit === 'weather') {
        install({...common, deveui: METER_EUI, name: 'Rain and flow meter', type_id: 'DRAGINO_LSN50'});
      } else {
        const trigger = scenario.reference.tiers.find(policy => policy.kind === 'swt-trigger');
        if (!trigger) throw new Error('The farm has no soil trigger setup');
        install({...common, deveui: VALVE_EUI, name: 'Bed valve', type_id: 'STREGA_VALVE',
          flowRateLpm: WATER.dripRateLpm, thresholdKpa: trigger.kPa, durationMinutes: trigger.minutes,
          triggerMetric: trigger.sensor});
      }
    } catch (error) {
      return {ok: false, reason: error instanceof Error ? error.message : 'Device setup failed'};
    }
    bridge.invalidate();
    return {ok: true};
  }

  drainNow(): void {
    const {sim, world, water, bridge} = this.built;
    drainNow(sim, world, water);
    bridge.invalidate();
  }

  litersBetween(zoneId: number, from: number, to: number) {
    return this.built.water.litersBetween(zoneId, from, to);
  }

  drain() { return this.built.water.drain(); }

  request(method: string, path: string, body: unknown = undefined): DemoResponse {
    return this.built.bridge.request(method, path, body);
  }

  /** Called by the single Run dispatcher, which logs the command and then drains the instant. */
  executePhoneWrite(command: Extract<Command, {kind: 'phoneRequest'}>): DemoResponse {
    if (command.simNow !== this.now) throw new Error('Phone write must dispatch at the current simulator instant');
    const {sim} = this.built;
    // Loaded saves also use this entry point. Validate their writes before entering the simulator.
    const result = checkWrite(this.tier, command.method, command.path, command.body);
    if ('code' in result || !this.isPhoneOpen()) throw new Error('Invalid dispatched phone write');
    return sim.requestResponse(command.method, command.path, result.body);
  }

  setPhoneOpen(open: boolean): void { this.built.bridge.setOpen(open); }
  isPhoneOpen(): boolean { return this.built.bridge.isOpen(); }
  phoneNow(): number { return this.built.bridge.now(); }
  phoneStats() { return this.built.bridge.stats(); }

  resetEnvironmentRecords(): void {
    this.built.sim.resetEnvironmentRecords();
    this.built.bridge.invalidate();
  }

  viewModel(selectedTool?: ToolId) {
    const {sim, world, water, bridge} = this.built;
    return world.viewModel(sim.now, {selectedTool, phoneOpen: bridge.isOpen(), ...water.view()});
  }

  /** Detached inputs to the simulator portion of the replay checkpoint digest (plan 4.8). */
  simulatorSnapshot() {
    return structuredClone(this.simulatorDigestInputs());
  }

  /**
   * The same inputs as `simulatorSnapshot()`, but the containers hold the simulator's live objects (readings excepted:
   * `forDevice` already copies them). The checkpoint digest serialises them at once and never keeps them. They are
   * plain objects and arrays, so `JSON.stringify` writes the same bytes as for the detached copy, without the cost of
   * copying the state at every checkpoint; tests/integration/checkpoint-digest.test.ts guards that.
   */
  simulatorDigestInputs() {
    const {sim} = this.built;
    return this.digestFields(sim.devices.map(device => [device.deveui, sim.readings.forDevice(device.deveui)] as const));
  }

  private digestFields<T>(readings: T) {
    const {sim} = this.built;
    return {
      zones: sim.zones, devices: sim.devices, outcomes: sim.outcomes,
      triggerEvaluations: sim.state.triggerEvaluations, readings,
      environmentRecords: [...sim.state.environmentRecords], schedules: [...sim.state.schedules],
      valveSettings: [...sim.state.valveSettings], activeCommands: [...sim.state.activeCommands], clockIds: sim.clock.ids(),
    };
  }

  /** The same JSON property order as simulatorDigestInputs. Read one device at a time and
   * encode up to 16 samples per hash update, including readings merged at a valve event. */
  *digestJson(): Generator<string> {
    const {sim} = this.built;
    let separator = '{';
    for (const [key, value] of Object.entries(this.digestFields([]))) {
      yield separator + JSON.stringify(key) + ':[';
      separator = ',';
      if (key === 'readings') {
        for (const [index, device] of sim.devices.entries()) {
          yield (index ? ',' : '') + '[' + JSON.stringify(device.deveui) + ',[';
          const samples = sim.readings.forDevice(device.deveui);
          yield* arrayContents(samples, 16);
          yield ']]';
        }
      } else yield* arrayContents(value, 4);
      yield ']';
    }
    yield '}';
  }

  /** Live, read-only zones (each with its trigger schedule), for per-tick readers that need no detached copy. */
  zones(): readonly Readonly<Simulator['zones'][number]>[] { return this.built.sim.zones; }

  /** Live, read-only valve plans by valve EUI (`sim.state.schedules`), for per-tick readers that need no detached copy. */
  valvePlans(): ReadonlyMap<string, readonly Readonly<ValvePlan>[]> { return this.built.sim.state.schedules; }

  latestProbeSample() { return this.built.sim.readings.latestSample(PROBE_EUI); }
  probeSamples() { return this.built.sim.readings.forDevice(PROBE_EUI); }
  triggerEvaluations() { return this.built.sim.state.triggerEvaluations; }

  waterSnapshot() { return this.built.water.snapshot(); }
}
