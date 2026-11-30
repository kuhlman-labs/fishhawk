package audit_test

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/pgtest"
)

// feedPollBound bounds every delivery-expecting feed read. The horizon is the
// cluster-wide snapshot xmin, so a transaction another test holds open on the
// shared server delays delivery (README.md, "Repository feed"); it never
// loses a row, so the tests wait for the horizon rather than flake.
const feedPollBound = 10 * time.Second

// feedCategory is the category the feed tests deliver; feedOtherCategory is
// one they do not ask for.
const (
	feedCategory      = "feed_test_event"
	feedOtherCategory = "feed_test_unlisted"
)

type feedFixture struct {
	t     *testing.T
	pool  *pgxpool.Pool
	audit audit.Repository
	feed  audit.RepositoryFeedReader
}

type feedRow struct {
	ID  uuid.UUID
	Pos audit.FeedPosition
}

func newFeedFixture(t *testing.T) *feedFixture {
	t.Helper()
	pool := pgtest.NewPool(t)
	return &feedFixture{t: t, pool: pool, audit: audit.NewPostgresRepository(pool), feed: audit.NewRepositoryFeedReader(pool)}
}

func (f *feedFixture) insertRun(repo string, acct *uuid.UUID) uuid.UUID {
	f.t.Helper()
	id := uuid.New()
	if _, err := f.pool.Exec(context.Background(),
		`INSERT INTO runs (id, repo, workflow_id, workflow_sha, trigger_source, state, account_id)
		 VALUES ($1, $2, 'feature_change', 'sha', 'cli', 'pending', $3)`, id, repo, acct); err != nil {
		f.t.Fatalf("insert run: %v", err)
	}
	return id
}

func (f *feedFixture) insertCampaign(repo string, acct *uuid.UUID) uuid.UUID {
	f.t.Helper()
	id := uuid.New()
	if _, err := f.pool.Exec(context.Background(),
		`INSERT INTO campaigns (id, repo, epic_ref, state, account_id) VALUES ($1, $2, 'issue:1', 'running', $3)`,
		id, repo, acct); err != nil {
		f.t.Fatalf("insert campaign: %v", err)
	}
	return id
}

// position reads a row's stored feed position.
func (f *feedFixture) position(id uuid.UUID) audit.FeedPosition {
	f.t.Helper()
	var xact *string
	var seq int64
	if err := f.pool.QueryRow(context.Background(),
		`SELECT xact_id::text, sequence FROM audit_entries WHERE id = $1`, id).Scan(&xact, &seq); err != nil {
		f.t.Fatalf("read position of %s: %v", id, err)
	}
	if xact == nil {
		return audit.FeedPosition{Seq: seq}
	}
	x, err := strconv.ParseUint(*xact, 10, 64)
	if err != nil {
		f.t.Fatalf("parse xact_id %q: %v", *xact, err)
	}
	return audit.FeedPosition{Xact: x, Seq: seq}
}

// appendRun appends a per-run row through the production chained path, which
// stamps the run's account and leaves xact_id to the column default.
func (f *feedFixture) appendRun(runID uuid.UUID, category string) feedRow {
	f.t.Helper()
	e, err := f.audit.AppendChained(context.Background(), audit.ChainAppendParams{
		RunID: runID, Timestamp: time.Now().UTC(), Category: category, Payload: json.RawMessage(`{"k":"v"}`),
	})
	if err != nil {
		f.t.Fatalf("AppendChained: %v", err)
	}
	return feedRow{ID: e.ID, Pos: f.position(e.ID)}
}

// appendRunless appends a run-less row through the production global-chain
// path; campaignID, when set, is the payload campaign_id the feed scopes by.
func (f *feedFixture) appendRunless(campaignID, acct *uuid.UUID, category string) feedRow {
	f.t.Helper()
	payload := json.RawMessage(`{}`)
	if campaignID != nil {
		payload, _ = json.Marshal(map[string]string{"campaign_id": campaignID.String()})
	}
	e, err := f.audit.AppendGlobalChained(context.Background(), audit.GlobalChainAppendParams{
		Timestamp: time.Now().UTC(), Category: category, Payload: payload, AccountID: acct,
	})
	if err != nil {
		f.t.Fatalf("AppendGlobalChained: %v", err)
	}
	return feedRow{ID: e.ID, Pos: f.position(e.ID)}
}

