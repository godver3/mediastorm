import {
  useCallback,
  useEffect,
  useLayoutEffect,
  useRef,
  useState,
  type KeyboardEvent,
  type ReactNode,
} from 'react';
import { cn } from '@/lib/cn';
import { IconButton } from './IconButton';

export interface PillTab {
  key: string | number;
  label: ReactNode;
}

export interface PillTabsProps {
  /** Accessible name of the tablist, e.g. "Seasons". */
  label: string;
  tabs: PillTab[];
  selectedIndex: number;
  onSelect: (index: number) => void;
  className?: string;
}

/** Edge width (px) that fades out when more pills are hidden on that side. */
const FADE = 40;

function prefersReducedMotion() {
  return (
    typeof window !== 'undefined' &&
    !!window.matchMedia?.('(prefers-reduced-motion: reduce)').matches
  );
}

/**
 * Single-row tablist of pill buttons (season pickers). Long rows scroll
 * horizontally: swipe on touch, arrow buttons with a mouse, ←/→/Home/End
 * on the keyboard. The selected pill is scrolled into view whenever the
 * selection changes, and the edges fade out while more pills are hidden there.
 */
export function PillTabs({ label, tabs, selectedIndex, onSelect, className }: PillTabsProps) {
  const scroller = useRef<HTMLDivElement>(null);
  const tabRefs = useRef<(HTMLButtonElement | null)[]>([]);
  const positioned = useRef(false);
  // Until the user scrolls or picks a pill, a late layout change (a web font,
  // a resize) re-centres the selection the first render aimed at.
  const touched = useRef(false);
  const selected = useRef(selectedIndex);
  selected.current = selectedIndex;
  const [canLeft, setCanLeft] = useState(false);
  const [canRight, setCanRight] = useState(false);
  // Callers rebuild the tabs array on every render; the observers follow the set of pills.
  const tabKeys = tabs.map((t) => t.key).join('|');

  const update = useCallback(() => {
    const el = scroller.current;
    if (!el) return;
    setCanLeft(el.scrollLeft > 4);
    setCanRight(el.scrollLeft + el.clientWidth < el.scrollWidth - 4);
  }, []);

  // Keep the selected pill visible: centre it when it is (partly) hidden
  // behind an edge or arrow.
  const reveal = useCallback((index: number, smooth: boolean) => {
    const el = scroller.current;
    const tab = tabRefs.current[index];
    if (!el || !tab || typeof el.scrollTo !== 'function') return;
    const box = el.getBoundingClientRect();
    const r = tab.getBoundingClientRect();
    const scrolledLeft = el.scrollLeft > 4;
    const moreRight = el.scrollLeft + el.clientWidth < el.scrollWidth - 4;
    const hiddenLeft = r.left < box.left + (scrolledLeft ? FADE : 0);
    const hiddenRight = r.right > box.right - (moreRight ? FADE : 0);
    if (!hiddenLeft && !hiddenRight) return;
    el.scrollTo({
      left: el.scrollLeft + (r.left - box.left) - (el.clientWidth - r.width) / 2,
      behavior: smooth && !prefersReducedMotion() ? 'smooth' : 'auto',
    });
  }, []);

  // The row overflows or stops overflowing when the scroller resizes or when
  // the pills change width (new labels, a late font), neither of which fires
  // a scroll event.
  useEffect(() => {
    update();
    const el = scroller.current;
    if (!el || typeof ResizeObserver === 'undefined') return;
    const ro = new ResizeObserver(() => {
      update();
      if (!touched.current) reveal(selected.current, false);
    });
    ro.observe(el);
    tabRefs.current.forEach((t) => t && ro.observe(t));
    return () => ro.disconnect();
  }, [update, reveal, tabKeys]);

  // Jump on first render, glide on later selection changes.
  useLayoutEffect(() => {
    reveal(selectedIndex, positioned.current);
    positioned.current = true;
  }, [reveal, selectedIndex, tabs.length]);

  const touch = () => {
    touched.current = true;
  };

  const page = (dir: 1 | -1) => {
    touch();
    const el = scroller.current;
    if (el)
      el.scrollBy({
        left: dir * el.clientWidth * 0.8,
        behavior: prefersReducedMotion() ? 'auto' : 'smooth',
      });
  };

  const onKey = (e: KeyboardEvent<HTMLButtonElement>, index: number) => {
    const n = tabs.length;
    let next: number;
    if (e.key === 'ArrowRight') next = (index + 1) % n;
    else if (e.key === 'ArrowLeft') next = (index - 1 + n) % n;
    else if (e.key === 'Home') next = 0;
    else if (e.key === 'End') next = n - 1;
    else return;
    e.preventDefault();
    touch();
    // reveal() does the scrolling, smoothly; focus() alone would first jump
    // the pill to the nearest edge, under the fade.
    tabRefs.current[next]?.focus({ preventScroll: true });
    onSelect(next);
  };

  const mask =
    canLeft || canRight
      ? `linear-gradient(to right, ${canLeft ? 'transparent' : '#000'} 0, #000 ${
          canLeft ? FADE : 0
        }px, #000 calc(100% - ${canRight ? FADE : 0}px), ${canRight ? 'transparent' : '#000'} 100%)`
      : undefined;

  return (
    <div className={cn('relative', className)}>
      <div
        ref={scroller}
        role="tablist"
        aria-label={label}
        onScroll={update}
        onPointerDown={touch}
        onWheel={touch}
        onTouchStart={touch}
        style={mask ? { maskImage: mask, WebkitMaskImage: mask } : undefined}
        className="no-scrollbar -mx-1 flex gap-2 overflow-x-auto overscroll-x-contain px-1 py-1"
      >
        {tabs.map((t, i) => {
          const selected = i === selectedIndex;
          // Keep the tablist reachable with Tab even without a valid selection.
          const focusable = selectedIndex >= 0 && selectedIndex < tabs.length ? selected : i === 0;
          return (
            <button
              key={t.key}
              ref={(el) => {
                tabRefs.current[i] = el;
              }}
              role="tab"
              type="button"
              aria-selected={selected}
              tabIndex={focusable ? 0 : -1}
              onKeyDown={(e) => onKey(e, i)}
              onClick={() => onSelect(i)}
              className={cn(
                'shrink-0 cursor-pointer rounded-full border px-4 py-1.5 text-sm font-medium whitespace-nowrap transition',
                'focus-visible:ring-2 focus-visible:ring-accent focus-visible:outline-none',
                selected
                  ? 'border-transparent accent-soft'
                  : 'border-line text-muted hover:bg-surface hover:text-fg',
              )}
            >
              {t.label}
            </button>
          );
        })}
      </div>
      {canLeft && (
        <IconButton
          icon="chevronLeft"
          label="Scroll left"
          size="sm"
          variant="glass"
          tabIndex={-1}
          onClick={() => page(-1)}
          className="absolute top-1/2 -left-1 -translate-y-1/2 shadow-card pointer-coarse:hidden"
        />
      )}
      {canRight && (
        <IconButton
          icon="chevronRight"
          label="Scroll right"
          size="sm"
          variant="glass"
          tabIndex={-1}
          onClick={() => page(1)}
          className="absolute top-1/2 -right-1 -translate-y-1/2 shadow-card pointer-coarse:hidden"
        />
      )}
    </div>
  );
}
