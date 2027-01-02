import type { ReactNode } from 'react';
import { Navigate, useParams } from 'react-router';
import type { GateReviewVerdict, Stage } from '@/api/types';
import { useAsync } from '@/api/use-async';
import { BackLink } from '@/components/ui/back-link';
import { Details } from '@/components/ui/details';
import { Fact } from '@/components/ui/fact';
import { FailedPage, LoadingPage } from '@/components/ui/load-state';
import { Notice } from '@/components/ui/notice';
import { Page, SectionTitle } from '@/components/ui/page';
import { PageTitle } from '@/components/ui/page-title';
import { Row } from '@/components/ui/row';
import { StateText } from '@/components/ui/state-text';
import { OutLink, TextLink } from '@/components/ui/text-link';
import type { StateLabel } from '@/lib/state-labels';
import { countWord, countWordCap, plainId, shortTime, workName } from '@/lib/words';
import type {
  AcceptanceOutcome,
  AcceptanceRow,
  AcceptanceRowStatus,
  ApprovalRow,
  JoinedVerdict,
} from '@/run-narrative/narrative';
import {
  loadRunNarrative,
  type AcceptanceModel,
  type DegradeNote,
  type MergeSectionModel,
  type RunNarrative,
  type SectionState,
  type VerdictsModel,
} from '@/run-narrative/use-run-narrative';
import { acceptanceSentence } from '@/work/acceptance-result';
import { FileList } from '@/work/file-list';
import { findingState, findingsOf, type Finding } from '@/work/findings';
import { entryPath, stagePath, workPath } from '@/work/paths';
import { FixupAttempts, ReviewEvidence } from '@/work/review-evidence';
import type { ReviewHistory } from '@/work/review-history';
import { Rules } from '@/work/rules';
import { inOrder, lastOfType, stageName } from '@/work/steps';

/** Everything behind the decisions on one piece of work, worst news first. */
export function Evidence() {
  const { runId } = useParams<{ runId: string }>();
  if (!runId) return <Navigate to="/runs" replace />;
  return <LoadedEvidence key={runId} runId={runId} />;
}

function LoadedEvidence({ runId }: { runId: string }) {
  const evidence = useAsync(() => loadRunNarrative(runId), [runId]);
  if (evidence.status === 'loading') return <LoadingPage what="the evidence" />;
  if (evidence.status === 'error') return <FailedPage what="the evidence" error={evidence.error} />;
  return <EvidencePage narrative={evidence.data} runId={runId} />;
}

function EvidencePage({ narrative, runId }: { narrative: RunNarrative; runId: string }) {
  const { run, stages, sections } = narrative;
  const steps = stages && inOrder(stages);
  const buildStage = steps && lastOfType(steps, 'implement');
  const planStage = steps && lastOfType(steps, 'plan');
  const plan = sections.plan.model;
  return (
    <Page>
      <header className="space-y-3">
        <BackLink to={workPath(run.id)}>Back to the work</BackLink>
        <PageTitle>Evidence</PageTitle>
        <p>{workName(run)}</p>
      </header>

      <Findings section={sections.verdicts} runId={runId} />

      <Part id="plan" title="The plan" notes={sections.plan.notes} none="There is no plan yet.">
        {plan && (
          <>
            <p className="break-words whitespace-pre-wrap">{plan.summary}</p>
            {planStage && (
              <p>
                <TextLink to={stagePath(run.id, planStage.id)}>Read the whole plan</TextLink>
              </p>
            )}
          </>
        )}
      </Part>

      <Files narrative={narrative} />
      {buildStage && <Rules runId={run.id} stageId={buildStage.id} />}
      <Tests section={sections.acceptance} />
      <Decisions
        approvals={sections.approvals}
        merge={sections.merge}
        runId={run.id}
        stages={stages ?? []}
      />

      <section>
        <SectionTitle>What the agents did</SectionTitle>
        {steps === null ? (
          <Notice tone="warning">The steps didn&apos;t load. Reload the page to try again.</Notice>
        ) : steps.length === 0 ? (
          <p>No steps yet.</p>
        ) : (
          <ol>
            {steps.map((stage) => (
              <Row
                key={stage.id}
                to={stagePath(run.id, stage.id)}
                name={stageName(stage.type)}
                fact={stage.executor.ref}
              />
            ))}
          </ol>
        )}
      </section>
    </Page>
  );
}

