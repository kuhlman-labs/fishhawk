/*
 * The person's theme choice. `system` removes the attribute and the stored
 * value, and CSS then follows the operating system without any script.
 * public/theme-init.js applies a saved choice before the first paint.
 */
export const THEMES = ['system', 'light', 'dark'] as const;
export type Theme = (typeof THEMES)[number];

export const THEME_STORAGE_KEY = 'fishhawk-theme';

function parseTheme(value: string | null): Theme {
  return value === 'light' || value === 'dark' ? value : 'system';
}

/** The theme in effect, read from the document so it is right even if storage is blocked. */
export function currentTheme(): Theme {
  return parseTheme(document.documentElement.getAttribute('data-theme'));
}

function applyTheme(theme: Theme) {
  if (theme === 'system') document.documentElement.removeAttribute('data-theme');
  else document.documentElement.setAttribute('data-theme', theme);
}

export function setTheme(theme: Theme) {
  applyTheme(theme);
  try {
    if (theme === 'system') localStorage.removeItem(THEME_STORAGE_KEY);
    else localStorage.setItem(THEME_STORAGE_KEY, theme);
  } catch {
    // Storage is blocked: the choice lasts until the page reloads.
  }
}

/** Follows a choice made in another tab. Returns the unsubscribe function. */
export function watchTheme(onChange: (theme: Theme) => void): () => void {
  function onStorage(event: StorageEvent) {
    // `key` is null when another tab clears all storage.
    if (event.key !== THEME_STORAGE_KEY && event.key !== null) return;
    const theme = parseTheme(event.key === null ? null : event.newValue);
    applyTheme(theme);
    onChange(theme);
  }
  window.addEventListener('storage', onStorage);
  return () => window.removeEventListener('storage', onStorage);
}
