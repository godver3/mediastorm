import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { render, screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import type { ReactNode } from 'react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import type { EPGProgram, LiveChannel } from '@/api/live';
import { HOUR } from '@/lib/guide';
import { GuideGrid } from './GuideGrid';
import { LiveActionDialog } from './LiveActionDialog';
import { StremioSourcePicker } from './StremioSourcePicker';
import type { useRecordActions } from './useLiveActions';

const now = Date.parse('2026-11-21T18:10:00Z');
const catchupChannel: LiveChannel = {
  id: 'cu:1',
  name: 'Catch-up Test',
  url: 'http://provider/live/1.ts',
  tvgId: 'cu1',
  catchup: { days: 2 },
};
const stremio: LiveChannel = {
  id: 'st:1',
  name: 'Sports 1',
  url: 'https://addon.example/stream/tv/sports1.json',
};
const past: EPGProgram = {
  title: 'Morning News',
  start: now - 3 * HOUR,
  stop: now - 2 * HOUR,
  isNew: false,
  isRerun: false,
};
const actions = { isPending: false, mutate: vi.fn() } as unknown as ReturnType<
  typeof useRecordActions
>;

const wrap = (ui: ReactNode) =>
  render(
    <QueryClientProvider
      client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}
    >
      {ui}
    </QueryClientProvider>,
  );

const dialogProps = {
  onClose: () => {},
  now,
  recordings: [],
  rules: [],
  profileId: 'p1',
  favorite: false,
  hidden: false,
  epgEnabled: true,
  onTune: () => {},
  onToggleFavorite: () => {},
  onToggleHidden: () => {},
  actions,
};

afterEach(() => vi.restoreAllMocks());

describe('LiveActionDialog parity', () => {
  it('offers catch-up for a past programme in the archive', async () => {
    const onReplay = vi.fn();
    render(
      <LiveActionDialog
        {...dialogProps}
        target={{ channel: catchupChannel, program: past }}
        onReplay={onReplay}
      />,
    );
    await userEvent.click(screen.getByRole('button', { name: 'Watch from catch-up' }));
    expect(onReplay).toHaveBeenCalledWith(catchupChannel, past);
  });

  it('explains when a past programme cannot be replayed', () => {
    render(
      <LiveActionDialog
        {...dialogProps}
        target={{ channel: { ...catchupChannel, catchup: undefined }, program: past }}
        onReplay={() => {}}
      />,
    );
    expect(screen.queryByRole('button', { name: /catch-up/ })).toBeNull();
    expect(screen.getByText(/no catch-up/)).toBeTruthy();
  });

  it('offers Choose source on a Stremio channel menu only', async () => {
    const onChooseSource = vi.fn();
    const { unmount } = render(
      <LiveActionDialog
        {...dialogProps}
        target={{ channel: stremio }}
        onChooseSource={onChooseSource}
      />,
    );
    await userEvent.click(screen.getByRole('button', { name: 'Choose source' }));
    expect(onChooseSource).toHaveBeenCalledWith(stremio);
    unmount();
    render(
      <LiveActionDialog
        {...dialogProps}
        target={{ channel: catchupChannel }}
        onChooseSource={onChooseSource}
      />,
    );
    expect(screen.queryByRole('button', { name: 'Choose source' })).toBeNull();
  });
});

