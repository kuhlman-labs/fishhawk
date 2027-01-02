import type { ReactNode } from 'react';
import type { GateReviewCommit, GateView, GateViewFixup } from '@/api/types';
import { Details } from '@/components/ui/details';
import { Fact } from '@/components/ui/fact';
import { Notice } from '@/components/ui/notice';
import { TextLink } from '@/components/ui/text-link';
import { countWord, countWordCap, listWords } from '@/lib/words';
import { FileList } from './file-list';
import { entryPath } from './paths';
import {
  latestResults,
  mismatchRound,
  original,
  recordedChanges,
  reviewerKey,
  reviewState,
  roundVersion,
  sameVersion,
  sharesCoverage,
  versionAge,
  versionText,
  type ReviewHistory,
  type ReviewResult,
  type ReviewRound,
} from './review-history';

function roundName(r: ReviewRound) {
  return 'round ' + countWord(r.number);
}

function fileCount(n: number) {
  return countWord(n) + (n === 1 ? ' file' : ' files');
}

function coverageWarning(round: ReviewRound, rounds: ReviewRound[]) {
  const { missing, complete, allShown } = round.coverage;
  const head = round.reviewed_head;
  const warnings: string[] = [];
  const name = roundName(round);
  if (missing) {
    const number = (complete ? '' : 'at least ') + fileCount(missing);
    warnings.push(
      `In ${name}, ${number} ${missing === 1 ? 'was' : 'were'} not fully shown to reviewers.`,
    );
    if (rounds.slice(0, -1).find((r) => r.coverage.missing > 0) === round)
      warnings.push("Fishhawk doesn't judge whether later reviews covered them.");
  }
  if (round.fixup_only) warnings.push(`Reviewers read only the fix-up in ${name}.`);
  if (head.patch_rendered === false) warnings.push(`The patch was missing in ${name}.`);
  if (head.truncated === true) warnings.push(`The patch was cut short in ${name}.`);
  if (head.inventory_best_effort === true)
    warnings.push(`The file list for ${name} may be incomplete.`);
  if (!allShown && !warnings.length) warnings.push(`File coverage in ${name} is unknown.`);
  return warnings.join(' ');
}

function Paths({ paths, label }: { paths: string[]; label: string }) {
  return (
    <>
      <p>{label}</p>
      <FileList files={paths.map((path) => ({ path }))} />
    </>
  );
}

function samePaths(a: string[], b: string[]) {
  return a.length === b.length && a.every((path, i) => path === b[i]);
}

function RoundCoverage({
  round,
  rounds,
  full = false,
}: {
  round: ReviewRound;
  rounds: ReviewRound[];
  full?: boolean;
}) {
  const { partial, omitted, changed, full: shown, complete, allShown } = round.coverage;
  const warning = coverageWarning(round, rounds);
  const matching = round.coverage.missing
    ? rounds.filter(
        ({ coverage }) =>
          samePaths(partial, coverage.partial) && samePaths(omitted, coverage.omitted),
      )
    : [];
  const amount = (n?: number) => {
    if (n === undefined || (!complete && n === 0)) return 'unknown';
    return (complete ? '' : 'at least ') + (n === 0 ? 'none' : countWord(n));
  };
  return (
    <>
      {warning && <p>{warning}</p>}
      {full && (
        <p>
          Changed files: {amount(changed)}. Shown in full: {amount(shown)}.
        </p>
      )}
      {full && allShown && <p>Reviewers were shown the whole change.</p>}
      {matching[0] === round && (
        <Details label={'Files in ' + listWords(matching.map(roundName))}>
          <Paths label="Shown in part" paths={partial} />
          <Paths label="Left out" paths={omitted} />
        </Details>
      )}
    </>
  );
}

