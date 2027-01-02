import { readFileSync } from 'node:fs';
import { resolve } from 'node:path';
import { cleanup, fireEvent, render, screen, within } from '@testing-library/react';
import { MemoryRouter } from 'react-router';
import { afterEach, describe, expect, it } from 'vitest';
import type { GateView } from '@/api/types';
import { gateFixtures } from '@/test-api';
import { ReviewEvidence, ReviewFacts } from './review-evidence';
import { decodeReviewHistory, resultsOf } from './review-history';

afterEach(cleanup);

const head = {
  status: 'recorded',
  kind: 'pushed_commit',
  sha: 'A',
  diff_mode: 'full',
  patch_rendered: true,
  truncated: false,
  inventory_best_effort: false,
  changed_file_count: 3,
  full_file_count: 3,
  partial_files: [],
  omitted_files: [],
};

function verdict(sequence: number, reviewer_model: string, over = {}) {
  return {
    sequence,
    reviewer_model,
    stage_id: 's',
    review_round_sequence: 10,
    verdict: 'approve',
    ...over,
  };
}
const pair = [verdict(11, 'first'), verdict(12, 'second')];
function round(sequence = 10, sha = 'A', over = {}) {
  return {
    sequence,
    stage_id: 's',
    fixup_only: false,
    reviewed_head: { ...head, sha },
    verdicts: sequence === 10 ? pair : [],
    ...over,
  };
}
function commit(kind: string, initial_publication = false, sha = 'B', sequence = 13) {
  return {
    kind,
    sha,
    initial_publication,
    records: [
      {
        category:
          kind === 'pr_opened'
            ? 'pull_request_opened'
            : initial_publication && kind === 'other'
              ? 'child_pushed'
              : 'fixup_pushed',
        sequence,
      },
    ],
  };
}
const mismatch = {
  stage_id: 's',
  review_round_sequence: 10,
  reviewed_head_sha: 'A',
  pushed_head_sha: 'pushed',
  reviewed_tree_sha: 'reviewed-tree',
  pushed_tree_sha: 'pushed-tree',
};
const data = {
  rounds_status: 'ok',
  verdicts_status: 'ok',
  commits_status: 'ok',
  children_status: 'ok',
  unavailable_sources: [],
  rounds: [round()],
  unmatched_verdicts: [],
  post_review_commits: [],
  has_children: false,
};

function show(full: boolean, review = {}, over = {}, concern = false) {
  const view = {
    run_id: 'r',
    open: [],
    settled: [],
    suppressed_relitigations: [],
    history_incomplete: false,
    review_history: { ...data, ...review },
    ...over,
  } as GateView;
  const history = decodeReviewHistory(view.run_id, view);
  return render(
    <MemoryRouter>
      {full ? (
        <ReviewEvidence history={history} />
      ) : (
        <ReviewFacts history={history} origin={concern ? resultsOf(history)[0] : undefined} />
      )}
    </MemoryRouter>,
  ).container;
}

function fact(label: string) {
  return screen.getByText(label).nextElementSibling!;
}
const earlier = 'Both approved an earlier version.';
const latest =
  'Both approved the latest recorded version and were shown all three changed files in full.';
const unknown = 'It isn’t known whether both approved the latest recorded version.';

