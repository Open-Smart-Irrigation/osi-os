// The specific supported hardware types
export type DeviceType = 'KIWI_SENSOR' | 'STREGA_VALVE' | 'DRAGINO_LSN50' | 'TEKTELIC_CLOVER' | 'SENSECAP_S2120' | 'AQUASCOPE_LORAIN' | 'MILESIGHT_UC512' | 'DRAGINO_SDI12' | 'RAK10701_FIELD_TESTER';
export type Sdi12ProbeStatus = 'pending_identify' | 'identified' | 'unmatched' | 'manual';
export type SentekSensorType = 'ENVIROSCAN' | 'TRISCAN';
export type Sdi12RecipeDeploymentStatus =
  | 'not_applied' | 'queueing' | 'queued'
  | 'observed_once' | 'observed_compatible' | 'degraded';
export interface Sdi12RecipeDeployment {
  desired_version: number;
  desired_layout_hash: string | null;
  status: Sdi12RecipeDeploymentStatus;
  queued_at: string | null;
  queue_drained_at: string | null;
  commissioning_deadline_at: string | null;
  last_observed_at: string | null;
  compatible_at: string | null;
  updated_at: string | null;
  frame_count: number | null;
  compatible_available: boolean;
  last_error_code: string | null;
}
export interface SentekChannelSensor {
  channel: number;
  response_position: number;
  depth_cm: number;
  type: SentekSensorType;
}
export interface SentekChannelLayout {
  version: 1;
  address: string;
  sensors: SentekChannelSensor[];
}
export interface TensiomarkChannelSensor {
  address: string;
  channel: 1 | 2;
  identity: string;
  depth_cm: number | null;
  calibration_range: 'unverified';
}
export interface TensiomarkChannelLayout {
  version: 1;
  kind: 'tensiomark';
  source_unit: 'pF';
  field_order: 'temperature_pf';
  qualification: 'bench_observed';
  sensors: TensiomarkChannelSensor[];
}
export type Sdi12ChannelLayout = SentekChannelLayout | TensiomarkChannelLayout;
export type Lsn50Mode = 'MOD1' | 'MOD2' | 'MOD3' | 'MOD4' | 'MOD5' | 'MOD6' | 'MOD7' | 'MOD8' | 'MOD9';
export type StregaModel = 'STANDARD' | 'MOTORIZED';
export type DendroModeUsed = 'legacy_single_adc' | 'ratio_mod3';
/** How the gateway chose the timezone of `latest_data.rain_day` (see osi-history-helper resolveDeviceTimezone). */
export type RainDayTimezoneBasis = 'zone' | 'weather_station_zone' | 'unassigned_default' | 'abbreviation' | 'invalid';

export type WatermarkChannelStatus =
  | 'ok' | 'saturated' | 'wet_offset_clipped' | 'short' | 'short_suspected' | 'open'
  | 'unsettled' | 'invalid_sample' | 'calibration_required' | 'temperature_missing'
  | 'temperature_out_of_range' | 'outside_200ss_range';

export interface WatermarkChannelLatest {
  status: WatermarkChannelStatus | null;
  kpa: number | null;
  kpa_upper_bound: number | null;
  r_solved: number | null;
  r_upper_bound: number | null;
  offset_mv: number | null;
}

export interface WatermarkLatest {
  recorded_at: string;
  supply_mv: number | null;
  soil_temp_c: number | null;
  soil_temp_source: number | null;
  die_temp_c: number | null;
  channels: [WatermarkChannelLatest, WatermarkChannelLatest];
}

export interface WatermarkCalibrationValues {
  pullup_1_ohm: number;
  pulldown_1_ohm: number;
  series_fwd_1_ohm: number;
  series_rev_1_ohm: number;
  pullup_2_ohm: number;
  pulldown_2_ohm: number;
  series_fwd_2_ohm: number;
  series_rev_2_ohm: number;
}

export interface WatermarkCalibration extends WatermarkCalibrationValues {
  measured_at: string | null;
  method: string | null;
  worst_residual_pct: number | null;
  notes: string | null;
  updated_at: string;
}

export interface WatermarkCalibrationState {
  deveui: string;
  sync_version: number;
  calibration: WatermarkCalibration | null;
}

export interface WatermarkPreviewChannel extends WatermarkChannelLatest {
  r_fwd: number | null;
  r_rev: number | null;
}

export interface Device {
  deveui: string;       // Unique LoRaWAN ID
  name: string;         // User-given name (e.g., "North Field")
  type_id: DeviceType;
  updated_at?: string | null;
  last_seen?: string | null;    // ISO Date string
  soilMoistureProbeDepths?: Record<string, number>;
  soilMoistureProbeDepthsConfigured?: boolean;
  soil_moisture_probe_depths_json?: Record<string, number> | null;
  soil_moisture_probe_depths_configured?: number | boolean | null;
  sdi12_probe_profile?: string | null;
  sdi12_probe_status?: Sdi12ProbeStatus | null;
  sdi12_identity?: string | null;
  sdi12_value_count?: number | null;
  sdi12_channel_layout_json?: Sdi12ChannelLayout | null;
  sdi12_recipe_deployment?: Sdi12RecipeDeployment | null;
  sdi12_discovered_address?: string | null;
  sdi12_layout_status?: 'legacy_count' | 'configured' | 'active_vwc' | 'vic_framing_unverified' | 'invalid' | null;

