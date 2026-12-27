import { useContext } from 'react';
import type { CaptainRecord, CaptainResponse } from '@/api/captain';
import type { AsyncState } from '@/api/use-async';
import { AuthContext } from '@/auth/auth-context';
import { Notice } from '@/components/ui/notice';
import { TextLink } from '@/components/ui/text-link';
import { countWordCap, personName, shortTime } from '@/lib/words';
import { errorCode } from './error-code';
import { Loaded } from './loaded';

/*
 * A name, marked when it matches the signed-in login. The match is only a
 * hint, because the session doesn't say which service the login belongs to. It
 * never hides or disables anything.
 */
export function Person({ subject }: { subject: string }) {
  const login = useContext(AuthContext)?.user?.github_login;
  const name = personName(subject);
  return (
    <>
      {name}
      {!!login && name === login && ' (you)'}
    </>
  );
}

/** What the record leaves uncertain about the person in command. */
export function CaptainDoubts({ captain }: { captain: CaptainRecord }) {
  return (
    <>
      {!captain.identity_verified && (
        <p>
          Fishhawk can&apos;t confirm who this is. The name comes from an access token, not a GitHub
          or GitLab sign-in.
        </p>
      )}
      {captain.claim_verified === false && (
        <p>
          They took command without an approval check, because the rules didn&apos;t say who may
          approve.
        </p>
      )}
    </>
  );
}

export function SkippedEntries({ record }: { record: CaptainResponse }) {
  const n = record.skipped_entries;
  if (n === 0) return null;
  return (
    <Notice tone="warning">
      {countWordCap(n)} captain {n === 1 ? 'entry' : 'entries'} couldn&apos;t be read, so this may
      be out of date.
    </Notice>
  );
}

export const NO_CAPTAIN_RECORD =
  "This Fishhawk server doesn't keep a captain record, so it can't say who is in command.";

export function CaptainSummary({
  state,
  commandPath,
}: {
  state: AsyncState<CaptainResponse>;
  commandPath: string;
}) {
  if (state.status === 'error' && errorCode(state.error) === 'captain_unconfigured') {
    return <p>{NO_CAPTAIN_RECORD}</p>;
  }
  return (
    <Loaded
      state={state}
      loading="Checking who is captain…"
      failed="The captain record didn't load, so this page can't say who is in command."
    >
      {(record) => {
        const { captain, pending_offer: offer } = record;
        return (
          <div className="space-y-3">
            <SkippedEntries record={record} />
            {captain ? (
              <>
                <p>
                  <Person subject={captain.subject} /> is captain, since{' '}
                  {shortTime(captain.assigned_at)}. The captain answers for what agents do here.
                </p>
                <CaptainDoubts captain={captain} />
              </>
            ) : (
              <p>
                Nobody is captain, so nobody answers for what agents do here.{' '}
                {record.last_captain
                  ? `The last captain was ${personName(record.last_captain)}.`
                  : 'There has never been one.'}
              </p>
            )}
            {offer && (
              <p>
                <Person subject={offer.offered_by} /> has offered command to{' '}
                <Person subject={offer.successor} />.
              </p>
            )}
            <p>
              <TextLink to={commandPath}>
                {offer ? 'Open the offer' : captain ? 'Hand over command' : 'Take command'}
              </TextLink>
            </p>
          </div>
        );
      }}
    </Loaded>
  );
}
