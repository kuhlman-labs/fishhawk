import { expect, it } from 'vitest';
import { safeNext } from './safe-next';

it.each(['/', '/runs', '/runs/abc?tab=x&y=1', '/audit?next=//evil.example'])('keeps %s', (path) => {
  expect(safeNext(path)).toBe(path);
});

it.each([
  null,
  '',
  'runs',
  'https://evil.example',
  '//evil.example',
  '/\\evil.example',
  '/\t/evil.example',
  '/\n/evil.example',
  'javascript:alert(1)',
])('drops %j', (path) => {
  expect(safeNext(path)).toBeNull();
});