  // Specific data payload matching Node-RED output
  latest_data: {
    swt_wm1?: number;           // Legacy Kiwi SWT channel 1 alias (kPa)
    swt_wm2?: number;           // Legacy Kiwi SWT channel 2 alias (kPa)
    swt_1?: number | null;      // Canonical SWT channel 1 (kPa)
    swt_2?: number | null;      // Canonical SWT channel 2 (kPa)
    swt_3?: number | null;      // Canonical SWT channel 3 (kPa)
    vwc_1?: number | null;
    vwc_2?: number | null;
    vwc_3?: number | null;
    vwc_4?: number | null;
    vwc_5?: number | null;
    vwc_6?: number | null;
    vwc_7?: number | null;
    vwc_8?: number | null;
    vwc_9?: number | null;
    vwc_10?: number | null;
    soil_vic_1?: number | null;
    soil_vic_2?: number | null;
    soil_vic_3?: number | null;
    soil_vic_4?: number | null;
    soil_vic_5?: number | null;
    soil_vic_6?: number | null;
    soil_vic_7?: number | null;
    soil_vic_8?: number | null;
    soil_vic_9?: number | null;
    soil_vic_10?: number | null;
    soil_temp_1?: number | null;
    soil_temp_2?: number | null;
    soil_temp_3?: number | null;
    soil_temp_4?: number | null;
    soil_temp_5?: number | null;
    soil_temp_6?: number | null;
    soil_temp_7?: number | null;
    soil_temp_8?: number | null;
    soil_ec_1?: number | null;
    soil_ec_2?: number | null;
    soil_ec_3?: number | null;
    soil_ec_4?: number | null;
    soil_ec_5?: number | null;
    soil_ec_6?: number | null;
    soil_ec_7?: number | null;
    soil_ec_8?: number | null;
    light_lux?: number | null;  // Light intensity
    ambient_temperature?: number;
    relative_humidity?: number;
    ext_temperature_c?: number; // DS18B20 probe temperature (°C) — LSN50
    bat_v?: number;             // Battery voltage (V) — LSN50
    adc_ch0v?: number;          // ADC CH0 raw voltage (V) — LSN50 analog input
    adc_ch1v?: number | null;   // ADC CH1 reference voltage (V) — LSN50 MOD3 ratio path
    // Dendrometer (OPKON SLPS linear potentiometer via LSN50 ADC)
    dendro_position_raw_mm?: number | null; // Unclamped engineering position in mm
    dendro_position_mm?: number | null; // Calculated trunk position (mm), 0–25 range
    dendro_valid?: number | null;       // 1 = valid reading, 0 = out-of-range/error
    dendro_delta_mm?: number | null;    // Change from previous reading (mm); null on first uplink
    dendro_stem_change_um?: number | null; // Comparable stem change relative to the device baseline (µm)
    dendro_ratio?: number | null;       // MOD3 ratio (ADC_CH0V / ADC_CH1V) when available
    dendro_mode_used?: DendroModeUsed | string | null;
    dendro_saturated?: number | null;
    dendro_saturation_side?: string | null;
    lsn50_mode_code?: number | null;
    lsn50_mode_label?: Lsn50Mode | string | null;
    lsn50_mode_observed_at?: string | null;
    // MOD9: rain gauge (Davis 6466M, 0.2 mm/tip) + flow meter (GWF Unico2, 1 pulse = 1 L)
    rain_count_cumulative?: number | null;
    rain_tips_delta?: number | null;
    rain_mm_delta?: number | null;
    rain_mm_per_hour?: number | null;
    rain_mm_per_10min?: number | null;
    rain_mm_today?: number | null;
    // Farm-local day (YYYY-MM-DD) of the latest rain value, set by GET /api/devices for rain
    // gauges; the "today" tiles show rain_mm_today as today only when this is the farm's date.
    rain_day?: string | null;
    rain_day_timezone?: string | null;
    rain_day_timezone_basis?: RainDayTimezoneBasis | null;
    rain_delta_status?: string | null;
    flow_count_cumulative?: number | null;
    flow_pulses_delta?: number | null;
    flow_liters_delta?: number | null;
    flow_liters_per_min?: number | null;
    flow_liters_per_10min?: number | null;
    flow_liters_today?: number | null;
    flow_delta_status?: string | null;
    counter_interval_seconds?: number | null;
    // Chameleon SWT array readings via LSN50
    chameleon_reading_id?: number | null;
    chameleon_payload_b64?: string | null;
    chameleon_payload_version?: number | null;
    chameleon_status_flags?: number | null;
    chameleon_i2c_missing?: number | null;
    chameleon_timeout?: number | null;
    chameleon_temp_fault?: number | null;
    chameleon_id_fault?: number | null;
    chameleon_ch1_open?: number | null;
    chameleon_ch2_open?: number | null;
    chameleon_ch3_open?: number | null;
    chameleon_temp_c?: number | null;
    chameleon_r1_ohm_comp?: number | null;
    chameleon_r2_ohm_comp?: number | null;
    chameleon_r3_ohm_comp?: number | null;
    chameleon_r1_ohm_raw?: number | null;
    chameleon_r2_ohm_raw?: number | null;
    chameleon_r3_ohm_raw?: number | null;
    chameleon_array_id?: string | null;
    // WATERMARK 200SS soil tension probes via LSN50 (profile 3)
    watermark?: WatermarkLatest | null;
    // SenseCAP S2120 weather station fields
    barometric_pressure_hpa?: number | null;
    wind_speed_mps?: number | null;
    wind_direction_deg?: number | null;
    wind_gust_mps?: number | null;
    uv_index?: number | null;
    rain_gauge_cumulative_mm?: number | null;
    bat_pct?: number | null;
  };

  // Only for Valves
  target_state?: 'OPEN' | 'CLOSED';
  current_state?: 'OPEN' | 'CLOSED';
  active_valve_actuation?: ValveActuationSummary | null;
  activeValveActuation?: ValveActuationSummary | null;

  // Per-device opt-in flags for optional LSN50 sensors
  dendro_enabled?: number;      // 0 = disabled (default), 1 = OPKON dendrometer on ADC
  temp_enabled?: number;        // 0 = disabled (default), 1 = DS18B20 probe on temp input
  rain_gauge_enabled?: number;  // 0 = disabled (default), 1 = rain gauge on count1 (MOD9)
  flow_meter_enabled?: number;  // 0 = disabled (default), 1 = flow meter on count2 (MOD9)
  chameleon_enabled?: number;   // 0 = disabled (default), 1 = Chameleon SWT array on I2C
  is_reference_tree?: number;   // 0 = monitored/irrigated, 1 = control/reference tree
  device_mode?: number | null;  // Requested/configured LSN50 mode on the edge
  dendro_force_legacy?: number | null;
  dendro_stroke_mm?: number | null;
  dendro_ratio_at_retracted?: number | null;
  dendro_ratio_at_extended?: number | null;
  dendro_ratio_zero?: number | null;
  dendro_ratio_span?: number | null;
  dendro_invert_direction?: number | null;
  dendro_baseline_pending?: number | null;
  chameleon_swt1_depth_cm?: number | null;
  chameleon_swt2_depth_cm?: number | null;
  chameleon_swt3_depth_cm?: number | null;
  /** 'default': soil tension from the default curve until the array's own calibration arrives. */
  calibration_status?: 'calibrated' | 'default' | 'pending' | 'unknown' | null;
  strega_model?: StregaModel | string | null;