describe.each([false, true])('review display (full = %s)', (full) => {
  it.each([
    ['rounds_status', 'review starts'],
    ['verdicts_status', 'review verdicts'],
    ['commits_status', 'recorded commits'],
    ['children_status', 'child runs'],
  ])('names each failed check for %s even with a well-shaped empty answer', (status, label) => {
    const page = show(full, { rounds: [], [status]: 'unavailable' });
    expect(page).toHaveTextContent("Fishhawk couldn't read " + label);
    expect(screen.getByRole('alert')).toHaveTextContent(
      "Fishhawk couldn't read " + label + '. Reload the page to try again.',
    );
    expect(screen.queryByText(/No review of/) !== null).toBe(
      status === 'commits_status' || status === 'children_status',
    );
  });

  it('names each failed check when starts withhold commits but results survive', () => {
    const page = show(
      full,
      {
        rounds_status: 'unavailable',
        rounds: undefined,
        commits_status: 'unavailable',
        post_review_commits: undefined,
        unavailable_sources: ['implement_review_started', 'fixup_pushed', 'fixup_pushed'],
        unmatched_verdicts: [
          verdict(33, 'late', { reason: 'rounds_unavailable', verdict: 'reject' }),
        ],
      },
      { history_incomplete: true, history_gaps: ['fixup_pushed'] },
    );
    expect(screen.getByRole('alert')).toHaveTextContent(
      'pushed fix-ups, review starts and recorded commits',
    );
    expect(page).toHaveTextContent('rejected');
    expect(page.textContent?.match(/pushed fix-ups/g)).toHaveLength(1);
    expect(page).not.toHaveTextContent('No review of the change');
  });

  it('names each failed check when verdicts are withheld', () => {
    const page = show(full, {
      verdicts_status: 'unavailable',
      unmatched_verdicts: undefined,
      rounds: [round(10, 'A', { verdicts: undefined })],
      unavailable_sources: ['implement_reviewed'],
    });
    expect(screen.getByRole('alert')).toHaveTextContent("couldn't read review verdicts.");
    expect(page).not.toHaveTextContent('No verdicts');
    expect(page).not.toHaveTextContent('approved');
  });

  it('names each failed check without confusing false with unavailable children', () => {
    const page = show(full, { rounds: [] });
    expect(page).toHaveTextContent('No review of the change is recorded.');
    expect(page).not.toHaveTextContent('child runs');
    expect(screen.queryByRole('alert')).toBeNull();
  });

  it('names gaps outside review history once alongside partial data', () => {
    const page = show(
      full,
      { children_status: 'unavailable', unavailable_sources: ['decomposed_children'] },
      {
        history_incomplete: true,
        history_gaps: ['plan_reviewed', 'plan_reviewed', 'gate_isolation_recorded'],
      },
    );
    expect(screen.getByRole('alert')).toHaveTextContent(
      'plan reviews, gate isolation and child runs',
    );
    expect(page).toHaveTextContent('approved');
    expect(page).not.toHaveTextContent('_');
  });

  it.each([undefined, []])(
    'names gaps outside review history without a source %j',
    (history_gaps) => {
      const page = show(full, {}, { history_incomplete: true, history_gaps });
      expect(screen.getByRole('alert')).toHaveTextContent("couldn't read part of the run history");
      expect(page).toHaveTextContent('approved');
    },
  );

  it.each([undefined, null])(
    'preserves independent legacy warnings with history %j',
    (review_history) => {
      const page = show(
        full,
        {},
        { review_history, ...gateFixtures.cut, review_head_mismatch: mismatch },
      );
      expect(screen.getByRole('alert')).toHaveTextContent('review history');
      expect(page).toHaveTextContent("The record doesn't say which round.");
      expect(page).toHaveTextContent('At least two files were not fully shown');
      expect(page).not.toHaveTextContent('three files');
      expect(page).toHaveTextContent('The file list may be incomplete.');
      expect(page).toHaveTextContent('This review covered only a fix-up.');
      expect(page).toHaveTextContent('The pushed version differed from the version reviewed.');
      expect(page).not.toHaveTextContent('round one');
      expect(page).toHaveTextContent('omitted.go');
    },
  );

  it('preserves independent legacy warnings without paths', () => {
    const page = show(
      full,
      {},
      {
        review_diff_truncated: {
          ...gateFixtures.cut.review_diff_truncated,
          omitted_files: undefined,
        },
      },
    );
    expect(page).toHaveTextContent('patch was cut short');
    expect(page).toHaveTextContent('two files');
    expect(page.querySelector('details')).toBeNull();
  });

  it('preserves independent legacy warnings with matching lists only once', () => {
    const page = show(
      full,
      {
        rounds: [
          round(10, 'A', {
            reviewed_head: {
              ...head,
              full_file_count: 1,
              partial_files: ['partial.go'],
              omitted_files: ['omitted.go'],
            },
          }),
        ],
      },
      gateFixtures.cut,
    );
    expect(page).toHaveTextContent('In round one, two files were not fully shown to reviewers.');
    expect(page).toHaveTextContent("The record doesn't say which round.");
    expect(page.querySelectorAll('details')).toHaveLength(1);
    expect(screen.getAllByText('omitted.go')).toHaveLength(1);
    expect(screen.getAllByText('partial.go')).toHaveLength(1);
  });

  it.each([
    ['best effort', { inventory_best_effort: true }, 'file list for round one may be incomplete'],
    ['zero paths on a cut', { truncated: true }, 'patch was cut short'],
    ['missing inventory', { partial_files: undefined }, 'File coverage in round one is unknown'],
    ['count disagreement', { changed_file_count: 4 }, 'File coverage in round one is unknown'],
    ['missing patch', { patch_rendered: false }, 'patch was missing'],
    ['unknown patch', { patch_rendered: undefined }, 'File coverage in round one is unknown'],
    ['unknown mode', { diff_mode: undefined }, 'File coverage in round one is unknown'],
    [
      'missing counts',
      { changed_file_count: undefined, full_file_count: undefined },
      'File coverage in round one is unknown',
    ],
  ] as const)('qualifies incomplete file lists for %s', (_, over, warning) => {
    const page = show(full, { rounds: [round(10, 'A', { reviewed_head: { ...head, ...over } })] });
    expect(page).toHaveTextContent(warning);
    expect(page).not.toHaveTextContent('all three changed files');
    expect(page).not.toHaveTextContent('shown the whole change');
    if (!full)
      expect(fact('Reviewers').textContent).toBe('Both approved the latest recorded version.');
  });

  it.each([
    [['one'], [], 2, 'one file was'],
    [[], ['two', 'one'], 1, 'two files were'],
    [['partial'], ['last', 'first'], 0, 'three files were'],
  ] as const)(
    'counts partial and omitted files together %j %j',
    (partial_files, omitted_files, full_file_count, expected) => {
      const page = show(full, {
        rounds: [
          round(10, 'A', {
            reviewed_head: { ...head, partial_files, omitted_files, full_file_count },
          }),
        ],
      });
      expect(page).toHaveTextContent(
        'In round one, ' + expected + ' not fully shown to reviewers.',
      );
      expect(page).not.toHaveTextContent('later reviews');
      expect(page.querySelectorAll('details')).toHaveLength(1);
      const summary = screen.getByText('Files in round one');
      expect(summary.tagName).toBe('SUMMARY');
      fireEvent.click(summary);
      expect(summary.parentElement).toHaveAttribute('open');
      expect(screen.getByText('Shown in part')).toBeVisible();
      expect(screen.getByText('Left out')).toBeVisible();
      expect([...page.querySelectorAll('li')].map((li) => li.textContent)).toEqual([
        ...partial_files,
        ...omitted_files,
      ]);
    },
  );

  it('counts partial and omitted files together on an absent patch without truncation', () => {
    const page = show(full, {
      rounds: [
        round(10, 'A', {
          reviewed_head: {
            ...head,
            patch_rendered: false,
            full_file_count: 0,
            omitted_files: ['b', 'a', 'c'],
          },
        }),
        round(20),
      ],
    });
    expect(page).toHaveTextContent('In round one, three files were not fully shown to reviewers.');
    expect(page).toHaveTextContent(
      "In round one, three files were not fully shown to reviewers. Fishhawk doesn't judge whether later reviews covered them.",
    );
    expect(page).toHaveTextContent('The patch was missing in round one.');
    expect(page.textContent?.match(/later reviews/g)).toHaveLength(1);
  });

  it('keeps an incomplete count a lower bound and paths inert through repeats', () => {
    const path = '<img src=x onerror=alert(1)>';
    const page = show(full, {
      rounds: [
        round(10, 'A', {
          reviewed_head: { ...head, omitted_files: [path], partial_files: undefined },
        }),
        round(12, 'A', { rerun_of: 10, fixup_only: true }),
        round(17, 'A', {
          stage_id: 'later',
          redispatch_of: 12,
          reviewed_head: { ...head, truncated: true },
        }),
      ],
    });
    expect(page).toHaveTextContent('In round one, at least one file was not fully shown');
    expect(page).toHaveTextContent('only the fix-up in round two');
    expect(page).toHaveTextContent('cut short in round three');
    expect(page.querySelector('img, details details')).toBeNull();
    expect(screen.getByText(path)).toBeInTheDocument();
    if (full) expect(page).toHaveTextContent('Changed files: at least three.');
  });

  it('distinguishes a start without verdicts from no start and directs readers to children', () => {
    const page = show(full, { rounds: [round(20)], has_children: true });
    expect(page).toHaveTextContent('No verdicts are recorded');
    expect(page).toHaveTextContent('See the child runs for their reviews.');
    expect(page).not.toHaveTextContent('passed');
  });

  it('keeps plan-only concerns separate from recorded change reviews', () => {
    const page = show(
      full,
      { rounds: [] },
      { open: [{ ...gateFixtures.concerns.open[0], stage_kind: 'plan' }] },
    );
    expect(page).toHaveTextContent('No review of the change is recorded.');
    expect(page).not.toHaveTextContent('No concerns');
  });

  it('keeps publication neutral with a late reset after repeats', () => {
    const page = show(full, {
      rounds: [round(), round(30, 'A', { rerun_of: 10 })],
      post_review_commits: [
        commit('other', false, 'reset', 13),
        commit('other', false, 'reset', 18),
      ],
    });
    if (full) {
      expect(page).toHaveTextContent('Recorded commits after round one');
      expect(page.textContent?.match(/reset — other/g)).toHaveLength(2);
    } else expect(page).toHaveTextContent('Fishhawk recorded two other commits after that review.');
  });

  it.each(['pr_opened', 'other'])('keeps publication neutral for %s', (kind) => {
    const page = show(full, { post_review_commits: [commit(kind, true, 'published')] });
    expect(page).not.toHaveTextContent('Recorded changes');
    expect(page).not.toHaveTextContent(earlier);
    if (full) {
      expect(page).toHaveTextContent('published —');
      expect(page).toHaveTextContent('first publication');
    } else {
      expect(page).not.toHaveTextContent('published');
      expect(fact('Reviewers').textContent).toBe(latest);
    }
  });

  it('reports filing failure, earlier fallback and incomplete suppression without rule data', () => {
    const page = show(
      full,
      {},
      {
        ...gateFixtures.problems,
        diff_secrets_suppressed: { suppressed_hit_count: 3, by_rule: [{ rule_id: 'private' }] },
      },
    );
    expect(page).toHaveTextContent('couldn’t file the live checks');
    expect(page).toHaveTextContent('fallback');
    expect(page).toHaveTextContent('count of suppressed secret matches');
    expect(page).not.toHaveTextContent('private');
    if (full) {
      expect(page).toHaveTextContent('Latest isolation path: container.');
      expect(page).toHaveTextContent('Suppressed secret matches: at least three');
    }
  });
});

