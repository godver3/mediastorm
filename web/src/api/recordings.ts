import { artworkUrl } from '@/lib/artwork';
import { apiRequest } from './client';
import type { EPGProgram, LiveChannel } from './live';

/**
 * Live TV recordings and recording rules. Mirrors native-tvos
 * StrmrTV/API/APIClient+Recordings.swift, APIClient+RecordingRules.swift,
 * RecordingModels.swift and RecordingRule+Matching.swift.
 */

export type RecordingStatus =
  'pending' | 'starting' | 'running' | 'completed' | 'cancelled' | 'failed' | 'unknown';

export interface Recording {
  id: string;
  ruleId?: string;
  status: RecordingStatus;
  channelId: string;
  tvgId?: string;
  channelName: string;
  title: string;
  description?: string;
  /** ISO strings as the server sent them (playback.html wants recordingEndsAt verbatim). */
  startAt: string;
  endAt: string;
  paddingBeforeSeconds?: number;
  paddingAfterSeconds?: number;
  /** Padding was set for this recording rather than taken from the profile / rule. */
  paddingCustom?: boolean;
  outputPath?: string;
  outputSizeBytes?: number;
  actualStartAt?: string;
  error?: string;
  /** The guide's image of the programme (the server serves it scaled, see recordingImageUrl). */
  guideImage?: string;
  /**
   * How long it is kept: its rule's keep when it was scheduled ("default" follows the server's
   * default keep), "all" for single ones.
   */
  keep?: RuleKeep;
  /** The keep that applies: keep with "default" resolved by the server. */
  effectiveKeep?: RecordingKeep;
  /** Never deleted automatically. */
  protected?: boolean;
  watchedAt?: string;
  lastPlayedAt?: string;
}

/** Which of a rule's recordings are kept (server models.RecordingKeep). */
export type KeepMode = 'all' | 'latest' | 'days' | 'watched' | 'space';

export interface RecordingKeep {
  mode: KeepMode;
  /** For latest (how many) and days (how long); 0 otherwise. */
  n: number;
}

/** A rule's keep as stored: one of its own, or "default" (it follows the server's default keep). */
export type RuleKeepMode = 'default' | KeepMode;

export interface RuleKeep {
  mode: RuleKeepMode;
  n: number;
}

export const KEEP_MODES: KeepMode[] = ['all', 'latest', 'days', 'watched', 'space'];

export const KEEP_DEFAULT: RuleKeep = { mode: 'default', n: 0 };

export const KEEP_LABELS: Record<KeepMode, string> = {
  all: 'All recordings',
  latest: 'Only the latest',
  days: 'For a number of days',
  watched: 'Until watched',
  space: 'Until space is needed',
};

/** Server limit on N for latest and days. */
export const MAX_KEEP_N = 1000;

export const KEEP_ALL: RecordingKeep = { mode: 'all', n: 0 };

/** A keep that applies (never "default"); unknown modes keep all. */
export function mapKeep(raw: unknown): RecordingKeep {
  const k = (raw ?? {}) as Record<string, unknown>;
  const mode = KEEP_MODES.includes(k.mode as KeepMode) ? (k.mode as KeepMode) : 'all';
  const n = num(k.n) ?? 0;
  return mode === 'latest' || mode === 'days' ? { mode, n } : { mode, n: 0 };
}

/** The server's default keep, or undefined when the server does not say (an older one). */
export function mapDefaultKeep(raw: unknown): RecordingKeep | undefined {
  const k = (raw ?? {}) as Record<string, unknown>;
  return KEEP_MODES.includes(k.mode as KeepMode) ? mapKeep(raw) : undefined;
}

/** A rule's (or its recordings') keep as stored, "default" included. */
export function mapRuleKeep(raw: unknown): RuleKeep {
  const k = (raw ?? {}) as Record<string, unknown>;
  return k.mode === 'default' ? KEEP_DEFAULT : mapKeep(raw);
}

/**
 * The keep that applies: the server's effectiveKeep, or, from servers without a default keep,
 * the stored keep ("default" then keeps all).
 */
