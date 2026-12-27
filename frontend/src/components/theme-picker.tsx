import { useEffect, useState } from 'react';
import { currentTheme, setTheme, THEMES, watchTheme, type Theme } from '@/lib/theme';

const LABELS: Record<Theme, string> = { system: 'System', light: 'Light', dark: 'Dark' };

export function ThemePicker() {
  const [theme, setThemeState] = useState<Theme>(currentTheme);
  useEffect(() => watchTheme(setThemeState), []);

  return (
    <label className="text-small flex items-center justify-between gap-2 px-2">
      Theme
      <select
        value={theme}
        onChange={(event) => {
          const next = event.target.value as Theme;
          setTheme(next);
          setThemeState(next);
        }}
        className="border-control bg-page text-ink focus-visible:outline-ink min-h-11 rounded-lg border px-2 focus-visible:outline-2 focus-visible:outline-offset-3"
      >
        {THEMES.map((value) => (
          <option key={value} value={value}>
            {LABELS[value]}
          </option>
        ))}
      </select>
    </label>
  );
}