func (f *feedFixture) read(p audit.RepositoryFeedParams) audit.RepositoryFeedPage {
	f.t.Helper()
	page, err := f.feed.ReadRepositoryFeed(context.Background(), p)
	if err != nil {
		f.t.Fatalf("ReadRepositoryFeed(%+v): %v", p, err)
	}
	return page
}

// start is the no-cursor read: it must return no entries, only the horizon.
func (f *feedFixture) start(p audit.RepositoryFeedParams) audit.FeedPosition {
	f.t.Helper()
	p.After = audit.FeedPosition{}
	page := f.read(p)
	if len(page.Entries) != 0 || page.Truncated {
		f.t.Fatalf("no-cursor read returned %d entries (truncated %v), want none", len(page.Entries), page.Truncated)
	}
	if page.Horizon.Xact == 0 || page.Horizon.Seq != 0 {
		f.t.Fatalf("no-cursor read horizon = %+v, want (xmin > 0, 0)", page.Horizon)
	}
	return page.Horizon
}

// pollSameCursor re-reads p, from the SAME cursor, until the horizon passes
// every xact in rows (so all of them are deliverable), and returns that page.
func (f *feedFixture) pollSameCursor(p audit.RepositoryFeedParams, rows ...feedRow) audit.RepositoryFeedPage {
	f.t.Helper()
	var maxXact uint64
	for _, r := range rows {
		if r.Pos.Xact > maxXact {
			maxXact = r.Pos.Xact
		}
	}
	deadline := time.Now().Add(feedPollBound)
	for {
		page := f.read(p)
		if page.Horizon.Xact > maxXact {
			return page
		}
		if time.Now().After(deadline) {
			f.t.Fatalf("feed horizon %d did not pass xact %d within %s (a transaction is held open on the cluster)",
				page.Horizon.Xact, maxXact, feedPollBound)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// nextCursor is the watch events read's page-cursor rule over a page with
// every entry examined: the last entry when truncated, else
// max(after, horizon). It never regresses.
func nextCursor(after audit.FeedPosition, page audit.RepositoryFeedPage) audit.FeedPosition {
	next := after
	if page.Truncated {
		if last := page.Entries[len(page.Entries)-1].Position; next.Less(last) {
			next = last
		}
		return next
	}
	if next.Less(page.Horizon) {
		next = page.Horizon
	}
	return next
}

func entryIDs(page audit.RepositoryFeedPage) []uuid.UUID {
	out := make([]uuid.UUID, 0, len(page.Entries))
	for _, e := range page.Entries {
		out = append(out, e.Entry.ID)
	}
	return out
}

func sameIDs(got []uuid.UUID, want ...feedRow) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range got {
		if got[i] != want[i].ID {
			return false
		}
	}
	return true
}

func rowIDs(rows ...feedRow) []uuid.UUID {
	out := make([]uuid.UUID, 0, len(rows))
	for _, r := range rows {
		out = append(out, r.ID)
	}
	return out
}

// TestRepositoryFeed_OutOfOrderCommitNeverSkipped is the gapless proof. tx1
// appends A (taking its transaction id first) and stays open; tx2 appends B
// (a later id) and commits. While tx1 is open the read delivers NOTHING: B's
// transaction is not below the horizon tx1 pins. After tx1 commits, the read
// from the returned cursor delivers A then B. Without the horizon bound the
// first read delivers B, its cursor passes A's position, and A is never
// delivered.
func TestRepositoryFeed_OutOfOrderCommitNeverSkipped(t *testing.T) {
	f := newFeedFixture(t)
	ctx := context.Background()
	acct := makeAccount(t, f.pool)
	runA, runB := f.insertRun("o/r", &acct), f.insertRun("o/r", &acct)
	p := audit.RepositoryFeedParams{AccountID: acct.String(), Repo: "o/r", Categories: []string{feedCategory}, Limit: 10}
	p.After = f.start(p)

	tx1, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin tx1: %v", err)
	}
	defer func() { _ = tx1.Rollback(ctx) }()
	a, err := audit.AppendChainedTx(ctx, tx1, audit.ChainAppendParams{
		RunID: runA, Timestamp: time.Now().UTC(), Category: feedCategory, Payload: json.RawMessage(`{"row":"A"}`),
	})
	if err != nil {
		t.Fatalf("append A in tx1: %v", err)
	}
	var b *audit.Entry
	if err := pgx.BeginFunc(ctx, f.pool, func(tx2 pgx.Tx) error {
		var err error
		b, err = audit.AppendChainedTx(ctx, tx2, audit.ChainAppendParams{
			RunID: runB, Timestamp: time.Now().UTC(), Category: feedCategory, Payload: json.RawMessage(`{"row":"B"}`),
		})
		return err
	}); err != nil {
		t.Fatalf("append and commit B in tx2: %v", err)
	}
	posB := f.position(b.ID)

	// Negative, single-shot: B is committed and visible, but tx1 (older) is
	// still open, so B must not be delivered yet.
	page := f.read(p)
	if len(page.Entries) != 0 {
		t.Fatalf("read while tx1 is open delivered %v (B = %s), want nothing: B's transaction is not below the horizon",
			entryIDs(page), b.ID)
	}
	if page.Horizon.Xact > posB.Xact {
		t.Fatalf("horizon %d passed B's transaction %d while the older tx1 is open", page.Horizon.Xact, posB.Xact)
	}
	cursor := nextCursor(p.After, page)

	if err := tx1.Commit(ctx); err != nil {
		t.Fatalf("commit tx1: %v", err)
	}
	posA := f.position(a.ID)
	if !posA.Less(posB) {
		t.Fatalf("fixture: A %+v must order before B %+v (tx1 took its id first)", posA, posB)
	}

	var got []uuid.UUID
	deadline := time.Now().Add(feedPollBound)
	for len(got) < 2 {
		p.After = cursor
		page := f.read(p)
		got = append(got, entryIDs(page)...)
		cursor = nextCursor(cursor, page)
		if len(got) >= 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("after tx1 committed the feed delivered %v within %s, want [A %s, B %s]", got, feedPollBound, a.ID, b.ID)
		}
		time.Sleep(50 * time.Millisecond)
	}
	if len(got) != 2 || got[0] != a.ID || got[1] != b.ID {
		t.Fatalf("delivered %v, want exactly [A %s, B %s] in commit-horizon order", got, a.ID, b.ID)
	}
}

