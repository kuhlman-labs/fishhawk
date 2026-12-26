import { describe, expect, it } from 'vitest';
import { durationWords, listWords, personName, plainId } from './words';

describe('durationWords', () => {
  it.each([
    [45, '1 min'],
    [20, 'less than a minute'],
    [-5, 'less than a minute'],
    [1800, '30 min'],
    [18_000, '5 h'],
    [18_720, '5 h 12 min'],
    [86_400, '1 day'],
    [86_400 * 2 + 3 * 3600, '2 days 3 h'],
  ])('%d seconds reads as %s', (seconds, words) => {
    expect(durationWords(seconds)).toBe(words);
  });
});

it('joins names the way a sentence does', () => {
  expect(listWords([])).toBe('');
  expect(listWords(['a'])).toBe('a');
  expect(listWords(['a', 'b'])).toBe('a and b');
  expect(listWords(['a', 'b', 'c'])).toBe('a, b and c');
});

it('drops only a known sign-in service from a name', () => {
  expect(personName('github:octo')).toBe('octo');
  expect(personName('gitlab:a:b')).toBe('a:b');
  expect(personName('ops-token')).toBe('ops-token');
  expect(personName('other:octo')).toBe('other:octo');
});

it('reads an id as words', () => {
  expect(plainId('feature_change')).toBe('feature change');
});
