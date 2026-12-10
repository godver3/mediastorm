import { describe, expect, it } from 'vitest';
import {
  canCancel,
  canDelete,
  canPlay,
  displayTitle,
  durationText,
  isStricterKeep,
  keepText,
  keepSummary,
  mapDefaultKeep,
  mapKeep,
  mapRecording,
  mapRule,
  mapRuleKeep,
  matchesFilter,
  normalizedTitle,
  recordingFor,
  recordingImageUrl,
  recordingPlaybackParams,
  ruleKeepSummary,
  sameKeep,
  ruleCovers,
  seriesRuleFor,
  sizeText,
  sortRecordings,
  storageSummary,
  storageWarning,
  visibleError,
  type Recording,
  type RecordingStorage,
} from './recordings';

const rec = (over: Partial<Recording> = {}): Recording => ({
  ...mapRecording({
    id: 'r1',
    status: 'completed',
    channelId: 'c1',
    channelName: 'BBC One',
    title: 'Doctor Who',
    startAt: '2026-11-21T18:00:00Z',
    endAt: '2026-11-21T19:30:00Z',
    outputPath: '/rec/BBC One - 2026-11-21 1800-1930 - Doctor Who.ts',
  })!,
  ...over,
});

describe('recording mappers', () => {
  it('maps unknown statuses and defaults', () => {
    const r = mapRecording({ id: 'x', status: 'weird' })!;
    expect(r.status).toBe('unknown');
    expect(r.channelName).toBe('');
    expect(mapRecording({})).toBeNull();
  });

  it('maps rules with defaults', () => {
    expect(mapRule({ id: 'r', pattern: 'News' })).toEqual(
      expect.objectContaining({
        matchType: 'title',
        enabled: true,
        newOnly: false,
        allChannels: false,
      }),
    );
  });

  it('derives the title from the file name when the title is the channel', () => {
    expect(displayTitle(rec())).toBe('Doctor Who');
    expect(displayTitle(rec({ title: 'BBC One' }))).toBe('Doctor Who');
    expect(displayTitle(rec({ title: '', outputPath: undefined }))).toBe('BBC One');
    expect(displayTitle(rec({ title: 'Match+of+the+Day' }))).toBe('Match of the Day');
  });

  it('computes capabilities', () => {
    expect(canPlay(rec())).toBe(true);
    expect(canPlay(rec({ status: 'pending' }))).toBe(false);
    expect(canCancel(rec({ status: 'running' }))).toBe(true);
    expect(canDelete(rec({ status: 'pending', ruleId: 'rule' }))).toBe(false);
    expect(canDelete(rec({ status: 'pending' }))).toBe(true);
  });

  it('formats duration, size and errors', () => {
    expect(durationText(rec())).toBe('1h 30m');
    expect(sizeText(1_500_000_000)).toBe('1.5 GB');
    expect(visibleError({ error: 'recording rule paused' })).toBeUndefined();
    expect(visibleError({ error: 'ffmpeg exited' })).toBe('ffmpeg exited');
  });

  it('filters and sorts like native', () => {
    expect(matchesFilter('upcoming', rec({ status: 'pending' }))).toBe(true);
    expect(matchesFilter('history', rec({ status: 'failed' }))).toBe(true);
    expect(matchesFilter('recording', rec({ status: 'starting' }))).toBe(true);
    const sorted = sortRecordings([
      rec({ id: 'done', status: 'completed' }),
      rec({ id: 'later', status: 'pending', startAt: '2026-11-22T10:00:00Z' }),
      rec({ id: 'soon', status: 'pending', startAt: '2026-11-21T20:00:00Z' }),
      rec({ id: 'live', status: 'running' }),
    ]);
    expect(sorted.map((r) => r.id)).toEqual(['live', 'soon', 'later', 'done']);
  });

  it('hands the recording to playback.html', () => {
    expect(recordingPlaybackParams(rec({ status: 'running' }))).toEqual({
      sourcePath: 'recording:r1/recording.ts',
      mediaType: 'movie',
      title: 'Doctor Who',
      displayName: 'Doctor Who.ts',
      growingRecording: '1',
      recordingEndsAt: '2026-11-21T19:30:00Z',
    });
  });
});

