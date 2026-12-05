import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { sessionStore } from '@/auth/sessionStore';
import { resetBrowserVideoCache, startPrequeue } from './playback';

const fetchMock = vi.fn<typeof fetch>(async () =>
  new Response(JSON.stringify({ prequeueId: 'pq', status: 'queued' }), {
    status: 200,
    headers: { 'Content-Type': 'application/json' },
  }),
);

beforeEach(() => {
  resetBrowserVideoCache();
  vi.stubGlobal('fetch', fetchMock);
  sessionStore.login({
    token: 'tok',
    expiresAt: new Date(Date.now() + 3600_000).toISOString(),
    accountId: 'acc',
    username: 'u',
    isMaster: false,
  });
});

afterEach(() => {
  fetchMock.mockClear();
  vi.unstubAllGlobals();
  sessionStore.logout();
});

async function prequeueBody() {
  await startPrequeue('p1', { titleId: 'tmdb:movie:675', titleName: 'Movie', mediaType: 'movie' });
  const call = fetchMock.mock.calls.find(([url]) => String(url).includes('/playback/prequeue'));
  return JSON.parse(String(call?.[1]?.body));
}

describe('startPrequeue', () => {
  it('declares the video the browser plays as it is', async () => {
    vi.stubGlobal('MediaSource', {
      isTypeSupported: (type: string) => type.includes('avc1') || type.includes('av01'),
    });
    vi.stubGlobal('navigator', { userAgent: 'Mozilla/5.0 (Windows NT 10.0; Win64; x64) Chrome/130.0 Safari/537.36' });
    const body = await prequeueBody();
    // HEVC needs Main 10 as well, which this browser lacks.
    expect(body.copyVideoCodecs).toEqual(['h264', 'av1']);
    // Desktop Chromium tone maps HDR itself.
    expect(body.copyVideoHdr).toBe(true);
    expect(body.skipHLS).toBe(true);
  });

  it('offers HDR only where the browser shows it', async () => {
    vi.stubGlobal('MediaSource', { isTypeSupported: () => true });
    vi.stubGlobal('navigator', { userAgent: 'Mozilla/5.0 (Windows NT 10.0; rv:133.0) Gecko/20100101 Firefox/133.0' });
    const body = await prequeueBody();
    expect(body.copyVideoCodecs).toEqual(['h264', 'hevc', 'av1']);
    expect(body.copyVideoHdr).toBe(false);
  });

  it('falls back to canPlayType, and sends nothing when no codec plays', async () => {
    vi.stubGlobal('MediaSource', undefined);
    const canPlay = vi.spyOn(HTMLVideoElement.prototype, 'canPlayType').mockReturnValue('');
    const body = await prequeueBody();
    expect(canPlay).toHaveBeenCalled();
    expect(body).not.toHaveProperty('copyVideoCodecs');
    expect(body).not.toHaveProperty('copyVideoHdr');
    canPlay.mockRestore();
  });
});
