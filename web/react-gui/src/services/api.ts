import axios, { type GenericAbortSignal, type InternalAxiosRequestConfig } from 'axios';
import { parseValveCancelResult, type ValveCancelResult } from './valveCancel';
import {
  StaleSessionRequestError,
  currentSessionSignal,
  expireAuthSession,
  getAuthSession,
  isCurrentAuthSession,
  type AuthSessionSnapshot,
} from './authSession';
import type {
  AnalysisCatalogResponse,
  AnalysisSeriesRequest,
  AnalysisSeriesResponse,
  AnalysisViewRequest,
  AnalysisViewResponse,
} from '../analysis/types';
import {
  adaptEdgeSavedViewResponse,
  adaptEdgeViewsResponse,
  toEdgeAnalysisViewPayload,
} from '../analysis/edgeAnalysisApi';
import { resolveAnalysisRangeForRequest } from '../analysis/range';
import type {
  HistoryCardSummaryResponse,
  HistoryCardDataResponse,
  HistoryAdvancedResponse,
  HistoryCardSummary,
  HistoryCardType,
  HistoryCardScope,
  HistoryViewMode,
  HistoryRangeLabel,
  HistoryAggregationLevel,
  HistoryCardAvailability,
  HistoryCardOrdering,
  HistoryCardMetadata,
  CoverageConfidence,
  HistoryRangeSelection,
  HistoryCardDataRequest,
  HistoryCardPreference,
  HistoryWorkspace,
  HistoryWorkspaceListResponse,
  HistoryWorkspaceRecord,
} from '../history/types';
import { migrateHistoryWorkspace } from '../history/workspaceModel';
import { historySourceChoicesFromSeries } from '../history/sourceSelection';
import { parseRainHistory, type RainHistory } from '../utils/rain';
import { normaliseZoneRainSource, type ZoneRainSource } from '../utils/zoneRainSource';
import { assertScheduleStartNotHeld, assertValveOpenNotHeld, holdValveOpen, isNoAnswerTimeout, scheduleUpdateWhileHeld } from './valveCommandHold';
import type {
  Device,
  LoginRequest,
  LoginResponse,
  RegisterRequest,
  RegisterResponse,
  DeviceCatalogItem,
  Sdi12Profile,
  SentekChannelLayout,
  SentekChannelSensor,
  TensiomarkChannelLayout,
  TensiomarkChannelSensor,
  Sdi12ChannelLayout,
  Sdi12RecipeDeployment,
  Sdi12RecipeDeploymentStatus,
  AddDeviceRequest,
  ValveActionRequest,
  IrrigationZone,
  CreateZoneRequest,
  UpdateIrrigationScheduleRequest,
  IrrigationSchedule,
  DendroDaily,
  ZoneRecommendation,
  ZoneRecommendationDiagnostics,
  SdVpdStatus,
  DendroReading,
  DendroModeUsed,
  Lsn50Mode,
  StregaModel,
  ZoneEnvironmentSummary,
  SupportDiagnosticsPreview,
  SupportRequest,
  SupportRequestCreateRequest,
  SupportRequestCreateResponse,
  StregaGeneration,
  ValveSummary,
  ValveSchedule,
  ValveSchedulesResponse,
  ValveScheduleInput,
  ValveSchedulerStatus,
  ValvePlanError,
  AdminAuthMode,
  AdminUser,
  WatermarkCalibrationState,
  WatermarkCalibrationValues,
  WatermarkPreviewChannel,
  IrrigationPolicyPauseAction,
  IrrigationPolicyRetryAction,
  IrrigationPolicyView,
} from '../types/farming';
import type { PolicyEditDraft } from '../utils/irrigationPolicy';
import { normalisePolicyView, toPolicyPayload } from '../utils/irrigationPolicy';

type ApiErrorPayload = {
  detail?: string;
  error?: string;
  message?: string;
};

export interface DeviceRemoveResult {
  message?: string;
  valve_cleanup?: { outcome?: string | null; may_still_hold_plan?: boolean | null } | null;
}

export interface SystemFeatureFlags {
  historyUxEnabled: boolean;
  historyComparisonEnabled: boolean;
  historyWorkspacesEnabled: boolean;
  historyAdvancedOverlaysEnabled: boolean;
  historyCloudAiEnabled: boolean;
}

export function getApiErrorMessage(error: unknown, fallback: string): string {
  if (axios.isAxiosError<ApiErrorPayload>(error)) {
    return error.response?.data?.detail
      || error.response?.data?.message
      || error.response?.data?.error
      || error.message
      || fallback;
  }

  if (error instanceof Error && error.message) {
    return error.message;
  }

  return fallback;
}

export interface ZoneRenameResult {
  id: number;
  zone_uuid: string;
  name: string;
  sync_version: number;
  changed: boolean;
}

export interface DeviceRenameResult {
  deveui: string;
  name: string;
  sync_version: number;
  changed: boolean;
  /** `skipped` when nothing changed or provisioning is not configured. */
  chirpstack: 'updated' | 'failed' | 'skipped';
}

/** An Error that also carries the `reason` code from a 400 rename response. */
export interface EntityRenameError extends Error {
  reason?: string;
}

/**
 * The rename routes answer `400 { message, reason }`. getApiErrorMessage
 * already lifts `message`; EditableName also needs the machine-readable
 * `reason` so it can show a translated sentence instead of the route's English.
 * Both travel on one Error, which keeps axios out of the component.
 */
function toRenameError(error: unknown, fallback: string): EntityRenameError {
  const mapped: EntityRenameError = new Error(getApiErrorMessage(error, fallback));
  if (axios.isAxiosError<{ reason?: unknown }>(error)) {
    const reason = error.response?.data?.reason;
    if (typeof reason === 'string' && reason.length > 0) {
      mapped.reason = reason;
    }
  }
  return mapped;
}

/** Timeout for valve commands (POST /api/valve/:deveui, the STREGA command PUTs); other requests keep the default. */
export const VALVE_COMMAND_TIMEOUT_MS = 30_000;

/**
 * The one dispatch point for a command that opens a valve. It refuses to send
 * while an earlier opening command for the valve got no answer, and starts that
 * hold when this one times out (services/valveCommandHold.ts). Every GUI caller
 * goes through it, whatever control it comes from.
 */
async function sendOpeningValveCommand(deveui: string, send: () => Promise<unknown>): Promise<void> {
  assertValveOpenNotHeld(deveui);
  try {
    await send();
  } catch (error) {
    if (isNoAnswerTimeout(error)) holdValveOpen(deveui);
    throw error;
  }
}

// Create axios instance with base configuration
const api = axios.create({
  baseURL: '/', // Vite proxy will forward to localhost:1880
  timeout: 10000,
  headers: {
    'Content-Type': 'application/json',
  },
});

declare module 'axios' {
  interface AxiosRequestConfig {
    /**
     * The session a request belongs to (#378). Set it on work that is queued
     * or sent later (services/authSession.ts SessionBoundRequest); the request
     * interceptor records the current session on every other request.
     */
    authSession?: AuthSessionSnapshot;
    /**
     * A credential request (login, register): it is sent without the
     * session's token, and its 401 is a credential error, not the end of a
     * session, so a wrong password neither signs out the current session nor
     * remounts the login page.
     */
    skipAuthExpiry?: boolean;
  }
}

const rejectStaleSessionRequest = (): Promise<never> =>
  Promise.reject(new StaleSessionRequestError());

function abortWithSession(own: GenericAbortSignal | undefined, session: AbortSignal): GenericAbortSignal {
  if (!own) return session;
  if (typeof AbortSignal.any === 'function' && own instanceof AbortSignal) {
    return AbortSignal.any([own, session]);
  }
  // Fallback without AbortSignal.any: the first abort removes both listeners.
  const either = new AbortController();
  if (own.aborted || session.aborted) {
    either.abort();
    return either.signal;
  }
  const abort = () => {
    own.removeEventListener?.('abort', abort);
    session.removeEventListener('abort', abort);
    either.abort();
  };
  own.addEventListener?.('abort', abort);
  session.addEventListener('abort', abort);
  return either.signal;
}

// Binds each request to its session at creation. Synchronous so the session
// is read when the caller creates the request, not a microtask later; a
// synchronous interceptor that throws would still dispatch, so a stale
// request is refused by replacing its adapter instead. Every request also
// carries the epoch's abort signal: ending the session cancels it.
api.interceptors.request.use(
  (config: InternalAxiosRequestConfig) => {
    const captured = config.authSession;
    if (captured && !isCurrentAuthSession(captured)) {
      config.adapter = rejectStaleSessionRequest;
      return config;
    }
    if (config.skipAuthExpiry) {
      // A credential request (login, register) belongs to no session: it
      // carries no session's token, and a session ending while it is in
      // flight does not cancel it (the login operation fence decides
      // whether its result may commit).
      config.authSession = undefined;
      return config;
    }
    config.signal = abortWithSession(config.signal, currentSessionSignal());
    const session = captured ?? getAuthSession();
    const bearer = session.token ? `Bearer ${session.token}` : null;
    const explicit = config.headers.get('Authorization');
    if (explicit) {
      // Never replace an Authorization the caller set. Only a header that is
      // this session's own token lets a 401 end the session.
      config.authSession = explicit === bearer ? session : undefined;
    } else {
      config.authSession = session;
      if (bearer) config.headers.set('Authorization', bearer);
    }
    return config;
  },
  undefined,
  { synchronous: true },
);

// A 401 ends the session only when it answers a request sent with the
// current session's token, and never for the credential endpoints.
api.interceptors.response.use(
  (response) => response,
  (error) => {
    if (error?.response?.status === 401 && !error.config?.skipAuthExpiry) {
      expireAuthSession(error.config?.authSession);
    }
    return Promise.reject(error);
  },
);

const CREDENTIAL_REQUEST = { skipAuthExpiry: true } as const;

// Auth API
export const authAPI = {
  login: async (credentials: LoginRequest): Promise<LoginResponse> => {
    const response = await api.post<LoginResponse>('/auth/login', credentials, CREDENTIAL_REQUEST);
    return response.data;
  },

  register: async (credentials: RegisterRequest): Promise<RegisterResponse> => {
    const response = await api.post<RegisterResponse>('/auth/register', credentials, CREDENTIAL_REQUEST);
    return response.data;
  },
};

/** The reset route's code for an account that signs in through its cloud link (#521). */
export const LINKED_PASSWORD_RESET_UNSUPPORTED = 'linked_account_password_reset_unsupported';

/** A local password reset the gateway refused because the account uses linked sign-in. */
export class LinkedPasswordResetError extends Error {
  readonly code = LINKED_PASSWORD_RESET_UNSUPPORTED;

  constructor(message: string) {
    super(message);
    this.name = 'LinkedPasswordResetError';
  }
}

export function isLinkedPasswordResetError(error: unknown): error is LinkedPasswordResetError {
  return error instanceof LinkedPasswordResetError;
}

// An older gateway sends no auth_mode. Anything other than local or server
// reads as unknown, so the page never offers a reset it cannot vouch for.
export function normaliseAdminAuthMode(value: unknown): AdminAuthMode {
  return value === 'local' || value === 'server' ? value : 'unknown';
}

function toAdminUser(row: unknown): AdminUser {
  const raw = (row && typeof row === 'object' ? row : {}) as Partial<AdminUser> & { auth_mode?: unknown };
  return { ...(raw as AdminUser), auth_mode: normaliseAdminAuthMode(raw.auth_mode) };
}

export const listUsers = () =>
  api.get<{ users?: unknown }>('/api/users').then((response) => {
    const users = response.data?.users;
    if (!Array.isArray(users)) throw new Error('The gateway returned an unreadable user list.');
    return users.map(toAdminUser);
  });

export const createUser = (body: { username: string; password: string; role: AdminUser['role'] }) =>
  api.post<unknown>('/api/users', body).then((response) => toAdminUser(response.data));

// Only HTTP 409 with the exact code is the linked refusal; every other
// failure, including a 401 the session interceptor already handled, passes
// through unchanged.
export const resetPassword = (uuid: string, password: string): Promise<void> =>
  api.post(`/api/users/${encodeURIComponent(uuid)}/password-reset`, { password }).then(
    () => undefined,
    (error: unknown) => {
      if (axios.isAxiosError<{ code?: unknown }>(error) && error.response?.status === 409
          && error.response.data?.code === LINKED_PASSWORD_RESET_UNSUPPORTED) {
        throw new LinkedPasswordResetError(getApiErrorMessage(error, 'This account uses linked sign-in.'));
      }
      throw error;
    },
  );

export const setUserRole = (uuid: string, role: AdminUser['role']) =>
  api.put(`/api/users/${encodeURIComponent(uuid)}/role`, { role });

export const setUserDisabled = (uuid: string, disabled: boolean) =>
  api.put(`/api/users/${encodeURIComponent(uuid)}/disabled`, { disabled });

export interface GrantAssignment {
  assignment_uuid: string;
  user_uuid: string;
  zone_uuid?: string;
  plot_uuid?: string;
}

export const grantZone = (user_uuid: string, zone_uuid: string) =>
  api.post<GrantAssignment>('/api/grants/zone', { user_uuid, zone_uuid })
    .then((response) => response.data);

export const grantPlot = (user_uuid: string, plot_uuid: string) =>
  api.post<GrantAssignment>('/api/grants/plot', { user_uuid, plot_uuid })
    .then((response) => response.data);

export const revokeGrant = (kind: 'zone' | 'plot', assignmentUuid: string) =>
  api.delete(`/api/grants/${kind}/${encodeURIComponent(assignmentUuid)}`);