function CutPatch({ history }: { history: ReviewHistory }) {
  const cut = history.gate?.review_diff_truncated;
  if (!cut) return null;
  const paths = cut.omitted_files ?? [];
  const sameList = history.rounds.some((r) => {
    const { partial, omitted } = r.coverage;
    return [omitted, partial, [...partial, ...omitted]].some((list) => samePaths(list, paths));
  });
  const n = cut.omitted_file_count;
  return (
    <>
      <p>
        A review patch was cut short. The record doesn&apos;t say which round.{' '}
        {Number.isSafeInteger(n) && n > 0
          ? (cut.best_effort
              ? 'At least ' + fileCount(n)
              : countWordCap(n) + (n === 1 ? ' file' : ' files')) +
            (n === 1 ? ' was' : ' were') +
            ' not fully shown to reviewers.'
          : 'The number of affected files is unknown.'}
        {cut.best_effort === true && ' The file list may be incomplete.'}
        {cut.delta_re_review === true && ' This review covered only a fix-up.'}
      </p>
      {paths.length > 0 && !sameList && (
        <Details label="Files in the cut patch">
          <FileList files={paths.map((path) => ({ path }))} />
        </Details>
      )}
    </>
  );
}

function Mismatch({ history, full }: { history: ReviewHistory; full: boolean }) {
  const mismatch = history.gate?.review_head_mismatch;
  if (!mismatch) return null;
  const round = mismatchRound(history);
  return (
    <p>
      The pushed version differed from the version reviewed{round && ' in ' + roundName(round)}.
      {full && (
        <>
          {' '}
          Reviewed head: {mismatch.reviewed_head_sha || 'unknown'}. Reviewed tree:{' '}
          {mismatch.reviewed_tree_sha || 'unknown'}. Pushed head:{' '}
          {mismatch.pushed_head_sha || 'unknown'}. Pushed tree:{' '}
          {mismatch.pushed_tree_sha || 'unknown'}.
        </>
      )}
    </p>
  );
}

function reviewerCount(n: number, total: number) {
  if (n !== total) return countWordCap(n);
  if (n === 1) return 'The reviewer';
  if (n === 2) return 'Both';
  return `All ${countWord(n)} reviewers`;
}

function priorWholeReview(history: ReviewHistory, round: ReviewRound, group: ReviewResult[]) {
  return history.rounds.find(
    (r) =>
      r.number < round.number &&
      r.stage_id === round.stage_id &&
      r.coverage.allShown &&
      group.every((g) =>
        r.verdicts?.some(
          (v) =>
            reviewerKey(v) === reviewerKey(g.verdict) && sharesCoverage({ verdict: v, round: r }),
        ),
      ),
  );
}

function sameReviewScope(a: ReviewResult, b: ReviewResult) {
  if (a.round?.fixup_only !== b.round?.fixup_only) return false;
  if (a.round && a.round === b.round && sharesCoverage(a) && sharesCoverage(b)) return true;
  return sameVersion(a, b);
}

