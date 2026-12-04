const HEX = /^#?([0-9a-f]{6})$/i;

/** The brand amber the native clients use (Android TV Theme.kt Accent, tvOS tint). */
export const DEFAULT_ACCENT = '#f5b400';

/** Normalise '#RRGGBB' / 'RRGGBB'; returns null for anything else. */
export function normalizeHex(value: string | undefined | null): string | null {
  const match = value?.trim().match(HEX);
  return match ? `#${match[1]!.toLowerCase()}` : null;
}

/**
 * Colour themes, shared with /admin and /account. Palettes live in
 * backend/handlers/static/themes.css; keep ids in sync with it and themes.js there.
 */
export const THEMES = [
  { id: 'midnight', label: 'Midnight', swatch: ['#0b0b0f', '#f5b400'] },
  { id: 'indigo', label: 'Indigo', swatch: ['#0d0d12', '#5f62ed'] },
  { id: 'oled', label: 'OLED Black', swatch: ['#000000', '#14b8a6'] },
  { id: 'slate', label: 'Slate', swatch: ['#0f172a', '#38bdf8'] },
  { id: 'ember', label: 'Ember', swatch: ['#120d0b', '#ff7a45'] },
  { id: 'mist', label: 'Mist', swatch: ['#d9dce1', '#3f6fb5'] },
  { id: 'light', label: 'Light', swatch: ['#f4f5f8', '#4f46e5'] },
] as const;

export type ThemeId = (typeof THEMES)[number]['id'];

const THEME_KEY = 'mediastorm.theme';
export const DEFAULT_THEME: ThemeId = 'midnight';

function isThemeId(value: unknown): value is ThemeId {
  return THEMES.some((t) => t.id === value);
}

/** The theme stored for this browser (shared with the admin pages). */
export function getTheme(): ThemeId {
  try {
    const v = localStorage.getItem(THEME_KEY);
    return isThemeId(v) ? v : DEFAULT_THEME;
  } catch {
    return DEFAULT_THEME;
  }
}

/** Apply and remember a theme for this browser. */
export function applyTheme(id: ThemeId): void {
  document.documentElement.setAttribute('data-theme', id);
  try {
    localStorage.setItem(THEME_KEY, id);
  } catch {
    /* storage unavailable */
  }
}

/**
 * Apply the profile's accent colour (CSS variable --accent) on top of the theme.
 * null/invalid clears the override so the theme's own accent shows.
 */
export function applyAccent(value: string | undefined | null): void {
  const hex = normalizeHex(value);
  const style = document.documentElement.style;
  if (!hex) {
    style.removeProperty('--accent');
    style.removeProperty('--accent-contrast');
    try {
      localStorage.removeItem('mediastorm.accent');
      localStorage.removeItem('mediastorm.accentContrast');
    } catch {
      /* storage unavailable */
    }
    return;
  }
  style.setProperty('--accent', hex);
  style.setProperty('--accent-contrast', accentContrast(hex));
  // The server-rendered player (playback.html) reads these to match.
  try {
    localStorage.setItem('mediastorm.accent', hex);
    localStorage.setItem('mediastorm.accentContrast', accentContrast(hex));
  } catch {
    /* storage unavailable */
  }
}

/** The accent currently in effect (profile override or the theme's own). */
export function currentAccent(): string {
  const v = getComputedStyle(document.documentElement).getPropertyValue('--accent');
  return normalizeHex(v) ?? DEFAULT_ACCENT;
}

/** Black text on light accents (the default amber), white on dark ones. */
export function accentContrast(hex: string): string {
  const n = parseInt(hex.slice(1), 16);
  const [r, g, b] = [(n >> 16) & 255, (n >> 8) & 255, n & 255].map((c) => {
    const v = c / 255;
    return v <= 0.03928 ? v / 12.92 : ((v + 0.055) / 1.055) ** 2.4;
  }) as [number, number, number];
  const luminance = 0.2126 * r + 0.7152 * g + 0.0722 * b;
  return luminance > 0.4 ? '#111111' : '#ffffff';
}
