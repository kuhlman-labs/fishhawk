import { clsx, type ClassValue } from 'clsx';
import { extendTailwindMerge } from 'tailwind-merge';

/*
 * tailwind-merge doesn't know our type sizes, so it reads `text-body` as a
 * color and drops it beside `text-muted`. Every `--text-*` token in index.css
 * must be listed here; theme-tokens.test.ts checks that.
 */
export const TEXT_SIZES = [
  'page-title',
  'page-title-phone',
  'decision',
  'section',
  'body',
  'small',
  'code',
] as const;

const twMerge = extendTailwindMerge({
  extend: { classGroups: { 'font-size': [{ text: [...TEXT_SIZES] }] } },
});

export function cn(...inputs: ClassValue[]) {
  return twMerge(clsx(inputs));
}