describe('LiveActionDialog padding', () => {
  const upcoming: EPGProgram = {
    title: 'Evening Film',
    start: now + HOUR,
    stop: now + 3 * HOUR,
    isNew: false,
    isRerun: false,
  };

  it('keeps Record one click and offers custom padding from the profile default', async () => {
    const mutate = vi.fn();
    const acts = { isPending: false, mutate } as unknown as typeof actions;
    vi.spyOn(globalThis, 'fetch').mockResolvedValue(
      new Response(JSON.stringify({ paddingBeforeSeconds: 120, paddingAfterSeconds: 600 }), {
        headers: { 'Content-Type': 'application/json' },
      }),
    );
    wrap(
      <LiveActionDialog
        {...dialogProps}
        actions={acts}
        target={{ channel: catchupChannel, program: upcoming }}
      />,
    );
    await userEvent.click(screen.getByRole('button', { name: 'Record once' }));
    expect(mutate.mock.calls[0]?.[0]).toEqual({
      kind: 'record',
      program: upcoming,
      channel: catchupChannel,
    });
    await userEvent.click(screen.getByRole('button', { name: 'Record with custom padding…' }));
    await waitFor(() => expect(screen.queryByText(/Loading default/)).toBeNull());
    const after = await screen.findByLabelText(/End late/);
    expect((screen.getByLabelText(/Start early/) as HTMLInputElement).value).toBe('2');
    expect((after as HTMLInputElement).value).toBe('10');
    await userEvent.clear(after);
    await userEvent.type(after, '30');
    await userEvent.click(screen.getByRole('button', { name: 'Record' }));
    expect(mutate.mock.calls[1]?.[0]).toMatchObject({
      kind: 'record',
      padding: { paddingBeforeSeconds: 120, paddingAfterSeconds: 1800 },
    });
  });

  it('edits only the end padding of a recording in progress', async () => {
    const mutate = vi.fn();
    const acts = { isPending: false, mutate } as unknown as typeof actions;
    const airing = { ...upcoming, start: now - HOUR, stop: now + HOUR };
    const recording = {
      id: 'r1',
      status: 'running' as const,
      channelId: catchupChannel.id,
      channelName: catchupChannel.name,
      title: airing.title,
      startAt: new Date(airing.start).toISOString(),
      endAt: new Date(airing.stop).toISOString(),
      paddingBeforeSeconds: 60,
      paddingAfterSeconds: 300,
    };
    wrap(
      <LiveActionDialog
        {...dialogProps}
        actions={acts}
        recordings={[recording]}
        target={{ channel: catchupChannel, program: airing }}
      />,
    );
    await userEvent.click(screen.getByRole('button', { name: 'Edit recording padding' }));
    expect((screen.getByLabelText(/Start early/) as HTMLInputElement).disabled).toBe(true);
    await userEvent.click(screen.getByRole('button', { name: 'Save padding' }));
    expect(mutate.mock.calls[0]?.[0]).toEqual({
      kind: 'padding',
      recording,
      padding: { paddingAfterSeconds: 300 },
    });
  });
});

describe('StremioSourcePicker', () => {
  it('lists the addon streams and picks one', async () => {
    vi.spyOn(globalThis, 'fetch').mockResolvedValue(
      new Response(
        JSON.stringify({
          streams: [
            { index: 0, label: 'Feed A 1080p' },
            { index: 3, label: 'Feed B 720p' },
          ],
        }),
        { status: 200, headers: { 'content-type': 'application/json' } },
      ),
    );
    const onPick = vi.fn();
    wrap(
      <StremioSourcePicker profileId="p1" channel={stremio} onClose={() => {}} onPick={onPick} />,
    );
    await waitFor(() => expect(screen.getByText('Feed B 720p')).toBeTruthy());
    await userEvent.click(screen.getByText('Feed B 720p'));
    expect(onPick).toHaveBeenCalledWith(stremio, expect.objectContaining({ index: 3 }));
  });
});

describe('GuideGrid catch-up paging', () => {
  it('moves the window back at the left edge and marks replayable programmes', async () => {
    const onShift = vi.fn();
    const start = now - 6 * HOUR;
    render(
      <GuideGrid
        channels={[catchupChannel]}
        schedules={{ cu1: [past] }}
        scheduleLoading={false}
        start={start}
        now={now}
        favorites={[]}
        recordings={[]}
        tuningId={null}
        onTune={() => {}}
        onProgram={() => {}}
        onChannelMenu={() => {}}
        canEarlier
        onShift={onShift}
      />,
    );
    expect(screen.getByLabelText('Catch-up available')).toBeTruthy();
    await userEvent.click(screen.getByRole('button', { name: 'Earlier' }));
    expect(onShift).toHaveBeenCalledWith(-1);
  });
});