  // Irrigation zone assignment
  irrigation_zone_id?: number | null;
  // Multi-zone assignment — populated for SENSECAP_S2120 only
  zone_ids?: number[] | null;
  zone_names?: string[] | null;
}

export interface ValveActuationSummary {
  expectation_id?: string | null;
  expectationId?: string | null;
  reconciliation_state?: 'PENDING_OBSERVATION' | 'OBSERVED_RUNNING' | string | null;
  reconciliationState?: 'PENDING_OBSERVATION' | 'OBSERVED_RUNNING' | string | null;
  commanded_at?: string | null;
  commandedAt?: string | null;
  expected_close_at?: string | null;
  expectedCloseAt?: string | null;
}

export interface User {
  username: string;
  token: string;
}

/** How an account signs in; `server` is linked sign-in through the cloud (#521). */
export type AdminAuthMode = 'local' | 'server' | 'unknown';

export interface AdminUser {
  username: string;
  user_uuid: string;
  role: 'admin' | 'researcher' | 'viewer';
  disabled_at: string | null;
  created_at: string;
  /** Normalized in services/api.ts; rows from an older gateway read as unknown. */
  auth_mode: AdminAuthMode;
}

export interface DeviceCatalogItem {
  id: DeviceType;
  name: string;
}

export interface Sdi12Profile {
  id: string;
  label: string;
  provisional: boolean;
  expectedValues?: number | null;
  defaultDepthsCm: number[];
  channels: string[];
  depthSlots?: number[];
}

export interface LoginRequest {
  username: string;
  password: string;
  /** Sent only while the gateway asks this account to set a new password. */
  newPassword?: string;
}

/** Outcome of a new password sent with a sign-in request. */
export type PasswordChangeOutcome = 'changed' | 'rejected' | 'failed';

export interface LoginResponse {
  token: string;
  /** The account must set a new password before normal use. */
  passwordChangeRequired?: boolean;
  passwordChange?: PasswordChangeOutcome;
  /** Set with passwordChange 'rejected': password_too_short, password_too_long or password_unchanged. */
  passwordChangeError?: string;
  passwordChangeMessage?: string;
}

export interface RegisterRequest {
  username: string;
  password: string;
}

export interface RegisterResponse {
  success: boolean;
}

export interface AddDeviceRequest {
  deveui: string;
  name: string;
  type_id: DeviceType;
  appkey?: string;
  strega_generation?: StregaGeneration;
  /** Optional target zone (W5). Absent means the device lands unassigned. */
  zone_id?: number;
}

export interface ValveActionRequest {
  action: 'OPEN' | 'CLOSE' | 'OPEN_FOR_DURATION';
  duration_seconds?: number;
}

// ---- Irrigation schedule types ----
export type TriggerMetric =
  | 'SWT_WM1' | 'SWT_WM2' | 'SWT_AVG'               // Legacy edge aliases (still accepted)
  | 'SWT_1' | 'SWT_2' | 'SWT_3'                      // Canonical per-sensor Soil Water Tension
  | 'VWC'                                             // Volumetric Water Content (planned; typed now)
  | 'DENDRO';                                         // Dendrometer stress-based

export type SchedulerType = 'SWT' | 'VWC' | 'DENDRO';

/** Dendrometer stress threshold (threshold_kpa encodes this for DENDRO trigger) */
export type DendroStressThreshold = 'mild' | 'moderate' | 'significant' | 'severe';

export interface IrrigationSchedule {
  irrigation_zone_id: number;
  trigger_metric: TriggerMetric;
  triggerMetric?: TriggerMetric;
  threshold_kpa: number;
  thresholdKpa?: number;
  enabled: boolean;
  duration_minutes?: number;
  durationMinutes?: number;
  last_triggered_at?: string | null;
  lastTriggeredAt?: string | null;
  response_mode?: string | null;
  responseMode?: string | null;
}

export interface UpdateIrrigationScheduleRequest {
  trigger_metric: TriggerMetric;
  threshold_kpa: number;
  enabled: boolean;
  duration_minutes?: number;
  response_mode?: string;
}

// ---- Conditional irrigation policy types -----------------------------------
// These are the GUI's normalized shapes.  The edge and cloud send snake_case
// wire fields; services/api.ts owns that boundary so components do not branch
// on transport spelling.
export type IrrigationPolicyKind = 'SWT' | 'VWC' | 'DENDRO';
export type IrrigationPolicyExecution = 'conditional' | 'always';

export interface IrrigationPolicySourceRef {
  deviceEui: string;
  channel: string;
}

export interface IrrigationPolicySourceChoiceBase {
  kind: IrrigationPolicyKind;
  eligible: boolean;
  reason?: string | null;
  name?: string | null;
  depthCm?: number | null;
}

export interface IrrigationPolicySensorSourceChoice extends IrrigationPolicySourceChoiceBase, IrrigationPolicySourceRef {
  kind: 'SWT' | 'VWC';
  typeId?: DeviceType | string | null;
}

export interface IrrigationPolicyDendroAvailability extends IrrigationPolicySourceChoiceBase {
  kind: 'DENDRO';
  state?: string | null;
  sources: IrrigationPolicySourceRef[];
}

export type IrrigationPolicySourceChoice = IrrigationPolicySensorSourceChoice | IrrigationPolicyDendroAvailability;

