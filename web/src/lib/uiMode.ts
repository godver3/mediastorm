export type UiMode = 'default' | 'plex';

const UI_MODE_KEY = 'mediastorm.uiMode';

export function getUiMode(): UiMode {
  try {
    return localStorage.getItem(UI_MODE_KEY) === 'plex' ? 'plex' : 'default';
  } catch {
    return 'default';
  }
}

export function applyUiMode(mode: UiMode): void {
  if (mode === 'plex') {
    document.documentElement.setAttribute('data-ui-mode', 'plex');
  } else {
    document.documentElement.removeAttribute('data-ui-mode');
  }
  try {
    localStorage.setItem(UI_MODE_KEY, mode);
  } catch {
    /* storage unavailable */
  }
}
