import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { sessionStore } from '@/auth/sessionStore';
import { rememberPrequeue, toSourceResult } from '@/api/playback';
import { resolvePlayback } from './resolve';

const title = { mediaType: 'series' as const, titleId: 'tmdb:tv:1', name: 'Show' };
const source = toSourceResult({ title: 'Show.S01E02.B', guid: 'b', serviceType: 'debrid' }, 3)!;
const fetchMock = vi.fn<typeof fetch>(
  async () =>
    new Response(JSON.stringify({ webdavPath: '/debrid/b.mkv' }), {
      headers: { 'Content-Type': 'application/json' },
    }),
);
const adoptions = () =>
  fetchMock.mock.calls.filter(([url]) => String(url).includes('/adopt-migration'));
const pick = (episodeNumber: number) =>
  resolvePlayback(
    { title, episode: { seasonNumber: 1, episodeNumber }, source },
    { profileId: 'p1' },
  );

beforeEach(() => {
  vi.stubGlobal('fetch', fetchMock);
  sessionStore.login({
    token: 'tok',
    expiresAt: new Date(Date.now() + 3600_000).toISOString(),
    accountId: 'acc',
    username: 'u',
    isMaster: false,
  });
  rememberPrequeue('p1', title.titleId, {
    prequeueId: 'pq1',
    status: 'ready',
    targetEpisode: { seasonNumber: 1, episodeNumber: 2 },
  });
});

afterEach(() => {
  fetchMock.mockClear();
  vi.unstubAllGlobals();
  sessionStorage.clear();
  sessionStore.logout();
});

describe('a source picked by hand', () => {
  it('replaces the stream of the prequeue Play reuses', async () => {
    await pick(2);
    expect(adoptions()).toHaveLength(1);
    const [url, init] = adoptions()[0]!;
    expect(String(url)).toContain('/playback/prequeue/pq1/adopt-migration');
    expect(init?.keepalive).toBe(true);
    expect(JSON.parse(String(init?.body))).toEqual({
      streamPath: '/debrid/b.mkv',
      result: source.raw,
      selectedResultIndex: 3,
    });
  });

  it("leaves another episode's prequeue alone", async () => {
    await pick(3);
    expect(adoptions()).toHaveLength(0);
  });
});