function mapEffectiveKeep(raw: unknown, stored: RuleKeep): RecordingKeep {
  if (raw && typeof raw === 'object') return mapKeep(raw);
  return stored.mode === 'default' ? KEEP_ALL : (stored as RecordingKeep);
}

/** "all recordings", "the latest 5", "7 days", "until watched", … */
export function keepText(k: RecordingKeep): string {
  switch (k.mode) {
    case 'latest':
      return `the latest ${k.n}`;
    case 'days':
      return k.n === 1 ? '1 day' : `${k.n} days`;
    case 'watched':
      return 'until watched';
    case 'space':
      return 'until space is needed';
    default:
      return 'all recordings';
  }
}

/** "Keeps all", "Keeps the latest 5", "Keeps 7 days", … */
export function keepSummary(k: RecordingKeep): string {
  switch (k.mode) {
    case 'latest':
      return `Keeps the latest ${k.n}`;
    case 'days':
      return k.n === 1 ? 'Keeps 1 day' : `Keeps ${k.n} days`;
    case 'watched':
      return 'Keeps until watched';
    case 'space':
      return 'Keeps until space is needed';
    default:
      return 'Keeps all';
  }
}

/** A rule's keep that applies, marked when it is the server's default: "Keeps all (server default)". */
export function ruleKeepSummary(rule: { keep: RuleKeep; effectiveKeep: RecordingKeep }): string {
  const summary = keepSummary(rule.effectiveKeep);
  return rule.keep.mode === 'default' ? `${summary} (server default)` : summary;
}

/**
 * Whether changing the keep that applies to a rule from `from` to `to` may delete recordings the
 * old one kept (worth a confirmation: the server applies it to the rule's recordings at once).
 */
export function isStricterKeep(from: RecordingKeep, to: RecordingKeep): boolean {
  if (to.mode === 'all') return false;
  if (from.mode !== to.mode) return true;
  return (to.mode === 'latest' || to.mode === 'days') && to.n < from.n;
}

/** Whether two keeps are the same. */
export function sameKeep(a: RecordingKeep, b: RecordingKeep): boolean {
  return a.mode === b.mode && a.n === b.n;
}

export interface RecordingRule {
  id: string;
  matchType: 'title' | 'regex' | string;
  pattern: string;
  channelId?: string;
  tvgId?: string;
  channelName?: string;
  allChannels: boolean;
  enabled: boolean;
  newOnly: boolean;
  paddingBeforeSeconds: number;
  paddingAfterSeconds: number;
  /** Its keep as stored: "default" follows the server's default keep. */
  keep: RuleKeep;
  /** The keep that applies (the server's default resolved). */
  effectiveKeep: RecordingKeep;
}

export interface RecordingSettings {
  paddingBeforeSeconds: number;
  paddingAfterSeconds: number;
}

const STATUSES: RecordingStatus[] = [
  'pending',
  'starting',
  'running',
  'completed',
  'cancelled',
  'failed',
];

const str = (v: unknown) => (typeof v === 'string' && v !== '' ? v : undefined);
const num = (v: unknown) => (typeof v === 'number' && Number.isFinite(v) ? v : undefined);

export function mapRecording(raw: unknown): Recording | null {
  const r = (raw ?? {}) as Record<string, unknown>;
  const id = str(r.id);
  if (!id) return null;
  const status = STATUSES.includes(r.status as RecordingStatus)
    ? (r.status as RecordingStatus)
    : 'unknown';
  const keep = mapRuleKeep(r.keep);
  return {
    id,
    ruleId: str(r.ruleId),
    status,
    channelId: str(r.channelId) ?? '',
    tvgId: str(r.tvgId),
    channelName: str(r.channelName) ?? '',
    title: str(r.title) ?? '',
    description: str(r.description),
    startAt: str(r.startAt) ?? '',
    endAt: str(r.endAt) ?? '',
    paddingBeforeSeconds: num(r.paddingBeforeSeconds),
    paddingAfterSeconds: num(r.paddingAfterSeconds),
    paddingCustom: r.paddingCustom === true || undefined,
    outputPath: str(r.outputPath),
    outputSizeBytes: num(r.outputSizeBytes),
    actualStartAt: str(r.actualStartAt),
    error: str(r.error),
    guideImage: str((r.guide as Record<string, unknown> | undefined)?.image),
    keep,
    effectiveKeep: mapEffectiveKeep(r.effectiveKeep, keep),
    protected: r.protected === true || undefined,
    watchedAt: str(r.watchedAt),
    lastPlayedAt: str(r.lastPlayedAt),
  };
}