describe('rule matching', () => {
  const channel = { id: 'c1', tvgId: 'bbc1.uk' };
  it('normalizes titles like the server', () => {
    expect(normalizedTitle("  Doctor Who: The Star's End! ")).toBe('doctor who the star s end');
  });

  it('matches title rules on the channel and regex rules anywhere', () => {
    const title = mapRule({ id: 't', pattern: 'doctor who', channelId: 'C1' })!;
    const regex = mapRule({ id: 'x', matchType: 'regex', pattern: '^doctor', allChannels: true })!;
    const other = mapRule({ id: 'o', pattern: 'Doctor Who', channelId: 'c2' })!;
    expect(ruleCovers(title, 'Doctor Who', channel)).toBe(true);
    expect(ruleCovers(other, 'Doctor Who', channel)).toBe(false);
    expect(ruleCovers(regex, 'Doctor Who', channel)).toBe(true);
    expect(seriesRuleFor([regex, title], 'Doctor Who', channel)?.id).toBe('t');
  });

  it('finds the active recording overlapping a programme', () => {
    const r = rec({ status: 'pending' });
    const start = Date.parse('2026-11-21T18:30:00Z');
    expect(recordingFor([r], channel, { start, stop: start + 3600_000 })?.id).toBe('r1');
    expect(
      recordingFor([r], channel, { start: start + 7200_000, stop: start + 9000_000 }),
    ).toBeUndefined();
    expect(
      recordingFor([rec({ status: 'completed' })], channel, { start, stop: start + 1 }),
    ).toBeUndefined();
  });
});

describe('recordingImageUrl', () => {
  it('asks the server for the guide image or a still, not for a recording without either', () => {
    const now = Date.parse('2026-11-21T19:00:00Z');
    const guide = recordingImageUrl(rec({ guideImage: 'https://img.example/a.jpg' }), now);
    expect(guide).toMatch(/\/live\/recordings\/r1\/image\?v=g[0-9a-z]+(&|$)/);
    // Another guide image is another URL (the server lets browsers keep a picture for long).
    expect(recordingImageUrl(rec({ guideImage: 'https://img.example/b.jpg' }), now)).not.toBe(
      guide,
    );
    expect(recordingImageUrl(rec(), now)).toMatch(
      /\/live\/recordings\/r1\/image\?v=completed(&|$)/,
    );
    expect(
      recordingImageUrl(rec({ status: 'pending', outputPath: undefined }), now),
    ).toBeUndefined();
  });

  it('renews the still of a running recording every ten minutes', () => {
    const running = rec({ status: 'running' });
    const t = Date.parse('2026-11-21T18:30:00Z');
    expect(recordingImageUrl(running, t)).toBe(recordingImageUrl(running, t + 60_000));
    expect(recordingImageUrl(running, t)).not.toBe(recordingImageUrl(running, t + 600_000));
    // A still that failed while the recording was starting is asked for again once it runs.
    expect(recordingImageUrl(rec({ status: 'starting' }), t)).not.toBe(
      recordingImageUrl(running, t),
    );
  });

  it('maps the guide image', () => {
    expect(
      mapRecording({ id: 'x', guide: { image: 'https://img.example/a.jpg' } })!.guideImage,
    ).toBe('https://img.example/a.jpg');
  });
});

describe('recording retention', () => {
  it('maps keep, protected and watched state', () => {
    const r = mapRecording({
      id: 'x',
      keep: { mode: 'latest', n: 3 },
      protected: true,
      watchedAt: '2026-11-22T10:00:00Z',
    })!;
    expect(r.keep).toEqual({ mode: 'latest', n: 3 });
    expect(r.protected).toBe(true);
    expect(r.watchedAt).toBe('2026-11-22T10:00:00Z');
    // Older servers send no keep: everything is kept.
    expect(mapRecording({ id: 'x' })!.keep).toEqual({ mode: 'all', n: 0 });
    expect(mapRule({ id: 'r', pattern: 'News' })!.keep).toEqual({ mode: 'all', n: 0 });
    expect(mapRule({ id: 'r', keep: { mode: 'days', n: 7 } })!.keep).toEqual({
      mode: 'days',
      n: 7,
    });
  });

  it('drops unknown modes and N where it means nothing', () => {
    expect(mapKeep({ mode: 'forever', n: 4 })).toEqual({ mode: 'all', n: 0 });
    expect(mapKeep({ mode: 'watched', n: 4 })).toEqual({ mode: 'watched', n: 0 });
    expect(mapKeep(null)).toEqual({ mode: 'all', n: 0 });
  });

  it('summarises keep rules', () => {
    expect(keepSummary({ mode: 'all', n: 0 })).toBe('Keeps all');
    expect(keepSummary({ mode: 'latest', n: 5 })).toBe('Keeps the latest 5');
    expect(keepSummary({ mode: 'days', n: 1 })).toBe('Keeps 1 day');
    expect(keepSummary({ mode: 'days', n: 14 })).toBe('Keeps 14 days');
    expect(keepSummary({ mode: 'space', n: 0 })).toBe('Keeps until space is needed');
  });

  it('knows which changes may delete recordings', () => {
    const all = { mode: 'all' as const, n: 0 };
    const latest = (n: number) => ({ mode: 'latest' as const, n });
    expect(isStricterKeep(all, latest(5))).toBe(true);
    expect(isStricterKeep(latest(5), latest(3))).toBe(true);
    expect(isStricterKeep(latest(3), latest(5))).toBe(false);
    expect(isStricterKeep(latest(3), all)).toBe(false);
    expect(isStricterKeep(latest(3), { mode: 'watched', n: 0 })).toBe(true);
    expect(isStricterKeep({ mode: 'space', n: 0 }, { mode: 'space', n: 0 })).toBe(false);
  });

  const storage = (over: Partial<RecordingStorage> = {}): RecordingStorage => ({
    usedBytes: 0,
    profileUsedBytes: 0,
    maxBytes: 0,
    minFreeBytes: 0,
    shortfallBytes: 0,
    freeSpaceStuck: false,
    profileOnly: false,
    defaultKeep: { mode: 'all', n: 0 },
    ...over,
  });

  it('summarises storage', () => {
    const gb = 1_000_000_000;
    expect(
      storageSummary(storage({ usedBytes: 12 * gb, maxBytes: 500 * gb, freeBytes: 80 * gb })),
    ).toBe('12.0 GB of 500 GB · 80.0 GB free');
    expect(storageSummary(storage())).toBe('0 B used');
  });

  it('says why the limits are not met', () => {
    expect(storageWarning(storage())).toBeUndefined();
    expect(storageWarning(storage({ shortfallBytes: 3_000_000_000 }))).toBe(
      '3.0 GB over the storage limits, and no other recording may be deleted for space.',
    );
    expect(storageWarning(storage({ freeSpaceStuck: true, shortfallBytes: 5 }))).toMatch(
      /Free space did not rise/,
    );
  });
});

