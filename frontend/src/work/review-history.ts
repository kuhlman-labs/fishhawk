import { api } from '@/api/client';
import type {
  GateReviewedHead,
  GateReviewRound,
  GateReviewVerdict,
  GateReviewCommit,
  GateView,
  GateViewConcern,
  GateViewSettledConcern,
} from '@/api/types';
import { inTime } from '@/api/use-live';
import { plainId } from '@/lib/words';

export interface ReviewRound extends GateReviewRound {
  number: number;
  coverage: ReturnType<typeof coverageOf>;
}

export interface ReviewResult {
  verdict: GateReviewVerdict;
  round?: ReviewRound;
}

export interface ReviewHistory {
  gate: GateView | null;
  gaps: string[];
  rounds: ReviewRound[];
  unmatched: GateReviewVerdict[];
  commits: GateReviewCommit[];
  hasChildren?: boolean;
}

const starts = 'review starts';
const verdicts = 'review verdicts';
const commits = 'recorded commits';
const children = 'child runs';
const sources = new Map([
  ['implement_review_started', starts],
  ['implement_reviewed', verdicts],
  ['decomposed_children', children],
  ['plan_reviewed', 'plan reviews'],
  ['fixup_pushed', 'pushed fix-ups'],
  ['child_pushed', 'child publications'],
  ['pull_request_opened', 'pull request openings'],
  ['branch_reset', 'branch resets'],
  ['stage_fixup_triggered', 'fix-up attempts'],
  ['gate_isolation_recorded', 'gate isolation'],
  ['diff_secrets_suppressed', 'the count of suppressed secret matches'],
  ['implement_review_diff_truncated', 'cut patches'],
  ['review_head_mismatch', 'reviewed and pushed versions'],
]);

function text(value: unknown): value is string {
  return typeof value === 'string' && !!value.trim();
}

function count(value: unknown): value is number {
  return typeof value === 'number' && Number.isSafeInteger(value) && value >= 0;
}

function positive(value: unknown): value is number {
  return count(value) && value > 0;
}

function object(value: unknown): boolean {
  return value !== null && typeof value === 'object' && !Array.isArray(value);
}

function strings(...fields: unknown[]) {
  return fields.every((v) => v === undefined || typeof v === 'string');
}

function concern(row: GateViewConcern | GateViewSettledConcern) {
  return (
    text(row?.id) &&
    (row.stage_kind === 'plan' || row.stage_kind === 'implement') &&
    strings(row.reviewer_model, row.state_reason, row.new_evidence, row.severity_clamped_from) &&
    [row.category, row.state, row.severity, row.note].every((v) => typeof v === 'string') &&
    (row.quote_unverified === undefined || typeof row.quote_unverified === 'boolean')
  );
}

function result(row: GateReviewVerdict) {
  return (
    positive(row?.sequence) &&
    strings(row.reviewer_model, row.persona, row.stage_id, row.verdict, row.head_sha, row.reason)
  );
}

function unmatchedReason(v: GateReviewVerdict, round: GateReviewRound) {
  if (!positive(v.review_round_sequence)) return 'missing_round_sequence';
  if (v.review_round_sequence !== round.sequence) return 'round_not_found';
  if (!text(v.stage_id) || !text(round.stage_id)) return 'missing_stage';
  if (v.stage_id !== round.stage_id) return 'stage_mismatch';
}

export function unavailableReview(gap = 'review evidence'): ReviewHistory {
  return { gate: null, gaps: [gap], rounds: [], unmatched: [], commits: [] };
}

export async function readReviewHistory(
  runId: string,
  client: Pick<typeof api, 'getRunGateView'> = api,
) {
  if (!text(runId)) return unavailableReview('the run ID');
  try {
    return decodeReviewHistory(runId, await inTime(client.getRunGateView(runId)));
  } catch {
    return unavailableReview();
  }
}