type RawIrrigationSchedule = Partial<IrrigationSchedule> & {
  irrigationZoneId?: number | null;
};

function normaliseSchedule(sched: RawIrrigationSchedule): IrrigationSchedule {
  return {
    ...sched,
    irrigation_zone_id: Number(sched?.irrigation_zone_id ?? sched?.irrigationZoneId ?? 0),
    trigger_metric: sched?.trigger_metric ?? sched?.triggerMetric ?? 'SWT_WM1',
    triggerMetric: sched?.triggerMetric ?? sched?.trigger_metric ?? 'SWT_WM1',
    threshold_kpa: Number(sched?.threshold_kpa ?? sched?.thresholdKpa ?? 0),
    thresholdKpa: Number(sched?.thresholdKpa ?? sched?.threshold_kpa ?? 0),
    enabled: sched.enabled ?? false,
    duration_minutes: sched?.duration_minutes ?? sched?.durationMinutes ?? undefined,
    durationMinutes: sched?.durationMinutes ?? sched?.duration_minutes ?? undefined,
    last_triggered_at: sched?.last_triggered_at ?? sched?.lastTriggeredAt ?? null,
    lastTriggeredAt: sched?.lastTriggeredAt ?? sched?.last_triggered_at ?? null,
    response_mode: sched?.response_mode ?? sched?.responseMode ?? 'proportional',
    responseMode: sched?.responseMode ?? sched?.response_mode ?? 'proportional',
  };
}

function normaliseSentekLayout(value: unknown): SentekChannelLayout | null {
  if (!value || typeof value !== 'object' || Array.isArray(value)) return null;
  const layout = value as Record<string, unknown>;
  if (layout.version !== 1 || typeof layout.address !== 'string' || !/^[0-9A-Za-z]$/.test(layout.address)
    || !Array.isArray(layout.sensors) || layout.sensors.length < 1 || layout.sensors.length > 10) return null;
  const sensors: SentekChannelSensor[] = [];
  const channels = new Set<number>();
  const positions = new Set<number>();
  const depths = new Set<number>();
  for (const valueSensor of layout.sensors) {
    if (!valueSensor || typeof valueSensor !== 'object' || Array.isArray(valueSensor)) return null;
    const sensor = valueSensor as Record<string, unknown>;
    if (!Number.isInteger(sensor.channel) || Number(sensor.channel) < 1 || Number(sensor.channel) > 10
      || !Number.isInteger(sensor.response_position) || Number(sensor.response_position) < 1 || Number(sensor.response_position) > 10
      || !Number.isInteger(sensor.depth_cm) || Number(sensor.depth_cm) < 1 || Number(sensor.depth_cm) > 1000
      || (sensor.type !== 'ENVIROSCAN' && sensor.type !== 'TRISCAN')) return null;
    const channel = Number(sensor.channel);
    const responsePosition = Number(sensor.response_position);
    const depthCm = Number(sensor.depth_cm);
    if (channels.has(channel) || positions.has(responsePosition) || depths.has(depthCm)) return null;
    channels.add(channel);
    positions.add(responsePosition);
    depths.add(depthCm);
    sensors.push({
      channel,
      response_position: responsePosition,
      depth_cm: depthCm,
      type: sensor.type,
    });
  }
  if (sensors.some((_, index) => !positions.has(index + 1))) return null;
  return { version: 1, address: layout.address, sensors };
}

function exactKeys(value: Record<string, unknown>, keys: readonly string[]): boolean {
  const actual = Object.keys(value).sort();
  const expected = [...keys].sort();
  return actual.length === expected.length && actual.every((key, index) => key === expected[index]);
}

function parseSdi12Layout(value: unknown): unknown {
  if (typeof value !== 'string') return value;
  try {
    return JSON.parse(value);
  } catch {
    return null;
  }
}

function normaliseTensiomarkLayout(value: unknown): TensiomarkChannelLayout | null {
  if (!value || typeof value !== 'object' || Array.isArray(value)) return null;
  const layout = value as Record<string, unknown>;
  if (!exactKeys(layout, ['version', 'kind', 'source_unit', 'field_order', 'qualification', 'sensors'])
    || layout.version !== 1 || layout.kind !== 'tensiomark' || layout.source_unit !== 'pF'
    || layout.field_order !== 'temperature_pf' || layout.qualification !== 'bench_observed'
    || !Array.isArray(layout.sensors) || layout.sensors.length < 1 || layout.sensors.length > 2) return null;

  const addresses = new Set<string>();
  const identities = new Set<string>();
  const channels = new Set<number>();
  const sensors: TensiomarkChannelSensor[] = [];
  for (const valueSensor of layout.sensors) {
    if (!valueSensor || typeof valueSensor !== 'object' || Array.isArray(valueSensor)) return null;
    const sensor = valueSensor as Record<string, unknown>;
    const depthCm = sensor.depth_cm;
    if (!exactKeys(sensor, ['address', 'channel', 'identity', 'depth_cm', 'calibration_range'])
      || typeof sensor.address !== 'string' || !/^[0-9A-Za-z]$/.test(sensor.address)
      || (sensor.channel !== 1 && sensor.channel !== 2)
      || typeof sensor.identity !== 'string'
      || !new RegExp(`^${sensor.address}11TENSIOMARK_2Vh_10A\\d{5}$`).test(sensor.identity)
      || (depthCm !== null && (typeof depthCm !== 'number' || !Number.isInteger(depthCm) || depthCm < 1 || depthCm > 1000))
      || sensor.calibration_range !== 'unverified') return null;
    if (addresses.has(sensor.address) || identities.has(sensor.identity) || channels.has(sensor.channel)) return null;
    addresses.add(sensor.address);
    identities.add(sensor.identity);
    channels.add(sensor.channel);
    sensors.push({
      address: sensor.address,
      channel: sensor.channel,
      identity: sensor.identity,
      depth_cm: depthCm,
      calibration_range: sensor.calibration_range,
    });
  }
  return {
    version: 1,
    kind: 'tensiomark',
    source_unit: 'pF',
    field_order: 'temperature_pf',
    qualification: 'bench_observed',
    sensors: sensors.sort((left, right) => left.channel - right.channel),
  };
}

const SDI12_DEPLOYMENT_STATUSES = new Set<Sdi12RecipeDeploymentStatus>([
  'not_applied', 'queueing', 'queued', 'observed_once', 'observed_compatible', 'degraded',
]);

function nullableString(value: unknown): string | null {
  return typeof value === 'string' && value.trim() ? value : null;
}

function normaliseSdi12RecipeDeployment(value: unknown): Sdi12RecipeDeployment | null {
  if (!value || typeof value !== 'object' || Array.isArray(value)) return null;
  const row = value as Record<string, unknown>;
  const status = row.status;
  const desiredVersion = Number(row.desired_version);
  const frameCount = row.frame_count == null ? null : Number(row.frame_count);
  if (typeof status !== 'string' || !SDI12_DEPLOYMENT_STATUSES.has(status as Sdi12RecipeDeploymentStatus)
    || !Number.isInteger(desiredVersion) || desiredVersion < 0
    || (frameCount != null && (!Number.isInteger(frameCount) || frameCount < 0))
    || typeof row.compatible_available !== 'boolean') return null;
  const errorCode = nullableString(row.last_error_code);
  if (errorCode != null && !/^[a-z0-9_]{1,64}$/.test(errorCode)) return null;
  return {
    desired_version: desiredVersion,
    desired_layout_hash: nullableString(row.desired_layout_hash),
    status: status as Sdi12RecipeDeploymentStatus,
    queued_at: nullableString(row.queued_at),
    queue_drained_at: nullableString(row.queue_drained_at),
    commissioning_deadline_at: nullableString(row.commissioning_deadline_at),
    last_observed_at: nullableString(row.last_observed_at),
    compatible_at: nullableString(row.compatible_at),
    updated_at: nullableString(row.updated_at),
    frame_count: frameCount,
    compatible_available: row.compatible_available,
    last_error_code: errorCode,
  };
}

export function normaliseDevice(device: any): Device {
  const rawDepths = device?.soil_moisture_probe_depths_json;
  const soilMoistureProbeDepths = rawDepths && typeof rawDepths === 'object' && !Array.isArray(rawDepths)
    ? Object.fromEntries(
        Object.entries(rawDepths)
          .map(([key, value]) => [String(key), Number(value)] as [string, number])
          .filter(([, value]) => Number.isFinite(value) && value > 0)
      )
    : undefined;
  const configuredFlag = device?.soil_moisture_probe_depths_configured;
  const soilMoistureProbeDepthsConfigured = configuredFlag === true || configuredFlag === 1
    ? true
    : configuredFlag === false || configuredFlag === 0
      ? false
      : undefined;
  const rawSdi12Layout = device?.sdi12_channel_layout_json
    ?? device?.sdi12ChannelLayoutJson
    ?? device?.sdi12_channel_layout
    ?? device?.sdi12ChannelLayout;
  const parsedSdi12Layout = parseSdi12Layout(rawSdi12Layout);
  const hasLayoutKind = Boolean(parsedSdi12Layout && typeof parsedSdi12Layout === 'object'
    && !Array.isArray(parsedSdi12Layout) && Object.prototype.hasOwnProperty.call(parsedSdi12Layout, 'kind'));
  const sdi12Layout: Sdi12ChannelLayout | null = hasLayoutKind
    ? (parsedSdi12Layout as { kind?: unknown }).kind === 'tensiomark' ? normaliseTensiomarkLayout(parsedSdi12Layout) : null
    : normaliseSentekLayout(parsedSdi12Layout);
  const deployment = normaliseSdi12RecipeDeployment(device?.sdi12_recipe_deployment);
  const discoveredAddress = typeof device?.sdi12_discovered_address === 'string'
    && /^[0-9A-Za-z]$/.test(device.sdi12_discovered_address)
    ? device.sdi12_discovered_address
    : null;
  const rawActiveActuation = device?.activeValveActuation ?? device?.active_valve_actuation ?? null;
  const activeValveActuation = rawActiveActuation && typeof rawActiveActuation === 'object' && !Array.isArray(rawActiveActuation)
    ? {
        ...rawActiveActuation,
        expectationId: rawActiveActuation.expectationId ?? rawActiveActuation.expectation_id ?? null,
        expectation_id: rawActiveActuation.expectation_id ?? rawActiveActuation.expectationId ?? null,
        reconciliationState: rawActiveActuation.reconciliationState ?? rawActiveActuation.reconciliation_state ?? null,
        reconciliation_state: rawActiveActuation.reconciliation_state ?? rawActiveActuation.reconciliationState ?? null,
        commandedAt: rawActiveActuation.commandedAt ?? rawActiveActuation.commanded_at ?? null,
        commanded_at: rawActiveActuation.commanded_at ?? rawActiveActuation.commandedAt ?? null,
        expectedCloseAt: rawActiveActuation.expectedCloseAt ?? rawActiveActuation.expected_close_at ?? null,
        expected_close_at: rawActiveActuation.expected_close_at ?? rawActiveActuation.expectedCloseAt ?? null,
      }
    : null;
  return {
    ...device,
    deveui: String(device?.deveui ?? '').trim().toUpperCase(),
    latest_data: device?.latest_data ?? {},
    last_seen: device?.last_seen ?? null,
    irrigation_zone_id: device?.irrigation_zone_id ?? null,
    zone_ids: Array.isArray(device?.zone_ids) ? device.zone_ids : null,
    zone_names: Array.isArray(device?.zone_names) ? device.zone_names : null,
    sdi12_probe_profile: device?.sdi12_probe_profile ?? null,
    sdi12_probe_status: device?.sdi12_probe_status ?? null,
    sdi12_identity: device?.sdi12_identity ?? null,
    sdi12_value_count: device?.sdi12_value_count ?? null,
    sdi12_channel_layout_json: sdi12Layout,
    sdi12ChannelLayoutJson: sdi12Layout,
    sdi12_channel_layout: sdi12Layout,
    sdi12ChannelLayout: sdi12Layout,
    sdi12_recipe_deployment: deployment,
    sdi12_discovered_address: discoveredAddress,
    sdi12_layout_status: rawSdi12Layout != null && !sdi12Layout ? 'invalid' : (device?.sdi12_layout_status ?? null),
    soilMoistureProbeDepths,
    soilMoistureProbeDepthsConfigured,
    activeValveActuation,
    active_valve_actuation: activeValveActuation,
  };
}

function normaliseDendroModeUsed(value: unknown): DendroModeUsed | string | null {
  const raw = String(value ?? '').trim();
  if (!raw) return null;
  return raw === 'legacy_single_adc' || raw === 'ratio_mod3' ? raw : raw;
}

