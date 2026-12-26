import { useState } from 'react';
import { useLocation, useSearchParams } from 'react-router';
import { api } from '@/api/client';
import type { RepoDelegation, RepoDelegationWorkflow } from '@/api/captain';
import { useAsync } from '@/api/use-async';
import { Button } from '@/components/ui/button';
import { Notice } from '@/components/ui/notice';
import { Page } from '@/components/ui/page';
import { PageTitle } from '@/components/ui/page-title';
import { Row } from '@/components/ui/row';
import { StateText } from '@/components/ui/state-text';
import { TextLink } from '@/components/ui/text-link';
import type { DecidedState } from '@/decisions/decision-path';
import { Answers, Fact, FailureNotice } from '@/decisions/parts';
import { useAnswer } from '@/decisions/use-answer';
import { capitalized, listWords, personName, plainId } from '@/lib/words';
import {
  readConfirmations,
  statusFor,
  statusLabel,
  statusSentence,
  UNSUPPORTED,
  type Confirmations,
} from '@/repository/confirmation';
import { actionName, answersFor } from '@/repository/limit-words';
import { LimitFacts } from '@/repository/limit-facts';
import { Loaded } from '@/repository/loaded';
import { LowerLimits } from '@/repository/lower-limits';
import { LIMITS_FINAL, LIMITS_REFUSED } from '@/repository/refusals';
import { useRepository, type Repository } from '@/repository/use-repository';

/*
 * Agent limits: a list of the kinds of work, then one question for each at
 * `?workflow=`. Both reads use the rules on the default branch and never fall
 * back to an older copy by themselves.
 */
export function LimitsRoute() {
  const repository = useRepository();
  const workflow = useSearchParams()[0].get('workflow');
  const key = `${repository.repo}?${workflow ?? ''}`;
  return (
    <Page>
      {workflow ? (
        <OneLimit key={key} id={workflow} {...repository} />
      ) : (
        <AllLimits key={key} {...repository} />
      )}
    </Page>
  );
}

function useLimits({ owner, name }: Repository) {
  // Reading again after a refusal has to replace what the person was shown.
  const [reading, setReading] = useState(0);
  const view = useAsync(() => api.getRepoDelegation(owner, name), [owner, name, reading]);
  const verdicts = useAsync(
    () => api.getRepoDelegationConfirmation(owner, name),
    [owner, name, reading],
  );
  return { view, verdicts, readAgain: () => setReading((n) => n + 1) };
}

const FAILED = "Agent limits didn't load, so nothing can be confirmed or lowered here.";

function ConfirmationsNotice({ confirmations }: { confirmations: Confirmations }) {
  if (confirmations.kind === 'unsupported') return <Notice tone="warning">{UNSUPPORTED}</Notice>;
  if (confirmations.kind !== 'unknown') return null;
  return (
    <Notice tone="warning">
      Fishhawk can&apos;t say which limits the captain has confirmed.
      <span className="text-small text-muted block break-words">{confirmations.why}</span>
    </Notice>
  );
}

function AllLimits(repository: Repository) {
  const { repo, path, limitsPath } = repository;
  const { view, verdicts } = useLimits(repository);
  const decided = (useLocation().state as DecidedState | null)?.decided;
  return (
    <>
      <div className="space-y-4">
        {decided && <Notice>{decided}</Notice>}
        <PageTitle>Agent limits</PageTitle>
        <p>
          What agents may do in {repo} without a person. The captain confirms these limits, and can
          ask for stricter ones here. Making them looser means editing the rules file.
        </p>
      </div>
      <Loaded state={view} loading="Loading agent limits…" failed={FAILED}>
        {(data) => {
          const confirmations = readConfirmations(data, verdicts);
          return (
            <div className="space-y-6">
              <ConfirmationsNotice confirmations={confirmations} />
              {data.workflows.length === 0 && (
                <p>The rules don&apos;t describe any kind of work, so there are no limits.</p>
              )}
              <ul aria-label="Kinds of work">
                {data.workflows.map((w) => (
                  <Row
                    key={w.id}
                    to={`${limitsPath}?workflow=${encodeURIComponent(w.id)}`}
                    name={capitalized(plainId(w.id))}
                    fact={summary(w)}
                    end={
                      <StateText
                        state={statusLabel(confirmations, statusFor(data, confirmations, w.id))}
                      />
                    }
                  />
                ))}
              </ul>
            </div>
          );
        }}
      </Loaded>
      <p>
        <TextLink to={path}>Back to {repo}</TextLink>
      </p>
    </>
  );
}