export function mapRule(raw: unknown): RecordingRule | null {
  const r = (raw ?? {}) as Record<string, unknown>;
  const id = str(r.id);
  if (!id) return null;
  const keep = mapRuleKeep(r.keep);
  return {
    id,
    matchType: str(r.matchType) ?? 'title',
    pattern: typeof r.pattern === 'string' ? r.pattern : '',
    channelId: str(r.channelId),
    tvgId: str(r.tvgId),
    channelName: str(r.channelName),
    allChannels: r.allChannels === true,
    enabled: r.enabled !== false,
    newOnly: r.newOnly === true,
    paddingBeforeSeconds: num(r.paddingBeforeSeconds) ?? 0,
    paddingAfterSeconds: num(r.paddingAfterSeconds) ?? 0,
    keep,
    effectiveKeep: mapEffectiveKeep(r.effectiveKeep, keep),
  };
}

// ---------- derived (native RecordingModels) ----------

export const STATUS_LABELS: Record<RecordingStatus, string> = {
  pending: 'Scheduled',
  starting: 'Starting',
  running: 'Recording',
  completed: 'Completed',
  cancelled: 'Cancelled',
  failed: 'Failed',
  unknown: 'Failed',
};

const ms = (iso: string | undefined) => {
  const t = iso ? Date.parse(iso) : NaN;
  return Number.isFinite(t) ? t : 0;
};
export const startMs = (r: Recording) => ms(r.startAt);
export const endMs = (r: Recording) => ms(r.endAt);

/** A file to play: completed, still recording, or stopped / failed part way. */
export const canPlay = (r: Recording) =>
  !!r.outputPath && ['completed', 'running', 'cancelled', 'failed'].includes(r.status);
/** Cancel a scheduled recording, or stop one in progress. */
export const canCancel = (r: Recording) => ['pending', 'starting', 'running'].includes(r.status);
/** Padding can change before it starts (both) or while recording (only the end). */
export const canEditPadding = (r: Recording) =>
  ['pending', 'starting', 'running'].includes(r.status);
/** Whether the start padding can still change (not once it has started). */
export const canEditPaddingBefore = (r: Recording) => r.status === 'pending';
/** Server limit on either padding, in seconds. */
export const MAX_PADDING_SECONDS = 3600;

/** A recording with a file can be protected from automatic deletion or marked watched. */
export const canKeepManually = (r: Recording) => canPlay(r);

/** Everything but a scheduled recording a rule made (the rule owns those). */
export const canDelete = (r: Recording) => !(r.ruleId && r.status === 'pending');

/** A short, stable hash (FNV-1a) of s, so a URL changes with what it shows. */
function shortHash(s: string): string {
  let h = 0x811c9dc5;
  for (let i = 0; i < s.length; i++) h = Math.imul(h ^ s.charCodeAt(i), 0x01000193);
  return (h >>> 0).toString(36);
}

/**
 * The recording's picture: the programme's guide image, else a still from the file
 * (undefined when it has neither yet). The URL changes with the guide image, and for a
 * still with the status and, while recording, every ten minutes (the server takes it
 * again then; a finished recording's replaces it).
 */
export function recordingImageUrl(r: Recording, now: number): string | undefined {
  if (!r.guideImage && !r.outputPath) return undefined;
  const live = r.status === 'running' || r.status === 'starting';
  const v = r.guideImage
    ? `g${shortHash(r.guideImage)}`
    : live
      ? `${r.status}-${Math.floor(now / 600_000)}`
      : r.status;
  return artworkUrl(`/api/live/recordings/${encodeURIComponent(r.id)}/image?v=${v}`);
}

