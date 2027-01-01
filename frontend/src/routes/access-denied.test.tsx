import { describe, expect, it, vi } from 'vitest';
import { fireEvent, render, screen } from '@testing-library/react';
import { MemoryRouter, Route, Routes } from 'react-router';
import { AccessDenied } from './access-denied';
import { AuthContext } from '@/auth/auth-context';
import type { AuthContextValue } from '@/auth/types';

function renderPage(query = '', signOut = vi.fn(async () => {})) {
  const value: AuthContextValue = {
    status: 'denied',
    user: null,
    reload: vi.fn(async () => {}),
    signOut,
  };
  render(
    <AuthContext.Provider value={value}>
      <MemoryRouter initialEntries={[`/access-denied${query}`]}>
        <Routes>
          <Route path="/access-denied" element={<AccessDenied />} />
          <Route path="/login" element={<div>login page</div>} />
        </Routes>
      </MemoryRouter>
    </AuthContext.Provider>,
  );
  return signOut;
}

describe('AccessDenied', () => {
  const SETUP = /This is a setup problem/;
  const NOT_ADMITTED = /No workspace accepted this sign-in/;

  it('says what is wrong and who can fix it, with no reason given', () => {
    renderPage();
    expect(screen.getByRole('heading', { name: "You don't have access" })).toBeInTheDocument();
    expect(screen.getByText(/isn't a member of any workspace/)).toBeInTheDocument();
    expect(screen.getByText(/Ask a workspace admin to invite you/)).toBeInTheDocument();
    expect(screen.queryByText(SETUP)).toBeNull();
  });

  it('explains how to get access after a login change', () => {
    renderPage('?reason=no_admitting_account');
    expect(screen.getByText(NOT_ADMITTED)).toBeInTheDocument();
    expect(screen.getByText(/login change/)).toHaveTextContent(
      /operator must update the workspace grant/,
    );
    expect(screen.getByText(/Ask a workspace admin to invite you/)).toHaveTextContent(
      'FISHHAWKD_SINGLE_TENANT_ACCOUNT_KEY',
    );
    expect(screen.queryByText(SETUP)).toBeNull();
  });

  it('says when the server, not the account, is the problem', () => {
    renderPage('?reason=no_membership_resolver');
    expect(screen.getByText(SETUP)).toBeInTheDocument();
    expect(screen.queryByText(NOT_ADMITTED)).toBeNull();
  });

  it.each(['totally-not-a-branch-code', 'constructor'])('never shows the reason %s', (reason) => {
    renderPage(`?reason=${reason}`);
    expect(screen.getByText(/isn't a member of any workspace/i)).toBeInTheDocument();
    expect(document.body.textContent).not.toContain(reason);
  });

  // Anyone can write a query, so a name from it could be false.
  it('never renders a login carried on the query', () => {
    renderPage('?reason=no_admitting_account&login=attacker-chosen&provider=github');
    expect(document.body.textContent).not.toContain('attacker-chosen');
    expect(document.body.textContent).not.toMatch(/you signed in/i);
  });

  it('signs out and routes to /login', async () => {
    const signOut = renderPage();
    fireEvent.click(screen.getByRole('button', { name: /sign out/i }));
    expect(await screen.findByText('login page')).toBeInTheDocument();
    expect(signOut).toHaveBeenCalledTimes(1);
  });
});
