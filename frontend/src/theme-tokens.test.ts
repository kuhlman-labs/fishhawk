// @vitest-environment node
import { readFileSync } from 'node:fs';
import path from 'node:path';
import { describe, expect, it } from 'vitest';
import { cn, TEXT_SIZES } from '@/lib/cn';

const root = path.resolve(import.meta.dirname, '..');
const css = readFileSync(path.join(root, 'src/index.css'), 'utf8');
const guide = readFileSync(path.join(root, 'STYLE_GUIDE.md'), 'utf8');

type Pair = { light: string; dark: string };

function collect(source: string, pattern: RegExp): Record<string, Pair> {
  return Object.fromEntries(
    [...source.matchAll(pattern)].map(([, role, light, dark]) => [role, { light, dark }]),
  );
}

const tokens = collect(css, /--color-([\w-]+):\s*light-dark\((#[0-9a-f]{6}),\s*(#[0-9a-f]{6})\)/g);
const documented = collect(
  guide,
  /^\|\s*`([\w-]+)`\s*\|\s*`(#[0-9a-f]{6})`\s*\|\s*`(#[0-9a-f]{6})`\s*\|/gm,
);

function luminance(hex: string): number {
  const [r, g, b] = [1, 3, 5].map((i) => {
    const c = parseInt(hex.slice(i, i + 2), 16) / 255;
    return c <= 0.04045 ? c / 12.92 : ((c + 0.055) / 1.055) ** 2.4;
  });
  return 0.2126 * r + 0.7152 * g + 0.0722 * b;
}

function contrast(a: string, b: string): number {
  const [hi, lo] = [luminance(a), luminance(b)].sort((x, y) => y - x);
  return (hi + 0.05) / (lo + 0.05);
}

describe('color tokens', () => {
  it('match the style guide exactly', () => {
    expect(Object.keys(documented)).toHaveLength(10);
    expect(tokens).toEqual(documented);
  });

  const text = ['ink', 'muted', 'needs-you', 'failed', 'warning', 'success'];
  const cases = (['light', 'dark'] as const).flatMap((theme) =>
    ['page', 'surface'].flatMap((background) => [
      ...text.map((role) => ({ theme, background, role, minimum: 4.5 })),
      { theme, background, role: 'control', minimum: 3 },
    ]),
  );
  it.each(cases)('$role on $background is readable in $theme', (c) => {
    const ratio = contrast(tokens[c.role][c.theme], tokens[c.background][c.theme]);
    expect(ratio).toBeGreaterThanOrEqual(c.minimum);
  });
});

describe('font tokens', () => {
  it.each([
    ['sans', 'inter'],
    ['mono', 'jetbrains-mono'],
  ])('--font-%s names the family that %s defines', (token, name) => {
    const source = `@fontsource-variable/${name}/wght.css`;
    expect(css).toContain(`@import '${source}';`);

    const faces = readFileSync(path.join(root, 'node_modules', source), 'utf8');
    const family = /font-family:\s*('[^']+')/.exec(faces)?.[1];
    const first = new RegExp(`--font-${token}:\\s*('[^']+')`).exec(css)?.[1];
    expect(family).toBeDefined();
    expect(first).toBe(family);
  });
});

describe('type tokens', () => {
  it('are all registered with cn', () => {
    const declared = [...css.matchAll(/--text-([a-z-]+?):/g)]
      .map(([, name]) => name)
      .filter((name) => !name.endsWith('--line-height'));
    expect(declared.sort()).toEqual([...TEXT_SIZES].sort());
  });

  it.each(TEXT_SIZES)('text-%s keeps its size beside a color', (size) => {
    expect(cn(`text-${size}`, 'text-muted')).toBe(`text-${size} text-muted`);
    expect(cn('text-sm', `text-${size}`)).toBe(`text-${size}`);
  });
});