export interface SwtPolicyCondition {
  kind: 'SWT';
  thresholdKpa: number | null;
  sources: IrrigationPolicySourceRef[];
}

export interface VwcPolicyCondition {
  kind: 'VWC';
  thresholdPercent: number | null;
  sources: IrrigationPolicySourceRef[];
}

export interface DendroPolicyCondition {
  kind: 'DENDRO';
  minimumStress: DendroStressThreshold | string | null;
  responseMode: 'fixed' | 'proportional' | string | null;
}

export type IrrigationPolicyCondition = SwtPolicyCondition | VwcPolicyCondition | DendroPolicyCondition;

export interface IrrigationPolicyDeliverySetting {
  deliveryIntervalMinutes: number;
}

export interface IrrigationPolicy {
  policyUuid: string;
  zoneUuid: string;
  condition: IrrigationPolicyCondition;
  timezone: string | null;
  enabled: boolean;
  observationWindowMinutes: number;
  minIntervalMinutes: number;
  maxDailyMinutes: number;
  deliverySettings: Record<string, IrrigationPolicyDeliverySetting>;
  effectiveFrom?: string | null;
  syncVersion: number;
  createdAt?: string | null;
  updatedAt?: string | null;
}

export interface IrrigationPolicySchedule {
  scheduleUuid: string;
  expectedSyncVersion?: number | null;
  syncVersion?: number | null;
  deviceEui: string;
  kind: 'WEEKLY' | 'ONCE';
  weekdaysMask?: number | null;
  startTime?: string | null;
  fireAt?: string | null;
  durationMinutes: number;
  timezone?: string | null;
  enabled: boolean;
  execution?: IrrigationPolicyExecution | null;
  label?: string | null;
  conditionPolicyUuid?: string | null;
  effectiveFrom?: string | null;
  deletedAt?: string | null;
}

export type IrrigationPolicyAvailability = 'unavailable' | 'clock_untrusted' | 'stale' | 'fresh' | string;

export interface IrrigationPolicyRuntimeValve {
  deviceEui: string;
  availability?: IrrigationPolicyAvailability | null;
  update?: { state: string; ready: boolean; reason?: string | null } | null;
  incident?: Record<string, unknown> | null;
  clock?: Record<string, unknown> | null;
  [key: string]: unknown;
}

export interface IrrigationPolicyRuntime {
  availability: IrrigationPolicyAvailability;
  projectionRevision?: number | string | null;
  asOf?: string | null;
  validUntil?: string | null;
  clock?: { trusted?: boolean | null; reason?: string | null; [key: string]: unknown } | null;
  eligibleSources: IrrigationPolicySourceChoice[];
  sourceChoices: Record<IrrigationPolicyKind, IrrigationPolicySourceChoice[]>;
  qualification?: Record<string, unknown> | null;
  valves: IrrigationPolicyRuntimeValve[];
  nextCheck?: string | null;
  lastResult?: Record<string, unknown> | null;
  legacyProcessTimezone?: string | null;
  /** R17-M1 / D18: the edge VWC gate (app_settings conditional_irrigation_vwc_enabled); absent = off. */
  vwcConditionEnabled?: boolean;
  /** Why the current policy is inactive, e.g. 'vwc_condition_disabled'. */
  inactiveReason?: string | null;
  [key: string]: unknown;
}

export interface IrrigationPolicyPending {
  policyEdit?: Record<string, unknown> | null;
  actions: Array<Record<string, unknown>>;
}

export interface IrrigationPolicyView {
  zone: { id?: number | null; zoneUuid: string | null; name: string; timezone: string | null };
  policy: IrrigationPolicy | null;
  schedules: IrrigationPolicySchedule[];
  pending: IrrigationPolicyPending;
  runtime: IrrigationPolicyRuntime;
  /** HTTP result for the most recent edge mutation; 202 means work is queued. */
  httpStatus?: number;
}

export interface IrrigationPolicyPauseAction {
  status: number;
  policy: Record<string, unknown> | null;
  cancellations: Array<Record<string, unknown>>;
  activeExpectations: Array<Record<string, unknown>>;
  httpStatus?: number;
}

export interface IrrigationPolicyRetryAction {
  status: number;
  deviceEui: string;
  result: Record<string, unknown>;
  httpStatus?: number;
}

// ---- Irrigation zone types ----
export interface IrrigationZone {
  id: number;
  name: string;
  device_count: number;
  deviceCount?: number;
  created_at: string;
  createdAt?: string;
  updated_at: string;
  updatedAt?: string;

  // Zone UUID compatibility aliases from edge snake_case and cloud camelCase APIs
  zone_uuid?: string | null;
  zoneUuid?: string | null;

  // Returned by GET /api/irrigation-zones (your Node-RED flow adds this)
  schedule: IrrigationSchedule | null;

  // Zone metadata (available after DB migration + Node-RED config endpoint)
  timezone?: string | null;
  latitude?: number | null;
  longitude?: number | null;
  gatewayDeviceEui?: string | null;
  gateway_device_eui?: string | null;
  phenological_stage?: string | null;
  crop_type?: string | null;
  variety?: string | null;
  soil_type?: string | null;
  irrigation_method?: string | null;
  area_m2?: number | null;
  irrigation_efficiency_pct?: number | null;
  measured_flow_rate_lpm?: number | null;
  measurement_method?: string | null;
  irrigation_calibration_updated_at?: string | null;
  scheduling_mode?: 'local' | 'server_preferred' | null;
  notes?: string | null;
  calibration_key?: string | null;
  prediction_card_enabled?: boolean | null;
  /** YYYY-MM-DD: the day the current growth stage began (FAO-56 Kc curve), or null. */
  stage_started_on?: string | null;
  /** 'auto' | 'open_meteo' | 'meteoswiss' | 'local', or a provider only the cloud implements. */
  weather_source?: string | null;

