import { act, renderHook } from '@testing-library/react';
import { afterEach, expect, it, vi } from 'vitest';
import { useLive } from './use-live';

afterEach(() => vi.useRealTimers());

it('says so when an answer never comes, and checks again', async () => {
  vi.useFakeTimers();
  const fetcher = vi
    .fn<() => Promise<string>>()
    .mockResolvedValueOnce('first')
    .mockReturnValueOnce(new Promise(() => {}))
    .mockResolvedValue('third');
  const { result } = renderHook(() => useLive(fetcher, 30_000));
  await act(() => vi.advanceTimersByTimeAsync(0));
  expect(result.current.data).toBe('first');
  await act(() => vi.advanceTimersByTimeAsync(30_000 + 19_999));
  expect(result.current.error).toBeNull();
  await act(() => vi.advanceTimersByTimeAsync(1));
  expect(result.current.error?.message).toContain('too long');
  expect(result.current.data).toBe('first');
  await act(() => vi.advanceTimersByTimeAsync(10_000));
  expect(result.current).toMatchObject({ data: 'third', error: null });
});
