import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { render, screen } from '@testing-library/react';
import { FailureBanner } from './failure-banner';
import type { FailureCategory, Stage } from '@/api/types';
import { FAILURE_DESCRIPTIONS } from '@/api/types';

function stage(overrides: Partial<Stage> = {}): Stage {
  return {
    id: '00000000-0000-0000-0000-0000000000aa',
    run_id: '00000000-0000-0000-0000-0000000000ab',
    sequence: 0,
    type: 'plan',
    executor: { kind: 'agent', ref: 'claude-code' },
    state: 'awaiting_approval',
    started_at: null,
    ended_at: null,
    failure_category: null,
    failure_reason: null,
    created_at: '2026-05-04T20:00:00Z',
    updated_at: '2026-05-04T20:00:00Z',
    ...overrides,
  };
}

describe('FailureBanner', () => {
  beforeEach(() => vi.unstubAllGlobals());
  afterEach(() => vi.unstubAllGlobals());

  it('renders nothing when stage is not failed', () => {
    const { container } = render(<FailureBanner stage={stage({ state: 'succeeded' })} />);
    expect(container.firstChild).toBeNull();
  });

  it('renders nothing when failure_category is missing', () => {
    const { container } = render(
      <FailureBanner stage={stage({ state: 'failed', failure_category: null })} />,
    );
    expect(container.firstChild).toBeNull();
  });

  it('renders category, description, and reason when failed', () => {
    render(
      <FailureBanner
        stage={stage({
          state: 'failed',
          failure_category: 'B',
          failure_reason: 'forbidden_paths violated: backend/internal/policy/secret.go',
        })}
      />,
    );
    const banner = screen.getByRole('alert');
    expect(banner).toHaveTextContent('category B');
    expect(banner).toHaveTextContent(FAILURE_DESCRIPTIONS.B);
    expect(banner).toHaveTextContent('forbidden_paths violated');
  });

  it('renders each category with its canonical description', () => {
    for (const cat of ['A', 'B', 'C', 'D'] satisfies FailureCategory[]) {
      const { unmount } = render(
        <FailureBanner stage={stage({ state: 'failed', failure_category: cat })} />,
      );
      expect(screen.getByRole('alert')).toHaveTextContent(FAILURE_DESCRIPTIONS[cat]);
      unmount();
    }
  });

  it('omits the Retry button for category B (not retriable)', () => {
    render(
      <FailureBanner
        stage={stage({
          state: 'failed',
          failure_category: 'B',
          failure_reason: 'forbidden_paths',
        })}
        onStageUpdate={vi.fn()}
        onStageRollback={vi.fn()}
      />,
    );
    expect(screen.queryByRole('button', { name: /retry/i })).not.toBeInTheDocument();
  });

  it('shows a "View violations" anchor link for category B (#233)', () => {
    render(
      <FailureBanner
        stage={stage({
          state: 'failed',
          failure_category: 'B',
          failure_reason: 'forbidden_paths',
        })}
      />,
    );
    const link = screen.getByRole('link', { name: /view violations/i });
    expect(link).toHaveAttribute('href', '#policy');
  });

  it('omits the "View violations" link for non-B failures', () => {
    for (const cat of ['A', 'C', 'D'] satisfies FailureCategory[]) {
      const { unmount } = render(
        <FailureBanner stage={stage({ state: 'failed', failure_category: cat })} />,
      );
      expect(screen.queryByRole('link', { name: /view violations/i })).not.toBeInTheDocument();
      unmount();
    }
  });

  it('never offers to restart the work', () => {
    for (const cat of ['A', 'B', 'C', 'D'] satisfies FailureCategory[]) {
      const { unmount } = render(
        <FailureBanner
          stage={stage({
            state: 'failed',
            failure_category: cat,
            failure_reason: 'sla_timeout: 24h elapsed',
          })}
        />,
      );
      expect(screen.queryByRole('button')).not.toBeInTheDocument();
      unmount();
    }
  });
});
