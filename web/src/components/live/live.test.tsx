import { fireEvent, render, screen } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { describe, expect, it, vi } from 'vitest';
import type { EPGProgram, LiveChannel } from '@/api/live';
import { mapRecording } from '@/api/recordings';
import { RecordingRow } from '@/components/recordings/RecordingRow';
import { HOUR } from '@/lib/guide';
import { GuideGrid } from './GuideGrid';

const now = Date.parse('2026-11-21T18:10:00Z');
const start = Date.parse('2026-11-21T17:30:00Z');
const channel: LiveChannel = { id: 'c1', name: 'BBC One', url: 'u', tvgId: 'bbc1' };
const prog = (title: string, s: number, e: number): EPGProgram => ({
  title,
  start: s,
  stop: e,
  isNew: false,
  isRerun: false,
});

describe('GuideGrid', () => {
  it('renders programme blocks and routes clicks', async () => {
    const onProgram = vi.fn();
    const onTune = vi.fn();
    render(
      <GuideGrid
        channels={[channel]}
        schedules={{
          bbc1: [
            prog('News', start, now + 20 * 60_000),
            prog('Film', now + 20 * 60_000, now + 2 * HOUR),
          ],
        }}
        scheduleLoading={false}
        start={start}
        now={now}
        favorites={[]}
        recordings={[]}
        tuningId={null}
        onTune={onTune}
        onProgram={onProgram}
        onChannelMenu={() => {}}
      />,
    );
    await userEvent.click(screen.getByText('Film'));
    expect(onProgram).toHaveBeenCalledWith(channel, expect.objectContaining({ title: 'Film' }));
    await userEvent.click(screen.getByRole('button', { name: 'Watch BBC One' }));
    expect(onTune).toHaveBeenCalledWith(channel);
  });

  it('shows an empty row without guide data', () => {
    render(
      <GuideGrid
        channels={[channel]}
        schedules={{ bbc1: [] }}
        scheduleLoading={false}
        start={start}
        now={now}
        favorites={[]}
        recordings={[]}
        tuningId={null}
        onTune={() => {}}
        onProgram={() => {}}
        onChannelMenu={() => {}}
      />,
    );
    expect(screen.getByText('No guide data')).toBeInTheDocument();
  });
});

describe('GuideGrid row virtualisation', () => {
  const many: LiveChannel[] = Array.from({ length: 500 }, (_, i) => ({
    id: `c${i}`,
    name: `Channel ${i}`,
    url: 'u',
    tvgId: `t${i}`,
  }));

  it('draws only the visible channels and reports them', () => {
    const onRows = vi.fn();
    render(
      <GuideGrid
        channels={many}
        schedules={{}}
        scheduleLoading={false}
        start={start}
        now={now}
        favorites={[]}
        recordings={[]}
        tuningId={null}
        onTune={() => {}}
        onProgram={() => {}}
        onChannelMenu={() => {}}
        onRows={onRows}
      />,
    );
    expect(screen.getByRole('button', { name: 'Watch Channel 0' })).toBeInTheDocument();
    expect(screen.queryByRole('button', { name: 'Watch Channel 499' })).toBeNull();
    const [first, last] = onRows.mock.calls.at(-1)!;
    expect(first).toBe(0);
    expect(last).toBeLessThan(many.length);

    const scroller = screen.getByLabelText('Guide timeline, use arrow keys to scroll');
    Object.defineProperty(scroller, 'scrollTop', { value: 400 * 68, configurable: true });
    fireEvent.scroll(scroller);
    expect(screen.getByRole('button', { name: 'Watch Channel 400' })).toBeInTheDocument();
    expect(screen.queryByRole('button', { name: 'Watch Channel 0' })).toBeNull();
    expect(onRows.mock.calls.at(-1)![0]).toBeGreaterThan(0);
  });
});