// Devices API
export const devicesAPI = {
  getAll: async (): Promise<Device[]> => {
    const response = await api.get<Device[]>('/api/devices');
    const rows = Array.isArray(response.data) ? response.data : [];
    return rows.map(normaliseDevice);
  },

  // zone_id is optional and is write-scope-checked by the edge route.
  add: async (device: AddDeviceRequest): Promise<Device> => {
    const response = await api.post<Device>('/api/devices', device);
    return normaliseDevice(response.data);
  },

  getCatalog: async (): Promise<DeviceCatalogItem[]> => {
    const response = await api.get<DeviceCatalogItem[]>('/api/catalog');
    return response.data;
  },

  // The gateway answers a valve command only after the radio transport has decided, which can
  // take longer than other requests; a timeout here does not mean the command was not sent
  // (services/valveCommandHold.ts).
  controlValve: async (deveui: string, action: ValveActionRequest): Promise<void> => {
    const send = () => api.post(`/api/valve/${deveui}`, action, { timeout: VALVE_COMMAND_TIMEOUT_MS });
    // Close is never held: closing twice does no harm.
    if (action.action === 'CLOSE') await send();
    else await sendOpeningValveCommand(deveui, send);
  },

  // Resolves with the cancel outcome and its flush collateral (null when the reply has none). A
  // handed-off or uncertain outcome rejects (409/503); read it with valveCancelResultFromError.
  // expectationId names the run to cancel: with several opens active the gateway refuses an
  // unnamed cancel as ambiguous_actuation (409). Without it the body is { reason } alone.
  cancelIrrigation: async (
    deveui: string,
    { expectationId = null, reason = 'operator_cancel' }: { expectationId?: string | null; reason?: string } = {},
  ): Promise<ValveCancelResult | null> => {
    const body = expectationId ? { reason, expectation_id: expectationId } : { reason };
    const response = await api.post(`/api/valve/${deveui}/cancel`, body);
    return parseValveCancelResult(response?.data);
  },

  // The DELETE answer carries valve_cleanup for a valve (R19 finding 1): whether its weekly plan
  // still has to be cleared on the device.
  remove: async (deveui: string): Promise<DeviceRemoveResult | undefined> => {
    const response = await api.delete(`/api/devices/${deveui}`);
    return response?.data as DeviceRemoveResult | undefined;
  },

  rename: async (deveui: string, name: string): Promise<DeviceRenameResult> => {
    try {
      const response = await api.put<DeviceRenameResult>(`/api/devices/${deveui}/name`, { name });
      return response.data;
    } catch (error) {
      throw toRenameError(error, 'Failed to rename device');
    }
  },
};

export interface InstallationLocationRevision {
  revisionUuid: string; revisionNo: number; latitude: number; longitude: number;
  effectiveFrom: string; coordinateSource: string; accuracyM?: number | null;
  sourceGatewayDeviceEui?: string | null;
}
export interface RadioConfigurationRevision {
  revisionUuid: string; revisionNo: number; txPowerDbm?: number | null;
  antennaGainDbi?: number | null; feederLossDb?: number | null;
  effectiveFrom: string; configurationSource: string;
}
export interface NetworkObservation { id?: number; deveui: string; recorded_at: string; rssi?: number | null; metadata_json?: string | null; [key: string]: unknown; }
export interface NetworkObservationPage { rows: NetworkObservation[]; truncated: boolean; nextOffset: number | null; from: string; to: string; }
const normaliseLocation = (value: unknown): InstallationLocationRevision | null => {
  if (!value || typeof value !== 'object') return null;
  const row = value as InstallationLocationRevision;
  return Number.isFinite(row.latitude) && Number.isFinite(row.longitude) ? row : null;
};
export const networkAPI = {
  location: async (deveui: string): Promise<InstallationLocationRevision | null> => normaliseLocation((await api.get(`/api/devices/${encodeURIComponent(deveui)}/installation-location`)).data),
  radio: async (deveui: string): Promise<RadioConfigurationRevision | null> => (await api.get(`/api/devices/${encodeURIComponent(deveui)}/radio-configuration`)).data,
  // `hours` opens the first page of a window; the reply's from/to then pin every
  // later page of it, so paging cannot slide while the operator reads.
  observations: async (limit = 500, offset = 0, window?: { from?: string; to?: string; hours?: number }): Promise<NetworkObservationPage> => (await api.get<NetworkObservationPage>('/api/network/observations', { params: { limit: Math.min(500, Math.max(1, limit)), offset: Math.max(0, Math.floor(offset)), ...window } })).data,
  saveLocation: async (deveui: string, body: { revision_uuid: string; base_revision_uuid?: string | null; values: Record<string, unknown> }): Promise<InstallationLocationRevision> => (await api.put(`/api/devices/${encodeURIComponent(deveui)}/installation-location`, body)).data,
  saveRadio: async (deveui: string, body: { revision_uuid: string; base_revision_uuid?: string | null; values: Record<string, unknown> }): Promise<RadioConfigurationRevision> => (await api.put(`/api/devices/${encodeURIComponent(deveui)}/radio-configuration`, body)).data,
};

export interface Sdi12ConfigRequest {
  probe_profile: string;
  depths?: Record<string, number>;
  value_count?: number | null;
  address?: string;
  sensors?: SentekChannelSensor[];
  tensiomark_layout?: TensiomarkChannelLayout;
}

export const fetchSdi12Profiles = async (): Promise<{ profiles: Sdi12Profile[] }> => {
  const response = await api.get<{ profiles: Sdi12Profile[] }>('/api/sdi12/probe-profiles');
  return response.data;
};

export const putSdi12Config = async (deveui: string, body: Sdi12ConfigRequest): Promise<void> => {
  await api.put(`/api/devices/${encodeURIComponent(deveui)}/sdi12/config`, body);
};

export const postSdi12Identify = async (deveui: string): Promise<void> => {
  await api.post(`/api/devices/${encodeURIComponent(deveui)}/sdi12/identify`);
};

export const postSdi12RecipeApply = async (deveui: string): Promise<Sdi12RecipeDeployment | null> => {
  const response = await api.post(`/api/devices/${encodeURIComponent(deveui)}/sdi12/recipe/apply`);
  return normaliseSdi12RecipeDeployment(response.data);
};

export const postSdi12RecipeRollback = async (deveui: string): Promise<Sdi12RecipeDeployment | null> => {
  const response = await api.post(`/api/devices/${encodeURIComponent(deveui)}/sdi12/recipe/rollback`);
  return normaliseSdi12RecipeDeployment(response.data);
};

type RawIrrigationZone = Omit<Partial<IrrigationZone>, 'schedule'> & {
  id: number;
  name: string;
  device_count: number;
  created_at: string;
  updated_at: string;
  schedule: RawIrrigationSchedule | null;
  variety_compat?: string | null;
  weather_source_default?: 'open_meteo' | 'meteoswiss' | null;
};

function normaliseZone(z: RawIrrigationZone): IrrigationZone {
  const sched = z.schedule;
  const canonicalZoneUuid = z.zone_uuid ?? z.zoneUuid ?? null;
  return {
    ...z,
    deviceCount:       z.deviceCount       ?? z.device_count ?? 0,
    createdAt:         z.createdAt         ?? z.created_at,
    updatedAt:         z.updatedAt         ?? z.updated_at,
    zone_uuid:         canonicalZoneUuid,
    zoneUuid:          canonicalZoneUuid,
    // Camelise new metadata fields from Pi snake_case API
    cropType:          z.cropType          ?? z.crop_type          ?? null,
    variety:           z.variety                                   ?? null,
    soilType:          z.soilType          ?? z.soil_type          ?? null,
    irrigationMethod:  z.irrigationMethod  ?? z.irrigation_method  ?? null,
    areaM2:            z.areaM2            ?? z.area_m2            ?? null,
    irrigationEfficiencyPct: z.irrigationEfficiencyPct ?? z.irrigation_efficiency_pct ?? null,
    measuredFlowRateLpm: z.measuredFlowRateLpm ?? z.measured_flow_rate_lpm ?? null,
    measurementMethod: z.measurementMethod ?? z.measurement_method ?? null,
    irrigationCalibrationUpdatedAt: z.irrigationCalibrationUpdatedAt ?? z.irrigation_calibration_updated_at ?? null,
    schedulingMode:    z.schedulingMode    ?? z.scheduling_mode    ?? 'local',
    notes:             z.notes                                     ?? null,
    timezone:          z.timezone                                  ?? null,
    phenologicalStage: z.phenologicalStage ?? z.phenological_stage ?? null,
    calibrationKey:    z.calibrationKey    ?? z.calibration_key    ?? null,
    stageStartedOn:    z.stageStartedOn    ?? z.stage_started_on   ?? null,
    weatherSource:     z.weatherSource     ?? z.weather_source     ?? 'auto',
    weatherSourceDefault: z.weatherSourceDefault ?? z.weather_source_default ?? 'open_meteo',
    predictionCardEnabled: z.predictionCardEnabled ?? z.prediction_card_enabled ?? false,
    gatewayDeviceEui:  z.gatewayDeviceEui  ?? z.gateway_device_eui ?? null,
    varietyCompat:     z.varietyCompat      ?? z.variety_compat       ?? z.variety ?? null,
    schedule: sched ? normaliseSchedule(sched) : null,
  } as IrrigationZone;
}

function normaliseSdVpdStatus(raw: unknown): SdVpdStatus {
  return raw === 'coupled' || raw === 'decoupled' || raw === 'insufficient_data'
    ? raw
    : 'insufficient_data';
}

function parseRecommendationDiagnostics(raw: string | null): ZoneRecommendationDiagnostics | null {
  if (!raw) return null;
  try {
    const parsed = JSON.parse(raw);
    const overrideSummary = parsed?.vpd_override_summary ?? {};
    const sdVpdSummary = parsed?.sd_vpd_summary ?? {};
    return {
      vpdOverrideSummary: {
        downgradedTreeCount: Number(overrideSummary.downgraded_tree_count ?? 0),
        upgradedTreeCount: Number(overrideSummary.upgraded_tree_count ?? 0),
      },
      sdVpdSummary: {
        baselineR2: sdVpdSummary.baseline_r2 ?? null,
        rolling14dR2: sdVpdSummary.rolling_14d_r2 ?? null,
        status: normaliseSdVpdStatus(sdVpdSummary.status),
        comparableTreeCount: Number(sdVpdSummary.comparable_tree_count ?? 0),
        decoupledTreeCount: Number(sdVpdSummary.decoupled_tree_count ?? 0),
      },
    };
  } catch {
    return null;
  }
}

// Irrigation Zones API
export const irrigationZonesAPI = {
  getAll: async (): Promise<IrrigationZone[]> => {
    const response = await api.get<RawIrrigationZone[]>('/api/irrigation-zones');
    const rows = Array.isArray(response.data) ? response.data : [];
    return rows.map(normaliseZone);
  },

  create: async (zone: CreateZoneRequest): Promise<IrrigationZone> => {
    const response = await api.post<IrrigationZone>('/api/irrigation-zones', zone);
    return normaliseZone(response.data);
  },

  delete: async (zoneId: number): Promise<void> => {
    await api.delete(`/api/irrigation-zones/${zoneId}`);
  },

  rename: async (zoneId: number, name: string): Promise<ZoneRenameResult> => {
    try {
      const response = await api.put<ZoneRenameResult>(`/api/irrigation-zones/${zoneId}/name`, { name });
      return response.data;
    } catch (error) {
      throw toRenameError(error, 'Failed to rename zone');
    }
  },

  assignDevice: async (zoneId: number, deveui: string): Promise<void> => {
    await api.put(`/api/irrigation-zones/${zoneId}/devices/${deveui}`);
  },

  removeDevice: async (zoneId: number, deveui: string): Promise<void> => {
    await api.delete(`/api/irrigation-zones/${zoneId}/devices/${deveui}`);
  },

  // Save/update schedule for a zone
  updateSchedule: async (
    zoneId: number,
    body: UpdateIrrigationScheduleRequest
  ): Promise<IrrigationSchedule> => {
    const response = await api.put<IrrigationSchedule>(
      `/api/irrigation-zones/${zoneId}/schedule`,
      body
    );
    return normaliseSchedule(response.data);
  },

  // Update zone configuration metadata
  updateConfig: async (zoneId: number, payload: {
    cropType?: string | null;
    variety?: string | null;
    soilType?: string | null;
    irrigationMethod?: string | null;
    areaM2?: number | null;
    irrigationEfficiencyPct?: number | null;
    schedulingMode?: 'local' | 'server_preferred' | null;
    notes?: string | null;
    timezone?: string | null;
    phenologicalStage?: string | null;
    calibrationKey?: string | null;
    predictionCardEnabled?: boolean;
    weatherSource?: string;
    stageStartedOn?: string | null;
  }): Promise<IrrigationZone> => {
    const response = await api.put<IrrigationZone>(
      `/api/irrigation-zones/${zoneId}/config`,
      payload
    );
    return normaliseZone(response.data);
  },

  updateCalibration: async (zoneId: number, payload: {
    measuredFlowRateLpm: number;
    measurementMethod: string | null;
  }): Promise<void> => {
    await api.post(`/api/irrigation-zones/${zoneId}/calibration`, payload);
  },

  setZoneLocation: async (zoneId: number, payload: {
    latitude: number;
    longitude: number;
  }): Promise<void> => {
    await api.put(`/api/irrigation-zones/${zoneId}/location`, payload);
  },

  disableAllSchedules: async (): Promise<{ disabledSchedules: number }> => {
    const response = await api.post<{ disabledSchedules?: number }>('/api/irrigation-zones/schedules/disable-all');
    return { disabledSchedules: Number(response.data?.disabledSchedules ?? 0) };
  },
};

/** Conditional irrigation policy boundary. Components receive one normalized view
 * whether the gateway answers with its local flat runtime shape or the cloud's
 * `{ runtime, pending }` projection. */
