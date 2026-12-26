import { AlertTriangle } from 'lucide-react';
import type { Stage } from '@/api/types';
import { describeFailure } from '@/api/types';

/*
 * Inline banner shown above a stage when its state is failed.
 * Surfaces the category letter (A/B/C/D), the canonical description
 * (mirrors run.FailureCategory.Description() in Go), and the
 * stage's failure_reason verbatim. MVP_SPEC §6 requires that
 * failed runs are equally visible to successful ones — this banner
 * is part of how the UI honours that.
 *
 * It offers no retry: restarting work stays out of the UI (STYLE_GUIDE.md).
 */
interface Props {
  stage: Stage;
}

export function FailureBanner({ stage }: Props) {
  if (stage.state !== 'failed' || !stage.failure_category) {
    return null;
  }

  const description = describeFailure(stage.failure_category);

  return (
    <div
      role="alert"
      className="flex gap-3 rounded-md border border-rose-300 bg-rose-50 p-4 text-sm text-rose-900 dark:border-rose-900/60 dark:bg-rose-950/40 dark:text-rose-200"
    >
      <AlertTriangle className="mt-0.5 size-4 shrink-0" aria-hidden />
      <div className="flex-1 space-y-1">
        <div className="font-medium">
          Failed · category {stage.failure_category}
          {description && <span className="font-normal"> — {description}</span>}
        </div>
        {stage.failure_reason && (
          <div className="font-mono text-xs leading-relaxed">{stage.failure_reason}</div>
        )}
        {/* Category B is a constraint/policy violation; the
         * implement page's <PolicySection> (#233) renders the
         * structured violations. Anchor link gets the reviewer
         * straight to it instead of leaving them to scroll. */}
        {stage.failure_category === 'B' && (
          <a href="#policy" className="inline-block text-xs underline">
            View violations
          </a>
        )}
      </div>
    </div>
  );
}
