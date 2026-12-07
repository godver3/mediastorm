/** Time math for the Live TV guide grid. */

export const HALF_HOUR = 30 * 60_000;
export const HOUR = 60 * 60_000;

/** Width of one minute in the guide, px. */
export const PX_PER_MIN = 6;
/** Hours shown in the guide from its start. */
export const GUIDE_HOURS = 12;

export const floorHalfHour = (t: number) => Math.floor(t / HALF_HOUR) * HALF_HOUR;

/** The guide starts half an hour before the current half hour (native guideBase). */
export const guideStart = (now: number) => floorHalfHour(now) - HALF_HOUR;

export const xFor = (t: number, start: number) => ((t - start) / 60_000) * PX_PER_MIN;

/** Left/width of a programme block clipped to [start, end]; null when outside. */
export function blockGeometry(
  p: { start: number; stop: number },
  start: number,
  end: number,
): { left: number; width: number } | null {
  const s = Math.max(p.start, start);
  const e = Math.min(p.stop, end);
  if (e <= s) return null;
  return { left: xFor(s, start), width: xFor(e, start) - xFor(s, start) };
}

/** Half-hour ticks in [start, end). */
export function halfHourTicks(start: number, end: number): number[] {
  const out: number[] = [];
  for (let t = floorHalfHour(start); t < end; t += HALF_HOUR) if (t >= start) out.push(t);
  return out;
}

export const formatClock = (t: number) =>
  new Date(t).toLocaleTimeString([], { hour: 'numeric', minute: '2-digit' });

export function formatRange(start: number, stop: number) {
  return `${formatClock(start)} – ${formatClock(stop)}`;
}

/** "Today", "Tomorrow", or a short weekday + date. */
export function formatDay(t: number, now = Date.now()): string {
  const d = new Date(t);
  const today = new Date(now);
  const startOf = (x: Date) => new Date(x.getFullYear(), x.getMonth(), x.getDate()).getTime();
  const diff = Math.round((startOf(d) - startOf(today)) / 86_400_000);
  if (diff === 0) return 'Today';
  if (diff === 1) return 'Tomorrow';
  if (diff === -1) return 'Yesterday';
  return d.toLocaleDateString([], { weekday: 'short', month: 'short', day: 'numeric' });
}

/** Rows drawn above and below the visible ones. */
const ROW_OVERSCAN = 6;

/** Rows [first, last) to draw for a scroll position, kept inside the list. */
export function visibleRows(
  scrollTop: number,
  viewport: number,
  rowHeight: number,
  count: number,
): { first: number; last: number } {
  const rows = Math.ceil(viewport / rowHeight) + 1;
  const top = Math.min(Math.max(0, Math.floor(scrollTop / rowHeight)), Math.max(0, count - rows));
  return {
    first: Math.max(0, top - ROW_OVERSCAN),
    last: Math.min(count, top + rows + ROW_OVERSCAN),
  };
}

/** Split into chunks of `size`. */
export function chunk<T>(items: T[], size: number): T[][] {
  const out: T[][] = [];
  for (let i = 0; i < items.length; i += size) out.push(items.slice(i, i + size));
  return out;
}

/** Hours one Earlier / Later page moves the guide window by. */
export const GUIDE_PAGE_HOURS = 6;

/** How far ahead the guide scrolls (the server keeps up to 14 days for HDHomeRun). */
export const GUIDE_AHEAD = 14 * 24 * HOUR;
/** How far back the guide scrolls at least; further when catch-up reaches further. */
export const GUIDE_BACK = 24 * HOUR;

/** The earliest guide start: as far as catch-up reaches, and at least a day back. */
export const earliestGuideStart = (now: number, history: number) =>
  floorHalfHour(now - Math.max(history, GUIDE_BACK));

/** The latest guide start: its window ends GUIDE_AHEAD from now. */
export const latestGuideStart = (now: number) => guideStart(now) + GUIDE_AHEAD - GUIDE_HOURS * HOUR;

/** The guide start one page earlier (dir -1) or later (dir 1), kept within the bounds above. */
export function shiftGuideStart(start: number, dir: 1 | -1, now: number, history: number): number {
  const next = start + dir * GUIDE_PAGE_HOURS * HOUR;
  return Math.min(Math.max(next, earliestGuideStart(now, history)), latestGuideStart(now));
}

/** The guide can page back from `start`. */
export const canPageEarlier = (start: number, now: number, history: number) =>
  start > earliestGuideStart(now, history);

/** The guide can page forward from `start`. */
export const canPageLater = (start: number, now: number) => start < latestGuideStart(now);