function reviewerSentence(history: ReviewHistory) {
  const latest = latestResults(history);
  if (!latest.length) return reviewState(history);
  const groups: ReviewResult[][] = [];
  for (const review of latest) {
    const group = groups.find(
      ([first]) =>
        first.verdict.verdict === review.verdict.verdict && sameReviewScope(first, review),
    );
    if (group) group.push(review);
    else groups.push([review]);
  }
  const different = latest.slice(1).some((r) => !sameReviewScope(latest[0], r));
  groups.sort(
    ([a], [b]) => Number(b.verdict.verdict === 'approve') - Number(a.verdict.verdict === 'approve'),
  );
  return groups
    .map((group, index) => {
      const who = reviewerCount(group.length, latest.length);
      const { verdict, round } = group[0];
      const approved = verdict.verdict === 'approve';
      const concerns = verdict.verdict === 'approve_with_concerns';
      if (!approved && !concerns && verdict.verdict !== 'reject')
        return who + ' gave an unknown verdict.';
      const action = who + (approved || concerns ? ' approved ' : ' rejected ');
      const end = concerns ? ' with concerns.' : '.';
      if (round?.fixup_only && group.every((r) => r.round === round && sharesCoverage(r))) {
        const whole = priorWholeReview(history, round, group);
        return (
          action +
          'the fix-up in ' +
          roundName(round) +
          end +
          (whole ? ` They read the whole change in ${roundName(whole)}.` : '')
        );
      }
      if (different) {
        const names = [...new Set(group.flatMap((r) => (r.round ? [roundName(r.round)] : [])))];
        if (!names.length) return action + 'an unlinked version' + end;
        const version = sharesCoverage(group[0]) ? 'the version in ' : 'a separate version in ';
        return action + version + listWords(names) + end;
      }
      if (index > 0) return action + 'it' + end;
      const age = versionAge(history, group);
      if (age === 'unknown') {
        if (approved && group.length === 2 && latest.length === 2)
          return 'It isn’t known whether both approved the latest recorded version.';
        return action + 'a version' + end + ' It isn’t known whether it was the latest.';
      }
      if (age === 'earlier') return action + 'an earlier version' + end;
      const sentence = action + 'the latest recorded version';
      const files = round?.coverage.changed;
      if (
        !approved ||
        groups.length !== 1 ||
        !files ||
        !group.every(
          (r) =>
            sharesCoverage(r) && r.round?.coverage.allShown && r.round.coverage.changed === files,
        )
      )
        return sentence + end;
      const shown = files === 1 ? 'the only changed file' : `all ${countWord(files)} changed files`;
      return `${sentence} and ${group.length === 1 ? 'was' : 'were'} shown ${shown} in full.`;
    })
    .join(' ');
}

const commitKinds = {
  base_merge: 'main was merged in',
  fixup: 'a fix-up',
  pr_opened: 'the pull request was opened',
  other: 'other',
};

function CommitList({ runId, items }: { runId?: string; items: GateReviewCommit[] }) {
  return (
    <ol>
      {items.map((c, i) => (
        <li key={i} className="break-all">
          {c.sha} — {commitKinds[c.kind]}
          {runId && c.initial_publication && ' (first publication)'}
          {runId &&
            c.records.map((r) => (
              <span key={r.sequence}>
                {' '}
                <TextLink to={entryPath(runId, r.sequence)}>Record {r.sequence}</TextLink>
              </span>
            ))}
        </li>
      ))}
    </ol>
  );
}

function RecordedChanges({ history }: { history: ReviewHistory }) {
  const changes = recordedChanges(history);
  if (!changes.length) return null;
  const counts: string[] = [];
  for (const [kind, one, many] of [
    ['fixup', 'fix-up', 'fix-ups'],
    ['base_merge', 'merge of main', 'merges of main'],
    ['other', 'other commit', 'other commits'],
  ]) {
    const n = changes.filter((c) => c.kind === kind).length;
    if (n) counts.push(countWord(n) + ' ' + (n === 1 ? one : many));
  }
  return (
    <Fact label="Recorded changes">
      <p>
        Fishhawk recorded {listWords(counts)}
        {history.rounds.some(original) && ' after that review'}.
      </p>
      <Details label="Recorded commits">
        <CommitList items={changes} />
      </Details>
    </Fact>
  );
}

function filing(gate: GateView) {
  const live = gate.live_validation;
  if (live?.filing_failed) return 'Fishhawk couldn’t file the live checks.';
  if (live?.filing_incomplete) return 'Filing the live checks is incomplete.';
}