const clean = (v: string) => v.replace(/\+/g, ' ').split(/\s+/).filter(Boolean).join(' ');

/** Programme title, else the one in the file name, else the channel (native displayTitle). */
export function displayTitle(r: Pick<Recording, 'title' | 'channelName' | 'outputPath'>): string {
  const channel = clean(r.channelName) || 'Recording';
  const raw = clean(r.title);
  if (raw && raw !== channel) return raw;
  const name = r.outputPath?.split('/').pop();
  if (name) {
    const stem = name.replace(/\.[^.]+$/, '');
    for (const re of [
      /^.+ - \d{4}-\d{2}-\d{2} \d{4}-\d{4} - (.+)$/i,
      /^.+ - \d{4}-\d{2}-\d{2} \d{4} - (.+)$/i,
    ]) {
      const m = stem.match(re);
      const derived = m?.[1] ? clean(m[1]) : '';
      if (derived && derived !== channel) return derived;
    }
  }
  return raw || channel;
}

/** The error worth showing (a paused or removed rule's cancellations aren't). */
export function visibleError(r: Pick<Recording, 'error'>): string | undefined {
  const e = r.error;
  if (!e || e === 'recording rule paused' || e.startsWith('cancelled because the recording rule'))
    return undefined;
  return e;
}

/** "45m", "1h 30m", "2h". */
export function durationText(r: Recording): string {
  const minutes = Math.round((endMs(r) - startMs(r)) / 60000);
  if (minutes <= 0) return '';
  if (minutes < 60) return `${minutes}m`;
  return minutes % 60 ? `${Math.floor(minutes / 60)}h ${minutes % 60}m` : `${minutes / 60}h`;
}

export function sizeText(bytes: number | undefined): string | undefined {
  if (!bytes || bytes <= 0) return undefined;
  const units = ['B', 'KB', 'MB', 'GB', 'TB'];
  let v = bytes;
  let i = 0;
  while (v >= 1000 && i < units.length - 1) {
    v /= 1000;
    i++;
  }
  return `${v >= 100 || i === 0 ? Math.round(v) : v.toFixed(1)} ${units[i]}`;
}

export const RECORDING_FILTERS = ['all', 'upcoming', 'recording', 'completed', 'history'] as const;
export type RecordingFilter = (typeof RECORDING_FILTERS)[number];

export const FILTER_LABELS: Record<RecordingFilter, string> = {
  all: 'All',
  upcoming: 'Upcoming',
  recording: 'Recording',
  completed: 'Completed',
  history: 'History',
};

export const FILTER_EMPTY: Record<RecordingFilter, string> = {
  all: 'No recordings',
  upcoming: 'Nothing scheduled',
  recording: 'Nothing recording right now',
  completed: 'No completed recordings',
  history: 'No failed or cancelled recordings',
};

export function matchesFilter(f: RecordingFilter, r: Recording): boolean {
  switch (f) {
    case 'all':
      return true;
    case 'upcoming':
      return r.status === 'pending';
    case 'recording':
      return r.status === 'starting' || r.status === 'running';
    case 'completed':
      return r.status === 'completed';
    case 'history':
      return ['failed', 'cancelled', 'unknown'].includes(r.status);
  }
}

/** In progress first, then upcoming soonest first, then the rest newest first. */
export function sortRecordings(list: Recording[]): Recording[] {
  const rank = (r: Recording) =>
    r.status === 'running' || r.status === 'starting' ? 0 : r.status === 'pending' ? 1 : 2;
  return [...list].sort((a, b) => {
    const d = rank(a) - rank(b);
    if (d) return d;
    return rank(a) === 1 ? startMs(a) - startMs(b) : startMs(b) - startMs(a);
  });
}

// ---------- rule matching (native RecordingRule+Matching) ----------

/** Lower-cased letters and digits, other runs collapsed to a space (server normalizeRecordingTitle). */
export function normalizedTitle(value: string): string {
  return value
    .toLowerCase()
    .replace(/[^\p{L}\p{Nd}]+/gu, ' ')
    .trim();
}

