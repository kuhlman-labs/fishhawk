import { decodeAcceptanceArtifact, type AcceptanceArtifactBody } from '@/api/acceptance';
import { api } from '@/api/client';
import type { Artifact, AuditEntry, PaginatedList, Run, Stage } from '@/api/types';
import { countWordCap, listWords } from '@/lib/words';
import { readReviewHistory, type ReviewHistory } from '@/work/review-history';
import {
  MERGE_CATEGORIES,
  REVIEW_CATEGORIES,
  decodePolicyDiff,
  decodeReviewVerdicts,
  derivePlan,
  deriveAcceptanceRows,
  deriveApprovals,
  deriveMerge,
  deriveScopeDivergence,
  joinConcernLifecycle,
  latestAcceptanceOutcome,
  type AcceptanceOutcome,
  type AcceptanceRow,
  type ApprovalRow,
  type JoinedVerdict,
  type MergeModel,
  type PlanModel,
  type ScopeDivergence,
} from './narrative';

/*
 * The composed loader behind the run-detail evidence narrative (#1715).
 * Reads settle independently. A failed read leaves a DegradeNote on each
 * affected section. Only getRun can leave the page without a header.
 */

/** The subset of the API client the loader reads. Injectable for tests. */
export type NarrativeClient = Pick<
  typeof api,
  | 'getRun'
  | 'listRunStages'
  | 'getRunGateView'
  | 'listRunAudit'
  | 'listStageArtifacts'
  | 'getArtifact'
>;

export type NarrativeSectionId =
  'plan' | 'verdicts' | 'diff' | 'acceptance' | 'approvals' | 'merge';

export type DegradeKind =
  /** The read itself rejected (network, 4xx/5xx, unconfigured). */
  | 'read_failed'
  /** The read succeeded but the thing does not exist (yet). */
  | 'absent'
  /** The read succeeded but its content could not be decoded. */
  | 'unreadable'
  /** The read succeeded but is partial (page bound hit, history gaps). */
  | 'incomplete';

export interface DegradeNote {
  section: NarrativeSectionId;
  kind: DegradeKind;
  /** The read (or derivation input) the note is about, e.g. `getRunGateView`, `audit:policy_evaluated`. */
  read: string;
  message: string;
}

/** A section's model plus its degrade notes. model === null means the whole section is unavailable. */
export interface SectionState<T> {
  model: T | null;
  notes: DegradeNote[];
}

export interface VerdictsModel {
  history: ReviewHistory;
  verdicts: JoinedVerdict[];
}

export interface AcceptanceModel {
  /** The newest recorded outcome, or null when acceptance has not recorded one. */
  outcome: AcceptanceOutcome | null;
  /**
   * Set when `outcome` is from an earlier round: the checks are running again,
   * or they ran again and no result arrived.
   */
  earlier?: 'running_again' | 'no_new_result';
  /**
   * One row per plan criterion (pending when unrecorded), or null when the
   * per-criterion evidence could not be read — the outcome's verdict and
   * tallies still render from the audit payload in that case.
   */
  rows: AcceptanceRow[] | null;
  body: AcceptanceArtifactBody | null;
}

export interface MergeSectionModel {
  /**
   * null = no merge-related entry was DECODED. On its own that is the
   * explicit not-merged state — but only when `unavailable` is empty; see
   * below.
   */
  merge: MergeModel | null;
  /**
   * The merge categories whose read FAILED. A failed read could itself hold
   * the merge event, so when no terminal outcome was established and this is
   * non-empty the merge state is INDETERMINATE — the render must not claim
   * 'Not merged' on evidence it could not read.
   */
  unavailable: string[];
}

export interface RunNarrativeSections {
  plan: SectionState<PlanModel>;
  verdicts: SectionState<VerdictsModel>;
  diff: SectionState<ScopeDivergence>;
  acceptance: SectionState<AcceptanceModel>;
  approvals: SectionState<ApprovalRow[]>;
  merge: SectionState<MergeSectionModel>;
}

export interface RunNarrative {
  run: Run;
  /** The run's stages, or null when they couldn't be read. */
  stages: Stage[] | null;
  sections: RunNarrativeSections;
  /** Every section's notes, flattened, in section order. */
  degraded: DegradeNote[];
}

/** Every audit category the narrative reads, one bounded category-filtered read each. */
export const NARRATIVE_AUDIT_CATEGORIES: readonly string[] = [
  ...new Set<string>([
    ...REVIEW_CATEGORIES,
    'policy_evaluated',
    ...MERGE_CATEGORIES,
    'approval_submitted',
    'acceptance_outcome_recorded',
    'acceptance_verdict_unshipped',
  ]),
];

// Old entries don't name their step.
const BUILT_BY = new Set<unknown>(['implement', undefined]);

