import { describe, expect, it } from 'vitest';
import { blockGeometry, chunk, guideStart, halfHourTicks, HOUR, PX_PER_MIN, visibleRows } from './guide';

describe('guide math', () => {
  const t0 = Date.parse('2026-11-21T18:00:00Z');

  it('starts half an hour before the current half hour', () => {
    expect(guideStart(t0 + 20 * 60_000)).toBe(t0 - 30 * 60_000);
  });

  it('clips programme blocks to the window', () => {
    expect(blockGeometry({ start: t0 - HOUR, stop: t0 + HOUR }, t0, t0 + 2 * HOUR)).toEqual({
      left: 0,
      width: 60 * PX_PER_MIN,
    });
    expect(blockGeometry({ start: t0 - 2 * HOUR, stop: t0 - HOUR }, t0, t0 + HOUR)).toBeNull();
  });

  it('lists half-hour ticks', () => {
    expect(halfHourTicks(t0, t0 + HOUR)).toEqual([t0, t0 + 30 * 60_000]);
  });

  it('chunks', () => {
    expect(chunk([1, 2, 3], 2)).toEqual([[1, 2], [3]]);
  });
});

describe('visibleRows', () => {
  it('draws the rows in view plus overscan, starting at the top', () => {
    expect(visibleRows(0, 680, 68, 1000)).toEqual({ first: 0, last: 17 });
  });

  it('follows the scroll position', () => {
    expect(visibleRows(100 * 68, 680, 68, 1000)).toEqual({ first: 94, last: 117 });
  });

  it('keeps a full page drawn at the end of the list', () => {
    expect(visibleRows(5000 * 68, 680, 68, 1000)).toEqual({ first: 983, last: 1000 });
  });

  it('handles short and empty lists', () => {
    expect(visibleRows(0, 680, 68, 3)).toEqual({ first: 0, last: 3 });
    expect(visibleRows(0, 680, 68, 0)).toEqual({ first: 0, last: 0 });
  });
});
