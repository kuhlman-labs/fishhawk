import { describe, expect, expectTypeOf, it } from 'vitest';
import type {
  CaptainPartition,
  CaptainPartitionBasis,
  CaptainPartitionKind,
  CaptainPartitionStray,
  CaptainResponse,
} from './captain';

// A GET /v0/captain body in the #6207 live shape: the record is read from the
// untenanted repository partition, and the repository also has a captain
// record in a workspace account's partition (a stray), plus one stray the
// caller may not read (approval condition C8: redacted, counts kept).
const body: CaptainResponse = {
  repo: 'kuhlman-labs/fishhawk',
  captain: {
    subject: 'github:kuhlman-labs',
    identity_verified: true,
    claim_verified: true,
    basis: 'claimed',
    assigned_sequence: 216044,
    assigned_entry_hash: 'h216044',
    assigned_at: '2026-12-01T00:00:00Z',
  },
  pending_offer: null,
  last_captain: null,
  history: [],
  history_total: 1,
  skipped_entries: 0,
  partition: {
    record: 'untenanted',
    basis: 'installation_unregistered',
    strays: [
      {
        partition: 'account',
        account_id: '2b0dd787-0000-4000-8000-000000000001',
        captain: 'github:kuhlman-labs',
        entries: 1,
        last_sequence: 215990,
        agrees_with_record: true,
      },
      {
        partition: 'account',
        captain: null,
        entries: 4,
        last_sequence: 215001,
        agrees_with_record: null,
        redacted: true,
        redaction_note: 'read with a credential in that account or an operator-scoped token',
      },
    ],
  },
};

describe('CaptainResponse partition mirror (#6207)', () => {
  it('carries the repository partition and every stray', () => {
    const p = body.partition;
    expect(p?.record).toBe('untenanted');
    expect(p?.basis).toBe('installation_unregistered');
    expect(p?.account_id).toBeUndefined();
    expect(p?.strays).toHaveLength(2);
    expect(p?.strays[0]).toMatchObject({
      partition: 'account',
      account_id: '2b0dd787-0000-4000-8000-000000000001',
      captain: 'github:kuhlman-labs',
      agrees_with_record: true,
    });
  });

  it('keeps a redacted stray counted with its subject withheld', () => {
    const redacted = body.partition?.strays[1];
    expect(redacted).toMatchObject({
      redacted: true,
      captain: null,
      agrees_with_record: null,
      entries: 4,
    });
    expect(redacted?.account_id).toBeUndefined();
    expect(redacted?.redaction_note).toBeTruthy();
  });

  it('pins the wire types', () => {
    expectTypeOf<CaptainPartitionStray['captain']>().toEqualTypeOf<string | null>();
    expectTypeOf<CaptainPartitionStray['agrees_with_record']>().toEqualTypeOf<boolean | null>();
    expectTypeOf<CaptainPartitionStray['partition']>().toEqualTypeOf<CaptainPartitionKind>();
    expectTypeOf<CaptainPartitionKind>().toEqualTypeOf<'untenanted' | 'account'>();
    expectTypeOf<CaptainPartitionBasis>().toEqualTypeOf<
      'installation_account' | 'installation_unregistered' | 'app_not_installed' | 'mapping_unwired'
    >();
    expectTypeOf<CaptainPartition['strays']>().toEqualTypeOf<CaptainPartitionStray[]>();
    // Optional: a server predating #6207 omits the block.
    expectTypeOf<CaptainResponse['partition']>().toEqualTypeOf<CaptainPartition | undefined>();
  });
});
