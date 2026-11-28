import { render, screen } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { useState } from 'react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { PillTabs } from './PillTabs';

const tabs = Array.from({ length: 27 }, (_, i) => ({ key: i + 1, label: `Season ${i + 1}` }));

function Harness({ initial = 0 }: { initial?: number }) {
  const [sel, setSel] = useState(initial);
  return <PillTabs label="Seasons" tabs={tabs} selectedIndex={sel} onSelect={setSel} />;
}

const scrollTo = vi.fn();
const scrollBy = vi.fn();

// jsdom has no layout: the row is 400px wide and each 100px pill (+8px gap)
// sits at its index.
function mockLayout() {
  vi.spyOn(HTMLElement.prototype, 'getBoundingClientRect').mockImplementation(function (
    this: HTMLElement,
  ) {
    if (this.getAttribute('role') === 'tablist') return new DOMRect(0, 0, 400, 40);
    const i = Number(this.textContent?.replace('Season ', '')) - 1;
    return new DOMRect(i * 108, 0, 100, 40);
  });
  vi.spyOn(HTMLElement.prototype, 'clientWidth', 'get').mockReturnValue(400);
  vi.spyOn(HTMLElement.prototype, 'scrollWidth', 'get').mockReturnValue(27 * 108 - 8);
}

describe('PillTabs', () => {
  beforeEach(() => {
    Object.defineProperty(HTMLElement.prototype, 'scrollTo', {
      configurable: true,
      value: scrollTo,
    });
    Object.defineProperty(HTMLElement.prototype, 'scrollBy', {
      configurable: true,
      value: scrollBy,
    });
  });
  afterEach(() => {
    vi.restoreAllMocks();
    scrollTo.mockReset();
    scrollBy.mockReset();
    delete (HTMLElement.prototype as { scrollTo?: unknown }).scrollTo;
    delete (HTMLElement.prototype as { scrollBy?: unknown }).scrollBy;
  });

  it('renders every tab with roving tabindex on the selected one', () => {
    render(<Harness initial={17} />);
    expect(screen.getByRole('tablist', { name: 'Seasons' })).toBeInTheDocument();
    expect(screen.getAllByRole('tab')).toHaveLength(27);
    const selected = screen.getByRole('tab', { name: 'Season 18', selected: true });
    expect(selected).toHaveAttribute('tabindex', '0');
    expect(screen.getByRole('tab', { name: 'Season 27' })).toHaveAttribute('tabindex', '-1');
  });

  it('moves focus and selection with arrow, Home and End keys', async () => {
    const user = userEvent.setup();
    render(<Harness />);
    await user.click(screen.getByRole('tab', { name: 'Season 1' }));
    await user.keyboard('{End}');
    expect(screen.getByRole('tab', { name: 'Season 27', selected: true })).toHaveFocus();
    await user.keyboard('{ArrowRight}');
    expect(screen.getByRole('tab', { name: 'Season 1', selected: true })).toHaveFocus();
    await user.keyboard('{ArrowLeft}{ArrowLeft}');
    expect(screen.getByRole('tab', { name: 'Season 26', selected: true })).toHaveFocus();
    await user.keyboard('{Home}');
    expect(screen.getByRole('tab', { name: 'Season 1', selected: true })).toHaveFocus();
  });

  it('scrolls a selected tab that is hidden past the edge into the middle', () => {
    mockLayout();
    render(<Harness initial={17} />);
    expect(scrollTo).toHaveBeenCalledTimes(1);
    expect(scrollTo).toHaveBeenCalledWith({ left: 17 * 108 - 150, behavior: 'auto' });
  });

  it('leaves the scroll position alone when the selected tab is visible', () => {
    mockLayout();
    render(<Harness initial={1} />);
    expect(scrollTo).not.toHaveBeenCalled();
  });

  it('glides to a hidden tab selected later', async () => {
    const user = userEvent.setup();
    mockLayout();
    render(<Harness initial={0} />);
    await user.click(screen.getByRole('tab', { name: 'Season 18' }));
    expect(scrollTo).toHaveBeenCalledTimes(1);
    expect(scrollTo).toHaveBeenCalledWith({ left: 17 * 108 - 150, behavior: 'smooth' });
  });

  it('shows a scroll button only towards the hidden side and pages the row', async () => {
    const user = userEvent.setup();
    mockLayout();
    render(<Harness />);
    expect(screen.queryByRole('button', { name: 'Scroll left' })).not.toBeInTheDocument();
    await user.click(screen.getByRole('button', { name: 'Scroll right' }));
    expect(scrollBy).toHaveBeenCalledWith({ left: 320, behavior: 'smooth' });
  });

  it('shows no scroll buttons when every tab fits', () => {
    render(
      <PillTabs label="Seasons" tabs={tabs.slice(0, 2)} selectedIndex={0} onSelect={() => {}} />,
    );
    expect(screen.queryByRole('button', { name: /Scroll/ })).not.toBeInTheDocument();
  });

  it('keeps the tablist reachable without a valid selection', () => {
    render(<PillTabs label="Seasons" tabs={tabs} selectedIndex={-1} onSelect={() => {}} />);
    expect(screen.getByRole('tab', { name: 'Season 1' })).toHaveAttribute('tabindex', '0');
  });
});
