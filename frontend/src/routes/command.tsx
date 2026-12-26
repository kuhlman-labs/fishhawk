import { useState } from 'react';
import { api } from '@/api/client';
import type { CaptainResponse, CaptainVerbResponse, HandoverBrief } from '@/api/captain';
import { useAsync, type AsyncState } from '@/api/use-async';
import { Button } from '@/components/ui/button';
import { Details } from '@/components/ui/details';
import { Page } from '@/components/ui/page';
import { PageTitle } from '@/components/ui/page-title';
import { TextLink } from '@/components/ui/text-link';
import { Answers, FailureNotice, TextInput } from '@/decisions/parts';
import { useAnswer } from '@/decisions/use-answer';
import { personName, waitedFor } from '@/lib/words';
import {
  CaptainDoubts,
  NO_CAPTAIN_RECORD,
  Person,
  SkippedEntries,
} from '@/repository/captain-summary';
import { HandoverBriefSummary } from '@/repository/handover-brief';
import { offerBriefNote } from '@/repository/offer-note';
import { errorCode } from '@/repository/error-code';
import { Loaded } from '@/repository/loaded';
import { COMMAND_FINAL, COMMAND_REFUSED } from '@/repository/refusals';
import { useRepository, type Repository } from '@/repository/use-repository';

const LAPSED = 'Earlier confirmations of agent limits no longer count.';

/*
 * Change of command. The record decides which answers exist: an offer can be
 * accepted or withdrawn, a captain can offer or step down, and an empty seat
 * can be taken. Who may give each answer is the server's decision alone.
 */
export function CommandRoute() {
  const repository = useRepository();
  return <CommandPage key={repository.repo} {...repository} />;
}

function CommandPage({ repo, path }: Repository) {
  const captain = useAsync(() => api.getCaptain(repo), [repo]);
  const brief = useAsync(() => api.getHandoverBrief({ repo }), [repo]);
  const unsupported =
    captain.status === 'error' && errorCode(captain.error) === 'captain_unconfigured';
  return (
    <Page>
      {captain.status === 'ok' ? (
        <Command record={captain.data} brief={brief} repo={repo} path={path} />
      ) : (
        <div className="space-y-4">
          <PageTitle>Command of {repo}</PageTitle>
          {unsupported ? (
            <p>{NO_CAPTAIN_RECORD}</p>
          ) : (
            <Loaded
              state={captain}
              loading="Checking who is captain…"
              failed="The captain record didn't load, so nothing can be changed here. Reload the page to try again."
            >
              {() => null}
            </Loaded>
          )}
        </div>
      )}
      <HandoverBriefSummary state={brief} repo={repo} />
      <p>
        <TextLink to={path}>Back to {repo}</TextLink>
      </p>
    </Page>
  );
}