it('reads the history golden in server order and links the real records', () => {
  const wire = JSON.parse(
    readFileSync(resolve(__dirname, '../../../testdata/wire/gate_view.json'), 'utf8'),
  );
  const page = show(true, {}, wire);
  expect(screen.getByRole('link', { name: 'Round one' })).toHaveAttribute(
    'href',
    '/record/runs/' + wire.run_id + '/10',
  );
  expect(screen.getByRole('link', { name: 'second (security)' })).toHaveAttribute(
    'href',
    '/record/runs/' + wire.run_id + '/29',
  );
  expect(screen.getByRole('link', { name: 'Record 27' })).toHaveAttribute(
    'href',
    '/record/runs/' + wire.run_id + '/27',
  );
  expect(page).toHaveTextContent('Version: wip tree wip.');
  expect(page).toHaveTextContent('Version: compare head compare.');
  expect(page).toHaveTextContent('Changed files: two. Shown in full: none.');
  expect(page).toHaveTextContent('reviewed in round two');
  expect(page).toHaveTextContent(
    'Reviewed head: compare. Reviewed tree: reviewed-tree. Pushed head: published. Pushed tree: pushed-tree.',
  );
  expect(page).toHaveTextContent('published — the pull request was opened (first publication)');
  expect(page).toHaveTextContent('fix — a fix-up');
  expect(page).toHaveTextContent('Version: extra.');
  expect(page.querySelector('details details')).toBeNull();
});