export function ruleCovers(
  rule: RecordingRule,
  title: string,
  channel: Pick<LiveChannel, 'id' | 'tvgId'>,
): boolean {
  const eq = (a?: string, b?: string) => !!a && !!b && a.toLowerCase() === b.toLowerCase();
  const onChannel =
    rule.allChannels || eq(rule.channelId, channel.id) || eq(rule.tvgId, channel.tvgId);
  if (!onChannel) return false;
  if (rule.matchType === 'regex') {
    try {
      return new RegExp(rule.pattern, 'i').test(title);
    } catch {
      return false;
    }
  }
  return normalizedTitle(rule.pattern) === normalizedTitle(title);
}

export function seriesRuleFor(
  rules: RecordingRule[],
  title: string,
  channel: Pick<LiveChannel, 'id' | 'tvgId'>,
): RecordingRule | undefined {
  const matches = rules.filter((r) => ruleCovers(r, title, channel));
  return matches.find((r) => r.matchType !== 'regex') ?? matches[0];
}

/** The active recording covering the programme (or now) on the channel; running ones first. */
export function recordingFor(
  recordings: Recording[],
  channel: Pick<LiveChannel, 'id'>,
  program?: Pick<EPGProgram, 'start' | 'stop'>,
  now = Date.now(),
): Recording | undefined {
  const matches = recordings.filter((r) => {
    if (r.channelId !== channel.id || !canCancel(r)) return false;
    if (program && program.stop > program.start)
      return startMs(r) < program.stop && endMs(r) > program.start;
    return startMs(r) <= now && endMs(r) > now;
  });
  return matches.find((r) => r.status === 'running') ?? matches[0];
}

export const ruleSummary = (r: RecordingRule) =>
  `“${r.pattern}” on ${r.allChannels ? 'all channels' : (r.channelName ?? 'this channel')}`;

// ---------- query keys ----------

export const recordingKeys = {
  all: (profileId: string) => ['recordings', profileId] as const,
  list: (profileId: string) => [...recordingKeys.all(profileId), 'list'] as const,
  active: (profileId: string) => [...recordingKeys.all(profileId), 'active'] as const,
  rules: (profileId: string) => [...recordingKeys.all(profileId), 'rules'] as const,
  settings: (profileId: string) => [...recordingKeys.all(profileId), 'settings'] as const,
  storage: (profileId: string) => [...recordingKeys.all(profileId), 'storage'] as const,
};

// ---------- requests ----------

const seg = encodeURIComponent;

async function getRecordings(profileId: string, status?: string, signal?: AbortSignal) {
  const raw = await apiRequest<{ recordings?: unknown[] } | null>('/live/recordings', {
    query: { profileId, status },
    signal,
  });
  return (raw?.recordings ?? []).map(mapRecording).filter((r): r is Recording => !!r);
}

export const fetchRecordings = (profileId: string, signal?: AbortSignal) =>
  getRecordings(profileId, undefined, signal);

/** Scheduled, starting and recording ones, which the guide marks. */
export const fetchActiveRecordings = (profileId: string, signal?: AbortSignal) =>
  getRecordings(profileId, 'pending,starting,running', signal);

export const cancelRecording = (profileId: string, id: string) =>
  apiRequest(`/live/recordings/${seg(id)}/cancel`, { method: 'POST', query: { profileId } });

export const deleteRecording = (profileId: string, id: string) =>
  apiRequest(`/live/recordings/${seg(id)}`, { method: 'DELETE', query: { profileId } });

export interface PaddingChoice {
  paddingBeforeSeconds?: number;
  paddingAfterSeconds?: number;
}