  // Compat aliases (server uses camelCase)
  stageStartedOn?: string | null;
  weatherSource?: string | null;
  /** The provider 'auto' resolves to on this gateway (GET /api/irrigation-zones). */
  weatherSourceDefault?: 'open_meteo' | 'meteoswiss' | null;
  phenologicalStage?: string | null;
  calibrationKey?: string | null;
  cropType?: string | null;
  soilType?: string | null;
  irrigationMethod?: string | null;
  areaM2?: number | null;
  irrigationEfficiencyPct?: number | null;
  measuredFlowRateLpm?: number | null;
  measurementMethod?: string | null;
  irrigationCalibrationUpdatedAt?: string | null;
  schedulingMode?: 'local' | 'server_preferred' | null;
  varietyCompat?: string | null;
  predictionCardEnabled?: boolean | null;
}

export interface CreateZoneRequest {
  name: string;
}

// ---- Dendrometer analytics types ----

// 'unknown' is emitted by the backend for low-confidence / insufficient-data days
// (e.g. sparse first days). Renderers must handle it, not just the five graded levels.
export type StressLevel = 'none' | 'mild' | 'moderate' | 'significant' | 'severe' | 'unknown';
export type IrrigationAction =
  | 'decrease_20'
  | 'decrease_10'
  | 'maintain'
  | 'maintain_rain_suppression'
  | 'maintain_recovery_hold'
  | 'increase_10'
  | 'increase_20'
  | 'emergency_irrigate';
export type DataQuality = 'good' | 'reduced' | 'unreliable' | 'insufficient';

/** One computed day of dendrometer indicators for a single device */
export interface DendroDaily {
  id: number;
  deveui: string;
  date: string;                            // YYYY-MM-DD
  // v3 fields
  d_max_um: number | null;
  d_min_um: number | null;
  mds_um: number | null;                   // Maximum Daily Shrinkage
  tgr_um: number | null;                   // Trunk Growth Rate (vs yesterday's D_max)
  tgr_smoothed_um: number | null;          // 3-day smoothed TGR
  twd_um: number | null;                   // Tree Water Deficit (30-day peak − today D_max)
  dr_um: number | null;                    // Daily Recovery (today D_max − yesterday D_min)
  recovery_delta_um: number | null;        // 5-day avg DR − avg MDS
  signal_intensity: number | null;         // MDS_tree / MDS_reference (v3)
  // v4 fields
  twd_night_um: number | null;             // Pre-dawn TWD (D_max_running − D_max)
  twd_day_um: number | null;               // Midday TWD (D_max_running − D_min)
  twd_norm_night: number | null;           // TWDnorm pre-dawn (TWD_night / MDS_max_reference)
  twd_norm_day: number | null;             // TWDnorm midday
  mds_norm: number | null;                 // MDSnorm (MDS / MDS_max_reference)
  recovery_ratio: number | null;           // DR / MDS (1.0 = full recovery)
  recovery_ratio_smoothed: number | null;  // 3-day smoothed Recovery Ratio
  r_delta_5day: number | null;             // 5-day avg(DR) − avg(MDS)
  delta_twd_smoothed: number | null;       // 3-day smoothed ΔTWD
  d_max_running_um: number | null;         // All-time zero-growth peak D_max (TWD reference)
  d_max_time: string | null;               // Local time of D_max (HH:MM)
  d_min_time: string | null;               // Local time of D_min (HH:MM)
  twd_episode_active: number;              // 0 or 1
  twd_episode_start: string | null;        // YYYY-MM-DD when current episode began
  twd_episode_max_um: number | null;       // Peak TWD in current episode (µm)
  // v5 canonical fields
  envelope_ref_um: number | null;
  twd_method: string | null;
  confidence_score: number | null;
  qa_flags_json: string | null;
  low_confidence_day: number;
  tree_state_v5: StressLevel;
  // Baseline info (JOINed from dendro_baselines)
  baseline_complete: number;               // 0 = collecting, 1 = established
  baseline_days: number | null;            // Days counted toward 14-day baseline
  mds_max_reference_um: number | null;     // 90th-pct MDS from baseline period (µm)
  // meta
  stress_level: StressLevel;
  data_quality: DataQuality;
  valid_readings_count: number;
  computed_at: string;
}

/** Zone-level daily irrigation recommendation */
export type SdVpdStatus = 'coupled' | 'decoupled' | 'insufficient_data';

export interface ZoneRecommendationDiagnostics {
  vpdOverrideSummary: {
    downgradedTreeCount: number;
    upgradedTreeCount: number;
  };
  sdVpdSummary: {
    baselineR2: number | null;
    rolling14dR2: number | null;
    status: SdVpdStatus;
    comparableTreeCount: number;
    decoupledTreeCount: number;
  };
}

export interface ZoneRecommendation {
  id: number;
  zone_id: number;
  date: string;
  zone_stress_summary: StressLevel;
  /** The day's rain under the rain-resolution policy; null when unknown, never 0. */
  rainfall_mm: number | null;
  water_delivered_liters: number;
  irrigation_action: IrrigationAction;
  action_reasoning: string;
  recommendation_json: string | null;
  diagnostics: ZoneRecommendationDiagnostics | null;
  computed_at: string;
  // v4 fields
  rain_suppression_active: number;        // 0 or 1
  recovery_verification_active: number;   // 0 or 1
  vpd_max_kpa: number | null;
  vpd_source: string | null;              // 'local_sensor' | 'openagri' | 'open_meteo' | 'unavailable'
  // zone quality metadata
  usable_tree_count: number;
  low_confidence_tree_count: number;
  outlier_filtered_tree_count: number;
  zone_confidence_score: number | null;
}

// ── Zone Environment Summary ──────────────────────────────────────────────────

export interface ZoneEnvironmentSummary {
  zoneId: number;
  zoneName: string;
  generatedAt: string;
  location: EnvironmentLocation;
  water: WaterEnvironment;
  local: LocalEnvironment;
  online: OnlineEnvironment;
  agronomic: AgronomicEnvironment;
  forecast: ForecastEnvironment;
  display?: DisplayStatus | null;
  drift?: RecommendationDrift | null;
  /** The zone's last daily check within two days. Absent on older gateways. */
  lastDailyCheck?: { action: string; reason: string; checkedAt: string } | null;
}