// Validate at the read boundary. A damaged sibling must not erase an otherwise
// readable warning, verdict, or concern.
export function decodeReviewHistory(runId: string, view: GateView): ReviewHistory {
  if (!object(view) || !text(view.run_id) || view.run_id !== runId) return unavailableReview();
  if (
    !Array.isArray(view.open) &&
    !Array.isArray(view.settled) &&
    !object(view.review_history) &&
    !object(view.review_head_mismatch) &&
    !object(view.review_diff_truncated) &&
    !object(view.live_validation) &&
    !object(view.gate_isolation) &&
    !object(view.diff_secrets_suppressed)
  )
    return unavailableReview();
  const gaps = new Set<string>();
  function rows<T>(value: T[] | undefined, label: string, valid: (row: T) => boolean): T[] {
    const kept = Array.isArray(value) ? value.filter(valid) : [];
    if (!Array.isArray(value) || kept.length !== value.length) gaps.add(label);
    return kept;
  }
  function names(value: string[] | undefined) {
    for (const name of rows(value, 'history sources', text)) {
      gaps.add(sources.get(name) ?? plainId(name));
    }
  }
  if (view.history_gaps !== undefined) names(view.history_gaps);
  if (view.history_incomplete !== false && gaps.size === 0) gaps.add('part of the run history');

  const open = rows(view.open, 'open concerns', concern).map((row) => ({
    ...row,
    fixups:
      row.fixups === undefined
        ? undefined
        : rows(
            row.fixups,
            'fix-up attempts',
            (f) =>
              positive(f?.sequence) &&
              text(f.outcome) &&
              strings(f.reason, f.head_sha, f.apply_path),
          ),
    resolutions:
      row.resolutions === undefined
        ? undefined
        : rows(
            row.resolutions,
            'concern resolutions',
            (r) => positive(r?.sequence) && text(r.resolution) && strings(r.note),
          ),
  }));
  // Consumers join concerns against the ledger and use only the checked
  // rounds below for attribution.
  const { review_history: h, ...ledger } = view;
  const gate: GateView = {
    ...ledger,
    open,
    settled: rows(view.settled, 'settled concerns', concern),
  };
  const live = gate.live_validation;
  if (
    live !== undefined &&
    (!count(live?.pending_criteria_count) ||
      typeof live.filing_failed !== 'boolean' ||
      !strings(live.walk_ref) ||
      (live.filing_incomplete !== undefined && typeof live.filing_incomplete !== 'boolean'))
  ) {
    gaps.add('live checks');
    delete gate.live_validation;
  }
  const isolation = gate.gate_isolation;
  if (isolation !== undefined && (!text(isolation?.path) || !text(isolation.worst_class))) {
    gaps.add('gate isolation');
    delete gate.gate_isolation;
  }
  if (
    gate.diff_secrets_suppressed !== undefined &&
    !count(gate.diff_secrets_suppressed?.suppressed_hit_count)
  ) {
    gaps.add('the count of suppressed secret matches');
    delete gate.diff_secrets_suppressed;
  }
  const mismatch = gate.review_head_mismatch;
  if (
    mismatch !== undefined &&
    (!object(mismatch) ||
      !strings(
        mismatch.reviewed_head_sha,
        mismatch.reviewed_tree_sha,
        mismatch.pushed_head_sha,
        mismatch.pushed_tree_sha,
      ))
  ) {
    gaps.add('reviewed and pushed versions');
    delete gate.review_head_mismatch;
  }
  const cut = gate.review_diff_truncated;
  if (cut !== undefined) {
    if (!object(cut)) {
      gaps.add('cut patches');
      delete gate.review_diff_truncated;
    } else {
      gate.review_diff_truncated = {
        ...cut,
        omitted_files:
          cut.omitted_files === undefined
            ? undefined
            : rows(cut.omitted_files, 'files in the cut patch', text),
      };
    }
  }

  if (!h || !object(h)) {
    gaps.add('review history');
    return { gate, gaps: [...gaps], rounds: [], unmatched: [], commits: [] };
  }
  names(h.unavailable_sources);
  function readable(status: string, label: string) {
    if (status === 'ok') return true;
    gaps.add(label);
    return false;
  }
  const canReadVerdicts = readable(h.verdicts_status, verdicts);
  const unmatched = canReadVerdicts ? rows(h.unmatched_verdicts, verdicts, result) : [];
  const rounds: ReviewRound[] = [];
  if (readable(h.rounds_status, starts)) {
    for (const [i, row] of (Array.isArray(h.rounds) ? h.rounds : []).entries()) {
      if (!positive(row?.sequence)) {
        gaps.add(starts);
        continue;
      }
      const head = row.reviewed_head;
      if (
        !object(head) ||
        !strings(head.kind, head.sha, head.tree_sha, head.change_id) ||
        !['recorded', 'head_unknown'].includes(head.status) ||
        typeof row.fixup_only !== 'boolean' ||
        !strings(row.stage_id) ||
        (row.rerun_of !== undefined && !positive(row.rerun_of)) ||
        (row.redispatch_of !== undefined && !positive(row.redispatch_of))
      )
        gaps.add(starts);
      const reviewed_head: GateReviewedHead = object(head) ? head : { status: 'head_unknown' };
      const linked: GateReviewVerdict[] = [];
      if (canReadVerdicts) {
        for (const v of rows(row.verdicts, verdicts, result)) {
          const reason = unmatchedReason(v, row);
          if (reason) {
            gaps.add(verdicts);
            unmatched.push({ ...v, reason });
          } else linked.push(v);
        }
      }
      const fixup_only =
        row.fixup_only === true ||
        reviewed_head.diff_mode === 'delta' ||
        row.round_origin === 'fixup_push' ||
        reviewed_head.origin === 'fixup_push';
      rounds.push({
        ...row,
        number: i + 1,
        reviewed_head,
        fixup_only,
        verdicts: canReadVerdicts && Array.isArray(row.verdicts) ? linked : undefined,
        coverage: coverageOf(reviewed_head, row.fixup_only === false && !fixup_only),
      });
    }
    if (!Array.isArray(h.rounds)) gaps.add(starts);
  }
  const recorded = readable(h.commits_status, commits)
    ? rows(
        h.post_review_commits,
        commits,
        (c) =>
          text(c?.sha) &&
          ['fixup', 'base_merge', 'pr_opened', 'other'].includes(c.kind) &&
          typeof c.initial_publication === 'boolean',
      ).map((c) => ({
        ...c,
        records: rows(c.records, commits, (r) => positive(r?.sequence) && text(r.category)),
      }))
    : [];
  const hasChildren =
    readable(h.children_status, children) && typeof h.has_children === 'boolean'
      ? h.has_children
      : undefined;
  if (hasChildren === undefined) gaps.add(children);
  return { gate, gaps: [...gaps], rounds, unmatched, commits: recorded, hasChildren };
}