// TestRepositoryFeed_ZeroAfterStartsAtHorizon: a no-cursor read returns no
// rows, only the horizon, so a session starts from now. A later read from
// that horizon delivers the new row, and never a pre-existing row below the
// horizon. (A pre-existing row at or above it, whose commit was overtaken by
// an older open transaction on the cluster, is the documented at-least-once
// overlap.)
func TestRepositoryFeed_ZeroAfterStartsAtHorizon(t *testing.T) {
	f := newFeedFixture(t)
	acct := makeAccount(t, f.pool)
	runID := f.insertRun("o/r", &acct)
	pre := []feedRow{f.appendRun(runID, feedCategory), f.appendRun(runID, feedCategory)}

	p := audit.RepositoryFeedParams{AccountID: acct.String(), Repo: "o/r", Categories: []string{feedCategory}, Limit: 10}
	p.After = f.start(p)
	post := f.appendRun(runID, feedCategory)

	page := f.pollSameCursor(p, post)
	delivered := map[uuid.UUID]bool{}
	for _, id := range entryIDs(page) {
		delivered[id] = true
	}
	if !delivered[post.ID] {
		t.Errorf("row appended after the no-cursor read was not delivered: got %v", entryIDs(page))
	}
	for _, r := range pre {
		if delivered[r.ID] && r.Pos.Xact < p.After.Xact {
			t.Errorf("pre-existing row %s (xact %d) below the start horizon %d was delivered", r.ID, r.Pos.Xact, p.After.Xact)
		}
	}
}