function recordingBody(
  profileId: string,
  channel: LiveChannel,
  title: string,
  start: number,
  stop: number,
  description?: string,
  padding?: PaddingChoice,
) {
  const body: Record<string, unknown> = {
    profileId,
    channelId: channel.id,
    channelName: channel.name,
    title,
    sourceUrl: channel.url,
    start: new Date(start).toISOString(),
    stop: new Date(stop).toISOString(),
  };
  if (channel.tvgId) body.tvgId = channel.tvgId;
  if (description) body.description = description;
  if (padding?.paddingBeforeSeconds !== undefined)
    body.paddingBeforeSeconds = padding.paddingBeforeSeconds;
  if (padding?.paddingAfterSeconds !== undefined)
    body.paddingAfterSeconds = padding.paddingAfterSeconds;
  return body;
}

/** Records one programme; without `padding` the server adds the profile's default. */
export const recordProgram = (
  profileId: string,
  program: EPGProgram,
  channel: LiveChannel,
  padding?: PaddingChoice,
) =>
  apiRequest('/live/recordings/epg', {
    method: 'POST',
    body: recordingBody(
      profileId,
      channel,
      program.title,
      program.start,
      program.stop,
      program.description,
      padding,
    ),
  });

/** Records the channel from now for `durationMs`. */
export function recordTimeBlock(
  profileId: string,
  channel: LiveChannel,
  durationMs: number,
  now = Date.now(),
) {
  return apiRequest('/live/recordings/time-block', {
    method: 'POST',
    body: recordingBody(
      profileId,
      channel,
      `${channel.name} Live Block`,
      now,
      now + durationMs,
      'Scheduled from the Live TV action menu.',
    ),
  });
}

/** Every airing of `title` on this channel (a channel-scoped title rule). */
export function recordSeries(
  profileId: string,
  title: string,
  channel: LiveChannel,
  newOnly = false,
) {
  const body: Record<string, unknown> = {
    profileId,
    matchType: 'title',
    pattern: title,
    channelId: channel.id,
    channelName: channel.name,
    newOnly,
  };
  if (channel.tvgId) body.tvgId = channel.tvgId;
  return apiRequest('/live/recording-rules', { method: 'POST', body });
}

export async function fetchRules(profileId: string, signal?: AbortSignal) {
  const raw = await apiRequest<{ rules?: unknown[] } | null>('/live/recording-rules', {
    query: { profileId },
    signal,
  });
  return (raw?.rules ?? []).map(mapRule).filter((r): r is RecordingRule => !!r);
}

/** A rule recording every guide title matching `pattern` (regex, ignoring case) on any channel. */
export const createRegexRule = (profileId: string, pattern: string) =>
  apiRequest('/live/recording-rules', {
    method: 'POST',
    body: { profileId, matchType: 'regex', pattern, allChannels: true },
  });

export interface RuleUpdate {
  enabled?: boolean;
  newOnly?: boolean;
  paddingBeforeSeconds?: number;
  paddingAfterSeconds?: number;
  keep?: RuleKeep;
}

export const updateRule = (profileId: string, id: string, patch: RuleUpdate) =>
  apiRequest(`/live/recording-rules/${seg(id)}`, {
    method: 'PUT',
    body: { profileId, ...patch },
  });

/**
 * Changes a scheduled or in-progress recording's padding. Once it has started only the
 * end padding may change (the server answers 409 otherwise).
 */
export async function updateRecordingPadding(
  profileId: string,
  id: string,
  padding: PaddingChoice,
) {
  const raw = await apiRequest<unknown>(`/live/recordings/${seg(id)}`, {
    method: 'PATCH',
    body: { profileId, ...padding },
  });
  return mapRecording(raw);
}

/** Protects a recording from automatic deletion (its rule's keep, storage limits), or lifts that. */
export async function setRecordingProtected(profileId: string, id: string, isProtected: boolean) {
  const raw = await apiRequest<unknown>(`/live/recordings/${seg(id)}`, {
    method: 'PATCH',
    body: { profileId, protected: isProtected },
  });
  return mapRecording(raw);
}

/** Marks a recording watched or unwatched ("keep until watched" rules go by it). */
export async function setRecordingWatched(profileId: string, id: string, watched: boolean) {
  const raw = await apiRequest<unknown>(`/live/recordings/${seg(id)}`, {
    method: 'PATCH',
    body: { profileId, watched },
  });
  return mapRecording(raw);
}