describe('RecordingRow', () => {
  it('offers play and delete for a completed recording', async () => {
    const r = mapRecording({
      id: 'r1',
      status: 'completed',
      channelName: 'BBC One',
      title: 'Doctor Who',
      startAt: '2026-11-21T18:00:00Z',
      endAt: '2026-11-21T19:00:00Z',
      outputPath: '/x.ts',
    })!;
    const onPlay = vi.fn();
    const onDelete = vi.fn();
    render(
      <RecordingRow
        recording={r}
        now={now}
        onPlay={onPlay}
        onCancel={() => {}}
        onDelete={onDelete}
      />,
    );
    await userEvent.click(screen.getByRole('button', { name: 'Play' }));
    expect(onPlay).toHaveBeenCalledWith(r);
    await userEvent.click(screen.getByRole('button', { name: 'Delete Doctor Who' }));
    expect(onDelete).toHaveBeenCalled();
    expect(screen.queryByRole('button', { name: 'Stop' })).toBeNull();
  });

  it('shows the picture, the channel tile when it fails, and tries again with a new URL', () => {
    const rec = (status: string) =>
      mapRecording({
        id: 'r1',
        status,
        channelName: 'BBC One',
        title: 'Doctor Who',
        startAt: '2026-11-21T18:00:00Z',
        endAt: '2026-11-21T19:00:00Z',
        outputPath: '/x.ts',
      })!;
    const props = { now, onPlay: () => {}, onCancel: () => {}, onDelete: () => {} };
    const { container, rerender } = render(<RecordingRow recording={rec('running')} {...props} />);
    const img = container.querySelector('img')!;
    expect(img.getAttribute('src')).toMatch(/\/live\/recordings\/r1\/image\?v=running-/);
    fireEvent.error(img);
    expect(container.querySelector('img')).toBeNull();
    expect(screen.getByText('BBC One')).toBeInTheDocument();
    rerender(<RecordingRow recording={rec('completed')} {...props} />);
    expect(container.querySelector('img')?.getAttribute('src')).toMatch(/\?v=completed/);
  });
});

describe('RecordingRow retention', () => {
  const completed = (extra: Record<string, unknown> = {}) =>
    mapRecording({
      id: 'r1',
      status: 'completed',
      channelName: 'BBC One',
      title: 'Doctor Who',
      startAt: '2026-11-21T18:00:00Z',
      endAt: '2026-11-21T19:00:00Z',
      outputPath: '/x.ts',
      ...extra,
    })!;
  const props = { now, onPlay: () => {}, onCancel: () => {}, onDelete: () => {} };

  it('protects and marks watched', async () => {
    const onToggleProtected = vi.fn();
    const onToggleWatched = vi.fn();
    const r = completed();
    render(
      <RecordingRow
        recording={r}
        {...props}
        onToggleProtected={onToggleProtected}
        onToggleWatched={onToggleWatched}
      />,
    );
    await userEvent.click(screen.getByRole('button', { name: 'Protect Doctor Who' }));
    expect(onToggleProtected).toHaveBeenCalledWith(r);
    await userEvent.click(screen.getByRole('button', { name: 'Mark watched: Doctor Who' }));
    expect(onToggleWatched).toHaveBeenCalledWith(r);
    expect(screen.queryByText('Protected')).toBeNull();
  });

  it('shows protected and watched state', () => {
    render(
      <RecordingRow
        recording={completed({ protected: true, watchedAt: '2026-11-21T20:00:00Z' })}
        {...props}
        onToggleProtected={() => {}}
        onToggleWatched={() => {}}
      />,
    );
    expect(screen.getByText('Protected')).toBeInTheDocument();
    expect(screen.getByText('Watched')).toBeInTheDocument();
    expect(screen.getByRole('button', { name: 'Unprotect Doctor Who' })).toHaveAttribute(
      'aria-pressed',
      'true',
    );
    expect(screen.getByRole('button', { name: 'Mark unwatched: Doctor Who' })).toBeInTheDocument();
  });

  it('offers neither for a scheduled recording', () => {
    render(
      <RecordingRow
        recording={completed({ status: 'pending', outputPath: '' })}
        {...props}
        onToggleProtected={() => {}}
        onToggleWatched={() => {}}
      />,
    );
    expect(screen.queryByRole('button', { name: /Protect/ })).toBeNull();
    expect(screen.queryByRole('button', { name: /watched/ })).toBeNull();
  });
});
