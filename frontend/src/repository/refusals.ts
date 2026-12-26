import type { Refusals } from '@/decisions/use-answer';

/*
 * Why the server refused. This page can't tell who may act: the session has a
 * login but no sign-in service, and a captain is named by both. So every action
 * the record allows stays on offer, and the server decides.
 */

export const COMMAND_FINAL: Refusals = {
  captain_no_offer: 'The offer is gone. Reload the page to see who is captain.',
  captain_no_captain: 'Nobody is captain now. Reload the page to see what you can do.',
  captain_exists: 'Someone is already captain. Reload the page to see who.',
  captain_unconfigured: "This Fishhawk server doesn't keep a captain record.",
};

export const COMMAND_REFUSED: Refusals = {
  captain_not_captain: 'Only the captain can do this, and the server says that is not you.',
  captain_not_offerer: 'Only the person who made the offer can withdraw it.',
  captain_offer_successor_mismatch: 'Only the person named in the offer can accept it.',
  captain_self_handover: 'That person is already captain.',
  captain_successor_required: 'Say who should be captain next.',
  captain_agent_identity_refused: 'Only a person can do this, not an agent.',
  captain_predicate_rejected: "This repository's approval rules don't let you take command.",
  captain_predicate_undeterminable:
    "Fishhawk couldn't work out this repository's approval rules, so it can't let you take command.",
  repo_forbidden: "You don't have access to this repository.",
  insufficient_scope: "Your sign-in doesn't allow this.",
};

export const LIMITS_FINAL: Refusals = {
  delegation_confirm_unconfigured: "This Fishhawk server doesn't keep confirmations.",
  delegation_no_captain: 'Nobody is captain, so nobody can answer this.',
  workflow_not_found: 'The rules no longer include this kind of work.',
  workflow_spec_invalid: "The rules file has an error, so its limits can't be answered.",
};

export const LIMITS_REFUSED: Refusals = {
  delegation_hash_stale:
    'These limits changed after you opened them. Read them again before you confirm.',
  delegation_not_captain: 'Only the captain can do this, and the server says that is not you.',
  delegation_agent_identity_refused: 'Only a person can do this, not an agent.',
  delegation_raise_refused: 'This would not lower the limits.',
  delegation_nothing_proposed: 'This would change nothing.',
  work_item_invalid:
    "The issue doesn't fit this repository's rules for issues. Check the details for the issue.",
  work_item_filing_failed: "The issue couldn't be filed.",
  repo_forbidden: "You don't have access to this repository.",
  insufficient_scope: "Your sign-in doesn't allow this.",
};
