import { useNavigate, useSearchParams } from 'react-router';
import { useAuth } from '@/auth/use-auth';
import { QuietFrame } from '@/components/quiet-frame';
import { Button } from '@/components/ui/button';
import { PageTitle } from '@/components/ui/page-title';

/*
 * For someone who signed in but has no account here. Going back to sign-in
 * would loop, so the only action is to sign out.
 *
 * `reason` picks from a fixed list and is never shown. The page also never says
 * who signed in: anyone can write a query, so a name from it could be false.
 */
const SETTING = 'FISHHAWKD_SINGLE_TENANT_ACCOUNT_KEY';

const REASONS = {
  no_membership_resolver: {
    why: 'This Fishhawk server has no way to look up who has access, so it turns everyone away. This is a setup problem, not a problem with your account.',
    remedy: `The person who runs the server needs to set up its database and workspace. If one person or organization uses it, they can set ${SETTING} to that GitHub login or organization.`,
  },
  no_admitting_account: {
    why: 'No workspace here includes your account.',
    remedy: `Ask a workspace admin to invite you. If you run this server for yourself, you can set ${SETTING} to your GitHub login instead.`,
  },
  unknown: {
    why: "Your account isn't a member of any workspace here.",
    remedy:
      'Ask a workspace admin to invite you, then sign in again. If nobody can sign in, the person who runs this server needs to finish setting it up.',
  },
};

export function AccessDenied() {
  const { signOut } = useAuth();
  const navigate = useNavigate();
  const reason = useSearchParams()[0].get('reason');
  const { why, remedy } =
    reason === 'no_membership_resolver' || reason === 'no_admitting_account'
      ? REASONS[reason]
      : REASONS.unknown;

  async function handleSignOut() {
    await signOut();
    navigate('/login', { replace: true });
  }

  return (
    <QuietFrame>
      <div className="space-y-6">
        <PageTitle>You don&apos;t have access</PageTitle>
        <div className="space-y-3 break-words">
          <p>{why}</p>
          <p>{remedy}</p>
        </div>
        <Button variant="primary" size="touch" onClick={handleSignOut}>
          Sign out
        </Button>
      </div>
    </QuietFrame>
  );
}