export const irrigationPolicyAPI = {
  get: async (zoneRef: number | string): Promise<IrrigationPolicyView> => {
    const response = await api.get<unknown>(`/api/irrigation-zones/${encodeURIComponent(String(zoneRef))}/irrigation-policy`);
    return { ...normalisePolicyView(response.data), httpStatus: response.status };
  },

  save: async (zoneRef: number | string, draft: PolicyEditDraft): Promise<IrrigationPolicyView> => {
    const response = await api.put<unknown>(
      `/api/irrigation-zones/${encodeURIComponent(String(zoneRef))}/irrigation-policy`,
      toPolicyPayload(draft),
    );
    return { ...normalisePolicyView(response.data), httpStatus: response.status };
  },

  pause: async (zoneRef: number | string, body: Record<string, unknown> = {}): Promise<IrrigationPolicyPauseAction> => {
    const response = await api.post<unknown>(
      `/api/irrigation-zones/${encodeURIComponent(String(zoneRef))}/irrigation-policy/pause`,
      body,
    );
    const value = response.data && typeof response.data === 'object' && !Array.isArray(response.data)
      ? response.data as Record<string, unknown>
      : {};
    const list = (input: unknown): Array<Record<string, unknown>> => Array.isArray(input)
      ? input.filter(item => item && typeof item === 'object' && !Array.isArray(item)) as Array<Record<string, unknown>>
      : [];
    return {
      status: Number(value.status ?? response.status),
      policy: value.policy && typeof value.policy === 'object' && !Array.isArray(value.policy) ? value.policy as Record<string, unknown> : null,
      cancellations: list(value.cancellations),
      activeExpectations: list(value.active_expectations ?? value.activeExpectations),
      httpStatus: response.status,
    };
  },

  retryValve: async (zoneRef: number | string, deviceEui: string, body: Record<string, unknown> = {}): Promise<IrrigationPolicyRetryAction> => {
    const response = await api.post<unknown>(
      `/api/irrigation-zones/${encodeURIComponent(String(zoneRef))}/irrigation-policy/retry-valve`,
      { ...body, device_eui: deviceEui.trim().toUpperCase() },
    );
    const value = response.data && typeof response.data === 'object' && !Array.isArray(response.data)
      ? response.data as Record<string, unknown>
      : {};
    return {
      status: Number(value.status ?? response.status),
      deviceEui: String(value.device_eui ?? deviceEui).trim().toUpperCase(),
      result: value,
      httpStatus: response.status,
    };
  },

  decisions: async (zoneRef: number | string, params: { before?: string; cursor?: string; limit?: number } = {}) => {
    const before = params.before ?? params.cursor;
    const response = await api.get<unknown>(
      `/api/irrigation-zones/${encodeURIComponent(String(zoneRef))}/irrigation-policy/decisions`,
      { params: { before, limit: params.limit } },
    );
    const value = response.data as Record<string, unknown>;
    return {
      decisions: Array.isArray(value?.decisions) ? value.decisions : [],
      nextCursor: typeof value?.next_cursor === 'string' ? value.next_cursor : null,
      limit: Number(value?.limit ?? params.limit ?? 25),
    };
  },
};

// A zone's rain gauge: which of the gauges reporting for the zone measures its
// rain. PUT { deveui } chooses one of the candidates; null clears the choice.
// The gateway re-projects the zone's last 30 days on a change.
export const zoneRainSourceAPI = {
  get: async (zoneId: number): Promise<ZoneRainSource> => {
    const response = await api.get<unknown>(`/api/irrigation-zones/${zoneId}/rain-source`);
    return normaliseZoneRainSource(response.data);
  },

  set: async (zoneId: number, deveui: string | null): Promise<ZoneRainSource> => {
    const response = await api.put<unknown>(`/api/irrigation-zones/${zoneId}/rain-source`, { deveui });
    return normaliseZoneRainSource(response.data);
  },
};

export interface DendroHistoryPoint {
  t: string;           // ISO timestamp
  position_raw_mm?: number | null;
  position_mm: number | null;
  delta_mm: number | null;
  stem_change_um: number | null;
  adc_v: number | null;
  adc_ch0v?: number | null;
  adc_ch1v?: number | null;
  dendro_ratio?: number | null;
  dendro_mode_used?: DendroModeUsed | string | null;
  saturated?: number | null;
  saturation_side?: string | null;
  valid: number;       // 1 = valid
}

function toNullableNumber(value: unknown): number | null {
  if (value === null || value === undefined || value === '') return null;
  const parsed = Number(value);
  return Number.isFinite(parsed) ? parsed : null;
}

function asBoolean(value: unknown): boolean {
  return value === true || value === 1 || value === '1' || value === 'true';
}

export function normaliseSystemFeatureFlags(row: any): SystemFeatureFlags {
  const source = row?.features ?? row ?? {};
  return {
    historyUxEnabled: asBoolean(source?.historyUxEnabled ?? source?.history_ux_enabled),
    historyComparisonEnabled: asBoolean(source?.historyComparisonEnabled ?? source?.history_comparison_enabled),
    historyWorkspacesEnabled: asBoolean(source?.historyWorkspacesEnabled ?? source?.history_workspaces_enabled),
    historyAdvancedOverlaysEnabled: asBoolean(
      source?.historyAdvancedOverlaysEnabled ?? source?.history_advanced_overlays_enabled,
    ),
    historyCloudAiEnabled: asBoolean(source?.historyCloudAiEnabled ?? source?.history_cloud_ai_enabled),
  };
}

function toCoverageConfidence(value: unknown): CoverageConfidence {
  return value === 'configured' || value === 'derived' || value === 'unknown'
    ? value
    : 'unknown';
}

function normaliseHistoryCardAvailability(row: any): HistoryCardAvailability {
  return {
    available: row?.available !== false,
    reasons: Array.isArray(row?.reasons) ? row.reasons.map(String) : [],
  };
}

function normaliseHistoryCardOrdering(row: any): HistoryCardOrdering {
  return {
    pinned: asBoolean(row?.pinned),
    score: Number(row?.score ?? 0),
    recentRank: row?.recentRank ?? row?.recent_rank ?? null,
    manualOrder: row?.manualOrder ?? row?.manual_order ?? null,
    criticalAlert: row?.criticalAlert ?? row?.critical_alert ?? undefined,
  };
}

function normaliseHistoryCardMetadata(row: any): HistoryCardMetadata {
  return {
    ...row,
    lastSeenAt: row?.lastSeenAt ?? row?.last_seen_at ?? null,
    coveragePct: row?.coveragePct ?? row?.coverage_pct ?? null,
    coverageConfidence: toCoverageConfidence(row?.coverageConfidence ?? row?.coverage_confidence),
    syncState: row?.syncState ?? row?.sync_state,
    calibrationStatus: row?.calibrationStatus ?? row?.calibration_status ?? null,
  };
}

export function normaliseHistoryCardSummary(row: any): HistoryCardSummary {
  const cardType = String(row?.cardType ?? row?.card_type ?? 'soil') as HistoryCardType;
  const rawSourceDevices = Array.isArray(row?.sourceDevices ?? row?.source_devices)
    ? (row.sourceDevices ?? row.source_devices)
    : [];
  const rawSourceLabels = Array.isArray(row?.sourceLabels ?? row?.source_labels)
    ? (row.sourceLabels ?? row.source_labels)
    : [];
  const sourceDeviceCountRaw = row?.sourceDeviceCount ?? row?.source_device_count;
  const sourceDeviceCount = typeof sourceDeviceCountRaw === 'number'
    ? sourceDeviceCountRaw
    : Number.parseInt(String(sourceDeviceCountRaw ?? ''), 10);
  return {
    cardId: String(row?.cardId ?? row?.card_id ?? ''),
    cardType,
    scope: String(row?.scope ?? 'zone') as HistoryCardScope,
    title: String(row?.title ?? cardType),
    subtitle: String(row?.subtitle ?? ''),
    defaultView: String(row?.defaultView ?? row?.default_view ?? 'line-chart') as HistoryViewMode,
    views: Array.isArray(row?.views) ? row.views.map(String) as HistoryViewMode[] : [],
    supportedRanges: Array.isArray(row?.supportedRanges ?? row?.supported_ranges)
      ? (row.supportedRanges ?? row.supported_ranges).map(String) as HistoryRangeLabel[]
      : [],
    defaultRange: String(row?.defaultRange ?? row?.default_range ?? '24h') as HistoryRangeLabel,
    sourceDeviceCount: Number.isFinite(sourceDeviceCount) ? sourceDeviceCount : undefined,
    sourceLabel: row?.sourceLabel ?? row?.source_label ?? null,
    sourceLabels: rawSourceLabels.map(String).filter((label: string) => label.trim().length > 0),
    sourceDevices: rawSourceDevices.map((device: any) => {
      const rawChameleonEnabled = device?.chameleonEnabled ?? device?.chameleon_enabled;
      return {
        name: typeof device?.name === 'string' && device.name.trim() ? device.name.trim() : null,
        typeId: typeof (device?.typeId ?? device?.type_id) === 'string'
          ? String(device.typeId ?? device.type_id).trim() || null
          : null,
        role: typeof device?.role === 'string' && device.role.trim() ? device.role.trim() : null,
        sourceKey: typeof (device?.sourceKey ?? device?.source_key) === 'string'
          ? String(device.sourceKey ?? device.source_key).trim() || null
          : null,
        chameleonEnabled: rawChameleonEnabled === undefined || rawChameleonEnabled === null
          ? undefined
          : asBoolean(rawChameleonEnabled),
      };
    }),
    metadata: normaliseHistoryCardMetadata(row?.metadata ?? {}),
    availability: normaliseHistoryCardAvailability(row?.availability ?? {}),
    ordering: normaliseHistoryCardOrdering(row?.ordering ?? {}),
  };
}

function normaliseHistoryCardSummaryResponse(row: any): HistoryCardSummaryResponse {
  const rawCards = Array.isArray(row?.cards) ? row.cards : [];
  return {
    zoneId: row?.zoneId ?? row?.zone_id,
    zoneUuid: row?.zoneUuid ?? row?.zone_uuid,
    gatewayEui: row?.gatewayEui ?? row?.gateway_eui,
    generatedAt: String(row?.generatedAt ?? row?.generated_at ?? ''),
    cards: rawCards.map(normaliseHistoryCardSummary),
  };
}

function normaliseHistoryRangeSelection(row: any): HistoryRangeSelection {
  return {
    label: String(row?.label ?? 'custom') as HistoryRangeLabel,
    from: row?.from ?? null,
    to: row?.to ?? null,
    timezone: String(row?.timezone ?? 'UTC'),
  };
}

export function normaliseHistoryCardDataResponse(row: any): HistoryCardDataResponse {
  const aggregation = row?.aggregation ?? {};
  const limits = row?.limits ?? {};
  const freshness = row?.freshness ?? {};
  const rawAvailability = row?.availability ?? {};
  const availabilityReasons = Array.isArray(rawAvailability?.reasons)
    ? rawAvailability.reasons.filter((reason: unknown): reason is string => typeof reason === 'string' && reason.length > 0)
    : [];
  const rawSeries = Array.isArray(row?.series) ? row.series : [];
  const recoveryReason = availabilityReasons.find((reason: string) => /(?:limit|budget|select_fewer|shorter|coarser)/i.test(reason)) ?? null;
  const derivedSources = historySourceChoicesFromSeries(rawSeries);
  const explicitSources = Array.isArray(limits?.availableSources ?? limits?.available_sources)
    ? (limits.availableSources ?? limits.available_sources).map((source: any) => ({
        sourceKey: String(source?.sourceKey ?? source?.source_key ?? ''),
        label: String(source?.label ?? source?.name ?? source?.sourceLabel ?? 'Source'),
        deviceSourceId: source?.deviceSourceId ?? source?.device_source_id ?? null,
      })).filter((source: { sourceKey: string }) => source.sourceKey.length > 0)
    : [];
  const normalizedExplicitSources = explicitSources.length > 0 ? historySourceChoicesFromSeries(explicitSources) : [];

  return {
    availability: {
      available: rawAvailability?.available !== false,
      reasons: availabilityReasons,
    },
    cardId: String(row?.cardId ?? row?.card_id ?? ''),
    cardType: String(row?.cardType ?? row?.card_type ?? 'soil') as HistoryCardType,
    view: String(row?.view ?? 'line-chart') as HistoryViewMode,
    range: normaliseHistoryRangeSelection(row?.range ?? {}),
    aggregation: {
      level: String(aggregation?.level ?? 'auto') as HistoryAggregationLevel,
      bucketSizeSeconds: aggregation?.bucketSizeSeconds ?? aggregation?.bucket_size_seconds ?? null,
      coveragePct: aggregation?.coveragePct ?? aggregation?.coverage_pct ?? null,
      coverageConfidence: toCoverageConfidence(aggregation?.coverageConfidence ?? aggregation?.coverage_confidence),
      pointCount: Number(aggregation?.pointCount ?? aggregation?.point_count ?? 0),
      dominantStatusMethod: aggregation?.dominantStatusMethod ?? aggregation?.dominant_status_method ?? null,
    },
    limits: {
      maxPointsPerSeries: Number(limits?.maxPointsPerSeries ?? limits?.max_points_per_series ?? 0),
      maxPointsTotal: Number.isFinite(Number(limits?.maxPointsTotal ?? limits?.max_points_total))
        ? Number(limits?.maxPointsTotal ?? limits?.max_points_total)
        : null,
      maxEvents: Number(limits?.maxEvents ?? limits?.max_events ?? 0),
      maxInterpretations: Number(limits?.maxInterpretations ?? limits?.max_interpretations ?? 0),
      truncated: asBoolean(limits?.truncated),
      reason: limits?.reason ?? recoveryReason,
      availableSources: normalizedExplicitSources.length > 0 ? normalizedExplicitSources : (derivedSources.length > 0 ? derivedSources : undefined),
    },
    seriesIdentityVersion: Number(row?.seriesIdentityVersion ?? row?.series_identity_version ?? 0),
    series: rawSeries.map((series: any) => ({
      ...series,
      id: String(series?.id ?? ''),
      deviceSourceId: series?.deviceSourceId ?? series?.device_source_id ?? null,
      sourceKey: series?.sourceKey ?? series?.source_key ?? null,
      channelKey: String(series?.channelKey ?? series?.channel_key ?? ''),
      sourceLabel: series?.sourceLabel ?? series?.source_label ?? null,
      label: String(series?.label ?? ''),
      unit: series?.unit ?? null,
      depthCm: series?.depthCm ?? series?.depth_cm ?? null,
      metadataBasis: series?.metadataBasis ?? series?.metadata_basis,
      points: Array.isArray(series?.points) ? series.points.map((point: any) => ({
        ...point,
        t: String(point?.t ?? ''),
        statisticAvailability: point?.statisticAvailability ?? point?.statistic_availability,
        coverageAvailability: point?.coverageAvailability ?? point?.coverage_availability ?? null,
        value: Object.prototype.hasOwnProperty.call(point ?? {}, 'value')
          ? (typeof point.value === 'number' && Number.isFinite(point.value) ? point.value : null)
          : null,
      })) : [],
    })),
    profiles: Array.isArray(row?.profiles) ? row.profiles : [],
    events: Array.isArray(row?.events) ? row.events : [],
    calendar: row?.calendar ?? null,
    interpretations: Array.isArray(row?.interpretations) ? row.interpretations : [],
    freshness: {
      dataAsOf: freshness?.dataAsOf ?? freshness?.data_as_of ?? null,
      syncState: freshness?.syncState ?? freshness?.sync_state ?? 'unknown',
    },
    advancedFields: row?.advancedFields ?? row?.advanced_fields ?? {},
  };
}