it('keeps late and supplemental verdicts on their versions', () => {
  const page = show(true, {
    rounds: [
      round(10, 'A', {
        verdicts: [
          verdict(55, 'late'),
          verdict(45, 'own', { head_sha: 'extra', origin: 'supplemental' }),
          verdict(44, 'same', { head_sha: 'A' }),
          verdict(46, 'absent', { origin: 'supplemental' }),
          verdict(56, 'elsewhere', { stage_id: 'wrong' }),
        ],
      }),
      round(20, 'B', {
        head_sha: 'outer-key',
        reviewed_head: {
          ...head,
          status: 'head_unknown',
          full_file_count: 2,
          omitted_files: ['kept'],
        },
        verdicts: [verdict(21, 'unknown', { review_round_sequence: 20 })],
      }),
      round(30, 'C', {
        reviewed_head: { status: 'recorded', tree_sha: 'tree-only' },
        verdicts: [verdict(31, 'tree', { review_round_sequence: 30 })],
      }),
    ],
  });
  const first = screen.getByText('Round one').closest('section')!;
  expect(within(first).getByText('late').parentElement).toHaveTextContent(
    'approved. Version: pushed commit A.',
  );
  expect(screen.getByText('own').parentElement).toHaveTextContent(
    'Version: extra. File coverage for this version is unknown.',
  );
  expect(screen.getByText('same').parentElement).toHaveTextContent('Version: A.');
  expect(screen.getByText('absent').parentElement).toHaveTextContent('Version: pushed commit A.');
  expect(screen.getByText('tree').parentElement).toHaveTextContent('Version: tree tree-only.');
  expect(screen.getByText('unknown').parentElement).toHaveTextContent('Version: unknown.');
  expect(page).toHaveTextContent('In round two, one file was not fully shown');
  expect(page).not.toHaveTextContent('outer-key');
  expect(screen.getByText('elsewhere').parentElement).toHaveTextContent(
    'Version: unknown. The steps differ.',
  );
  expect(within(first).queryByText('elsewhere')).toBeNull();
});

it.each([
  ['missing_round_sequence', 'No round number was recorded.'],
  ['round_not_found', 'The recorded round was not found.'],
  ['missing_stage', 'The step is unknown.'],
  ['stage_mismatch', 'The steps differ.'],
  ['rounds_unavailable', 'The rounds could not be read.'],
  ['new_reason', 'The reason is unknown.'],
])('keeps unmatched verdicts separate for %s', (reason, expected) => {
  show(true, {
    unmatched_verdicts: [
      verdict(41, 'unlinked', { reason, head_sha: 'own' }),
      verdict(42, 'unidentified', { reason }),
    ],
  });
  const section = screen.getByText('Verdicts without a matching round').parentElement!;
  expect(within(section).getByText('unlinked').parentElement).toHaveTextContent(
    'Version: own. ' + expected,
  );
  expect(within(section).getByText('unidentified').parentElement).toHaveTextContent(
    'Version: unknown. ' + expected,
  );
});

