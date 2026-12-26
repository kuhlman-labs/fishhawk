import { useState } from 'react';
import { api } from '@/api/client';
import type { AttentionItem } from '@/api/types';
import { DECISION_VERBS } from '@/attention/decision-verbs';
import { Button } from '@/components/ui/button';
import { countWord } from '@/lib/words';
import { Answers, CannotAnswer, FailureNotice, Question, TextArea, WorkLink } from './parts';
import { useAnswer } from './use-answer';

const FINAL = {
  invalid_state_transition: 'The agent is no longer waiting for this.',
  clarification_answer_invalid: 'The questions have changed. Reload the page to see the new ones.',
};

/** An agent can't write its plan until a person answers. */
export function ClarificationDecision({ item }: { item: AttentionItem }) {
  const [answers, setAnswers] = useState<Record<string, string>>({});
  const { submitting, failure, send, returnToQueue } = useAnswer(FINAL);
  const { stage_id: stageId } = item;
  const questions = item.context.questions ?? [];
  if (!stageId || questions.length === 0) {
    return (
      <CannotAnswer>
        Fishhawk couldn&apos;t read the agent&apos;s questions, so no answer can be recorded. Reload
        the page to try again.
      </CannotAnswer>
    );
  }

  const one = questions.length === 1;
  const complete = questions.every((q) => answers[q.id]?.trim());
  const [verb] = DECISION_VERBS.clarification;
  const submit = () =>
    send(
      () =>
        api.answerClarification(stageId, {
          answers: questions.map((q) => ({ id: q.id, answer: answers[q.id].trim() })),
        }),
      () => returnToQueue(`Sent your ${one ? 'answer' : 'answers'} for "${item.title}".`),
    );

  return (
    <article className="space-y-6">
      <Question
        title={
          one
            ? 'The agent has a question'
            : `The agent has ${countWord(questions.length)} questions`
        }
        item={item}
      >
        <p>
          It can&apos;t plan &ldquo;{item.title}&rdquo; without your {one ? 'answer' : 'answers'}.
        </p>
      </Question>
      <FailureNotice failure={failure} />
      {(!failure || failure.canAnswer) && (
        <div className="space-y-8">
          {questions.map((q, i) => (
            <div key={q.id} className="space-y-3">
              <TextArea
                id={`answer-${i}`}
                label={q.question}
                help={
                  q.recommended_default
                    ? `The agent suggests: ${q.recommended_default}`
                    : 'The agent made no suggestion.'
                }
                value={answers[q.id] ?? ''}
                onChange={(value) => setAnswers((prev) => ({ ...prev, [q.id]: value }))}
                disabled={submitting}
              />
              {q.recommended_default && (
                <Button
                  variant="secondary"
                  size="touch"
                  disabled={submitting}
                  onClick={() =>
                    setAnswers((prev) => ({ ...prev, [q.id]: q.recommended_default ?? '' }))
                  }
                >
                  Use this suggestion
                </Button>
              )}
            </div>
          ))}
          <Answers
            submitting={submitting}
            hint={
              complete
                ? "The agent must follow this. You can't undo it here."
                : one
                  ? 'Write an answer first.'
                  : 'Answer every question first.'
            }
          >
            <Button
              variant="primary"
              size="touch"
              data-decision-verb={verb}
              disabled={submitting || !complete}
              onClick={() => complete && submit()}
            >
              {verb} {one ? 'answer' : 'answers'}
            </Button>
          </Answers>
        </div>
      )}
      <WorkLink item={item} />
    </article>
  );
}