/** A section whose gaps are stated above what did load. */
function Part({
  id,
  title,
  notes,
  none,
  children,
}: {
  id: string;
  title: string;
  notes: readonly DegradeNote[];
  /** What to say when the thing doesn't exist yet. */
  none?: string;
  children?: ReactNode;
}) {
  const gaps = notes.filter((n) => n.kind !== 'absent');
  const absent = notes.some((n) => n.kind === 'absent');
  return (
    <section id={id} className="scroll-mt-8">
      <SectionTitle>{title}</SectionTitle>
      <div className="space-y-4">
        {gaps.length > 0 && (
          <Notice tone="warning">
            Some of this is missing or couldn&apos;t be read, so it may not be the whole story.
            {gaps.map((n, i) => (
              <span key={i} className="text-small text-muted block break-words">
                {n.message}
              </span>
            ))}
          </Notice>
        )}
        {absent && none && <p>{none}</p>}
        {children}
      </div>
    </section>
  );
}

function concernCount(n: number) {
  return ` ${countWordCap(n)} ${n === 1 ? 'concern' : 'concerns'}.`;
}

// The reads can straddle an append. Keep the gate's round links and add only
// facts from the same verdict, leaving other change reviews unlinked.
function combinedReviews({ history, verdicts }: VerdictsModel) {
  const changes = verdicts.filter((v) => v.stageKind === 'implement');
  const counts = new Map<GateReviewVerdict, number>();
  const remaining = new Set(changes);
  function withAudit(v: GateReviewVerdict) {
    const audit = changes.find(
      (a) => a.sequence === v.sequence && (!a.stageId || !v.stage_id || a.stageId === v.stage_id),
    );
    if (!audit) return v;
    remaining.delete(audit);
    const result = {
      ...v,
      head_sha: v.head_sha?.trim() || audit.headSha,
      persona: v.persona || audit.persona,
      reviewer_model: v.reviewer_model || audit.reviewerModel,
      verdict: v.verdict || audit.verdict,
    };
    counts.set(result, audit.concerns.length);
    return result;
  }
  const rounds = history.rounds.map((r) => ({ ...r, verdicts: r.verdicts?.map(withAudit) }));
  const unmatched = history.unmatched.map(withAudit);
  for (const a of remaining) {
    const result = {
      sequence: a.sequence,
      reviewer_model: a.reviewerModel,
      persona: a.persona,
      verdict: a.verdict,
      head_sha: a.headSha,
    };
    unmatched.push(result);
    counts.set(result, a.concerns.length);
  }
  return { history: { ...history, rounds, unmatched }, counts };
}

function Findings({ section, runId }: { section: SectionState<VerdictsModel>; runId: string }) {
  const model = section.model;
  const findings = model ? findingsOf(model.verdicts, model.history) : [];
  const current = findings.filter((f) => f.lifecycle !== 'superseded');
  const replaced = findings.filter((f) => f.lifecycle === 'superseded');
  const combined = model && combinedReviews(model);
  // ReviewEvidence already names the gate gaps and their remedy.
  const notes = section.notes.filter((n) => !model || n.read !== 'getRunGateView');
  return (
    <Part id="reviewers" title="What reviewers found" notes={notes}>
      {model && combined && (
        <>
          {current.length > 0 && (
            <FindingList findings={current} history={model.history} runId={runId} />
          )}
          {replaced.length > 0 && (
            <Details label={`Concerns that no longer apply (${replaced.length})`}>
              <FindingList findings={replaced} history={model.history} runId={runId} />
            </Details>
          )}
          <ReviewEvidence
            history={combined.history}
            attemptsWithFindings
            verdictDetail={({ verdict }) => {
              const count = combined.counts.get(verdict);
              return count === undefined ? null : concernCount(count);
            }}
          />
          {!model.history.gate && (
            <AuditReviews runId={runId} verdicts={model.verdicts} about="implement" />
          )}
          <AuditReviews runId={runId} verdicts={model.verdicts} about="plan" />
        </>
      )}
    </Part>
  );
}

