import { readFileSync } from 'node:fs';
import path from 'node:path';
import { act, fireEvent, render, screen } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { ThemePicker } from '@/components/theme-picker';
import { THEME_STORAGE_KEY } from './theme';

const initScript = readFileSync(path.resolve('public/theme-init.js'), 'utf8');
const runInitScript = () => new Function(initScript)();
const choose = (value: string) =>
  fireEvent.change(screen.getByLabelText('Theme'), { target: { value } });
const attribute = () => document.documentElement.getAttribute('data-theme');

beforeEach(() => {
  localStorage.clear();
  document.documentElement.removeAttribute('data-theme');
});
afterEach(() => vi.restoreAllMocks());

describe('theme choice', () => {
  it('starts on System and leaves the theme to CSS', () => {
    runInitScript();
    render(<ThemePicker />);
    expect(screen.getByLabelText('Theme')).toHaveValue('system');
    expect(attribute()).toBeNull();
  });

  it.each(['light', 'dark'])('applies %s now and on the next load', (theme) => {
    render(<ThemePicker />);
    choose(theme);
    expect(attribute()).toBe(theme);

    document.documentElement.removeAttribute('data-theme');
    runInitScript();
    expect(attribute()).toBe(theme);
  });

  it('forgets the choice when System is picked again', () => {
    localStorage.setItem(THEME_STORAGE_KEY, 'dark');
    runInitScript();
    render(<ThemePicker />);
    choose('system');
    expect(attribute()).toBeNull();
    expect(localStorage.getItem(THEME_STORAGE_KEY)).toBeNull();
  });

  it('ignores an unknown stored value', () => {
    localStorage.setItem(THEME_STORAGE_KEY, 'sepia');
    runInitScript();
    expect(attribute()).toBeNull();
  });

  it('still switches when storage is blocked', () => {
    const blocked = () => {
      throw new DOMException('blocked', 'SecurityError');
    };
    vi.spyOn(Storage.prototype, 'getItem').mockImplementation(blocked);
    vi.spyOn(Storage.prototype, 'setItem').mockImplementation(blocked);
    expect(runInitScript).not.toThrow();
    render(<ThemePicker />);
    choose('dark');
    expect(attribute()).toBe('dark');
    expect(screen.getByLabelText('Theme')).toHaveValue('dark');
  });

  it('follows a choice made in another tab', () => {
    render(<ThemePicker />);
    act(() => {
      window.dispatchEvent(
        new StorageEvent('storage', { key: THEME_STORAGE_KEY, newValue: 'dark' }),
      );
    });
    expect(attribute()).toBe('dark');
    expect(screen.getByLabelText('Theme')).toHaveValue('dark');
  });
});