function summary(workflow: RepoDelegationWorkflow): string {
  const answers = answersFor(workflow);
  const allowed = answers.filter((a) => a.allowed).map((a) => actionName(a.action).toLowerCase());
  if (allowed.length > 0) return `Agents may, on conditions: ${listWords(allowed)}`;
  return answers.some((a) => a.answer.startsWith('Unknown'))
    ? 'Some limits are unknown'
    : 'A person decides everything';
}

function OneLimit({ id, ...repository }: Repository & { id: string }) {
  const { owner, name, limitsPath } = repository;
  const { view, verdicts, readAgain } = useLimits(repository);
  const answer = useAnswer(LIMITS_FINAL, LIMITS_REFUSED);
  const { submitting, failure, send, returnTo } = answer;
  const [lowering, setLowering] = useState(false);
  const label = plainId(id);

  // The confirmation names the exact limits on the screen, so that a change
  // nobody has read can't be confirmed.
  const confirm = (workflow: RepoDelegationWorkflow) =>
    send(
      () =>
        api.confirmRepoDelegation(owner, name, {
          workflow: workflow.id,
          content_hash: workflow.content_hash,
        }),
      () => returnTo(limitsPath, `Confirmed the agent limits for ${label}.`),
      (code) => {
        if (code === 'delegation_hash_stale') readAgain();
      },
    );

  const question = (data: RepoDelegation) => {
    const workflow = data.workflows.find((w) => w.id === id);
    if (!workflow) {
      return (
        <>
          <PageTitle>No limits for {label}</PageTitle>
          <p>
            The rules don&apos;t include this kind of work. It may have been renamed or removed.
          </p>
        </>
      );
    }
    const confirmations = readConfirmations(data, verdicts);
    const status = statusFor(data, confirmations, id);
    const confirmed = status?.status === 'confirmed';
    const vacant = confirmations.kind === 'known' && confirmations.data.captain === null;
    const asked = status?.lower_proposal;

    if (lowering) {
      return (
        <LowerLimits
          workflow={workflow}
          repository={repository}
          onCancel={() => setLowering(false)}
        />
      );
    }
    return (
      <>
        <div className="space-y-3">
          <PageTitle>
            {confirmed ? `Agent limits for ${label}` : `Keep these agent limits for ${label}?`}
          </PageTitle>
          {confirmations.kind === 'known' && <p>{statusSentence(status)}</p>}
          {confirmations.kind === 'loading' && (
            <p role="status" className="text-muted">
              Checking whether the captain has confirmed these…
            </p>
          )}
        </div>
        <ConfirmationsNotice confirmations={confirmations} />
        <LimitFacts workflow={workflow} />
        {asked && (
          <dl>
            <Fact label="Already asked for">
              {personName(asked.subject)} asked for stricter limits: {asked.reason}
              <span className="text-small text-muted block break-all">{asked.filed_ref}</span>
            </Fact>
          </dl>
        )}
        <FailureNotice failure={failure} />
        {vacant && (
          <p>
            Nobody is captain, so nobody can confirm or lower these limits.{' '}
            <TextLink to={repository.commandPath}>Take command</TextLink>
          </p>
        )}
        {!vacant && confirmations.kind !== 'unsupported' && (!failure || failure.canAnswer) && (
          <Answers
            submitting={submitting}
            hint={
              confirmed
                ? 'Only the captain can ask.'
                : 'Only the captain can answer. Limits stay in force either way.'
            }
          >
            {!confirmed && (
              <Button
                variant="primary"
                size="touch"
                data-delegation-verb="confirm"
                disabled={submitting}
                onClick={() => confirm(workflow)}
              >
                Confirm these limits
              </Button>
            )}
            <Button
              variant={confirmed ? 'primary' : 'secondary'}
              size="touch"
              disabled={submitting}
              onClick={() => setLowering(true)}
            >
              Ask for stricter limits
            </Button>
          </Answers>
        )}
      </>
    );
  };

  return (
    <>
      <article className="space-y-6">
        {view.status !== 'ok' && (
          <>
            <PageTitle>Agent limits for {label}</PageTitle>
            <FailureNotice failure={failure} />
          </>
        )}
        <Loaded state={view} loading="Loading agent limits…" failed={FAILED}>
          {question}
        </Loaded>
      </article>
      <p>
        <TextLink to={limitsPath}>Back to agent limits</TextLink>
      </p>
    </>
  );
}