function AuditReviews({
  runId,
  verdicts,
  about,
}: {
  runId: string;
  verdicts: JoinedVerdict[];
  about: JoinedVerdict['stageKind'];
}) {
  const rows = verdicts.filter((v) => v.stageKind === about);
  if (!rows.length) return null;
  return (
    <div className="space-y-2 [overflow-wrap:anywhere]">
      <h3>{about === 'plan' ? 'Plan reviews' : 'Change reviews in the record'}</h3>
      {rows.map((v) => (
        <p key={v.sequence}>
          <TextLink to={entryPath(runId, v.sequence)}>
            {v.reviewerModel || 'Unknown reviewer'}
            {v.persona && ` (${v.persona})`}
          </TextLink>
          {' — '}
          {v.verdict === 'approve'
            ? 'approved'
            : v.verdict === 'approve_with_concerns'
              ? 'approved with concerns'
              : v.verdict === 'reject'
                ? 'rejected'
                : 'verdict unknown'}
          .{about === 'plan' ? ' Plan revision unknown.' : ` Version: ${v.headSha ?? 'unknown'}.`}
          {concernCount(v.concerns.length)}
        </p>
      ))}
    </div>
  );
}

function severityText(severity: string): string {
  return severity
    ? `${severity[0].toUpperCase()}${severity.slice(1)} severity`
    : 'Unknown severity';
}

function FindingList({
  findings,
  history,
  runId,
}: {
  findings: Finding[];
  history: ReviewHistory;
  runId: string;
}) {
  return (
    <ul>
      {findings.map((f, i) => (
        <li
          key={`${f.sequence}-${i}`}
          className="border-line space-y-2 border-t py-4 [overflow-wrap:anywhere]"
        >
          <p className="flex flex-wrap justify-between gap-x-6">
            <span className="font-medium">{severityText(f.severity)}</span>
            <StateText state={findingState(f)} />
          </p>
          <p className="break-words whitespace-pre-wrap">{f.note}</p>
          {f.severityClampedFrom && (
            <p>
              Fishhawk lowered the severity from {f.severityClampedFrom} to {f.severity}.
            </p>
          )}
          {f.quoteUnverified && <p>Fishhawk could not verify the quoted passage.</p>}
          {f.newEvidence && <p className="whitespace-pre-wrap">New evidence: {f.newEvidence}</p>}
          {f.hasSuggestedPatch && <p>The reviewer suggested a patch.</p>}
          {f.disputed && <p>Reviewers disagree about this one.</p>}
          {f.stateReason && (
            <p className="text-small break-words whitespace-pre-wrap">
              Recorded reason: {f.stateReason}
            </p>
          )}
          <p className="text-small text-muted">
            {f.ledgerOnly && 'From the concern ledger. '}
            {f.reviewer}, about the {f.about === 'plan' ? 'plan' : 'change'}
            {f.category && ` (${plainId(f.category)})`}.{' '}
            {f.sequence === undefined ? (
              'The review that raised this concern is unknown.'
            ) : (
              <TextLink to={entryPath(runId, f.sequence)}>Review in the record</TextLink>
            )}
          </p>
          {[...f.fixups, ...f.resolutions]
            .sort((a, b) => a.sequence - b.sequence)
            .map((step) =>
              'outcome' in step ? (
                <FixupAttempts key={step.sequence} history={history} attempts={[step]} />
              ) : (
                <p key={step.sequence} className="whitespace-pre-wrap">
                  <TextLink to={entryPath(runId, step.sequence)}>Follow-up review</TextLink>
                  {' — '}
                  {plainId(step.resolution)}.{step.note && ' ' + step.note}
                </p>
              ),
            )}
        </li>
      ))}
    </ul>
  );
}