/** Deletes a rule; the server cancels the upcoming recordings it scheduled. */
export const deleteRule = (profileId: string, id: string) =>
  apiRequest(`/live/recording-rules/${seg(id)}`, { method: 'DELETE', query: { profileId } });

export async function fetchRecordingSettings(
  profileId: string,
  signal?: AbortSignal,
): Promise<RecordingSettings> {
  const raw = await apiRequest<Partial<RecordingSettings> | null>('/live/recording-settings', {
    query: { profileId },
    signal,
  });
  return {
    paddingBeforeSeconds: num(raw?.paddingBeforeSeconds) ?? 0,
    paddingAfterSeconds: num(raw?.paddingAfterSeconds) ?? 0,
  };
}

/** Space recordings take on the server, and its limits (0 = none); sizes in bytes. */
export interface RecordingStorage {
  usedBytes: number;
  /** This profile's share of usedBytes. */
  profileUsedBytes: number;
  /** Free space on the recordings disk, when the server can tell. */
  freeBytes?: number;
  maxBytes: number;
  minFreeBytes: number;
  /** How far the last cleanup left recordings over the limits, with nothing more it may delete. */
  shortfallBytes: number;
  /** It deleted for the free-space limit and free space did not rise; it waits until it does. */
  freeSpaceStuck: boolean;
  /** Only this profile's use (an account's view): no server totals, free space or limits. */
  profileOnly: boolean;
  /** The server's default keep, what rules set to "default" keep (undefined: not known). */
  defaultKeep?: RecordingKeep;
}

export async function fetchRecordingStorage(
  profileId: string,
  signal?: AbortSignal,
): Promise<RecordingStorage> {
  const raw = await apiRequest<Record<string, unknown> | null>('/live/recording-storage', {
    query: { profileId },
    signal,
  });
  return {
    usedBytes: num(raw?.usedBytes) ?? 0,
    profileUsedBytes: num(raw?.profileUsedBytes) ?? 0,
    freeBytes: raw?.freeKnown === true ? (num(raw.freeBytes) ?? 0) : undefined,
    maxBytes: num(raw?.maxBytes) ?? 0,
    minFreeBytes: num(raw?.minFreeBytes) ?? 0,
    shortfallBytes: num(raw?.shortfallBytes) ?? 0,
    freeSpaceStuck: raw?.freeSpaceStuck === true,
    profileOnly: raw?.profileOnly === true,
    defaultKeep: mapDefaultKeep(raw?.defaultKeep),
  };
}

/** "12 GB of 500 GB · 80 GB free" (sizes as sizeText). */
export function storageSummary(s: RecordingStorage): string {
  const used = sizeText(s.usedBytes) ?? '0 B';
  const parts = [s.maxBytes > 0 ? `${used} of ${sizeText(s.maxBytes)}` : `${used} used`];
  if (s.freeBytes !== undefined) parts.push(`${sizeText(s.freeBytes) ?? '0 B'} free`);
  return parts.join(' · ');
}

/** Why the storage limits are not met, or undefined when they are. */
export function storageWarning(s: RecordingStorage): string | undefined {
  if (s.freeSpaceStuck)
    return 'Free space did not rise after recordings were deleted for it; no more are deleted for free space until it does.';
  if (s.shortfallBytes > 0)
    return `${sizeText(s.shortfallBytes)} over the storage limits, and no other recording may be deleted for space.`;
  return undefined;
}

export const saveRecordingSettings = (profileId: string, s: RecordingSettings) =>
  apiRequest('/live/recording-settings', { method: 'PUT', body: { profileId, ...s } });

/** playback.html params for a recording (mirrors Expo NewRecordingsScreen's web handoff). */
export function recordingPlaybackParams(r: Recording) {
  const title = displayTitle(r);
  return {
    sourcePath: `recording:${r.id}/recording.ts`,
    mediaType: 'movie',
    title,
    displayName: `${title}.ts`,
    growingRecording: r.status === 'running' ? '1' : undefined,
    recordingEndsAt: r.endAt || undefined,
  };
}
