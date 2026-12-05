import { afterEach, describe, expect, it, vi } from 'vitest';
import { sessionStore } from '@/auth/sessionStore';
import { startPrequeue } from './playback';

afterEach(() => {
  vi.unstubAllGlobals();
  sessionStore.logout();
});

describe('startPrequeue', () => {
  it('declares the video codecs the browser plays, for servers that never transcode video', async () => {
    vi.stubGlobal('MediaSource', {
      isTypeSupported: (type: string) => type.includes('avc1') || type.includes('av01'),
    });
    const fetchMock = vi.fn<typeof fetch>(async () =>
      new Response(JSON.stringify({ prequeueId: 'pq', status: 'queued' }), {
        status: 200,
        headers: { 'Content-Type': 'application/json' },
      }),
    );
    vi.stubGlobal('fetch', fetchMock);
    sessionStore.login({ token: 'tok', expiresAt: new Date(Date.now() + 3600_000).toISOString(), accountId: 'acc', username: 'u', isMaster: false });

    await startPrequeue('p1', { titleId: 'tmdb:movie:675', titleName: 'Movie', mediaType: 'movie' });

    const call = fetchMock.mock.calls.find(([url]) => String(url).includes('/playback/prequeue'));
    const body = JSON.parse(String(call?.[1]?.body));
    // HEVC needs Main 10 as well, which this browser lacks.
    expect(body.copyVideoCodecs).toEqual(['h264', 'av1']);
    expect(body.skipHLS).toBe(true);
  });
});
