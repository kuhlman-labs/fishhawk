import { api } from '@/api/client';
import { useAsync } from '@/api/use-async';
import { Details } from '@/components/ui/details';
import { Fact } from '@/components/ui/fact';
import { PartFailed } from '@/components/ui/load-state';
import { Notice } from '@/components/ui/notice';
import { SectionTitle } from '@/components/ui/page';
import { countWord } from '@/lib/words';
import { FileList } from './file-list';

/** Mirrors policy.EvaluationPayload in the backend. */
interface RulesPayload {
  diff?: { path?: string; status?: string }[];
  applied_constraints?: {
    forbidden_paths?: string[];
    allowed_paths?: string[];
    max_files_changed?: number;
    required_outcomes?: string[];
    ci_green?: boolean | null;
  };
  violations?: { constraint?: string; detail?: string; files?: string[] }[];
  passed?: boolean;
  skip_reason?: string;
  skip_detail?: string;
  deferred_outcomes?: string[];
}

const SKIPPED: Record<string, string> = {
  spec_unavailable: "This work has no saved copy of the repository's rules.",
  spec_unparseable: "The saved copy of the repository's rules can't be read.",
  workflow_not_in_spec: "This work's workflow isn't in the repository's rules.",
  stage_not_in_spec: "This step isn't in the workflow's rules.",
  no_diff_in_bundle: "The agent's upload didn't list the changed files.",
  bundle_unreadable: "The agent's upload can't be read.",
};

const RULES: Record<string, string> = {
  forbidden_paths: "Files that mustn't change",
  allowed_paths: 'Files that may change',
  max_files_changed: 'Most files that may change',
  required_outcomes: 'What must be true',
  ci_green: 'Checks on GitHub must pass',
};

function ruleName(key: string | undefined): string {
  if (!key) return 'Unnamed rule';
  return Object.hasOwn(RULES, key) ? RULES[key] : key;
}

/** Whether the change kept to the repository's rules. Only a recorded pass reads as one. */
export function Rules({ runId, stageId }: { runId: string; stageId: string }) {
  const result = useAsync(
    () => api.listRunAudit(runId, { stageId, category: 'policy_evaluated', limit: 500 }),
    [runId, stageId],
  );
  return (
    <section id="policy">
      <SectionTitle>Rules</SectionTitle>
      {result.status === 'loading' && (
        <p role="status" className="text-muted">
          Loading the rules check…
        </p>
      )}
      {result.status === 'error' && <PartFailed what="The rules check" error={result.error} />}
      {result.status === 'ok' &&
        (result.data.items.length === 0 ? (
          <p>The rules haven&apos;t been checked yet.</p>
        ) : (
          <RulesResult
            payload={
              ([...result.data.items].sort((a, b) => b.sequence - a.sequence)[0]
                .payload as RulesPayload | null) ?? {}
            }
          />
        ))}
    </section>
  );
}

function RulesResult({ payload }: { payload: RulesPayload }) {
  const violations = payload.violations ?? [];
  const applied = Object.entries(payload.applied_constraints ?? {}).filter(
    ([, value]) => value !== null && value !== 0 && !(Array.isArray(value) && value.length === 0),
  );
  const files = payload.diff?.length;

  if (payload.skip_reason) {
    const why = Object.hasOwn(SKIPPED, payload.skip_reason)
      ? SKIPPED[payload.skip_reason]
      : payload.skip_reason;
    return (
      <Notice tone={payload.passed === false ? 'failed' : 'warning'}>
        {payload.passed === false
          ? "The rules check failed because it couldn't run."
          : "The rules weren't checked."}{' '}
        {why}
        {payload.skip_detail && (
          <span className="text-small mt-1 block break-words whitespace-pre-wrap">
            {payload.skip_detail}
          </span>
        )}
      </Notice>
    );
  }

  return (
    <div className="space-y-4">
      {payload.passed === true ? (
        <p>
          The change kept to the rules
          {files !== undefined &&
            `. ${files === 1 ? 'One file was' : `${files} files were`} checked`}
          .
        </p>
      ) : (
        <Notice tone="failed">
          {violations.length > 0
            ? `The change broke ${countWord(violations.length)} rule${violations.length === 1 ? '' : 's'}.`
            : "The rules check didn't pass, and it recorded no reason."}
        </Notice>
      )}
      {violations.map((v, i) => (
        <div key={i}>
          <h3 className="font-medium">{ruleName(v.constraint)}</h3>
          {v.detail && <p className="break-words">{v.detail}</p>}
          {v.files && v.files.length > 0 && <FileList files={v.files.map((path) => ({ path }))} />}
        </div>
      ))}
      {payload.deferred_outcomes && payload.deferred_outcomes.length > 0 && (
        <p>
          Not checked here: {payload.deferred_outcomes.map(ruleName).join(', ')}. GitHub decides
          that before a merge.
        </p>
      )}
      {applied.length > 0 && (
        <Details label="The rules that were checked">
          <dl>
            {applied.map(([key, value]) => (
              <Fact key={key} label={ruleName(key)}>
                {Array.isArray(value)
                  ? value.join('\n')
                  : typeof value === 'boolean'
                    ? value
                      ? 'Yes'
                      : 'No'
                    : String(value)}
              </Fact>
            ))}
          </dl>
        </Details>
      )}
    </div>
  );
}