// TestRepositoryFeed_FiltersRepoCategoryAccount: the repository match (the
// run's repo, or a run-less row's payload campaign_id joined to the
// campaign's repo), the category set, the account rule and the legacy
// NULL-xact_id exclusion, for a tenant caller and an untenanted caller.
func TestRepositoryFeed_FiltersRepoCategoryAccount(t *testing.T) {
	f := newFeedFixture(t)
	ctx := context.Background()
	acctA, acctB := makeAccount(t, f.pool), makeAccount(t, f.pool)
	const repo = "o/r"
	p := audit.RepositoryFeedParams{Repo: repo, Categories: []string{feedCategory}, Limit: 50}
	start := f.start(p)

	runA := f.insertRun(repo, &acctA)
	runForeignRepo := f.insertRun("o/other", &acctA)
	runForeignAcct := f.insertRun(repo, &acctB)
	runUntenanted := f.insertRun(repo, nil)
	campA := f.insertCampaign(repo, &acctA)
	campForeignRepo := f.insertCampaign("o/other", &acctA)
	campUntenanted := f.insertCampaign(repo, nil)

	inRunA := f.appendRun(runA, feedCategory)
	_ = f.appendRun(runForeignRepo, feedCategory)
	_ = f.appendRun(runForeignAcct, feedCategory)
	inRunUntenanted := f.appendRun(runUntenanted, feedCategory)
	inCampA := f.appendRunless(&campA, &acctA, feedCategory)
	_ = f.appendRunless(&campForeignRepo, &acctA, feedCategory)
	_ = f.appendRunless(nil, &acctA, feedCategory) // run-less, no campaign_id: unscoped
	_ = f.appendRun(runA, feedOtherCategory)
	// A tenant-A row on an untenanted campaign of the repository.
	inCampUntenantedAcctA := f.appendRunless(&campUntenanted, &acctA, feedCategory)
	inCampUntenanted := f.appendRunless(&campUntenanted, nil, feedCategory)
	// A legacy row with no transaction id (as written before 0124).
	legacy := uuid.New()
	if _, err := f.pool.Exec(ctx,
		`INSERT INTO audit_entries (id, run_id, category, payload, entry_hash, account_id, xact_id)
		 VALUES ($1, $2, $3, '{}'::jsonb, 'legacy', $4, NULL)`, legacy, runA, feedCategory, acctA); err != nil {
		t.Fatalf("insert legacy row: %v", err)
	}
	last := f.appendRun(runA, feedCategory) // also bounds the horizon wait
	if got := f.position(legacy); got.Xact != 0 {
		t.Fatalf("fixture: legacy row xact = %d, want NULL", got.Xact)
	}

	cases := []struct {
		name    string
		account string
		want    []feedRow
	}{
		{"tenant caller", acctA.String(), []feedRow{inRunA, inRunUntenanted, inCampA, inCampUntenantedAcctA, inCampUntenanted, last}},
		{"untenanted caller", "", []feedRow{inRunUntenanted, inCampUntenanted}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			q := p
			q.AccountID, q.After = c.account, start
			page := f.pollSameCursor(q, last)
			if !sameIDs(entryIDs(page), c.want...) {
				t.Fatalf("delivered %v, want %v", entryIDs(page), rowIDs(c.want...))
			}
			for i, e := range page.Entries {
				if e.Position != c.want[i].Pos {
					t.Errorf("entry %s position %+v, want the stored %+v", e.Entry.ID, e.Position, c.want[i].Pos)
				}
				if i > 0 && !page.Entries[i-1].Position.Less(e.Position) {
					t.Errorf("entries out of (xact, seq) order at %d: %+v then %+v", i, page.Entries[i-1].Position, e.Position)
				}
				if e.Entry.Category != feedCategory {
					t.Errorf("entry %s category %q, want %q", e.Entry.ID, e.Entry.Category, feedCategory)
				}
			}
		})
	}
}