it.each([1, 2, 3])('counts the newest verdict of each of %i reviewers', (n) => {
  const verdicts = [
    verdict(14, 'same', { persona: 'one' }),
    verdict(12, 'same', { persona: 'two' }),
    verdict(13, 'third'),
  ];
  show(false, {
    rounds: [
      round(10, 'A', {
        verdicts: [
          ...verdicts.slice(0, n),
          verdict(11, 'same', { persona: 'one', verdict: 'reject' }),
        ],
      }),
    ],
  });
  expect(fact('Reviewers').textContent).toBe(
    [
      'The reviewer approved the latest recorded version and was shown all three changed files in full.',
      latest,
      'All three reviewers approved the latest recorded version and were shown all three changed files in full.',
    ][n - 1],
  );
  expect(fact('Not checked').textContent).toBe("Fishhawk hasn't checked the live branch.");
});

it.each([
  ['reject', 'One rejected it.'],
  ['approve_with_concerns', 'One approved it with concerns.'],
])('names dissent beside two approvals for %s', (vote, sentence) => {
  show(false, {
    rounds: [round(10, 'A', { verdicts: [...pair, verdict(13, 'third', { verdict: vote })] })],
  });
  expect(fact('Reviewers').textContent).toBe(
    'Two approved the latest recorded version. ' + sentence,
  );
});

it('names each group by round on different versions', () => {
  show(false, {
    rounds: [
      round(10, 'A', { verdicts: [pair[0]] }),
      round(20, 'B', {
        verdicts: [verdict(21, 'second', { review_round_sequence: 20, verdict: 'reject' })],
      }),
    ],
  });
  expect(fact('Reviewers').textContent).toBe(
    'One approved the version in round one. One rejected the version in round two.',
  );
});

it.each([true, false])(
  'names a fix-up round after a full round for both reviewers = %s',
  (both) => {
    show(false, {
      rounds: [
        round(10, 'A', { verdicts: both ? pair : [pair[0]] }),
        round(20, 'B', {
          fixup_only: true,
          verdicts: [
            verdict(21, 'first', { review_round_sequence: 20 }),
            verdict(22, 'second', { review_round_sequence: 20 }),
          ],
        }),
      ],
    });
    expect(fact('Reviewers').textContent).toBe(
      'Both approved the fix-up in round two.' +
        (both ? ' They read the whole change in round one.' : ''),
    );
  },
);

it('says a concern review read only the fix-up even with a complete file list', () => {
  show(false, { rounds: [round(10, 'A', { fixup_only: true })] }, {}, true);
  expect(fact('Not checked')).toHaveTextContent('Reviewers read only the fix-up in round one.');
  expect(fact('Not checked')).not.toHaveTextContent('No files were left out');
  expect(screen.queryByText('Reviewers')).toBeNull();
});

it('does not transfer a round inventory or mismatch to a different supplemental head', () => {
  const page = show(
    false,
    { rounds: [round(10, 'A', { verdicts: pair.map((v) => ({ ...v, head_sha: 'extra' })) })] },
    { review_head_mismatch: mismatch },
  );
  expect(fact('Reviewers').textContent).toBe(unknown);
  expect(page).not.toHaveTextContent('shown all');
  expect(page).toHaveTextContent('pushed version differed');
});

it('reports unknown coverage on a supplemental concern and keeps the round warning distinct', () => {
  show(
    false,
    {
      rounds: [
        round(10, 'A', {
          verdicts: [verdict(12, 'first', { head_sha: 'extra' })],
          reviewed_head: { ...head, full_file_count: 2, omitted_files: ['path'] },
        }),
      ],
    },
    {},
    true,
  );
  expect(fact('Not checked')).toHaveTextContent(
    'File coverage for the review that raised this concern is unknown.',
  );
  expect(fact('Not checked')).not.toHaveTextContent('In round one, one file was not fully shown');
  expect(screen.getByText(/In round one, one file was not fully shown/)).toBeVisible();
});