function coverageOf(head: GateReviewedHead, wholeChange: boolean) {
  const paths = (value?: string[]) => (Array.isArray(value) ? value.filter(text) : []);
  const partial = paths(head.partial_files);
  const omitted = paths(head.omitted_files);
  const missing = new Set([...partial, ...omitted]).size;
  const changed = count(head.changed_file_count) ? head.changed_file_count : undefined;
  const full = count(head.full_file_count) ? head.full_file_count : undefined;
  const complete =
    changed !== undefined &&
    full !== undefined &&
    changed === full + missing &&
    Array.isArray(head.partial_files) &&
    Array.isArray(head.omitted_files) &&
    missing === head.partial_files.length + head.omitted_files.length &&
    head.inventory_best_effort === false;
  const allShown =
    complete &&
    missing === 0 &&
    wholeChange &&
    head.diff_mode === 'full' &&
    head.patch_rendered === true &&
    head.truncated === false;
  return { partial, omitted, missing, changed, full, complete, allShown };
}

export function resultsOf(history: ReviewHistory): ReviewResult[] {
  return history.rounds.flatMap((round) =>
    (round.verdicts ?? []).map((verdict) => ({ verdict, round })),
  );
}

export function original(round: ReviewRound) {
  return round.rerun_of === undefined && round.redispatch_of === undefined;
}

export function recordedChanges(history: ReviewHistory) {
  // The server already applied the last original start as its cutoff. A child
  // publishes without opening a PR. Both kinds can also carry a real change.
  return history.commits.filter(
    (c) => !(c.kind === 'pr_opened' || (c.kind === 'other' && c.initial_publication)),
  );
}

export function mismatchRound(history: ReviewHistory) {
  const m = history.gate?.review_head_mismatch;
  return m && text(m.stage_id) && positive(m.review_round_sequence)
    ? history.rounds.find(
        (r) => r.sequence === m.review_round_sequence && r.stage_id === m.stage_id,
      )
    : undefined;
}

function recorded(head?: GateReviewedHead) {
  if (head?.status !== 'recorded') return {};
  return {
    sha: text(head.sha) ? head.sha : undefined,
    tree: text(head.tree_sha) ? head.tree_sha : undefined,
    change: text(head.change_id) ? head.change_id : undefined,
  };
}