export interface DisplayStatus {
  mode: 'shared_server' | 'shared_server_stale' | 'local_fallback' | 'unlinked_local' | 'cloud_local' | string;
  schedulingMode: 'local' | 'server_preferred' | string;
  sourceLabel: string;
  sharedGeneratedAt: string | null;
  sharedObservedAt: string | null;
  lastReceivedAt: string | null;
  fallbackReason: string | null;
  /**
   * Stable machine-readable reason for the fallback banner (#310, open
   * vocabulary): 'using_last_synced' or 'bundle_unavailable' from the edge's
   * own catch paths today; null when the reason is inherited cloud prose or
   * unknown. Absent on older gateways, which still carry the legacy English
   * `fallbackReason` sentence. Consumers must render their own generic
   * wording for unrecognized codes, never a raw identifier or the prose.
   */
  fallbackReasonCode?: string | null;
}

export interface RecommendationDrift {
  active: boolean;
  severity: 'low' | 'medium' | 'high' | string;
  reason: string;
  /**
   * Machine-readable drift reason codes (open vocabulary): stable identifiers such
   * as 'irrigation_action_conflict' or 'water_need_difference', one per difference
   * that fired. Newer gateways may emit codes this GUI does not know; treat
   * unknown codes (and the field's absence on older gateways) as "no codes" and
   * never render a raw identifier. No GUI reader exists yet.
   */
  reasonCodes?: string[];
  localActionCode: string | null;
  serverActionCode: string | null;
  waterNeededDeltaMm: number | null;
  next24hRainDeltaMm: number | null;
  balanceDeltaMm: number | null;
  canSwitchScheduling: boolean;
}

export interface WaterEnvironment {
  available: boolean;
  observedAt: string | null;
  areaM2: number | null;
  irrigationEfficiencyPct: number | null;
  rainTodayMm: number | null;
  /**
   * 'unknown' when no rain gauge observed today (rainTodayMm is then null, never 0);
   * a measured zero is 'observed'. Sent by the gateway; absent in a cloud bundle.
   */
  rainTodayStatus?: 'observed' | 'unknown';
  /**
   * Rain-resolution policy coverage of rainTodayMm: gauge 'complete_so_far', provider
   * 'complete'/'partial', 'unknown', or 'legacy_unvalidated' for a pre-policy row
   * (audit only, never shown as a warning).
   */
  rainTodayCoverage?: string | null;
  /** What the gauge received today when the day is not certified: a lower bound, never balanced. */
  rainTodayReceivedMm?: number | null;
  /** Rain-resolution policy reason codes for today's rain (open vocabulary). */
  rainTodayReasons?: string[];
  irrigationTodayLiters: number | null;
  irrigationTodayNetMm: number | null;
  irrigationTodayMeasuredLiters?: number | null;
  irrigationTodayEstimatedLiters?: number | null;
  measuredIrrigationNetMm?: number | null;
  estimatedIrrigationNetMm?: number | null;
  waterNeededTodayMm: number | null;
  balanceTodayMm: number | null;
  next24hRainMm: number | null;
  action: WaterAction | null;
  daily: WaterDay[];
  sensorHealth: SensorHealth;
  /** The zone's local calendar day (YYYY-MM-DD); the row with this date is today's. */
  todayDate?: string | null;
  /**
   * Where today's rain comes from. The gateway may resolve elapsed provider
   * rain as weather_service; linked cloud bundles may also name a station.
   */
  rainSource?: 'gauge' | 'meteoswiss_station' | 'weather_service' | null;
  rainStation?: RainStation | null;
  /** Source of the seven daily rain values: measured rain only. */
  dailyRainSource?: 'gauge' | 'meteoswiss_station' | null;
}

export interface RainStation {
  id: string;
  name: string | null;
  distanceKm: number | null;
  network: string | null;
}

export interface WaterAction {
  /** `null` when the edge had no input it could stand a recommendation on. */
  code: string | null;
  /** `heuristic`, `dendro`, `insufficient_data`, or whatever the cloud mirror sends. */
  source: string;
  /** Why, as a stable identifier the GUI translates. Absent on the cloud mirror. */
  reasonCode?: string | null;
  /** Prose from a stored dendrometer recommendation; the heuristic no longer writes one. */
  reasoning?: string | null;
  recommendationDate: string | null;
}

export interface WaterDay {
  date: string;
  rainMm: number | null;
  /** The period covered by a station's daily rain value; gauges and local-day values may omit it. */
  rainPeriod?: 'local_day' | 'utc_day' | null;
  /** Rain-resolution policy coverage of a policy-1 gateway day; absent on a legacy day. */
  rainCoverage?: string | null;
  /** What the gauge received on an uncertified policy-1 day (rainMm is then null). */
  rainReceivedMm?: number | null;
  irrigationLiters: number | null;
  irrigationNetMm: number | null;
  measuredIrrigationLiters?: number | null;
  estimatedIrrigationLiters?: number | null;
  measuredIrrigationNetMm?: number | null;
  estimatedIrrigationNetMm?: number | null;
  totalWaterMm: number | null;
  estimatedTotalWaterMm?: number | null;
  /** Crop demand (ETc): calculated for a completed day, the forecast for today. */
  demandMm?: number | null;
  demandSource?: 'calculated' | 'forecast' | null;
  et0Mm?: number | null;
  et0Source?: string | null;
  et0Tier?: 'station_fao56' | 'provider_hourly_sum' | 'hargreaves_station' | 'open_meteo_daily' | null;
  et0StationId?: string | null;
  et0StationName?: string | null;
  kc?: number | null;
  kcSource?: string | null;
  cropType?: string | null;
  phenologicalStage?: string | null;
  hoursPresent?: number | null;
  expectedHours?: number | null;
  /** Why a day has no demand: `pending`, `partial_day`, `no_source`, `no_location`, ... */
  nullReason?: string | null;
  /** The day is past its stage's FAO-56 Table 11 length (the stage may be out of date). */
  stageOverrun?: boolean | null;
  /** Who computed a past day's demand: this gateway, or OSI Cloud from model ET0 (shared mode). */
  demandComputedBy?: 'edge' | 'cloud' | null;
}