function Command({
  record,
  brief,
  repo,
  path,
}: {
  record: CaptainResponse;
  brief: AsyncState<HandoverBrief>;
  repo: string;
  path: string;
}) {
  const [successor, setSuccessor] = useState('');
  const { submitting, failure, send, returnTo } = useAnswer(COMMAND_FINAL, COMMAND_REFUSED);
  const { captain, pending_offer: offer } = record;
  const canAnswer = !failure || failure.canAnswer;

  const nowCaptain = (result: CaptainVerbResponse) =>
    returnTo(
      path,
      `${result.captain ? personName(result.captain.subject) : 'The next captain'} is now captain. ${LAPSED}`,
    );
  const accept = () => send(() => api.captainAccept(repo), nowCaptain);
  const claim = () => send(() => api.captainClaim(repo), nowCaptain);
  const withdraw = () =>
    send(
      () => api.captainWithdraw(repo),
      () => returnTo(path, 'Withdrew the offer. The captain has not changed.'),
    );
  const relinquish = () =>
    send(
      () => api.captainRelinquish(repo),
      () => returnTo(path, `Stepped down. Nobody is captain of ${repo} now. ${LAPSED}`),
    );
  const makeOffer = () => {
    const to = successor.trim();
    if (!to) return;
    void send(
      () => api.captainOffer({ repo, successor: to }),
      () =>
        returnTo(
          path,
          `Offered command to ${personName(to)}. The captain doesn't change until they accept.`,
        ),
    );
  };

  const offerForm = (primary: boolean) => (
    <div className="space-y-4">
      <TextInput
        id="successor"
        label="Who should be captain next?"
        help="Give the service they sign in with, then their name. For example, github:octo."
        value={successor}
        onChange={setSuccessor}
        disabled={submitting}
      />
      <Answers
        submitting={submitting}
        hint={
          !successor.trim()
            ? 'Say who should be captain next first.'
            : offer
              ? 'This replaces the offer that is waiting.'
              : 'The captain stays in command until they accept.'
        }
      >
        <Button
          variant={primary ? 'primary' : 'secondary'}
          size="touch"
          data-captain-verb="offer"
          disabled={submitting || !successor.trim()}
          onClick={makeOffer}
        >
          Offer command
        </Button>
      </Answers>
    </div>
  );

  const stepDown = (
    <Details label="Step down without a next captain">
      <Answers
        submitting={submitting}
        hint="Nobody will be captain until someone takes command. You can't undo this here."
      >
        <Button
          variant="secondary"
          size="touch"
          data-captain-verb="relinquish"
          disabled={submitting}
          onClick={relinquish}
        >
          Step down
        </Button>
      </Answers>
    </Details>
  );

  const claimAnswer = (primary: boolean) => (
    <div className="space-y-4">
      <p>
        The server checks you against the rules for who may approve work here. If the rules
        don&apos;t limit that, you can still take command, and the record will say you weren&apos;t
        checked.
      </p>
      <Answers submitting={submitting} hint="The record will name you as captain.">
        <Button
          variant={primary ? 'primary' : 'secondary'}
          size="touch"
          data-captain-verb="claim"
          disabled={submitting}
          onClick={claim}
        >
          Take command
        </Button>
      </Answers>
    </div>
  );

  if (offer) {
    const offered = waitedFor(offer.offered_at);
    return (
      <section className="space-y-4">
        <PageTitle>Hand command to {personName(offer.successor)}?</PageTitle>
        <SkippedEntries record={record} />
        <p>
          <Person subject={offer.offered_by} /> offered command of {repo} to{' '}
          <Person subject={offer.successor} />
          {offered && ` ${offered} ago`}. Only the person named can accept, and only the person who
          offered can withdraw.
        </p>
        {!offer.identity_verified && (
          <p>
            Fishhawk can&apos;t confirm who {personName(offer.successor)} is. The name doesn&apos;t
            say which service they sign in with.
          </p>
        )}
        <p>{offerBriefNote(offer, brief)}</p>
        <FailureNotice failure={failure} />
        {canAnswer && (
          <>
            <Answers
              submitting={submitting}
              hint="Accepting changes the captain, and the limits need confirming again."
            >
              <Button
                variant="primary"
                size="touch"
                data-captain-verb="accept"
                disabled={submitting}
                onClick={accept}
              >
                Accept command
              </Button>
              <Button
                variant="secondary"
                size="touch"
                data-captain-verb="withdraw"
                disabled={submitting}
                onClick={withdraw}
              >
                Withdraw the offer
              </Button>
            </Answers>
            <div>
              {captain ? (
                <>
                  <Details label="Offer it to someone else">{offerForm(false)}</Details>
                  {stepDown}
                </>
              ) : (
                <Details label="Take command without the offer">{claimAnswer(false)}</Details>
              )}
            </div>
          </>
        )}
      </section>
    );
  }

  if (!captain) {
    return (
      <section className="space-y-4">
        <PageTitle>Take command of {repo}?</PageTitle>
        <SkippedEntries record={record} />
        <p>
          Nobody is captain. The captain answers for what agents do here.{' '}
          {record.last_captain
            ? `The last one was ${personName(record.last_captain)}.`
            : 'There has never been one.'}
        </p>
        <FailureNotice failure={failure} />
        {canAnswer && claimAnswer(true)}
      </section>
    );
  }

  return (
    <section className="space-y-4">
      <PageTitle>Hand over command of {repo}?</PageTitle>
      <SkippedEntries record={record} />
      <p>
        <Person subject={captain.subject} /> is captain. The captain answers for what agents do
        here.
      </p>
      <CaptainDoubts captain={captain} />
      <FailureNotice failure={failure} />
      {canAnswer && (
        <>
          {offerForm(true)}
          {stepDown}
        </>
      )}
    </section>
  );
}