export function sharesCoverage({ verdict, round }: ReviewResult) {
  return (
    !!round && (!text(verdict.head_sha) || verdict.head_sha === recorded(round.reviewed_head).sha)
  );
}

function versionOf(review: ReviewResult): Version {
  return sharesCoverage(review)
    ? recorded(review.round?.reviewed_head)
    : { sha: text(review.verdict.head_sha) ? review.verdict.head_sha : undefined };
}

export function versionText({ verdict, round }: ReviewResult) {
  return text(verdict.head_sha) ? verdict.head_sha : roundVersion(round);
}

export function roundVersion(round?: ReviewRound) {
  const head = round?.reviewed_head;
  const { sha, tree } = recorded(head);
  if (!sha && !tree) return 'unknown';
  const kind = text(head?.kind) ? plainId(head.kind) + ' ' : '';
  return kind + (sha ?? 'tree ' + tree);
}

interface Version {
  sha?: string;
  tree?: string;
  change?: string;
}
function compare(a: Version, b: Version) {
  if (a.sha && b.sha) return a.sha === b.sha;
  if (a.tree && b.tree) return a.tree === b.tree;
  return undefined;
}

export function sameVersion(a: ReviewResult, b: ReviewResult) {
  return compare(versionOf(a), versionOf(b)) === true;
}

export function reviewerKey(v: GateReviewVerdict) {
  return JSON.stringify([v.reviewer_model, v.persona || '']);
}

export function latestResults(history: ReviewHistory) {
  const latest = new Map<string, ReviewResult>();
  const results = [...resultsOf(history), ...history.unmatched.map((verdict) => ({ verdict }))];
  for (const r of results.sort((a, b) => a.verdict.sequence - b.verdict.sequence)) {
    const v = r.verdict;
    latest.set(text(v.reviewer_model) ? reviewerKey(v) : String(v.sequence), r);
  }
  return [...latest.values()];
}

export function reviewState(history: ReviewHistory) {
  if (history.gaps.some((g) => [starts, verdicts, 'review history'].includes(g)) || !history.gate)
    return 'Review results are unknown.';
  return history.rounds.length
    ? 'No verdicts are recorded yet.'
    : 'No review of the change is recorded.';
}

// One positive witness is enough, even when another comparison is unavailable.
// A rerun can repeat an old version after a newer original start.
function earlierVersion(history: ReviewHistory, reviews: ReviewResult[]) {
  const mismatch = mismatchRound(history);
  return reviews.some((review) => {
    const { round } = review;
    if (!round || !sharesCoverage(review)) return false;
    if (round === mismatch) return true;
    const head = recorded(round.reviewed_head);
    const source = round.rerun_of ?? round.redispatch_of ?? round.sequence;
    return (
      history.rounds.some((r) => {
        if (!original(r) || r.sequence <= source || r.stage_id !== round.stage_id) return false;
        const later = recorded(r.reviewed_head);
        return (
          (head.change && later.change && head.change !== later.change) ||
          compare(head, later) === false
        );
      }) ||
      (head.sha && recordedChanges(history).some((c) => c.sha !== head.sha))
    );
  });
}

export function versionAge(history: ReviewHistory, reviews: ReviewResult[]) {
  const version = versionOf(reviews[0]);
  if (
    (!version.sha && !version.tree) ||
    reviews.some((r) => !text(r.verdict.reviewer_model) || !sameVersion(reviews[0], r))
  )
    return 'unknown';
  if (earlierVersion(history, reviews)) return 'earlier';

  const originals = history.rounds.filter(original);
  const last = originals.at(-1);
  if (
    !last ||
    history.gaps.some((g) =>
      [starts, verdicts, commits, 'reviewed and pushed versions'].includes(g),
    ) ||
    compare(version, recorded(last.reviewed_head)) !== true ||
    reviews.some((review) => {
      const { round } = review;
      if (!round || !sharesCoverage(review) || round.stage_id !== last.stage_id) return true;
      return originals.some(
        (r) =>
          r.stage_id === round.stage_id &&
          r.number > round.number &&
          compare(version, recorded(r.reviewed_head)) === undefined,
      );
    }) ||
    recordedChanges(history).some((c) => c.sha !== version.sha)
  )
    return 'unknown';
  return 'latest';
}
