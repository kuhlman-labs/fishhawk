import { useState } from 'react';
import { api } from '@/api/client';
import type {
  AutonomyTier,
  DelegationLowerRequest,
  DelegationVerbResponse,
  RepoDelegationWorkflow,
} from '@/api/captain';
import { Button } from '@/components/ui/button';
import { Details } from '@/components/ui/details';
import { Notice } from '@/components/ui/notice';
import { PageTitle } from '@/components/ui/page-title';
import { Answers, FailureNotice, Select, TextArea, TextInput } from '@/decisions/parts';
import { useAnswer } from '@/decisions/use-answer';
import { plainId } from '@/lib/words';
import { fileLimitLevels, LEVELS, levelsBelow } from './limit-words';
import { LIMITS_FINAL, LIMITS_REFUSED } from './refusals';
import type { Repository } from './use-repository';

const splitList = (text: string) =>
  text
    .split(/[\n,]/)
    .map((part) => part.trim())
    .filter(Boolean);

/** `name=value` pairs. One without a name is dropped. */
function titleValues(text: string): Record<string, string> | undefined {
  const pairs = splitList(text).flatMap((pair) => {
    const at = pair.indexOf('=');
    return at > 0 ? [[pair.slice(0, at).trim(), pair.slice(at + 1).trim()]] : [];
  });
  return pairs.length > 0 ? (Object.fromEntries(pairs) as Record<string, string>) : undefined;
}

const options = (levels: AutonomyTier[]) =>
  levels.map((value) => ({ value, label: LEVELS[value] }));

/*
 * Asks for stricter limits. It can only lower: the choices stop below today's
 * level, and the server checks again. The answer files one issue for a person
 * to act on and changes nothing in force, so it never says limits are lower.
 */
export function LowerLimits({
  workflow,
  repository,
  onCancel,
}: {
  workflow: RepoDelegationWorkflow;
  repository: Repository;
  onCancel: () => void;
}) {
  const { owner, name } = repository;
  const [level, setLevel] = useState<AutonomyTier | ''>('');
  const [paths, setPaths] = useState('');
  const [fileLevel, setFileLevel] = useState<AutonomyTier | ''>('');
  const [reason, setReason] = useState('');
  const [epic, setEpic] = useState('');
  const [labels, setLabels] = useState('');
  const [title, setTitle] = useState('');
  const [filed, setFiled] = useState<DelegationVerbResponse | null>(null);
  const { submitting, failure, send } = useAnswer(LIMITS_FINAL, LIMITS_REFUSED);

  const label = plainId(workflow.id);
  const current = workflow.autonomy;
  const levels = levelsBelow(current);

  if (filed) return <Filed result={filed} label={label} />;

  if (levels.length === 0) {
    return (
      <>
        <PageTitle>These limits can&apos;t be lowered here</PageTitle>
        <p>
          {current
            ? `Agents already have the lowest level for ${label}, where a person decides.`
            : `The rules set no overall level for ${label}, so there is nothing to lower from. Edit the rules file instead.`}
        </p>
        <Button variant="secondary" size="touch" onClick={onCancel}>
          Go back
        </Button>
      </>
    );
  }

  const fileLevels = fileLimitLevels(current, level);
  const files = splitList(paths);
  // A choice made before the overall level dropped may now be too high.
  const ceiling = fileLevel !== '' && fileLevels.includes(fileLevel) ? fileLevel : '';
  const halfDone = files.length > 0 !== (ceiling !== '');
  const something = level !== '' || (files.length > 0 && ceiling !== '');
  const ready = something && !halfDone && !!reason.trim();

  let hint = 'This files an issue for a person to act on. Limits stay as they are until then.';
  if (halfDone) hint = 'For certain files, give both the files and their level.';
  else if (!something) hint = 'Choose a lower level, or name files that need one.';
  else if (!reason.trim()) hint = 'Say why first.';

  function submit() {
    if (!ready) return;
    const body: DelegationLowerRequest = { workflow: workflow.id, reason: reason.trim() };
    if (level !== '') body.proposed_tier = level;
    if (files.length > 0 && ceiling !== '') {
      body.proposed_escalation = { paths: files, max_autonomy: ceiling };
    }
    if (epic.trim()) body.parent_epic = epic.trim();
    const extra = splitList(labels);
    if (extra.length > 0) body.labels = extra;
    const values = titleValues(title);
    if (values) body.title_vars = values;
    void send(() => api.lowerRepoDelegation(owner, name, body), setFiled);
  }

  const pick = (value: string, from: AutonomyTier[]) => from.find((l) => l === value) ?? '';

  return (
    <>
      <PageTitle>What should be stricter for {label}?</PageTitle>
      <FailureNotice failure={failure} />
      {(!failure || failure.canAnswer) && (
        <div className="space-y-6">
          <Select
            id="level"
            label="Overall level"
            placeholder={`Keep it at ${current}`}
            options={options(levels)}
            value={level}
            onChange={(value) => setLevel(pick(value, levels))}
            disabled={submitting}
          />
          <div className="space-y-4">
            <TextArea
              id="files"
              label="Files that need a lower level (optional)"
              help="One pattern on each line. For example, db/migrations/**"
              value={paths}
              onChange={setPaths}
              disabled={submitting}
            />
            <Select
              id="file-level"
              label="Highest level for those files"
              placeholder="Choose a level"
              options={options(fileLevels)}
              value={ceiling}
              onChange={(value) => setFileLevel(pick(value, fileLevels))}
              disabled={submitting}
            />
          </div>
          <TextArea
            id="reason"
            label="Why should it be stricter?"
            value={reason}
            onChange={setReason}
            disabled={submitting}
          />
          <Details label="Details for the issue (optional)">
            <div className="space-y-4">
              <TextInput
                id="epic"
                label="Parent epic"
                help="For example, #1196"
                value={epic}
                onChange={setEpic}
                disabled={submitting}
              />
              <TextInput
                id="labels"
                label="Labels"
                help="Put commas between them."
                value={labels}
                onChange={setLabels}
                disabled={submitting}
              />
              <TextInput
                id="title"
                label="Title values"
                help="Needed only if this repository's issue titles have blanks to fill. For example, area=backend"
                value={title}
                onChange={setTitle}
                disabled={submitting}
              />
            </div>
          </Details>
          <Answers submitting={submitting} hint={hint}>
            <Button
              variant="primary"
              size="touch"
              data-delegation-verb="lower"
              disabled={submitting || !ready}
              onClick={submit}
            >
              Ask for stricter limits
            </Button>
            <Button variant="secondary" size="touch" disabled={submitting} onClick={onCancel}>
              Go back
            </Button>
          </Answers>
        </div>
      )}
    </>
  );
}

function Filed({ result, label }: { result: DelegationVerbResponse; label: string }) {
  const { filed } = result;
  return (
    <>
      <PageTitle>Asked for stricter limits for {label}</PageTitle>
      <Notice>
        {filed ? (
          <>
            Filed issue{' '}
            <a
              href={filed.url}
              target="_blank"
              rel="noreferrer"
              className="focus-visible:outline-ink underline underline-offset-4 focus-visible:outline-2 focus-visible:outline-offset-3"
            >
              #{filed.number}
            </a>
            : {filed.title}
          </>
        ) : (
          "Recorded the request, but the server didn't say which issue it filed."
        )}
      </Notice>
      <p>The limits haven&apos;t changed. They change when a person edits the rules file.</p>
    </>
  );
}
