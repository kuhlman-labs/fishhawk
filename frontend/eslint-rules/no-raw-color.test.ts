// @vitest-environment node
import { readdirSync } from 'node:fs';
import path from 'node:path';
import { RuleTester } from 'eslint';
import { expect, it } from 'vitest';
import rule from './no-raw-color.js';

const tester = new RuleTester({
  languageOptions: { ecmaVersion: 2022, parserOptions: { ecmaFeatures: { jsx: true } } },
});

const raw = [
  `cn('text-neutral-500')`,
  `cn('p-2 dark:hover:bg-rose-950/40')`,
  `cn('border-t-amber-400')`,
  `cn('bg-white')`,
  `cn('!text-black')`,
  `cn('text-[#33241a]')`,
  `cn('bg-[oklch(0.5_0_0)]')`,
  'cn(`ring-blue-500 ${size}`)',
  `<p className="text-emerald-700" />`,
  `<p style={{ color: '#33241a' }} />`,
];

tester.run('no-raw-color', rule, {
  valid: [
    `cn('text-ink bg-surface border-control')`,
    `cn('text-small w-[42rem] text-[length:var(--x)]')`,
    `cn('whitespace-pre-wrap')`,
    `const issue = 'See #205 for details'`,
    `const label = 'to black-box test'`,
  ],
  invalid: raw.map((code) => ({ code, errors: [{ messageId: 'raw' }] })),
});

it('keeps index.css the only stylesheet, since the rule reads only TypeScript', () => {
  const src = path.resolve(import.meta.dirname, '../src');
  const sheets = readdirSync(src, { recursive: true, encoding: 'utf8' }).filter((file) =>
    /\.(css|scss|sass|less)$/.test(file),
  );
  expect(sheets).toEqual(['index.css']);
});
