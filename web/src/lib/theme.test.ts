import { describe, expect, it } from 'vitest';
import { applyAccent, applyTheme, getTheme, normalizeHex } from './theme';

describe('theme', () => {
  it('normalises hex colours', () => {
    expect(normalizeHex('FF00aa')).toBe('#ff00aa');
    expect(normalizeHex('red')).toBeNull();
  });
  it('overrides the accent, and clears it back to the theme accent', () => {
    const style = document.documentElement.style;
    applyAccent('#3f66ff');
    expect(style.getPropertyValue('--accent')).toBe('#3f66ff');
    expect(style.getPropertyValue('--accent-contrast')).toBe('#ffffff');
    applyAccent('#f5b400');
    expect(style.getPropertyValue('--accent-contrast')).toBe('#111111');
    applyAccent('nope');
    expect(style.getPropertyValue('--accent')).toBe('');
    expect(localStorage.getItem('mediastorm.accent')).toBeNull();
  });
  it('applies and remembers the theme', () => {
    expect(getTheme()).toBe('midnight');
    applyTheme('light');
    expect(document.documentElement.dataset.theme).toBe('light');
    expect(getTheme()).toBe('light');
    localStorage.setItem('mediastorm.theme', 'bogus');
    expect(getTheme()).toBe('midnight');
  });
});