it.each([
  ['linked mismatch', {}, { review_head_mismatch: mismatch }],
  [
    'different change IDs',
    {
      rounds: [
        round(10, 'A', { reviewed_head: { ...head, change_id: 'one' } }),
        round(20, 'A', { reviewed_head: { ...head, change_id: 'two' } }),
      ],
    },
    {},
  ],
  ['different recorded heads without IDs', { rounds: [round(), round(20, 'B')] }, {}],
  [
    'same model distinct personas',
    {
      rounds: [
        round(10, 'A', {
          verdicts: [verdict(11, 'same', { persona: 'a' }), verdict(12, 'same', { persona: 'b' })],
        }),
        round(20, 'B'),
      ],
    },
    {},
  ],
  [
    'different rounds of the same version',
    {
      rounds: [
        round(10, 'A', { verdicts: [pair[0]] }),
        round(20, 'A', { verdicts: [verdict(21, 'second', { review_round_sequence: 20 })] }),
        round(30, 'B'),
      ],
    },
    {},
  ],
  [
    'different trees',
    {
      rounds: [
        round(10, 'A', { reviewed_head: { ...head, sha: undefined, tree_sha: 't1' } }),
        round(20, 'B', { reviewed_head: { ...head, sha: undefined, tree_sha: 't2' } }),
      ],
    },
    {},
  ],
  [
    'later original before repeats',
    {
      rounds: [
        round(),
        round(20, 'B'),
        round(30, 'A', { rerun_of: 10 }),
        round(40, 'A', { redispatch_of: 10 }),
      ],
    },
    {},
  ],
  ['fix-up only', { post_review_commits: [commit('fixup')] }, {}],
  ['merge only', { post_review_commits: [commit('base_merge')] }, {}],
  ['initial fix-up', { post_review_commits: [commit('fixup', true)] }, {}],
  ['initial merge', { post_review_commits: [commit('base_merge', true)] }, {}],
  ['other change', { post_review_commits: [commit('other')] }, {}],
  [
    'mismatch despite missing commits',
    { commits_status: 'unavailable', post_review_commits: undefined },
    { review_head_mismatch: mismatch },
  ],
] as const)('qualifies earlier approvals with %s', (name, review, over) => {
  const page = show(false, review, over);
  if (name === 'linked mismatch')
    expect(page).toHaveTextContent(
      'The pushed version differed from the version reviewed in round one.',
    );
  expect(fact('Reviewers').textContent).toBe(earlier);
});

it.each([
  ['later round', [round(), round(20, 'B')], []],
  ['fix-up only', [round()], [commit('fixup')]],
  ['both', [round(), round(20, 'B')], [commit('fixup')]],
] as const)(
  'recognizes a fix-up with and without a new round (%s)',
  (_, rounds, post_review_commits) => {
    show(false, { rounds, post_review_commits });
    expect(fact('Reviewers').textContent).toBe(earlier);
  },
);

it.each([
  ['plain PR opening', { post_review_commits: [commit('pr_opened', true)] }, {}],
  ['child first publication', { post_review_commits: [commit('other', true)] }, {}],
  ['rerun', { rounds: [round(), round(20, 'B', { rerun_of: 10 })] }, {}],
  ['redispatch', { rounds: [round(), round(20, 'B', { redispatch_of: 10 })] }, {}],
  ['equal SHA', { post_review_commits: [commit('fixup', false, 'A')] }, {}],
  ['unrelated mismatch', {}, { review_head_mismatch: { ...mismatch, stage_id: 'other' } }],
  ['other sequence', {}, { review_head_mismatch: { ...mismatch, review_round_sequence: 20 } }],
  ['no positive witness', {}, {}],
] as const)('qualifies earlier approvals without a false warning for %s', (_, review, over) => {
  show(false, review, over);
  expect(fact('Reviewers').textContent).toBe(latest);
  expect(fact('Reviewers')).not.toHaveTextContent(earlier);
});

it('qualifies earlier approvals without counting a duplicate reviewer twice', () => {
  show(false, {
    rounds: [round(10, 'A', { verdicts: [pair[0], verdict(12, 'first')] }), round(20, 'B')],
  });
  expect(fact('Reviewers').textContent).toBe('The reviewer approved an earlier version.');
});

it.each([
  [
    'unknown earlier head',
    { rounds: [round(10, 'A', { reviewed_head: { status: 'head_unknown' } }), round(20, 'B')] },
  ],
  [
    'unknown later head',
    { rounds: [round(), round(20, 'B', { reviewed_head: { status: 'head_unknown' } })] },
  ],
  [
    'incomparable IDs',
    {
      rounds: [
        round(),
        round(20, 'B', { reviewed_head: { status: 'recorded', tree_sha: 'tree' } }),
      ],
    },
  ],
  ['another stage', { rounds: [round(), round(20, 'B', { stage_id: 'other' })] }],
  ['absent commits', { post_review_commits: undefined }],
  ['null commits', { post_review_commits: null }],
  ['malformed commits', { post_review_commits: [{}] }],
  ['unavailable commits', { commits_status: 'unavailable' }],
])('leaves the latest version unknown for %s', (_, review) => {
  show(false, review);
  expect(fact('Reviewers').textContent).toBe(unknown);
  expect(fact('Reviewers')).not.toHaveTextContent(earlier);
});

it('counts later commits by kind and keeps the list one click away', () => {
  const page = show(false, {
    post_review_commits: [commit('base_merge', true, 'merged'), commit('fixup', true, 'fixed')],
  });
  expect(page).toHaveTextContent(
    'Fishhawk recorded one fix-up and one merge of main after that review.',
  );
  expect(screen.getByText('merged — main was merged in')).not.toBeVisible();
  fireEvent.click(screen.getByText('Recorded commits'));
  expect(screen.getByText('merged — main was merged in')).toBeVisible();
  expect(screen.getByText('fixed — a fix-up')).toBeVisible();
  expect(page.querySelector('details details')).toBeNull();
});