const ENDED = new Set<string>(['succeeded', 'failed', 'cancelled', 'superseded']);

/**
 * The outcome that speaks for the run. Each acceptance stage counts by its
 * newest outcome, and a failure in one is never hidden by a pass in another.
 */
function decidingOutcome(
  entries: readonly AuditEntry[],
  stages: readonly Stage[] | null,
): AcceptanceOutcome | null {
  const dropped = new Set(
    stages?.filter((s) => s.state === 'superseded' || s.state === 'cancelled').map((s) => s.id),
  );
  const byStage = new Map<string | null, AuditEntry[]>();
  for (const e of entries) {
    const id = e.stage_id ?? null;
    byStage.set(id, [...(byStage.get(id) ?? []), e]);
  }
  const newest = [...byStage]
    .filter(([id]) => byStage.size === 1 || id === null || !dropped.has(id))
    .map(([, group]) => latestAcceptanceOutcome(group))
    .filter((o) => o !== null)
    .sort((a, b) => b.sequence - a.sequence);
  return newest.find((o) => o.verdict === 'failed') ?? newest.at(0) ?? null;
}

/** Whether `outcome` is from before the round that is running or ran last. */
function earlierRound(
  outcome: AcceptanceOutcome,
  stages: readonly Stage[] | null,
  unshipped: readonly AuditEntry[],
): AcceptanceModel['earlier'] {
  const stage = stages?.find((s) => s.id === outcome.stageId);
  if (stage && !ENDED.has(stage.state)) return 'running_again';
  const missing = unshipped.some(
    (e) => e.sequence > outcome.sequence && (!e.stage_id || e.stage_id === outcome.stageId),
  );
  return missing || stage?.state === 'failed' ? 'no_new_result' : undefined;
}

/** listRunAudit's server cap. */
export const AUDIT_PAGE_LIMIT = 500;
/** Hard bound on pages per category read; hitting it records an `incomplete` note. */
export const AUDIT_MAX_PAGES = 10;

interface CategoryRead {
  entries: AuditEntry[];
  truncated: boolean;
}

async function readCategory(
  client: NarrativeClient,
  runId: string,
  category: string,
): Promise<CategoryRead> {
  const entries: AuditEntry[] = [];
  let cursor: string | undefined;
  for (let page = 0; page < AUDIT_MAX_PAGES; page++) {
    const res: PaginatedList<AuditEntry> = await client.listRunAudit(runId, {
      category,
      limit: AUDIT_PAGE_LIMIT,
      cursor,
    });
    entries.push(...res.items);
    if (!res.next_cursor) return { entries, truncated: false };
    cursor = res.next_cursor;
  }
  return { entries, truncated: true };
}

function errorText(reason: unknown): string {
  return reason instanceof Error ? reason.message : String(reason);
}

interface PlanRead {
  artifact: Artifact | null;
  absent: string | null;
}

/** Newest plan stage → newest plan artifact → its content. */
async function readPlanArtifact(
  client: NarrativeClient,
  stages: readonly Stage[],
): Promise<PlanRead> {
  const planStage = [...stages]
    .filter((s) => s.type === 'plan')
    .sort((a, b) => b.sequence - a.sequence)[0];
  if (!planStage) return { artifact: null, absent: 'run has no plan stage' };
  const list = await client.listStageArtifacts(planStage.id);
  const planArtifact = list.items
    .filter((a) => a.kind === 'plan')
    .sort((a, b) => (a.created_at < b.created_at ? 1 : a.created_at > b.created_at ? -1 : 0))[0];
  if (!planArtifact) return { artifact: null, absent: 'plan stage has no plan artifact' };
  if (planArtifact.content !== undefined) return { artifact: planArtifact, absent: null };
  return { artifact: await client.getArtifact(planArtifact.id), absent: null };
}

/**
 * Load every read the narrative needs and derive each section. Rejects only
 * when getRun rejects.
 */