describe('the server default keep', () => {
  it('maps a rule following the default and the keep that applies', () => {
    const rule = mapRule({
      id: 'r',
      keep: { mode: 'default' },
      effectiveKeep: { mode: 'latest', n: 4 },
    })!;
    expect(rule.keep).toEqual({ mode: 'default', n: 0 });
    expect(rule.effectiveKeep).toEqual({ mode: 'latest', n: 4 });
    const r = mapRecording({
      id: 'x',
      keep: { mode: 'default' },
      effectiveKeep: { mode: 'space' },
    })!;
    expect(r.keep).toEqual({ mode: 'default', n: 0 });
    expect(r.effectiveKeep).toEqual({ mode: 'space', n: 0 });
    // A server without effectiveKeep: a keep of its own applies, "default" keeps all.
    expect(mapRule({ id: 'r', keep: { mode: 'days', n: 7 } })!.effectiveKeep).toEqual({
      mode: 'days',
      n: 7,
    });
    expect(mapRule({ id: 'r', keep: { mode: 'default' } })!.effectiveKeep).toEqual({
      mode: 'all',
      n: 0,
    });
    // The keep that applies is never "default".
    expect(mapKeep({ mode: 'default' })).toEqual({ mode: 'all', n: 0 });
    expect(mapRuleKeep({ mode: 'default', n: 3 })).toEqual({ mode: 'default', n: 0 });
    expect(mapRuleKeep({ mode: 'latest', n: 3 })).toEqual({ mode: 'latest', n: 3 });
  });

  it('marks the default in rule rows', () => {
    expect(
      ruleKeepSummary({ keep: { mode: 'default', n: 0 }, effectiveKeep: { mode: 'latest', n: 5 } }),
    ).toBe('Keeps the latest 5 (server default)');
    expect(
      ruleKeepSummary({ keep: { mode: 'all', n: 0 }, effectiveKeep: { mode: 'all', n: 0 } }),
    ).toBe('Keeps all');
  });

  it('names keeps', () => {
    expect(keepText({ mode: 'all', n: 0 })).toBe('all recordings');
    expect(keepText({ mode: 'latest', n: 5 })).toBe('the latest 5');
    expect(keepText({ mode: 'days', n: 1 })).toBe('1 day');
    expect(keepText({ mode: 'days', n: 30 })).toBe('30 days');
    expect(keepText({ mode: 'watched', n: 0 })).toBe('until watched');
    expect(keepText({ mode: 'space', n: 0 })).toBe('until space is needed');
  });
});

describe('the server default keep of the storage report', () => {
  it('is unknown when the server does not say', () => {
    expect(mapDefaultKeep({ mode: 'days', n: 7 })).toEqual({ mode: 'days', n: 7 });
    expect(mapDefaultKeep(undefined)).toBeUndefined();
    expect(mapDefaultKeep(null)).toBeUndefined();
    expect(mapDefaultKeep({ mode: 'default' })).toBeUndefined();
    expect(sameKeep({ mode: 'latest', n: 2 }, { mode: 'latest', n: 2 })).toBe(true);
    expect(sameKeep({ mode: 'latest', n: 2 }, { mode: 'latest', n: 3 })).toBe(false);
  });
});