it('shows all recorded commits without implying a review when no round started', () => {
  const page = show(true, { rounds: [], post_review_commits: [commit('fixup')] });
  expect(page).toHaveTextContent('Recorded commits');
  expect(page).toHaveTextContent('B — a fix-up');
  expect(page).not.toHaveTextContent('after round');
});

it.each([true, false])('shows normal check details only on Evidence (full = %s)', (full) => {
  const page = show(full, {}, gateFixtures.checks);
  expect(page.textContent?.includes('Filed in #14300.')).toBe(full);
  expect(page.textContent?.includes('Live checks pending: two.')).toBe(full);
  expect(page.textContent?.includes('Worst isolation: container.')).toBe(full);
  expect(page.textContent?.includes('Suppressed secret matches: three.')).toBe(full);
  expect(screen.queryByRole('alert')).toBeNull();
});

it('keeps incomplete filing, refused checks and unresolved failed fix-ups visible', () => {
  const page = show(
    false,
    {},
    {
      live_validation: { ...gateFixtures.checks.live_validation, filing_incomplete: true },
      gate_isolation: { path: 'container', worst_class: 'refused' },
      open: [{ ...gateFixtures.concerns.open[0], fixups: [{ sequence: 5, outcome: 'recovered' }] }],
    },
  );
  expect(page).toHaveTextContent('Filing the live checks is incomplete.');
  expect(page).toHaveTextContent('refused to run a check');
  expect(page).toHaveTextContent('A fix-up failed');
});

it('shows each earlier attempt without duplicating a later commit', () => {
  const fixups = [
    'pushed',
    'no_changes',
    'recovered',
    'superseded',
    'pending',
    'new_outcome',
    'pushed',
  ].map((outcome, i) => ({
    outcome,
    sequence: i + 1,
    head_sha: i === 0 ? 'older' : i === 6 ? 'later' : undefined,
  }));
  const page = show(
    true,
    { post_review_commits: [commit('fixup', false, 'later')] },
    { open: [{ ...gateFixtures.concerns.open[0], fixups }] },
  );
  expect(page).toHaveTextContent('A fix-up was pushed. older');
  expect(page).toHaveTextContent('made no changes');
  expect(page).toHaveTextContent('restored the previous check');
  expect(page).toHaveTextContent('superseded before it ran');
  expect(page).toHaveTextContent('no recorded outcome yet');
  expect(page).toHaveTextContent('fix-up outcome is unknown');
  expect(page.textContent?.match(/later/g)).toHaveLength(1);
  expect(screen.getAllByText('Fix-up attempt')).toHaveLength(6);
});

it.each([
  ['a missing result link', { review_round_sequence: 0 }, 'No round number was recorded.'],
  ['a missing stage', { stage_id: undefined }, 'The step is unknown.'],
  ['another round', { review_round_sequence: 999 }, 'The recorded round was not found.'],
])('keeps an own version but no borrowed coverage for %s', (_, over, message) => {
  const page = show(true, {
    rounds: [round(10, 'A', { verdicts: [verdict(13, 'unlinked', { ...over, head_sha: 'own' })] })],
  });
  expect(page).toHaveTextContent("couldn't read review verdicts");
  expect(page).not.toHaveTextContent('No verdicts are recorded');
  expect(screen.getByText('unlinked').parentElement).toHaveTextContent('Version: own. ' + message);
});

it('keeps the newest verdict even when it arrives for an older round', () => {
  show(false, {
    rounds: [
      round(10, 'A', { verdicts: [verdict(31, 'first', { verdict: 'reject' })] }),
      round(20, 'B', { verdicts: [verdict(21, 'first', { review_round_sequence: 20 })] }),
    ],
  });
  expect(fact('Reviewers').textContent).toBe('The reviewer rejected an earlier version.');
});

it('keeps different supplemental and original versions distinct in the same round', () => {
  show(false, {
    rounds: [round(10, 'A', { verdicts: [pair[0], verdict(12, 'second', { head_sha: 'extra' })] })],
  });
  expect(fact('Reviewers').textContent).toBe(
    'One approved the version in round one. One approved a separate version in round one.',
  );
});

it('keeps an unlinked rejection visible beside an approval', () => {
  show(false, {
    rounds: [round(10, 'A', { verdicts: [pair[0]] })],
    unmatched_verdicts: [verdict(15, 'second', { verdict: 'reject', reason: 'round_not_found' })],
  });
  expect(fact('Reviewers').textContent).toBe(
    'One approved the version in round one. One rejected an unlinked version.',
  );
});