export async function loadRunNarrative(
  runId: string,
  client: NarrativeClient = api,
): Promise<RunNarrative> {
  const [history, [runR, stagesR, ...categoryRs]] = await Promise.all([
    readReviewHistory(runId, client),
    Promise.allSettled([
      client.getRun(runId),
      client.listRunStages(runId),
      ...NARRATIVE_AUDIT_CATEGORIES.map((c) => readCategory(client, runId, c)),
    ] as const),
  ]);
  if (runR.status === 'rejected') throw runR.reason;
  const run = runR.value as Run;

  const byCategory = new Map<string, PromiseSettledResult<CategoryRead>>();
  NARRATIVE_AUDIT_CATEGORIES.forEach((c, i) => {
    byCategory.set(c, categoryRs[i] as PromiseSettledResult<CategoryRead>);
  });

  const notes: Record<NarrativeSectionId, DegradeNote[]> = {
    plan: [],
    verdicts: [],
    diff: [],
    acceptance: [],
    approvals: [],
    merge: [],
  };
  const note = (section: NarrativeSectionId, kind: DegradeKind, read: string, message: string) => {
    notes[section].push({ section, kind, read, message });
  };

  /**
   * Entries for `category`, or null when its read rejected. A read that hit
   * the page bound returns its entries and records an `incomplete` note on
   * each section named.
   */
  const entriesFor = (category: string, sections: NarrativeSectionId[]): AuditEntry[] | null => {
    const r = byCategory.get(category);
    if (!r || r.status === 'rejected') return null;
    if (r.value.truncated) {
      for (const s of sections) {
        note(
          s,
          'incomplete',
          `audit:${category}`,
          `${category} history truncated after ${AUDIT_MAX_PAGES} pages`,
        );
      }
    }
    return r.value.entries;
  };
  const failedRead = (category: string): string => {
    const r = byCategory.get(category);
    return r && r.status === 'rejected' ? errorText(r.reason) : 'read failed';
  };

  const stages: Stage[] | null =
    stagesR.status === 'fulfilled' ? (stagesR.value as { items: Stage[] }).items : null;

  // Phase 2: the two artifact reads that depend on phase-1 results.
  const acceptanceEntries = entriesFor('acceptance_outcome_recorded', ['acceptance']);
  const outcome = acceptanceEntries ? decidingOutcome(acceptanceEntries, stages) : null;
  const [planR, acceptanceArtifactR] = await Promise.allSettled([
    stages ? readPlanArtifact(client, stages) : Promise.reject(new Error('run stages unavailable')),
    outcome?.artifactId ? client.getArtifact(outcome.artifactId) : Promise.resolve(null),
  ]);

  // --- plan -------------------------------------------------------------
  let plan: PlanModel | null = null;
  if (planR.status === 'rejected') {
    note('plan', 'read_failed', 'plan artifact', `no plan artifact: ${errorText(planR.reason)}`);
  } else if (planR.value.artifact === null) {
    note('plan', 'absent', 'plan artifact', `no plan artifact (${planR.value.absent})`);
  } else {
    plan = derivePlan(planR.value.artifact);
    if (plan === null) {
      note(
        'plan',
        'unreadable',
        'plan artifact',
        'no plan artifact: content is not a standard_v1 plan',
      );
    }
  }

  // --- verdicts ---------------------------------------------------------
  let verdicts: VerdictsModel | null = null;
  {
    const reviewEntries: AuditEntry[] = [];
    let readable = false;
    let invalid = 0;
    for (const category of REVIEW_CATEGORIES) {
      const entries = entriesFor(category, ['verdicts']);
      if (!entries) {
        const subject = category === 'plan_reviewed' ? 'plan' : 'change';
        note(
          'verdicts',
          'read_failed',
          `audit:${category}`,
          `Fishhawk couldn't read the ${subject} reviews in the record. Reload the page to try again.`,
        );
        continue;
      }
      readable = true;
      for (const entry of entries) {
        if (entry?.run_id === runId && entry.category === category) reviewEntries.push(entry);
        else invalid++;
      }
    }
    if (history.gaps.length) {
      note(
        'verdicts',
        history.gate ? 'incomplete' : 'read_failed',
        'getRunGateView',
        `Fishhawk couldn't read ${listWords(history.gaps)}. Reload the page to try again.`,
      );
    }
    if (readable || history.gate) {
      const { rows, undecodable } = decodeReviewVerdicts(reviewEntries);
      const missed = undecodable + invalid;
      if (missed) {
        note(
          'verdicts',
          'unreadable',
          'audit:review',
          `${countWordCap(missed)} review ${missed === 1 ? 'verdict was' : 'verdicts were'} unreadable. Reload the page to try again.`,
        );
      }
      verdicts = { history, verdicts: joinConcernLifecycle(rows, history.gate) };
    }
  }

  // --- diff summary -----------------------------------------------------
  let policyPayload: unknown = undefined;
  {
    const planGap = notes.plan.find((n) => n.read === 'plan artifact');
    if (plan === null) {
      note('diff', planGap?.kind ?? 'absent', 'plan artifact', 'declared scope unavailable');
    }
    const policyEntries = entriesFor('policy_evaluated', ['diff']);
    if (policyEntries === null) {
      note(
        'diff',
        'read_failed',
        'audit:policy_evaluated',
        `staged scope unavailable: ${failedRead('policy_evaluated')}`,
      );
    } else {
      // An older check is about an older change, so it can't stand in for the newest.
      // Every step's upload is checked, but only building changes files.
      const newest = policyEntries
        .filter((e) => BUILT_BY.has((e.payload as { stage_type?: unknown } | null)?.stage_type))
        .sort((a, b) => b.sequence - a.sequence)
        .at(0);
      if (newest && decodePolicyDiff(newest.payload) !== null) {
        policyPayload = newest.payload;
      } else if (newest) {
        note(
          'diff',
          'unreadable',
          'audit:policy_evaluated',
          'staged scope unreadable: the newest policy_evaluated entry has no diff',
        );
      } else {
        note('diff', 'absent', 'audit:policy_evaluated', 'staged scope not yet evaluated');
      }
    }
  }
  const diff = deriveScopeDivergence(plan ? plan.scopeFiles : null, policyPayload);

  // --- acceptance -------------------------------------------------------
  let acceptance: AcceptanceModel | null = null;
  if (acceptanceEntries === null) {
    note(
      'acceptance',
      'read_failed',
      'audit:acceptance_outcome_recorded',
      `acceptance outcome unavailable: ${failedRead('acceptance_outcome_recorded')}`,
    );
  } else {
    const unshipped = entriesFor('acceptance_verdict_unshipped', ['acceptance']);
    if (unshipped === null) {
      note(
        'acceptance',
        'read_failed',
        'audit:acceptance_verdict_unshipped',
        `newer acceptance rounds unavailable: ${failedRead('acceptance_verdict_unshipped')}`,
      );
    }
    const planCriteria = plan ? plan.acceptanceCriteria : [];
    if (plan === null) {
      note(
        'acceptance',
        'absent',
        'plan artifact',
        'acceptance criteria inventory unavailable (no plan artifact)',
      );
    }
    if (outcome === null) {
      acceptance = {
        outcome: null,
        rows: deriveAcceptanceRows(planCriteria, null),
        body: null,
      };
    } else if (outcome.artifactId === undefined) {
      acceptance = { outcome, rows: [], body: null };
    } else if (acceptanceArtifactR.status === 'rejected') {
      note(
        'acceptance',
        'read_failed',
        'acceptance artifact',
        `per-criterion evidence unavailable: ${errorText(acceptanceArtifactR.reason)}`,
      );
      acceptance = { outcome, rows: null, body: null };
    } else {
      const artifact = acceptanceArtifactR.value as Artifact | null;
      const body = artifact ? decodeAcceptanceArtifact(artifact.content) : null;
      if (artifact === null || body === null) {
        note(
          'acceptance',
          'unreadable',
          'acceptance artifact',
          'unreadable acceptance artifact: per-criterion evidence unavailable',
        );
        acceptance = {
          outcome,
          rows: null,
          body: null,
        };
      } else {
        acceptance = {
          outcome,
          rows: deriveAcceptanceRows(planCriteria, body),
          body,
        };
      }
    }
    if (outcome) acceptance.earlier = earlierRound(outcome, stages, unshipped ?? []);
    if (
      acceptanceEntries.some(
        (e) =>
          e.sequence > (outcome?.sequence ?? -1) &&
          (e.stage_id ?? null) === (outcome?.stageId ?? null),
      )
    ) {
      note(
        'acceptance',
        'unreadable',
        'audit:acceptance_outcome_recorded',
        'the newest acceptance outcome could not be decoded',
      );
    }
  }

  // --- approvals --------------------------------------------------------
  let approvals: ApprovalRow[] | null = null;
  {
    const es = entriesFor('approval_submitted', ['approvals']);
    if (es === null) {
      note(
        'approvals',
        'read_failed',
        'audit:approval_submitted',
        `approvals unavailable: ${failedRead('approval_submitted')}`,
      );
    } else {
      approvals = deriveApprovals(es);
    }
  }

  // --- merge ------------------------------------------------------------
  let merge: MergeSectionModel | null = null;
  {
    const mergeEntries: AuditEntry[] = [];
    let readable = 0;
    const unavailable: string[] = [];
    for (const c of MERGE_CATEGORIES) {
      const es = entriesFor(c, ['merge']);
      if (es === null) {
        unavailable.push(c);
        note('merge', 'read_failed', `audit:${c}`, `${c} unavailable: ${failedRead(c)}`);
      } else {
        readable++;
        mergeEntries.push(...es);
      }
    }
    if (readable > 0) merge = { merge: deriveMerge(mergeEntries), unavailable };
  }

  const sections: RunNarrativeSections = {
    plan: { model: plan, notes: notes.plan },
    verdicts: { model: verdicts, notes: notes.verdicts },
    diff: { model: diff, notes: notes.diff },
    acceptance: { model: acceptance, notes: notes.acceptance },
    approvals: { model: approvals, notes: notes.approvals },
    merge: { model: merge, notes: notes.merge },
  };
  return {
    run,
    stages,
    sections,
    degraded: (Object.keys(notes) as NarrativeSectionId[]).flatMap((s) => notes[s]),
  };
}
