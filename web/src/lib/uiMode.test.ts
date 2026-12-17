import { describe, expect, it } from 'vitest';
import { applyUiMode, getUiMode } from './uiMode';

describe('UI mode', () => {
  it('defaults to the current layout and rejects unknown values', () => {
    localStorage.removeItem('mediastorm.uiMode');
    expect(getUiMode()).toBe('default');
    localStorage.setItem('mediastorm.uiMode', 'unknown');
    expect(getUiMode()).toBe('default');
  });

  it('applies and remembers the Plex-inspired layout', () => {
    applyUiMode('plex');
    expect(document.documentElement.dataset.uiMode).toBe('plex');
    expect(getUiMode()).toBe('plex');

    applyUiMode('default');
    expect(document.documentElement.hasAttribute('data-ui-mode')).toBe(false);
    expect(getUiMode()).toBe('default');
  });
});