function Checks({ history, full }: { history: ReviewHistory; full: boolean }) {
  const gate = history.gate;
  const live = gate?.live_validation;
  const isolation = gate?.gate_isolation;
  const suppressed = gate?.diff_secrets_suppressed;
  const failed = gate?.open.some((c) => {
    const latest = c.fixups?.at(-1);
    return latest?.outcome === 'recovered' || latest?.outcome === 'no_changes';
  });
  const filingProblem = gate && filing(gate);
  const problems = [
    filingProblem,
    !full &&
      isolation?.worst_class === 'refused' &&
      'Fishhawk refused to run a check without isolation.',
    !full && isolation?.worst_class === 'fallback' && 'A check ran with fallback isolation.',
    !full && failed && 'A fix-up failed or made no changes. The concern is still open.',
  ].filter(Boolean);
  return (
    <>
      {history.gaps.length > 0 && (
        <Notice tone="warning">
          Fishhawk couldn&apos;t read {listWords(history.gaps)}. Reload the page to try again.
        </Notice>
      )}
      {problems.length > 0 && (
        <Notice tone="warning">{problems.join(' ')} Check the record before deciding.</Notice>
      )}
      {full && live && (
        <p>
          Live checks pending: {countWord(live.pending_criteria_count)}.
          {!filingProblem && live.walk_ref && ' Filed in ' + live.walk_ref + '.'}
        </p>
      )}
      {full && isolation && (
        <p>
          Latest isolation path: {isolation.path}. Worst isolation: {isolation.worst_class}.
        </p>
      )}
      {full && suppressed && (
        <p>
          Suppressed secret matches:{' '}
          {history.gaps.includes('the count of suppressed secret matches') && 'at least '}
          {countWord(suppressed.suppressed_hit_count)}.
        </p>
      )}
      {history.hasChildren && <p>See the child runs for their reviews.</p>}
      <Mismatch history={history} full={full} />
      <CutPatch history={history} />
    </>
  );
}

// Supply a linked raising review or a short explanation for a plan, check,
// or unknown origin. Change decisions omit origin and include the verdicts.
export function ReviewFacts({
  history,
  origin,
  children,
}: {
  history: ReviewHistory;
  origin?: ReviewResult | string;
  children?: ReactNode;
}) {
  const raising = typeof origin === 'object' && sharesCoverage(origin) ? origin.round : undefined;
  const warnings = history.rounds.filter((r) => r !== raising && !r.coverage.allShown);
  const otherRounds = warnings.map((r) => (
    <RoundCoverage key={r.sequence} round={r} rounds={history.rounds} />
  ));
  let unchecked: ReactNode = warnings.length ? (
    otherRounds
  ) : (
    <p>Fishhawk hasn&apos;t checked the live branch.</p>
  );
  if (typeof origin === 'string') unchecked = <p>{origin}</p>;
  else if (origin && !raising)
    unchecked = <p>File coverage for the review that raised this concern is unknown.</p>;
  else if (origin && raising)
    unchecked = (
      <>
        <p>
          The review that raised this concern was in {roundName(raising)}. Version:{' '}
          {versionText(origin)}.
          {raising.coverage.allShown && ' No files were left out or shown only in part.'}
        </p>
        <RoundCoverage round={raising} rounds={history.rounds} />
      </>
    );
  return (
    <>
      <Checks history={history} full={false} />
      {origin !== undefined && otherRounds}
      <dl>
        {children}
        <Fact label="Not checked">{unchecked}</Fact>
        {origin === undefined && <Fact label="Reviewers">{reviewerSentence(history)}</Fact>}
        <RecordedChanges history={history} />
      </dl>
    </>
  );
}

const reasons = {
  missing_round_sequence: 'No round number was recorded.',
  round_not_found: 'The recorded round was not found.',
  missing_stage: 'The step is unknown.',
  stage_mismatch: 'The steps differ.',
  rounds_unavailable: 'The rounds could not be read.',
};

type VerdictDetail = (review: ReviewResult) => ReactNode;

