import type { AttentionItem } from '@/api/types';
import { DECISION_VERBS } from '@/attention/decision-verbs';
import { decisionPath } from '@/decisions/decision-path';
import { countWord } from '@/lib/words';

export interface QuestionRow {
  question: string;
  /** What kind of decision it is. */
  kind: string;
  to: string;
}

/** The row for one waiting decision. The server's title is always shown as text. */
export function questionFor(item: AttentionItem): QuestionRow {
  const { context: ctx } = item;
  // Kinds with nothing to submit, or that this client doesn't know, open the work.
  const answerable =
    item.kind === 'acceptance_disposition' || (DECISION_VERBS[item.kind] ?? []).length > 0;
  const to = answerable ? decisionPath(item.id) : item.detail_path;
  switch (item.kind) {
    case 'plan_gate':
      return { question: `Approve the plan for "${item.title}"?`, kind: 'Plan ready', to };
    case 'clarification': {
      const n = ctx.questions?.length ?? 0;
      const what = n === 1 ? 'question' : n > 1 ? `${countWord(n)} questions` : 'questions';
      return {
        question: `Answer the agent's ${what} about "${item.title}"`,
        kind: 'An agent is waiting',
        to,
      };
    }
    case 'scope_completeness':
      return {
        question: `Accept an incomplete change for "${item.title}"?`,
        kind: "The change doesn't match its plan",
        to,
      };
    case 'deploy_approval':
      return { question: `Deploy "${item.title}"?`, kind: 'Ready to deploy', to };
    case 'review_gate':
      return { question: `Approve the change for "${item.title}"?`, kind: 'Ready for review', to };
    case 'scope_amendment': {
      const n = ctx.requested_paths?.length ?? 0;
      const files = n === 1 ? 'one more file' : n > 1 ? `${countWord(n)} more files` : 'more files';
      return {
        question: `Let the agent change ${files} for "${item.title}"?`,
        kind: 'An agent is waiting',
        to,
      };
    }
    case 'acceptance_disposition': {
      const n = ctx.criteria_failed ?? 0;
      const failed = n > 0 ? ` with ${countWord(n)} failed check${n === 1 ? '' : 's'}` : '';
      return { question: `Accept "${item.title}"${failed}?`, kind: 'Acceptance failed', to };
    }
    case 'split_verdict':
      return {
        question: `Waive the concern about "${item.title}"?`,
        kind: 'Reviewers disagree',
        to,
      };
    case 'paged_concern':
      return {
        question: `Waive the concern about "${item.title}"?`,
        kind: ctx.severity
          ? `${ctx.severity[0].toUpperCase()}${ctx.severity.slice(1)}-severity concern`
          : 'Open concern',
        to,
      };
    case 'attend_human_led_campaign':
      return { question: `"${item.title}" needs someone to lead it`, kind: 'Campaign', to };
    default:
      return { question: `"${item.title}" needs a person`, kind: 'Unknown kind of decision', to };
  }
}