function normaliseHistoryAdvancedResponse(row: any): HistoryAdvancedResponse {
  const aggregation = row?.aggregation ?? {};
  const freshness = row?.freshness ?? {};
  return {
    generatedAt: String(row?.generatedAt ?? row?.generated_at ?? ''),
    cardId: String(row?.cardId ?? row?.card_id ?? ''),
    cardType: String(row?.cardType ?? row?.card_type ?? 'soil') as HistoryCardType,
    range: normaliseHistoryRangeSelection(row?.range ?? {}),
    aggregation: {
      level: String(aggregation?.level ?? 'auto') as HistoryAggregationLevel,
      bucketSizeSeconds: aggregation?.bucketSizeSeconds ?? aggregation?.bucket_size_seconds ?? null,
      coveragePct: aggregation?.coveragePct ?? aggregation?.coverage_pct ?? null,
      coverageConfidence: toCoverageConfidence(aggregation?.coverageConfidence ?? aggregation?.coverage_confidence),
      pointCount: Number(aggregation?.pointCount ?? aggregation?.point_count ?? 0),
      dominantStatusMethod: aggregation?.dominantStatusMethod ?? aggregation?.dominant_status_method ?? null,
    },
    freshness: {
      dataAsOf: freshness?.dataAsOf ?? freshness?.data_as_of ?? null,
      syncState: freshness?.syncState ?? freshness?.sync_state ?? 'unknown',
    },
    placeholder: row?.placeholder && typeof row.placeholder === 'object' ? row.placeholder : {},
    advancedFields: row?.advancedFields ?? row?.advanced_fields ?? {},
  };
}

function normaliseHistoryCardPreference(row: any): HistoryCardPreference {
  return {
    cardId: String(row?.cardId ?? row?.card_id ?? ''),
    scope: String(row?.scope ?? row?.scope_type ?? 'zone') as HistoryCardScope,
    pinned: asBoolean(row?.pinned),
    manualOrder: row?.manualOrder ?? row?.manual_order ?? null,
    openCount: Number(row?.openCount ?? row?.open_count ?? 0),
    lastOpenedAt: row?.lastOpenedAt ?? row?.last_opened_at ?? null,
    lastViewMode: (row?.lastViewMode ?? row?.last_view_mode ?? null) as HistoryViewMode | null,
    hidden: asBoolean(row?.hidden),
    updatedAt: String(row?.updatedAt ?? row?.updated_at ?? ''),
  };
}

function parseHistoryWorkspacePayload(raw: any): unknown {
  if (typeof raw !== 'string') return raw;
  try {
    return JSON.parse(raw);
  } catch {
    return {};
  }
}

function normaliseHistoryWorkspaceRecord(row: any): HistoryWorkspaceRecord {
  const rawWorkspace = parseHistoryWorkspacePayload(row?.workspace ?? row?.workspace_json ?? {});
  const rawWorkspaceRecord = rawWorkspace && typeof rawWorkspace === 'object' && !Array.isArray(rawWorkspace)
    ? rawWorkspace as Record<string, any>
    : {};
  const zoneId = row?.zoneId ?? row?.zone_id ?? null;
  const workspace = migrateHistoryWorkspace(rawWorkspace, {
    platform: 'edge',
    farmId: rawWorkspaceRecord.farmId ?? rawWorkspaceRecord.farm_id ?? null,
    hubId: rawWorkspaceRecord.hubId ?? rawWorkspaceRecord.hub_id ?? null,
    zoneId: zoneId === null || zoneId === undefined ? null : Number(zoneId),
    zoneUuid: rawWorkspaceRecord.zoneUuid ?? rawWorkspaceRecord.zone_uuid ?? null,
  });

  return {
    id: Number(row?.id ?? 0),
    userId: Number(row?.userId ?? row?.user_id ?? 0),
    ownerUserUuid: row?.ownerUserUuid ?? row?.owner_user_uuid ?? null,
    zoneId: zoneId === null || zoneId === undefined ? null : Number(zoneId),
    name: String(row?.name ?? ''),
    isDefault: asBoolean(row?.isDefault ?? row?.is_default),
    workspace,
    createdAt: String(row?.createdAt ?? row?.created_at ?? ''),
    updatedAt: String(row?.updatedAt ?? row?.updated_at ?? ''),
  };
}

function normaliseHistoryWorkspaceListResponse(row: any): HistoryWorkspaceListResponse {
  const rows = Array.isArray(row?.workspaces) ? row.workspaces : [];
  return {
    generatedAt: String(row?.generatedAt ?? row?.generated_at ?? ''),
    workspaces: rows.map(normaliseHistoryWorkspaceRecord),
  };
}

function buildHistoryCardDataParams(request: HistoryCardDataRequest): URLSearchParams {
  const params = new URLSearchParams({
    view: request.view,
    range: request.range.label,
    timezone: request.range.timezone,
    aggregation: request.aggregation,
  });
  if (request.range.from) params.set('from', request.range.from);
  if (request.range.to) params.set('to', request.range.to);
  if (request.overlays.length > 0) params.set('overlays', request.overlays.join(','));
  if (request.sourceKey) params.set('sourceKey', request.sourceKey);
  return params;
}

function normaliseDendroHistoryPoint(row: any): DendroHistoryPoint {
  return {
    t: String(row?.t ?? row?.recorded_at ?? ''),
    position_raw_mm: toNullableNumber(row?.position_raw_mm ?? row?.dendro_position_raw_mm),
    position_mm: toNullableNumber(row?.position_mm ?? row?.dendro_position_mm),
    delta_mm: toNullableNumber(row?.delta_mm ?? row?.dendro_delta_mm),
    stem_change_um: toNullableNumber(row?.stem_change_um ?? row?.dendro_stem_change_um),
    adc_v: toNullableNumber(row?.adc_v ?? row?.adc_ch0v),
    adc_ch0v: toNullableNumber(row?.adc_ch0v ?? row?.adc_v),
    adc_ch1v: toNullableNumber(row?.adc_ch1v),
    dendro_ratio: toNullableNumber(row?.dendro_ratio),
    dendro_mode_used: normaliseDendroModeUsed(row?.dendro_mode_used),
    saturated: toNullableNumber(row?.saturated ?? row?.dendro_saturated),
    saturation_side: row?.saturation_side ?? row?.dendro_saturation_side ?? null,
    valid: Number(row?.valid ?? row?.dendro_valid ?? 0),
  };
}

function normaliseDendroReading(row: any): DendroReading {
  return {
    id: toNullableNumber(row?.id),
    deveui: String(row?.deveui ?? '').trim().toUpperCase(),
    position_um: toNullableNumber(row?.position_um),
    position_raw_um: toNullableNumber(row?.position_raw_um),
    adc_v: toNullableNumber(row?.adc_v),
    adc_ch0v: toNullableNumber(row?.adc_ch0v ?? row?.adc_v),
    adc_ch1v: toNullableNumber(row?.adc_ch1v),
    dendro_ratio: toNullableNumber(row?.dendro_ratio),
    dendro_mode_used: normaliseDendroModeUsed(row?.dendro_mode_used),
    bat_v: toNullableNumber(row?.bat_v),
    is_valid: Number(row?.is_valid ?? 0),
    is_outlier: Number(row?.is_outlier ?? 0),
    dendro_saturated: toNullableNumber(row?.dendro_saturated),
    dendro_saturation_side: row?.dendro_saturation_side ?? null,
    recorded_at: String(row?.recorded_at ?? ''),
  };
}

export const lsn50API = {
  setDendroEnabled: async (deveui: string, enabled: boolean): Promise<void> => {
    await api.put(`/api/devices/${deveui}/dendro`, { enabled });
  },
  setTempEnabled: async (deveui: string, enabled: boolean): Promise<void> => {
    await api.put(`/api/devices/${deveui}/temp`, { enabled });
  },
  setRainGaugeEnabled: async (deveui: string, enabled: boolean): Promise<void> => {
    await api.put(`/api/devices/${deveui}/rain-gauge`, { enabled });
  },
  setFlowMeterEnabled: async (deveui: string, enabled: boolean): Promise<void> => {
    await api.put(`/api/devices/${deveui}/flow-meter`, { enabled });
  },
  setChameleonEnabled: async (deveui: string, enabled: boolean): Promise<void> => {
    await api.put(`/api/devices/${deveui}/chameleon`, { enabled });
  },
  setMode: async (deveui: string, mode: Lsn50Mode): Promise<void> => {
    await api.put(`/api/devices/${deveui}/lsn50/mode`, { mode });
  },
  setUplinkInterval: async (deveui: string, minutes: number): Promise<void> => {
    await api.put(`/api/devices/${deveui}/lsn50/interval`, { minutes });
  },
  setInterruptMode: async (deveui: string, mode: number): Promise<void> => {
    await api.put(`/api/devices/${deveui}/lsn50/interrupt-mode`, { mode });
  },
  setFiveVoltWarmup: async (deveui: string, milliseconds: number): Promise<void> => {
    await api.put(`/api/devices/${deveui}/lsn50/5v-warmup`, { milliseconds });
  },
  setDendroConfig: async (deveui: string, payload: {
    dendroForceLegacy?: boolean | null;
    dendroStrokeMm?: number | null;
    dendroRatioAtRetracted?: number | null;
    dendroRatioAtExtended?: number | null;
  }): Promise<void> => {
    await api.put(`/api/devices/${deveui}/dendro-config`, payload);
  },
  resetDendroBaseline: async (deveui: string): Promise<void> => {
    await api.post(`/api/devices/${deveui}/dendro-baseline/reset`);
  },
  refreshChameleonCalibration: async (deveui: string): Promise<{
    status: 'calibrated' | 'pending' | 'unknown';
    source?: string;
    sensor_id?: string;
  }> => {
    const res = await api.post(`/api/devices/${deveui}/chameleon/refresh-calibration`);
    return res.data;
  },
  setChameleonDepth: async (deveui: string, payload: {
    chameleonSwt1DepthCm?: number | null;
    chameleonSwt2DepthCm?: number | null;
    chameleonSwt3DepthCm?: number | null;
  }): Promise<void> => {
    await api.put(`/api/devices/${deveui}/chameleon/depth`, payload);
  },
  getWatermarkCalibration: async (deveui: string): Promise<WatermarkCalibrationState> => {
    const res = await api.get(`/api/devices/${deveui}/watermark/calibration`);
    return res.data;
  },
  saveWatermarkCalibration: async (
    deveui: string,
    values: WatermarkCalibrationValues & { measured_at?: string | null; method?: string | null; notes?: string | null },
    expectedSyncVersion: number,
  ): Promise<WatermarkCalibrationState & { backfilled: number }> => {
    const res = await api.put(`/api/devices/${deveui}/watermark/calibration`, { ...values, expected_sync_version: expectedSyncVersion });
    return res.data;
  },
  previewWatermarkCalibration: async (
    deveui: string,
    values: WatermarkCalibrationValues,
  ): Promise<{ preview: { recorded_at: string; channels: WatermarkPreviewChannel[] } | null }> => {
    const res = await api.put(`/api/devices/${deveui}/watermark/calibration`, { ...values, dry_run: true });
    return res.data;
  },
  deleteWatermarkCalibration: async (deveui: string, expectedSyncVersion: number): Promise<WatermarkCalibrationState> => {
    const res = await api.delete(`/api/devices/${deveui}/watermark/calibration`, { params: { expected_sync_version: expectedSyncVersion } });
    return res.data;
  },
};

export const kiwiAPI = {
  setUplinkInterval: async (deveui: string, minutes: number): Promise<void> => {
    await api.put(`/api/devices/${deveui}/kiwi/interval`, { minutes });
  },
  enableTemperatureHumidity: async (deveui: string, minutes: number): Promise<void> => {
    await api.post(`/api/devices/${deveui}/kiwi/temperature-humidity/enable`, { minutes });
  },
};