function Verdict({
  review,
  runId,
  detail,
}: {
  review: ReviewResult;
  runId: string;
  detail?: VerdictDetail;
}) {
  const { verdict: v, round } = review;
  const reason =
    v.reason && Object.hasOwn(reasons, v.reason) ? reasons[v.reason] : 'The reason is unknown.';
  const decision =
    v.verdict === 'approve'
      ? 'approved'
      : v.verdict === 'reject'
        ? 'rejected'
        : v.verdict === 'approve_with_concerns'
          ? 'approved with concerns'
          : 'verdict unknown';
  return (
    <p>
      <TextLink to={entryPath(runId, v.sequence)}>
        {v.reviewer_model || 'Unknown reviewer'}
        {v.persona && ' (' + v.persona + ')'}
      </TextLink>
      {' — '}
      {decision}. Version: {versionText(review)}.
      {round && !sharesCoverage(review) && ' File coverage for this version is unknown.'}
      {!round && ' ' + reason}
      {detail?.(review)}
    </p>
  );
}

function attemptText(attempt: GateViewFixup) {
  switch (attempt.outcome) {
    case 'pushed':
      return 'A fix-up was pushed.';
    case 'no_changes':
      return 'The fix-up made no changes.';
    case 'recovered':
      return 'The fix-up failed. Fishhawk restored the previous check.';
    case 'superseded':
      return 'The fix-up was superseded before it ran.';
    case 'pending':
      return 'The fix-up has no recorded outcome yet.';
    default:
      return 'The fix-up outcome is unknown.';
  }
}

export function FixupAttempts({
  history,
  attempts,
}: {
  history: ReviewHistory;
  attempts: GateViewFixup[];
}) {
  const runId = history.gate?.run_id;
  if (!runId) return null;
  return attempts.map((f) =>
    f.outcome === 'pushed' && history.commits.some((c) => c.sha === f.head_sha) ? null : (
      <p key={f.sequence}>
        <TextLink to={entryPath(runId, f.sequence)}>Fix-up attempt</TextLink> — {attemptText(f)}
        {f.head_sha && ' ' + f.head_sha}
        {f.reason && ' ' + f.reason}
      </p>
    ),
  );
}

export function ReviewEvidence({
  history,
  verdictDetail,
  attemptsWithFindings = false,
}: {
  history: ReviewHistory;
  verdictDetail?: VerdictDetail;
  attemptsWithFindings?: boolean;
}) {
  const { gate, rounds, unmatched, commits } = history;
  const last = rounds.filter(original).at(-1);
  return (
    <div className="space-y-4 [overflow-wrap:anywhere]">
      <Checks history={history} full />
      {gate && (
        <>
          {!rounds.length && !unmatched.length && <p>{reviewState(history)}</p>}
          {rounds.map((r) => (
            <section key={r.sequence} className="space-y-2">
              <h3>
                <TextLink to={entryPath(gate.run_id, r.sequence)}>
                  Round {countWord(r.number)}
                </TextLink>
                {r.rerun_of && ' (rerun)'}
                {r.redispatch_of && ' (redispatch)'}
              </h3>
              <p>Version: {roundVersion(r)}.</p>
              <RoundCoverage round={r} rounds={rounds} full />
              {r.verdicts?.length === 0 && !history.gaps.includes('review verdicts') && (
                <p>No verdicts are recorded for this round yet.</p>
              )}
              {r.verdicts?.map((verdict, i) => (
                <Verdict
                  key={i}
                  runId={gate.run_id}
                  review={{ verdict, round: r }}
                  detail={verdictDetail}
                />
              ))}
            </section>
          ))}
          {unmatched.length > 0 && (
            <section>
              <h3>Verdicts without a matching round</h3>
              {unmatched.map((verdict, i) => (
                <Verdict key={i} runId={gate.run_id} review={{ verdict }} detail={verdictDetail} />
              ))}
            </section>
          )}
          {commits.length > 0 && (
            <section>
              <h3>Recorded commits{last && ' after ' + roundName(last)}</h3>
              <CommitList runId={gate.run_id} items={commits} />
            </section>
          )}
          {!attemptsWithFindings &&
            gate.open.map((c) => (
              <FixupAttempts key={c.id} history={history} attempts={c.fixups ?? []} />
            ))}
          <p>
            Only recorded changes in this run are shown. Fishhawk hasn&apos;t checked the live
            branch.
          </p>
        </>
      )}
    </div>
  );
}