export interface SensorHealth {
  sensorCount: number;
  freshSensorCount: number;
  staleSensorCount: number;
  rainGaugePresent: boolean;
  flowMeterPresent: boolean;
  warnings: string[];
}

export interface EnvironmentLocation {
  latitude: number | null;
  longitude: number | null;
  timezone: string;
  source: 'zone' | 'gateway' | 'unavailable';
}

export interface LocalEnvironment {
  available: boolean;
  observedAt: string | null;
  sensorCount: number;
  freshSensorCount: number;
  staleSensorCount: number;
  metrics: LocalMetric[];
  devices: LocalSensorDevice[];
}

export interface LocalMetric {
  key: string;
  label: string;
  unit: string;
  mean: number;
  median: number;
  min: number;
  max: number;
  sampleCount: number;
}

export interface LocalSensorDevice {
  deviceEui: string;
  name: string;
  type: string;
  observedAt: string;
  metrics: Record<string, number>;
}

export interface OnlineEnvironment {
  available: boolean;
  source: 'openagri' | 'open_meteo' | 'meteoswiss' | 'unavailable';
  cacheStatus: 'live' | 'stale' | 'miss';
  observedAt: string | null;
  expiresAt: string | null;
  current: OnlineWeather | null;
}

export interface OnlineWeather {
  description: string | null;
  weatherCode: number | null;
  airTemperatureC: number | null;
  relativeHumidityPct: number | null;
  pressureHpa: number | null;
  windSpeedMps: number | null;
  windDirectionDeg: number | null;
  cloudCoverPct: number | null;
  rainMm: number | null;
  precipitationProbabilityPct: number | null;
}

export interface AgronomicEnvironment {
  preferredSource: string;
  current: AgronomicCurrent | null;
}

export interface AgronomicCurrent {
  thermodynamicSource: string;
  evapotranspirationSource: string;
  cropCoefficientSource: string;
  airTemperatureC: number | null;
  relativeHumidityPct: number | null;
  vpdKpa: number | null;
  dewPointC: number | null;
  heatIndexC: number | null;
  thi: number | null;
  referenceEt0MmDay: number | null;
  cropCoefficientKc: number | null;
  etcMmDay: number | null;
}

export interface ForecastEnvironment {
  available: boolean;
  source: 'openagri' | 'open_meteo' | 'meteoswiss' | 'unavailable';
  cacheStatus: 'live' | 'stale' | 'miss';
  observedAt: string | null;
  expiresAt: string | null;
  rainFocus: RainFocus | null;
}

export interface RainFocus {
  /** null when no forecast hour in the horizon carries a rain value (unknown, not 0 mm). */
  totalNext24hMm: number | null;
  totalNext72hMm: number | null;
  /** Forecast hours behind totalNext24hMm; absent from an older gateway or the cloud. */
  next24hCoverage?: { coveredHours: number; expectedHours: number };
  maxHourlyRainMm: number;
  maxHourlyRainAt: string | null;
  nextRainEta: string | null;
  rainHoursNext24h: number;
  daily: DailyForecast[];
  hourly: HourlyForecast[];
}

export interface DailyForecast {
  date: string;
  description: string | null;
  weatherCode: number | null;
  maxTempC: number | null;
  minTempC: number | null;
  rainMm: number | null;
  rainProbabilityPct: number | null;
  windSpeedMps: number | null;
  et0MmDay: number | null;
  etcMmDay: number | null;
}

export interface HourlyForecast {
  time: string;
  rainMm: number | null;
  rainProbabilityPct: number | null;
  tempC: number | null;
  windSpeedMps: number | null;
}

// ---- Field-originated support and improvement requests ----
export type SupportRequestType = 'bug' | 'improvement' | 'feedback';

export type SupportRequestArea =
  | 'dashboard'
  | 'history'
  | 'analysis'
  | 'copy'
  | 'watering'
  | 'sync'
  | 'devices'
  | 'system'
  | 'other';

export type SupportRequestSeverity = 'cant_work' | 'workaround' | 'annoying' | 'idea';

export type SupportRequestLocalStatus =
  | 'QUEUED'
  | 'SUBMITTED'
  | 'REJECTED'
  | 'SYNCED'
  | 'FAILED_RETRYABLE'
  | 'FAILED_PERMANENT';

export type SupportRequestCloudStatus =
  | 'SUBMITTED'
  | 'AWAITING_PUBLISH'
  | 'PUBLISHING'
  | 'PUBLISH_BLOCKED_CONFIG'
  | 'PUBLISH_BLOCKED_SECRET'
  | 'TRIAGED'
  | 'BEING_REVIEWED'
  | 'NEEDS_INFO'
  | 'ISSUE_ONLY'
  | 'ISSUE_OPEN'
  | 'NOT_PLANNED'
  | 'RATE_LIMITED'
  | 'RELEASED'
  | 'REJECTED'
  | 'DUPLICATE'
  | 'DUPLICATE_OF'
  | 'AWAITING_APPROVAL'
  | 'AGENT_RUNNING'
  | 'VERIFYING'
  | 'PR_OPEN'
  | 'IN_REVIEW'
  | 'MERGED'
  | 'CLOSED'
  | 'AGENT_FAILED';

export type SupportDiagnosticsValue =
  | string
  | number
  | boolean
  | null
  | SupportDiagnosticsValue[]
  | { [key: string]: SupportDiagnosticsValue };

export interface SupportDiagnosticsPreview {
  generated_at: string | null;
  diagnostics: Record<string, SupportDiagnosticsValue> | null;
}

export interface SupportRequest {
  request_id: string;
  type: SupportRequestType;
  title: string;
  contact_email?: string | null;
  description_preview: string | null;
  area: SupportRequestArea;
  severity: SupportRequestSeverity;
  local_status: SupportRequestLocalStatus;
  cloud_status: SupportRequestCloudStatus | null;
  cloud_reason?: string | null;
  cloud_human_message?: string | null;
  released_version?: string | null;
  submitted_at?: string | null;
  last_status_at?: string | null;
  updated_at?: string | null;
}