export const deviceMetadataAPI = {
  setSoilMoistureDepths: async (
    deveui: string,
    soilMoistureProbeDepths: Record<string, number>
  ): Promise<Device> => {
    const response = await api.put<Device>(`/api/devices/${deveui}/soil-moisture-depths`, {
      soilMoistureProbeDepths,
    });
    return normaliseDevice(response.data);
  },
};

export const stregaAPI = {
  setUplinkInterval: async (deveui: string, payload: {
    minutes?: number;
    closedMinutes?: number;
    openedMinutes?: number;
    tamperDisabled?: boolean;
  }): Promise<void> => {
    await api.put(`/api/devices/${deveui}/strega/interval`, payload, { timeout: VALVE_COMMAND_TIMEOUT_MS });
  },
  setModel: async (deveui: string, model: StregaModel): Promise<void> => {
    await api.put(`/api/devices/${deveui}/strega/model`, { model });
  },
  setTimedAction: async (deveui: string, payload: {
    action: 'OPEN';
    unit: 'seconds' | 'minutes' | 'hours';
    amount: number;
  }): Promise<void> => {
    const send = () => api.put(`/api/devices/${deveui}/strega/timed-action`, payload, { timeout: VALVE_COMMAND_TIMEOUT_MS });
    await sendOpeningValveCommand(deveui, send);
  },
  setMagnetEnabled: async (deveui: string, enabled: boolean): Promise<void> => {
    await api.put(`/api/devices/${deveui}/strega/magnet`, { enabled }, { timeout: VALVE_COMMAND_TIMEOUT_MS });
  },
  setPartialOpening: async (deveui: string, payload: {
    action: 'OPEN' | 'CLOSE';
    percentage: number;
  }): Promise<void> => {
    const send = () => api.put(`/api/devices/${deveui}/strega/partial-opening`, payload, { timeout: VALVE_COMMAND_TIMEOUT_MS });
    if (payload.action === 'OPEN') await sendOpeningValveCommand(deveui, send);
    else await send();
  },
  setFlushing: async (deveui: string, payload: {
    returnPosition: 'OPEN' | 'CLOSE';
    percentage: number;
  }): Promise<void> => {
    // A flush opens the valve, whatever position it returns to.
    await sendOpeningValveCommand(deveui, () => api.put(`/api/devices/${deveui}/strega/flushing`, payload, { timeout: VALVE_COMMAND_TIMEOUT_MS }));
  },
};

export const valveAPI = {
  getTodayLiters: async (deveui: string): Promise<{ liters: number | null; source: string }> => {
    const resp = await api.get<{ liters: number | null; source: string }>(
      `/api/v1/devices/${deveui}/today-liters`
    );
    return resp.data;
  },
};

function normaliseDendroDaily(row: any): DendroDaily {
  return {
    id: row.id,
    deveui: row.deveui,
    date: row.date,
    d_max_um: row.d_max_um ?? null,
    d_min_um: row.d_min_um ?? null,
    mds_um: row.mds_um ?? null,
    tgr_um: row.tgr_um ?? null,
    tgr_smoothed_um: row.tgr_smoothed_um ?? null,
    twd_um: row.twd_um ?? null,
    dr_um: row.dr_um ?? null,
    recovery_delta_um: row.recovery_delta_um ?? null,
    signal_intensity: row.signal_intensity ?? null,
    twd_night_um: row.twd_night_um ?? null,
    twd_day_um: row.twd_day_um ?? null,
    twd_norm_night: row.twd_norm_night ?? null,
    twd_norm_day: row.twd_norm_day ?? null,
    mds_norm: row.mds_norm ?? null,
    recovery_ratio: row.recovery_ratio ?? null,
    recovery_ratio_smoothed: row.recovery_ratio_smoothed ?? null,
    r_delta_5day: row.r_delta_5day ?? null,
    delta_twd_smoothed: row.delta_twd_smoothed ?? null,
    d_max_running_um: row.d_max_running_um ?? null,
    d_max_time: row.d_max_time ?? null,
    d_min_time: row.d_min_time ?? null,
    twd_episode_active: row.twd_episode_active ?? 0,
    twd_episode_start: row.twd_episode_start ?? null,
    twd_episode_max_um: row.twd_episode_max_um ?? null,
    envelope_ref_um: row.envelope_ref_um ?? null,
    twd_method: row.twd_method ?? null,
    confidence_score: row.confidence_score ?? null,
    qa_flags_json: row.qa_flags_json ?? null,
    low_confidence_day: row.low_confidence_day ?? 0,
    tree_state_v5: row.tree_state_v5 ?? row.stress_level ?? 'none',
    baseline_complete: row.baseline_complete ?? 0,
    baseline_days: row.baseline_days ?? null,
    mds_max_reference_um: row.mds_max_reference_um ?? null,
    stress_level: row.stress_level ?? 'none',
    data_quality: row.data_quality ?? 'insufficient',
    valid_readings_count: row.valid_readings_count ?? 0,
    computed_at: row.computed_at,
  };
}

function normaliseZoneRecommendation(row: any): ZoneRecommendation {
  const recommendationJson = typeof row.recommendation_json === 'string' ? row.recommendation_json : null;
  return {
    id: row.id,
    zone_id: row.zone_id,
    date: row.date,
    zone_stress_summary: row.zone_stress_summary ?? 'none',
    // Unknown rain stays null (rain-resolution policy), never 0.
    rainfall_mm: row.rainfall_mm ?? null,
    water_delivered_liters: row.water_delivered_liters ?? 0,
    irrigation_action: row.irrigation_action ?? 'maintain',
    action_reasoning: row.action_reasoning ?? '',
    recommendation_json: recommendationJson,
    diagnostics: parseRecommendationDiagnostics(recommendationJson),
    computed_at: row.computed_at,
    rain_suppression_active: row.rain_suppression_active ?? 0,
    recovery_verification_active: row.recovery_verification_active ?? 0,
    vpd_max_kpa: row.vpd_max_kpa ?? null,
    vpd_source: row.vpd_source ?? null,
    usable_tree_count: row.usable_tree_count ?? 0,
    low_confidence_tree_count: row.low_confidence_tree_count ?? 0,
    outlier_filtered_tree_count: row.outlier_filtered_tree_count ?? 0,
    zone_confidence_score: row.zone_confidence_score ?? null,
  };
}

export const dendroAnalyticsAPI = {
  getDailyIndicators: async (deveui: string, days = 7): Promise<DendroDaily[]> => {
    const response = await api.get<any[]>(`/api/dendrometer/${deveui}/daily`, { params: { days } });
    const rows = Array.isArray(response.data) ? response.data : [];
    return rows.map(normaliseDendroDaily);
  },
  getZoneRecommendations: async (zoneId: number, days = 14): Promise<ZoneRecommendation[]> => {
    const response = await api.get<any[]>(`/api/irrigation-zones/${zoneId}/recommendations`, { params: { days } });
    const rows = Array.isArray(response.data) ? response.data : [];
    return rows.map(normaliseZoneRecommendation);
  },
  getRawReadings: async (deveui: string, from: string, to: string): Promise<DendroReading[]> => {
    const response = await api.get<any[]>(`/api/dendrometer/${deveui}/readings`, { params: { from, to } });
    const rows = Array.isArray(response.data) ? response.data : [];
    return rows.map(normaliseDendroReading);
  },
  setReferenceTree: async (deveui: string, isRef: boolean): Promise<void> => {
    await api.put(`/api/devices/${deveui}/reference-tree`, { is_reference_tree: isRef ? 1 : 0 });
  },
};

export const dendroAPI = {
  getHistory: async (deveui: string, hours = 24): Promise<DendroHistoryPoint[]> => {
    const response = await api.get<any[]>(
      `/api/devices/${deveui}/dendro-history`,
      { params: { hours } }
    );
    const rows = Array.isArray(response.data) ? response.data : [];
    return rows.map(normaliseDendroHistoryPoint);
  },
};

export interface SensorHistoryPoint {
  t: string;      // ISO timestamp
  value: number | null;
}

export const sensorAPI = {
  getHistory: async (deveui: string, field: string, hours = 24): Promise<SensorHistoryPoint[]> => {
    const response = await api.get<SensorHistoryPoint[]>(
      `/api/devices/${deveui}/sensor-history`,
      { params: { field, hours } }
    );
    return response.data;
  },
  // Daily rainfall totals over the farm's own days: the gateway buckets them
  // in the device's zone timezone. No browser offset is sent.
  getDailyRainHistory: async (deveui: string, days: number): Promise<RainHistory> => {
    const response = await api.get<unknown>(`/api/devices/${deveui}/rain-history`, { params: { days } });
    return parseRainHistory(response.data);
  },
};

export interface SystemStats {
  cpu_temp_c: number;
  mem_total_mb: number;
  mem_used_mb: number;
  mem_free_mb: number;
  mem_percent: number;
  load_1: number;
  load_5: number;
  load_15: number;
  cpu_count: number;
  fan_available: boolean;
  fan_mode: 'pwm' | 'cooling' | 'none';
  fan_value: number | null;
  fan_max: number | null;
  /** 'manual' while a speed set here holds the fan out of the kernel's thermal control; null when it cannot be observed. */
  fan_control_mode?: 'auto' | 'manual' | null;
  restartPending?: {
    restartAt: string | null;
    reason: string;
    status?: 'blocked' | 'malformed' | 'unreadable';
    error?: string;
  } | null;
}

export const systemAPI = {
  getStats: async (): Promise<SystemStats> => {
    const res = await api.get<SystemStats>('/api/system/stats');
    return res.data;
  },
  getFeatures: async (): Promise<SystemFeatureFlags> => {
    const res = await api.get('/api/system/features');
    return normaliseSystemFeatureFlags(res.data);
  },
  reboot: async (): Promise<void> => {
    await api.post('/api/system/reboot');
  },
  setFan: async (speed: number): Promise<void> => {
    await api.post('/api/system/fan', { speed });
  },
};

/**
 * Gateway-level module switches. Each is absent until the switch has been
 * written on that gateway, which means "use the gateway's declared default".
 */
export interface GatewayModuleSettings {
  dataModuleEnabled?: boolean;
  networkModuleEnabled?: boolean;
  gatewayHubModuleEnabled?: boolean;
  journalModuleEnabled?: boolean;
}

/**
 * What each module is set to on a gateway where the switch has never been
 * written. Declared by the gateway itself (osi-module-defaults on the edge) and
 * reported on every GET/PUT, so the browser holds no copy: a branch that ships
 * a module hidden changes one file on the gateway and this response follows.
 * Absent from a gateway older than the contract.
 */
export type GatewayModuleDefaults = Required<GatewayModuleSettings>;

export interface SystemSettings extends GatewayModuleSettings {
  gatewayTimezone: string;
  moduleDefaults?: GatewayModuleDefaults;
  /** The gateway's 0.9 release gate for the Field Journal user surface. Not the stored preference. */
  journalUserSurface?: boolean;
}

/**
 * A PUT either carries a time zone, or one or more module switches, or both.
 * The time zone stays required for a plain time-zone write -- the gateway
 * rejects a PUT with neither.
 */
export type UpdateSystemSettingsRequest =
  | ({ gatewayTimezone: string; applyToAllZones?: boolean } & GatewayModuleSettings)
  | GatewayModuleSettings;

export interface UpdateSystemSettingsResult extends GatewayModuleSettings {
  gatewayTimezone: string;
  zonesUpdated: number;
  moduleDefaults?: GatewayModuleDefaults;
  journalUserSurface?: boolean;
}

export const systemSettingsAPI = {
  get: async (): Promise<SystemSettings> => {
    const res = await api.get<SystemSettings>('/api/system/settings');
    return res.data;
  },
  update: async (body: UpdateSystemSettingsRequest): Promise<UpdateSystemSettingsResult> => {
    const res = await api.put<UpdateSystemSettingsResult>('/api/system/settings', body);
    return res.data;
  },
};

export interface ScopeProfile {
  username: string;
  user_uuid: string;
  role: 'admin' | 'researcher' | 'viewer';
  zone_uuids: string[] | null;
  plot_uuids: string[] | null;
  features: { scoped_access: boolean };
}

export async function fetchScopeProfile(): Promise<ScopeProfile> {
  const response = await api.get<ScopeProfile>('/api/me');
  return response.data;
}

export interface AccountLinkRequest {
  serverUrl: string;
  action: 'login' | 'register';
  username: string;
  email?: string;
  password: string;
}

export interface AccountLinkStatus {
  linked: boolean;
  serverUsername: string | null;
  linkedAt: string | null;
  serverUrl?: string | null;
  /** True when the gateway itself is linked, whichever account linked it. */
  gatewayLinked?: boolean;
  /** True when the gateway would accept this account's unlink (an enabled admin, or the linked account on a gateway without one). */
  canUnlink?: boolean;
}

export interface AccountLinkResult {
  success: boolean;
  serverUsername: string;
  claimedDevices: string[];
  skippedDevices: string[];
}