function Files({ narrative }: { narrative: RunNarrative }) {
  const { model, notes } = narrative.sections.diff;
  const noPlan = notes.some((n) => n.read === 'plan artifact' && n.kind === 'absent');
  return (
    <Part id="files" title="Files" notes={notes}>
      {model && model.staged === null && <p>The changed files aren&apos;t known yet.</p>}
      {model?.staged && model.declared === null && (
        <>
          <p>
            {noPlan
              ? 'There is no plan to compare these with.'
              : "The plan couldn't be read, so these aren't compared with it."}
          </p>
          <FileList files={model.staged.map((path) => ({ path }))} />
        </>
      )}
      {model?.staged && model.declared && (
        <>
          {model.stagedOnly.length > 0 ? (
            <div>
              <h3 className="mb-2 font-medium">Changed, but not in the plan</h3>
              <FileList files={model.stagedOnly.map((path) => ({ path }))} />
            </div>
          ) : (
            <p>Every changed file was in the plan.</p>
          )}
          {model.declaredOnly.length > 0 && (
            <div>
              <h3 className="mb-2 font-medium">In the plan, but not changed</h3>
              <FileList files={model.declaredOnly.map((path) => ({ path }))} />
            </div>
          )}
          {model.both.length > 0 && (
            <Details label={`Changed as planned (${model.both.length})`}>
              <FileList files={model.both.map((path) => ({ path }))} />
            </Details>
          )}
        </>
      )}
    </Part>
  );
}

const TEST_STATES: Record<AcceptanceRowStatus, StateLabel> = {
  passed: { label: 'Passed', tone: 'muted' },
  failed: { label: 'Failed', tone: 'failed', mark: '✕' },
  undecidable: { label: "Couldn't tell", tone: 'warning', mark: '!' },
  skipped: { label: 'Skipped', tone: 'warning', mark: '!' },
  pending: { label: 'No result yet', tone: 'muted' },
};
const TEST_ORDER: AcceptanceRowStatus[] = ['failed', 'undecidable', 'skipped', 'pending', 'passed'];

function Tests({ section }: { section: SectionState<AcceptanceModel> }) {
  const model = section.model;
  const rows = [...(model?.rows ?? [])].sort(
    (a, b) => TEST_ORDER.indexOf(a.status) - TEST_ORDER.indexOf(b.status),
  );
  const outcome = model?.outcome;
  const tallies = outcome?.tallies;
  return (
    <Part id="tests" title="Tests" notes={section.notes}>
      {model && !model.outcome && <p>The acceptance checks have no result.</p>}
      {model?.earlier && (
        <Notice tone="warning">
          {model.earlier === 'running_again'
            ? 'The acceptance checks are running again. This is from an earlier round:'
            : 'The acceptance checks ran again, but no result arrived. This is from an earlier round:'}
        </Notice>
      )}
      {outcome && <Verdict outcome={outcome} />}
      {tallies && (
        <p>
          {tallies.total === 0
            ? "None of the plan's checks ran."
            : `${countWordCap(tallies.passed)} of the plan's ${countWord(tallies.total)} checks passed.`}
          {tallies.failed > 0 && ` ${countWordCap(tallies.failed)} failed.`}
          {tallies.undecidable > 0 && ` ${countWordCap(tallies.undecidable)} couldn't be decided.`}
          {tallies.skipped > 0 && ` ${countWordCap(tallies.skipped)} skipped.`}
        </p>
      )}
      {rows.length > 0 && (
        <ul>
          {rows.map((row) => (
            <Test key={row.id} row={row} />
          ))}
        </ul>
      )}
    </Part>
  );
}

function Verdict({ outcome }: { outcome: AcceptanceOutcome }) {
  const { verdict, failedScenarios } = outcome;
  if (verdict === 'passed') return <p>The acceptance checks passed.</p>;
  if (verdict !== 'failed') {
    return (
      <Notice tone="warning">
        {verdict === 'undecidable' || verdict === 'not_validated'
          ? acceptanceSentence(verdict)
          : `The acceptance checks ended with a result this page doesn't know: "${verdict}".`}
      </Notice>
    );
  }
  return (
    <Notice tone="failed">
      The acceptance checks failed.
      {failedScenarios.length > 0 && (
        <span className="mt-1 block break-words">
          Failed when repeating earlier checks: {failedScenarios.join(', ')}
        </span>
      )}
    </Notice>
  );
}