it.each([true, false])('keeps an unknown verdict unknown (full = %s)', (full) => {
  const page = show(full, {
    rounds: [round(10, 'A', { verdicts: [verdict(11, 'first', { verdict: 'new' })] })],
  });
  expect(page).toHaveTextContent(
    full ? 'verdict unknown' : 'The reviewer gave an unknown verdict.',
  );
  expect(page).not.toHaveTextContent('approved');
});

it.each([true, false])('reports a cut even without a usable count or list (full = %s)', (full) => {
  const page = show(
    full,
    {},
    {
      review_diff_truncated: {
        reason: 'runner_patch_cap',
        omitted_file_count: 0,
        omitted_files: [false],
      },
    },
  );
  expect(page).toHaveTextContent('A review patch was cut short.');
  expect(page).toHaveTextContent('The number of affected files is unknown.');
  expect(page).toHaveTextContent("couldn't read files in the cut patch");
  expect(page.querySelector('details')).toBeNull();
});

it('does not turn an earlier failed attempt into a current failure', () => {
  const page = show(
    false,
    {},
    {
      open: [
        {
          ...gateFixtures.concerns.open[0],
          fixups: [
            { sequence: 5, outcome: 'recovered' },
            { sequence: 6, outcome: 'pushed' },
          ],
        },
      ],
    },
  );
  expect(page).not.toHaveTextContent('A fix-up failed');
  expect(screen.queryByRole('alert')).toBeNull();
});

it('leaves the latest version unknown through an incomparable intermediate original', () => {
  show(false, {
    rounds: [
      round(),
      round(20, 'B', { reviewed_head: { status: 'head_unknown' } }),
      round(30, 'A'),
    ],
  });
  expect(fact('Reviewers').textContent).toBe(unknown);
});

it('leaves the latest version unknown when a tree is compared with a commit', () => {
  show(false, {
    rounds: [round(10, 'A', { reviewed_head: { ...head, sha: undefined, tree_sha: 'only-tree' } })],
    post_review_commits: [commit('fixup')],
  });
  expect(fact('Reviewers').textContent).toBe(unknown);
});

it('keeps an unrecorded version separate from its file inventory', () => {
  const page = show(true, { rounds: [round(10, 'A', { reviewed_head: null })] });
  expect(page).toHaveTextContent("couldn't read review starts");
  expect(page).toHaveTextContent('Changed files: unknown. Shown in full: unknown.');
  expect(screen.getByText('first').parentElement).toHaveTextContent('approved. Version: unknown.');
});

it.each([{ round_origin: 'fixup_push' }, { reviewed_head: { ...head, diff_mode: 'delta' } }])(
  'keeps a fix-up restriction despite a false flag %j',
  (over) => {
    show(false, { rounds: [round(10, 'A', over)] });
    expect(fact('Reviewers').textContent).toBe('Both approved the fix-up in round one.');
    expect(fact('Not checked')).toHaveTextContent('only the fix-up');
  },
);

it('keeps a full raising review separate from later gaps', () => {
  show(
    false,
    {
      rounds: [
        round(),
        round(20, 'B', {
          reviewed_head: { ...head, omitted_files: ['later'], full_file_count: 2 },
        }),
      ],
    },
    {},
    true,
  );
  expect(fact('Not checked')).toHaveTextContent(
    'round one. Version: pushed commit A. No files were left out or shown only in part.',
  );
  expect(fact('Not checked')).not.toHaveTextContent('round two');
  expect(
    screen.getByText('In round two, one file was not fully shown to reviewers.'),
  ).toBeVisible();
});

it('preserves the supplied reason when no raising review is available', () => {
  const history = decodeReviewHistory('r', {
    run_id: 'r',
    open: [],
    settled: [],
    history_incomplete: false,
    suppressed_relitigations: [],
  });
  render(
    <MemoryRouter>
      <ReviewFacts history={history} origin="An automatic check raised this concern." />
    </MemoryRouter>,
  );
  expect(fact('Not checked')).toHaveTextContent('An automatic check raised this concern.');
  expect(screen.queryByText('Reviewers')).toBeNull();
});

it('does not claim any missing optional checks passed', () => {
  const page = show(true);
  expect(page).not.toHaveTextContent(
    /live checks|passed|pushed version|cut short|matches|isolation/i,
  );
});

it.each([true, false])(
  'lists identical paths once without losing either round warning (full = %s)',
  (full) => {
    const reviewed_head = { ...head, full_file_count: 2, partial_files: ['cut'] };
    const page = show(full, {
      rounds: [round(10, 'A', { reviewed_head }), round(20, 'A', { reviewed_head, rerun_of: 10 })],
    });
    expect(page).toHaveTextContent('In round one, one file was not fully shown to reviewers.');
    expect(page).toHaveTextContent('In round two, one file was not fully shown to reviewers.');
    expect(page.querySelectorAll('details')).toHaveLength(1);
    expect(screen.getByText('Files in round one and round two')).toBeVisible();
    expect(screen.getAllByText('cut')).toHaveLength(1);
  },
);