export interface ForceSyncResult {
  success: boolean;
  forcedAt: string;
  refresh: {
    attempted: boolean;
    succeeded: boolean;
    statusCode?: number | null;
    syncTokenExpiresAt?: number | null;
    error?: string | null;
  };
  bootstrap: {
    attempted: boolean;
    succeeded: boolean;
    applied: number;
    skipped: number;
    statusCode?: number | null;
    error?: string | null;
  };
  outbox: {
    attempted: boolean;
    succeeded: boolean;
    selected: number;
    applied: number;
    duplicate: number;
    retryable: number;
    rejected: number;
    protocolErrors: number;
    pendingAfter: number;
    rejectedByCode: Record<string, number>;
    beforeCount: number;
    deliveredCount: number;
    afterCount: number;
    appliedLegacy?: number;
    skipped: number;
    statusCode?: number | null;
    error?: string | null;
  };
  pendingCommands: {
    attempted: boolean;
    succeeded: boolean;
    fetchedCount: number;
    queuedCount: number;
    appliesAfterResponse: boolean;
    applyPhase: 'NO_PENDING_COMMANDS' | 'QUEUED_LOCAL_APPLY';
    statusCode?: number | null;
    error?: string | null;
  };
  lastError: {
    source: string;
    message: string;
    statusCode?: number | null;
  } | null;
}

export interface SyncLastError {
  source: string;
  message: string;
  statusCode?: number | null;
  at?: string | null;
}

export interface SyncStateSummary {
  pendingOutboxCount: number;
  pendingOutboxOldestAt: string | null;
  rejectedOutboxCount: number;
  rejectedLast24h: number;
  lastRejection: { at: string; op: string | null; reason: string | null } | null;
  lastOutboxDeliverySuccessAt: string | null;
  lastError: SyncLastError | null;
}

// Every lastError source that carries the gateway's cloud sync token. A 401/403
// from any of them means the 7-day sync token has expired (it is only refreshed
// while still valid, so an outage longer than its lifetime is terminal) and the
// gateway needs an interactive re-authentication. MQTT telemetry keeps flowing
// throughout, which is exactly why this has to be surfaced explicitly.
export const SYNC_TOKEN_ERROR_SOURCES: readonly string[] = [
  'sync-token-refresh',
  'outbox',
  'bootstrap',
  'pending-commands',
  'history-build',
  'history-mark',
  'history-batch',
  'history-ack',
  'history-shadow-ack',
];

export function isSyncTokenAuthFailure(lastError: SyncLastError | null | undefined): boolean {
  if (!lastError) return false;
  const status = lastError.statusCode;
  if (status !== 401 && status !== 403) return false;
  return SYNC_TOKEN_ERROR_SOURCES.includes(lastError.source);
}

export const accountLinkAPI = {
  getStatus: () => api.get<AccountLinkStatus>('/api/account-link/status').then(r => r.data),
  link: (req: AccountLinkRequest) =>
    api.post<AccountLinkResult>('/api/account-link', req).then(r => r.data),
  unlink: () => api.delete('/api/account-link'),
  forceSync: () => api.post<ForceSyncResult>('/api/sync/force').then(r => r.data),
  getSyncState: () => api.get<SyncStateSummary>('/api/sync/state').then(r => r.data),
};

export const environmentAPI = {
  getSummary: (zoneId: number): Promise<ZoneEnvironmentSummary> =>
    api.get<ZoneEnvironmentSummary>(`/api/irrigation-zones/${zoneId}/environment-summary`).then(r => r.data),
};

// ---- Valve control ----

function normaliseValvePushState(row: any): ValveSummary['pushState'] {
  return {
    queued: Number(row?.queued ?? 0),
    acked: Number(row?.acked ?? 0),
    failed: Number(row?.failed ?? 0),
    // CMD-04 PR0: absent on gateways that predate the LOST state.
    lost: Number(row?.lost ?? 0),
    schedulerStatusLost: row?.scheduler_status_lost === true,
    lastPlanQueuedAt: row?.last_plan_queued_at ?? null,
    lastPlanAckedAt: row?.last_plan_acked_at ?? null,
  };
}

function normaliseValveActiveActuation(row: any): ValveSummary['activeActuation'] {
  if (!row) return null;
  // An actuation without both timestamps can't be reasoned about (deriveValveGlyphState
  // parses them with Date.parse() and does arithmetic on the result) — treat it as no
  // active actuation rather than let a partial row produce NaN durations/progress in the UI.
  if (!row.commanded_at || !row.expected_close_at) return null;
  return {
    expectationId: String(row.expectation_id ?? ''),
    reconciliationState: String(row.reconciliation_state ?? ''),
    commandedAt: row.commanded_at,
    expectedCloseAt: row.expected_close_at,
    durationSeconds: row.duration_seconds ?? null,
    trigger: row.trigger ?? null,
  };
}

function normaliseValveNextRun(row: any): ValveSummary['nextRun'] {
  if (!row) return null;
  return {
    at: row.at,
    kind: row.kind,
    minutes: Number(row.minutes),
    scheduleUuid: String(row.scheduleUuid ?? row.schedule_uuid ?? ''),
  };
}

function normaliseValveSummary(row: any): ValveSummary {
  return {
    deviceEui: String(row?.device_eui ?? '').toUpperCase(),
    name: row?.name ?? '',
    zoneId: row?.zone_id ?? null,
    zoneName: row?.zone_name ?? null,
    zoneUuid: row?.zone_uuid ?? null,
    timezone: row?.timezone ?? 'UTC',
    currentState: row?.current_state ?? null,
    targetState: row?.target_state ?? null,
    stregaGeneration: row?.strega_generation ?? 'GEN1',
    flowRateLpm: row?.flow_rate_lpm ?? null,
    flowRateSource: row?.flow_rate_source ?? null,
    defaultOpenMinutes: row?.default_open_minutes ?? null,
    schedulerStatus: row?.scheduler_status ?? 'ACTIVE',
    skipTodayDate: row?.skip_today_date ?? null,
    lastUplinkAt: row?.last_uplink_at ?? null,
    activeActuation: normaliseValveActiveActuation(row?.active_actuation),
    recentStaleState: row?.recent_stale_state ?? null,
    nextRun: normaliseValveNextRun(row?.next_run),
    scheduleCount: Number(row?.schedule_count ?? 0),
    pushState: normaliseValvePushState(row?.push_state),
    lastClockSyncAckedAt: row?.last_clock_sync_acked_at ?? null,
    enclosureTemperatureC: row?.enclosure_temperature_c ?? null,
    enclosureHumidityPct: row?.enclosure_humidity_pct ?? null,
    enclosureMeasuredAt: row?.enclosure_measured_at ?? null,
  };
}

function normaliseValveSchedule(row: any): ValveSchedule {
  return {
    scheduleUuid: String(row?.schedule_uuid ?? row?.scheduleUuid ?? ''),
    deviceEui: String(row?.device_eui ?? row?.deviceEui ?? '').toUpperCase(),
    kind: row?.kind,
    label: row?.label ?? null,
    weekdaysMask: row?.weekdays_mask ?? row?.weekdaysMask ?? null,
    startTime: row?.start_time ?? row?.startTime ?? null,
    fireAt: row?.fire_at ?? row?.fireAt ?? null,
    durationMinutes: Number(row?.duration_minutes ?? row?.durationMinutes ?? 0),
    timezone: row?.timezone ?? '',
    enabled: Boolean(row?.enabled),
    onceState: row?.once_state ?? row?.onceState ?? null,
    dispatchState: row?.dispatch_state ?? row?.dispatchState ?? null,
    dispatchCommandId: row?.dispatch_command_id ?? row?.dispatchCommandId ?? null,
    dispatchCreatedAt: row?.dispatch_created_at ?? row?.dispatchCreatedAt ?? null,
    dispatchAttemptedAt: row?.dispatch_attempted_at ?? row?.dispatchAttemptedAt ?? null,
    awaitingConfirmationUntil: row?.awaiting_confirmation_until ?? row?.awaitingConfirmationUntil ?? null,
    onceProof: row?.once_proof ?? row?.onceProof ?? null,
    onceOutcome: row?.once_outcome ?? row?.onceOutcome ?? null,
    syncVersion: row?.sync_version == null ? null : Number(row.sync_version),
    conditionPolicyUuid: row?.condition_policy_uuid ?? row?.conditionPolicyUuid ?? null,
    effectiveFrom: row?.effective_from ?? row?.effectiveFrom ?? null,
    execution: row?.execution == null
      ? (row?.condition_policy_uuid || row?.conditionPolicyUuid ? 'conditional' : null)
      : (String(row.execution).toLowerCase() as ValveSchedule['execution']),
  };
}

function normaliseValveCompiledWindow(w: any) {
  return {
    onH: Number(w?.onH ?? 0),
    onM: Number(w?.onM ?? 0),
    offH: Number(w?.offH ?? 0),
    offM: Number(w?.offM ?? 0),
    scheduleUuid: String(w?.scheduleUuid ?? ''),
    label: w?.label ?? null,
  };
}

function normaliseValvePlanError(e: any): ValvePlanError {
  return {
    code: e?.code,
    weekday: e?.weekday ?? null,
    conflicts: Array.isArray(e?.conflicts) ? e.conflicts.map(String) : [],
    labels: Array.isArray(e?.labels) ? e.labels.map((l: unknown) => (l == null ? null : String(l))) : [],
  };
}

function normaliseValveWeekdayPush(row: any) {
  return {
    purpose: row?.purpose ?? '',
    weekday: row?.weekday ?? null,
    state: row?.state,
    queuedAt: row?.queued_at ?? row?.queuedAt,
    ackedAt: row?.acked_at ?? row?.ackedAt ?? null,
    error: row?.error ?? null,
  };
}

function normaliseValveSchedules(data: any): ValveSchedulesResponse {
  return {
    schedules: Array.isArray(data?.schedules) ? data.schedules.map(normaliseValveSchedule) : [],
    compiled: {
      days: Array.isArray(data?.compiled?.days)
        ? data.compiled.days.map((day: any[]) => (Array.isArray(day) ? day.map(normaliseValveCompiledWindow) : []))
        : [[], [], [], [], [], [], []],
      errors: Array.isArray(data?.compiled?.errors) ? data.compiled.errors.map(normaliseValvePlanError) : [],
    },
    pushState: Array.isArray(data?.push_state) ? data.push_state.map(normaliseValveWeekdayPush) : [],
    settings: {
      stregaGeneration: data?.settings?.strega_generation ?? 'GEN1',
      flowRateLpm: data?.settings?.flow_rate_lpm ?? null,
      flowRateSource: data?.settings?.flow_rate_source ?? null,
      defaultOpenMinutes: data?.settings?.default_open_minutes ?? null,
    },
  };
}

function toScheduleBody(input: Partial<ValveScheduleInput>): Record<string, unknown> {
  const body: Record<string, unknown> = {};
  if (input.kind !== undefined) body.kind = input.kind;
  if (input.label !== undefined) body.label = input.label;
  if (input.weekdaysMask !== undefined) body.weekdays_mask = input.weekdaysMask;
  if (input.startTime !== undefined) body.start_time = input.startTime;
  if (input.fireAt !== undefined) body.fire_at = input.fireAt;
  if (input.durationMinutes !== undefined) body.duration_minutes = input.durationMinutes;
  if (input.enabled !== undefined) body.enabled = input.enabled;
  return body;
}

/** A 422 `plan_conflict` response from a schedule create/update, carrying the compiled
 * conflict details (with schedule labels attached server-side) so the GUI can show which
 * existing windows collide instead of a bare error string. */
export class ValvePlanConflictError extends Error {
  details: ValvePlanError[];
  constructor(details: ValvePlanError[]) {
    super('Schedule conflicts with an existing window');
    this.name = 'ValvePlanConflictError';
    this.details = details;
  }
}

function rethrowValveError(error: unknown): never {
  if (
    axios.isAxiosError<{ error?: string; details?: unknown }>(error)
    && error.response?.status === 422
    && error.response.data?.error === 'plan_conflict'
  ) {
    const details = Array.isArray(error.response.data?.details)
      ? error.response.data.details.map(normaliseValvePlanError)
      : [];
    throw new ValvePlanConflictError(details);
  }
  throw error;
}