function Test({ row }: { row: AcceptanceRow }) {
  return (
    <li className="border-line space-y-2 border-t py-4">
      <p className="flex justify-between gap-6">
        <span className="min-w-0 break-words">{row.statement || row.id}</span>
        <span className="shrink-0">
          <StateText state={TEST_STATES[row.status]} />
        </span>
      </p>
      {!row.inPlan && <p className="text-small text-muted">This check wasn&apos;t in the plan.</p>}
      {row.status !== 'passed' && (row.expected || row.observed || row.undecidableReason) && (
        <dl className="text-small">
          {row.expected && <Fact label="Expected">{row.expected}</Fact>}
          {row.observed && <Fact label="What happened">{row.observed}</Fact>}
          {row.undecidableReason && <Fact label="Why">{row.undecidableReason}</Fact>}
        </dl>
      )}
    </li>
  );
}

const ANSWERS: Record<string, string> = { approve: 'approved', reject: 'rejected' };
const SUBJECTS: Record<string, string> = {
  plan: 'the plan',
  implement: 'the change',
  review: 'the review',
  deploy: 'the deploy',
};

function decisionText(row: ApprovalRow, stageType: string | undefined): string {
  const who = row.approver ?? row.identity?.subject ?? 'Someone Fishhawk has no name for';
  const did = Object.hasOwn(ANSWERS, row.decision)
    ? ANSWERS[row.decision]
    : `answered "${row.decision}" about`;
  const what = stageType && Object.hasOwn(SUBJECTS, stageType) ? SUBJECTS[stageType] : 'a step';
  return `${who} ${did} ${what}`;
}

function Decisions({
  approvals,
  merge,
  runId,
  stages,
}: {
  approvals: SectionState<ApprovalRow[]>;
  merge: SectionState<MergeSectionModel>;
  runId: string;
  stages: Stage[];
}) {
  const types = new Map(stages.map((s) => [s.id, s.type]));
  const rows = approvals.model ?? [];
  const outcome = merge.model?.merge?.outcome;
  const verdict = merge.model?.merge?.verdict;
  return (
    <Part id="decisions" title="Who decided" notes={[...approvals.notes, ...merge.notes]}>
      {approvals.model && rows.length === 0 && approvals.notes.length === 0 && (
        <p>Nobody has approved or rejected anything yet.</p>
      )}
      {rows.length > 0 && (
        <ul>
          {rows.map((row) => (
            <Row
              key={row.sequence}
              to={entryPath(runId, row.sequence)}
              name={decisionText(row, row.stageId ? types.get(row.stageId) : undefined)}
              fact={
                <>
                  {row.delegated && 'An agent answered within its limits. '}
                  {row.onBehalfOf && `On behalf of ${row.onBehalfOf}. `}
                  {row.comment && (
                    <span className="break-words whitespace-pre-wrap">“{row.comment}”</span>
                  )}
                </>
              }
              end={shortTime(row.ts)}
            />
          ))}
        </ul>
      )}
      {outcome ? (
        <p>
          {outcome.kind === 'merged' ? 'Merged' : 'Closed without merging'}
          {outcome.actor && ` by ${outcome.actor}`}, {shortTime(outcome.ts)}.
          {outcome.prUrl && (
            <>
              {' '}
              <OutLink href={outcome.prUrl}>Pull request on GitHub</OutLink>
            </>
          )}
        </p>
      ) : merge.model === null || merge.model.unavailable.length > 0 ? (
        <p>Whether this was merged is unknown.</p>
      ) : (
        <p>
          Not merged.
          {verdict &&
            ` ${verdict.actor ?? 'Someone'} answered "${verdict.verdict}" to merging it, ${shortTime(verdict.ts)}.`}
        </p>
      )}
    </Part>
  );
}