// TestRepositoryFeed_TruncatedPage: Limit+1 detection. Three deliverable rows
// under Limit 2 return the first two and Truncated; resuming from the last
// entry's position returns the third, untruncated. Limit 3 is not truncated.
func TestRepositoryFeed_TruncatedPage(t *testing.T) {
	f := newFeedFixture(t)
	acct := makeAccount(t, f.pool)
	runID := f.insertRun("o/r", &acct)
	p := audit.RepositoryFeedParams{AccountID: acct.String(), Repo: "o/r", Categories: []string{feedCategory}, Limit: 2}
	start := f.start(p)
	r1, r2, r3 := f.appendRun(runID, feedCategory), f.appendRun(runID, feedCategory), f.appendRun(runID, feedCategory)

	p.After = start
	page := f.pollSameCursor(p, r3)
	if !page.Truncated || !sameIDs(entryIDs(page), r1, r2) {
		t.Fatalf("Limit 2 page = %v (truncated %v), want [r1 r2] truncated", entryIDs(page), page.Truncated)
	}
	cursor := nextCursor(p.After, page)
	if cursor != r2.Pos {
		t.Fatalf("truncated page cursor = %+v, want the last entry's position %+v", cursor, r2.Pos)
	}

	p.After = cursor
	page = f.pollSameCursor(p, r3)
	if page.Truncated || !sameIDs(entryIDs(page), r3) {
		t.Fatalf("resumed page = %v (truncated %v), want [r3] untruncated", entryIDs(page), page.Truncated)
	}

	p.After, p.Limit = start, 3
	page = f.pollSameCursor(p, r3)
	if page.Truncated || !sameIDs(entryIDs(page), r1, r2, r3) {
		t.Fatalf("Limit 3 page = %v (truncated %v), want [r1 r2 r3] untruncated", entryIDs(page), page.Truncated)
	}
}

// TestRepositoryFeed_CursorAheadRefused: a position beyond the cluster's
// transaction horizon (as a cursor carried across a logical dump/restore
// would be) is refused with ErrFeedPositionAhead, never read as an empty
// page. A position this cluster issued is accepted, at the boundary too.
func TestRepositoryFeed_CursorAheadRefused(t *testing.T) {
	f := newFeedFixture(t)
	p := audit.RepositoryFeedParams{Repo: "o/r", Categories: []string{feedCategory}, Limit: 10}
	horizon := f.start(p)

	var xmaxText string
	if err := f.pool.QueryRow(context.Background(),
		`SELECT pg_snapshot_xmax(pg_current_snapshot())::text`).Scan(&xmaxText); err != nil {
		t.Fatalf("read xmax: %v", err)
	}
	xmax, err := strconv.ParseUint(xmaxText, 10, 64)
	if err != nil {
		t.Fatalf("parse xmax %q: %v", xmaxText, err)
	}

	p.After = audit.FeedPosition{Xact: xmax + 1_000_000, Seq: 1}
	page, err := f.feed.ReadRepositoryFeed(context.Background(), p)
	if !errors.Is(err, audit.ErrFeedPositionAhead) {
		t.Fatalf("read from a position past the cluster horizon: page %+v, err %v; want ErrFeedPositionAhead", page, err)
	}

	for _, ok := range []audit.FeedPosition{horizon, {Xact: xmax}} {
		p.After = ok
		if _, err := f.feed.ReadRepositoryFeed(context.Background(), p); err != nil {
			t.Errorf("read from issued position %+v: %v, want accepted", ok, err)
		}
	}
}