export interface SupportRequestCreateRequest {
  type: SupportRequestType;
  title: string;
  contact_email?: string | null;
  description: string;
  expected?: string | null;
  actual?: string | null;
  steps?: string | null;
  area: SupportRequestArea;
  severity: SupportRequestSeverity;
  consent_public: true;
  consent_diagnostics: boolean;
  route?: string | null;
  current_route?: string | null;
}

export interface SupportRequestCreateResponse {
  request_id: string;
  local_status: SupportRequestLocalStatus;
  status_secret: string;
}

// ---- Valve control types ----
export type StregaGeneration = 'GEN1' | 'GEN2';
export type ValveSchedulerStatus = 'ACTIVE' | 'SKIP_TODAY' | 'DEACTIVATED';

export interface ValveNextRun {
  at: string;
  kind: 'WEEKLY' | 'ONCE';
  minutes: number;
  scheduleUuid: string;
}

export interface ValveActiveActuation {
  expectationId: string;
  reconciliationState: string;
  commandedAt: string;
  expectedCloseAt: string;
  durationSeconds: number | null;
  trigger: string | null;
}

export interface ValvePushState {
  queued: number;
  acked: number;
  failed: number;
  /**
   * CMD-04 PR0 (owner decision Q02 c): plan slots of the latest snapshot that are LOST, never
   * re-sent automatically (a subset of `failed`): refused by the transport or removed by a
   * whole-queue flush (at once), or not confirmed by the valve within 24 hours. The valve may
   * not hold this plan. The service normaliser always sets it; optional only so fixtures from
   * older gateways stay valid.
   */
  lost?: number;
  /** The newest scheduler-status push (pause / skip today / resume) is LOST the same way. */
  schedulerStatusLost?: boolean;
  lastPlanQueuedAt: string | null;
  lastPlanAckedAt: string | null;
}

export interface ValveSummary {
  deviceEui: string;
  name: string;
  zoneId: number | null;
  zoneName: string | null;
  zoneUuid: string | null;
  timezone: string;
  currentState: 'OPEN' | 'CLOSED' | null;
  targetState: 'OPEN' | 'CLOSED' | null;
  stregaGeneration: StregaGeneration;
  flowRateLpm: number | null;
  flowRateSource: 'measured' | 'estimated' | 'zone' | null;
  defaultOpenMinutes: number | null;
  schedulerStatus: ValveSchedulerStatus;
  skipTodayDate: string | null;
  lastUplinkAt: string | null;
  activeActuation: ValveActiveActuation | null;
  recentStaleState: string | null;
  nextRun: ValveNextRun | null;
  scheduleCount: number;
  pushState: ValvePushState;
  lastClockSyncAckedAt: string | null;
  enclosureTemperatureC: number | null;
  enclosureHumidityPct: number | null;
  enclosureMeasuredAt: string | null;
}

export interface ValveSchedule {
  scheduleUuid: string;
  deviceEui: string;
  kind: 'WEEKLY' | 'ONCE';
  label: string | null;
  weekdaysMask: number | null;
  startTime: string | null;
  fireAt: string | null;
  durationMinutes: number;
  timezone: string;
  enabled: boolean;
  onceState: 'PENDING' | 'FIRED' | 'SKIPPED' | 'CANCELLED' | null;
  dispatchState?: 'PENDING' | 'ATTEMPTED' | 'SENT' | 'UNKNOWN' | 'SKIPPED' | null;
  dispatchCommandId?: string | null;
  dispatchCreatedAt?: string | null;
  dispatchAttemptedAt?: string | null;
  awaitingConfirmationUntil?: string | null;
  onceProof?: 'receipt' | 'queue' | 'observed_open' | null;
  onceOutcome?: 'uncertain' | 'missed' | null;
  syncVersion?: number | null;
  conditionPolicyUuid?: string | null;
  effectiveFrom?: string | null;
  execution?: IrrigationPolicyExecution | null;
}

export interface ValveCompiledWindow {
  onH: number;
  onM: number;
  offH: number;
  offM: number;
  scheduleUuid: string;
  label: string | null;
}

export interface ValvePlanError {
  code: 'too_many_windows' | 'overlap' | 'invalid_start_time';
  weekday: number | null;
  conflicts: string[];
  labels: (string | null)[];
}

export interface ValveWeekdayPush {
  purpose: string;
  weekday: number | null;
  /** 'LOST' (CMD-04 PR0): refused by the transport or flushed (at once), or unconfirmed after 24 hours; not re-sent automatically. */
  state: 'QUEUED' | 'ACKED' | 'FAILED' | 'LOST';
  queuedAt: string;
  ackedAt: string | null;
  error: string | null;
}

export interface ValveSchedulesResponse {
  schedules: ValveSchedule[];
  compiled: { days: ValveCompiledWindow[][]; errors: ValvePlanError[] };
  pushState: ValveWeekdayPush[];
  settings: {
    stregaGeneration: StregaGeneration;
    flowRateLpm: number | null;
    flowRateSource: 'measured' | 'estimated' | null;
    defaultOpenMinutes: number | null;
  };
}

export interface ValveScheduleInput {
  kind: 'WEEKLY' | 'ONCE';
  label?: string | null;
  weekdaysMask?: number;
  startTime?: string;
  fireAt?: string;
  durationMinutes: number;
  enabled?: boolean;
}

/** One raw dendrometer reading from dendrometer_readings table */
export interface DendroReading {
  id: number | null;
  deveui: string;
  position_um: number | null;
  position_raw_um?: number | null;
  adc_v: number | null;
  adc_ch0v?: number | null;
  adc_ch1v?: number | null;
  dendro_ratio?: number | null;
  dendro_mode_used?: DendroModeUsed | string | null;
  bat_v: number | null;
  is_valid: number;
  is_outlier: number;
  dendro_saturated?: number | null;
  dendro_saturation_side?: string | null;
  recorded_at: string;
}