export const valvesAPI = {
  list: async (): Promise<ValveSummary[]> => {
    const r = await api.get<{ valves: unknown[] }>('/api/valves');
    return (r.data?.valves ?? []).map(normaliseValveSummary);
  },
  schedules: async (eui: string): Promise<ValveSchedulesResponse> => {
    const r = await api.get(`/api/valves/${eui}/schedules`);
    return normaliseValveSchedules(r.data);
  },
  // A one-time schedule that would start while the valve's open hold lasts is refused here,
  // before anything is sent (services/valveCommandHold.ts assertScheduleStartNotHeld).
  createSchedule: async (eui: string, input: ValveScheduleInput): Promise<{ schedule: ValveSchedule; pushesQueued: number }> => {
    assertScheduleStartNotHeld(eui, input);
    try {
      const r = await api.post(`/api/valves/${eui}/schedules`, toScheduleBody(input));
      return { schedule: normaliseValveSchedule(r.data.schedule), pushesQueued: Number(r.data.pushes_queued ?? 0) };
    } catch (error) {
      return rethrowValveError(error);
    }
  },
  // `current` is the row as the GUI last read it. While the valve's open hold is active it only
  // completes the body of a one-time update (both `enabled` and `fireAt`), and the body alone
  // decides (services/valveCommandHold.ts scheduleUpdateWhileHeld). It is never sent itself.
  updateSchedule: async (
    eui: string,
    uuid: string,
    patch: Partial<ValveScheduleInput>,
    current?: Pick<ValveSchedule, 'kind' | 'fireAt' | 'enabled'>,
  ): Promise<{ pushesQueued: number }> => {
    const body = scheduleUpdateWhileHeld(eui, patch, current);
    try {
      const r = await api.put(`/api/valves/${eui}/schedules/${uuid}`, toScheduleBody(body));
      return { pushesQueued: Number(r.data.pushes_queued ?? 0) };
    } catch (error) {
      return rethrowValveError(error);
    }
  },
  deleteSchedule: async (eui: string, uuid: string): Promise<{ pushesQueued: number }> => {
    try {
      const r = await api.delete(`/api/valves/${eui}/schedules/${uuid}`);
      return { pushesQueued: Number(r.data.pushes_queued ?? 0) };
    } catch (error) {
      return rethrowValveError(error);
    }
  },
  resendPlan: async (eui: string): Promise<{ pushesQueued: number }> => {
    try {
      const r = await api.post(`/api/valves/${eui}/plan/resend`, {});
      return { pushesQueued: Number(r.data.pushes_queued ?? 0) };
    } catch (error) {
      return rethrowValveError(error);
    }
  },
  setSchedulerStatus: async (eui: string, status: ValveSchedulerStatus): Promise<void> => {
    try {
      await api.post(`/api/valves/${eui}/scheduler-status`, { status });
    } catch (error) {
      // A conditional valve refuses Resume while its conditional clear is not confirmed (the
      // valve may still hold a resident plan). Tag it so the panel can explain the refusal.
      if (
        axios.isAxiosError<{ error?: string }>(error)
        && error.response?.status === 409
        && error.response.data?.error === 'conditional_readiness_pending'
      ) {
        throw Object.assign(new Error('Resume refused until the conditional clear is confirmed'), {
          name: 'ValveResumeRefusedError',
          code: 'conditional_readiness_pending',
        });
      }
      throw error;
    }
  },
  updateSettings: async (
    eui: string,
    patch: { stregaGeneration?: StregaGeneration; flowRateLpm?: number | null; flowRateSource?: 'measured' | 'estimated'; defaultOpenMinutes?: number },
  ): Promise<void> => {
    await api.put(`/api/valves/${eui}/settings`, {
      strega_generation: patch.stregaGeneration,
      flow_rate_lpm: patch.flowRateLpm,
      flow_rate_source: patch.flowRateSource,
      default_open_minutes: patch.defaultOpenMinutes,
    });
  },
};

export const analysisAPI = {
  getChannels: async (): Promise<AnalysisCatalogResponse> => {
    const response = await api.get<AnalysisCatalogResponse>('/api/analysis/channels');
    return response.data;
  },

  getSeries: async (request: AnalysisSeriesRequest, options: { signal?: AbortSignal } = {}): Promise<AnalysisSeriesResponse> => {
    const response = await api.post<AnalysisSeriesResponse>('/api/analysis/series', {
      ...request,
      range: resolveAnalysisRangeForRequest(request.range),
    }, { signal: options.signal });
    return response.data;
  },

  listViews: async (): Promise<AnalysisViewResponse[]> => {
    const response = await api.get<unknown>('/api/analysis/views');
    return adaptEdgeViewsResponse(response.data);
  },

  saveView: async (request: AnalysisViewRequest): Promise<AnalysisViewResponse> => {
    const response = await api.post<unknown>('/api/analysis/views', toEdgeAnalysisViewPayload(request));
    return adaptEdgeSavedViewResponse(response.data);
  },

  deleteView: async (id: number): Promise<void> => {
    await api.delete(`/api/analysis/views/${id}`);
  },
};

export const historyAPI = {
  getZoneCards: async (zoneId: number): Promise<HistoryCardSummaryResponse> => {
    const response = await api.get(`/api/history/zones/${zoneId}/cards`);
    return normaliseHistoryCardSummaryResponse(response.data);
  },

  getGatewayCards: async (gatewayEui: string): Promise<HistoryCardSummaryResponse> => {
    const response = await api.get(`/api/history/gateways/${encodeURIComponent(gatewayEui)}/cards`);
    return normaliseHistoryCardSummaryResponse(response.data);
  },

  setZoneCardPreference: async (
    zoneId: number,
    cardId: string,
    payload: Partial<Pick<HistoryCardPreference, 'pinned' | 'manualOrder' | 'lastViewMode' | 'hidden'>>,
  ): Promise<HistoryCardPreference> => {
    const response = await api.put(
      `/api/history/zones/${zoneId}/cards/${encodeURIComponent(cardId)}/preferences`,
      payload,
    );
    return normaliseHistoryCardPreference(response.data);
  },

  markZoneCardOpened: async (
    zoneId: number,
    cardId: string,
    payload: Partial<Pick<HistoryCardPreference, 'lastViewMode'>> = {},
  ): Promise<HistoryCardPreference> => {
    const response = await api.post(
      `/api/history/zones/${zoneId}/cards/${encodeURIComponent(cardId)}/opened`,
      payload,
    );
    return normaliseHistoryCardPreference(response.data);
  },

  getZoneCardData: async (
    zoneId: number,
    cardId: string,
    request: HistoryCardDataRequest,
  ): Promise<HistoryCardDataResponse> => {
    const params = buildHistoryCardDataParams(request);
    const response = await api.get(`/api/history/zones/${zoneId}/cards/${encodeURIComponent(cardId)}/data`, {
      params,
      signal: request.signal,
    });
    return normaliseHistoryCardDataResponse(response.data);
  },

  getZoneCardAdvanced: async (
    zoneId: number,
    cardId: string,
    request: HistoryCardDataRequest,
  ): Promise<HistoryAdvancedResponse> => {
    const params = buildHistoryCardDataParams(request);
    const response = await api.get(`/api/history/zones/${zoneId}/cards/${encodeURIComponent(cardId)}/advanced`, { params });
    return normaliseHistoryAdvancedResponse(response.data);
  },

  getGatewayCardData: async (
    gatewayEui: string,
    cardId: string,
    request: HistoryCardDataRequest,
  ): Promise<HistoryCardDataResponse> => {
    const params = buildHistoryCardDataParams(request);
    const response = await api.get(
      `/api/history/gateways/${encodeURIComponent(gatewayEui)}/cards/${encodeURIComponent(cardId)}/data`,
      { params, signal: request.signal },
    );
    return normaliseHistoryCardDataResponse(response.data);
  },

  getGatewayCardAdvanced: async (
    gatewayEui: string,
    cardId: string,
    request: HistoryCardDataRequest,
  ): Promise<HistoryAdvancedResponse> => {
    const params = buildHistoryCardDataParams(request);
    const response = await api.get(
      `/api/history/gateways/${encodeURIComponent(gatewayEui)}/cards/${encodeURIComponent(cardId)}/advanced`,
      { params },
    );
    return normaliseHistoryAdvancedResponse(response.data);
  },

  getWorkspaces: async (): Promise<HistoryWorkspaceListResponse> => {
    const response = await api.get('/api/history/workspaces');
    return normaliseHistoryWorkspaceListResponse(response.data);
  },

  createWorkspace: async (payload: {
    name: string;
    zoneId: number | null;
    workspace: HistoryWorkspace;
    isDefault?: boolean;
  }): Promise<HistoryWorkspaceRecord> => {
    const response = await api.post('/api/history/workspaces', payload);
    return normaliseHistoryWorkspaceRecord(response.data);
  },

  updateWorkspace: async (
    workspaceId: number,
    payload: Partial<{
      name: string;
      zoneId: number | null;
      workspace: HistoryWorkspace;
      isDefault: boolean;
    }>,
  ): Promise<HistoryWorkspaceRecord> => {
    const response = await api.put(`/api/history/workspaces/${workspaceId}`, payload);
    return normaliseHistoryWorkspaceRecord(response.data);
  },

  deleteWorkspace: async (workspaceId: number): Promise<void> => {
    await api.delete(`/api/history/workspaces/${workspaceId}`);
  },
};

export type HistoryExportGranularity = 'raw' | 'hourly' | 'daily';
export type ZoneExportGranularity = HistoryExportGranularity;

async function downloadHistoryCsv(
  endpoint: string,
  params: Record<string, string>,
  filename: string,
): Promise<void> {
  const response = await api.get(endpoint, { params, responseType: 'blob' });
  const blob = new Blob([response.data], { type: 'text/csv;charset=utf-8' });
  const url = URL.createObjectURL(blob);
  const anchor = document.createElement('a');
  anchor.href = url;
  anchor.download = filename;
  document.body.appendChild(anchor);
  anchor.click();
  anchor.remove();
  URL.revokeObjectURL(url);
}

// A refused or failed CSV export: the HTTP status (null without an answer)
// and the gateway's suggestion, read from the JSON error body that arrives as
// a Blob because the request asks for one.
export class HistoryExportError extends Error {
  readonly status: number | null;
  readonly suggestion: string | null;

  constructor(message: string, status: number | null, suggestion: string | null) {
    super(message);
    this.name = 'HistoryExportError';
    this.status = status;
    this.suggestion = suggestion;
  }
}

async function toHistoryExportError(error: unknown): Promise<HistoryExportError> {
  const response = (error as { response?: { status?: unknown; data?: unknown } } | null)?.response;
  const status = typeof response?.status === 'number' ? response.status : null;
  let message = error instanceof Error ? error.message : 'export failed';
  let suggestion: string | null = null;
  const data = response?.data;
  try {
    const text = data instanceof Blob ? await data.text() : typeof data === 'string' ? data : null;
    const body = text ? JSON.parse(text) as { error?: unknown; suggestion?: unknown } : null;
    if (body && typeof body.error === 'string') message = body.error;
    if (body && typeof body.suggestion === 'string') suggestion = body.suggestion;
  } catch {
    // A body that is not JSON keeps the status alone.
  }
  return new HistoryExportError(message, status, suggestion);
}

export const historyExportAPI = {
  downloadAllZones: async (opts: {
    from: string;
    to: string;
    granularity: HistoryExportGranularity;
  }): Promise<void> => {
    try {
      await downloadHistoryCsv(
        '/api/history/export.csv',
        {
          scope: 'allZones',
          from: opts.from,
          to: opts.to,
          granularity: opts.granularity,
        },
        `all-zones-${opts.from}_${opts.to}-${opts.granularity}.csv`,
      );
    } catch (error) {
      throw await toHistoryExportError(error);
    }
  },
};

export const zoneExportAPI = {
  download: async (
    zoneId: number,
    opts: { from: string; to: string; granularity: ZoneExportGranularity; channels?: string[] },
  ): Promise<void> => {
    const params: Record<string, string> = {
      from: opts.from,
      to: opts.to,
      granularity: opts.granularity,
    };
    if (opts.channels?.length) params.channels = opts.channels.join(',');
    await downloadHistoryCsv(
      `/api/history/zones/${zoneId}/export.csv`,
      params,
      `zone-${zoneId}-${opts.from}_${opts.to}-${opts.granularity}.csv`,
    );
  },
};

export type IrrigationActuationStatus =
  | 'PENDING_OPEN'
  | 'RUNNING'
  | 'COMPLETED'
  | 'CANCELLED'
  | 'COMMAND_FAILED'
  | 'OPEN_TIMEOUT'
  | 'CLOSE_TIMEOUT'
  | 'UNKNOWN';

export type IrrigationTrigger =
  | 'manual'
  | 'cloud_command'
  | 'trigger_based'
  | 'one_time'
  | 'on_valve_schedule'
  | 'service_action'
  | 'unexplained';

export interface IrrigationActuation {
  expectationId: string;
  deviceEui: string;
  deviceName: string | null;
  zoneId: number | null;
  zoneName: string | null;
  commandId: string | null;
  commandedAt: string;
  commandedDurationSeconds: number;
  expectedCloseAt: string;
  observedOpenAt: string | null;
  observedCloseAt: string | null;
  estimatedGrossLiters: number | null;
  flowRateLpm: number | null;
  reconciliationState: string;
  cancelReason: string | null;
  trigger: IrrigationTrigger | null;
  commandResult: string | null;
  commandResultDetail: string | null;
  commandAppliedAt: string | null;
  /** The valve reported this run while the gateway had no internet time since its start. */
  untimedReport?: 'OPEN' | 'CLOSED' | null;
  status: IrrigationActuationStatus;
}

export interface IrrigationActuationsResponse {
  generatedAt: string;
  actuations: IrrigationActuation[];
}

export const irrigationOutcomesAPI = {
  recentActuations: (): Promise<IrrigationActuationsResponse> =>
    api.get<IrrigationActuationsResponse>('/api/irrigation/recent-actuations').then(r => r.data),
};

export const supportRequestsAPI = {
  list: async (): Promise<SupportRequest[]> =>
    api.get<SupportRequest[]>('/api/improvement-requests').then((r) => r.data),
  diagnosticsPreview: async (route?: string): Promise<SupportDiagnosticsPreview> =>
    api.get<SupportDiagnosticsPreview>('/api/improvement-requests/diagnostics-preview', { params: { route } }).then((r) => r.data),
  create: async (request: SupportRequestCreateRequest): Promise<SupportRequestCreateResponse> =>
    api.post<SupportRequestCreateResponse>('/api/improvement-requests', request).then((r) => r.data),
};

export const s2120API = {
  getZoneAssignments: async (deveui: string): Promise<Array<{ zone_id: number; zone_name: string }>> => {
    const response = await api.get(`/api/devices/${deveui}/zone-assignments`);
    return response.data;
  },
  setZoneAssignments: async (deveui: string, zoneIds: number[]): Promise<void> => {
    await api.put(`/api/devices/${deveui}/zone-assignments`, { zone_ids: zoneIds });
  },
};

// Named export for modules that take the configured axios instance directly
// (journalApi.ts). Mirrors the AgroLink source of the journal client.
export { api };

export default api;
