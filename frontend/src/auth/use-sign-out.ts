import { useState } from 'react';
import { useNavigate } from 'react-router';
import { useAuth } from './use-auth';

/** Signs out, then opens the sign-in page. `failed` means the session is still open. */
export function useSignOut() {
  const { signOut } = useAuth();
  const navigate = useNavigate();
  const [failed, setFailed] = useState(false);

  async function leave() {
    setFailed(false);
    try {
      await signOut();
    } catch {
      setFailed(true);
      return;
    }
    navigate('/login', { replace: true });
  }

  return { leave, failed };
}

export const STILL_SIGNED_IN = "You're still signed in, because Fishhawk didn't answer. Try again.";
