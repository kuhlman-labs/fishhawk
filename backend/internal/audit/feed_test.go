package audit

import (
	"context"
	"errors"
	"math"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
)

// countingQuerier records every statement the feed reader sends. A refused
// read must send none.
type countingQuerier struct{ calls int }

func (c *countingQuerier) Query(context.Context, string, ...any) (pgx.Rows, error) {
	c.calls++
	return nil, errors.New("countingQuerier: Query reached")
}

func (c *countingQuerier) QueryRow(context.Context, string, ...any) pgx.Row {
	c.calls++
	return errRow{}
}

type errRow struct{}

func (errRow) Scan(...any) error { return errors.New("countingQuerier: QueryRow reached") }

func TestFeedPosition_LessOrdersByXactThenSeq(t *testing.T) {
	cases := []struct {
		a, b FeedPosition
		want bool
	}{
		{FeedPosition{Xact: 1, Seq: 9}, FeedPosition{Xact: 2, Seq: 1}, true},  // lower xact wins over higher seq
		{FeedPosition{Xact: 2, Seq: 1}, FeedPosition{Xact: 1, Seq: 9}, false}, // and the reverse
		{FeedPosition{Xact: 5, Seq: 1}, FeedPosition{Xact: 5, Seq: 2}, true},  // same xact: seq decides
		{FeedPosition{Xact: 5, Seq: 2}, FeedPosition{Xact: 5, Seq: 1}, false},
		{FeedPosition{Xact: 5, Seq: 2}, FeedPosition{Xact: 5, Seq: 2}, false}, // strict
		{FeedPosition{Xact: 5, Seq: 0}, FeedPosition{Xact: 5, Seq: 1}, true},  // a horizon position precedes its transaction's rows
		{FeedPosition{}, FeedPosition{Xact: 1}, true},
		{FeedPosition{Xact: math.MaxUint64 - 1}, FeedPosition{Xact: math.MaxUint64}, true}, // no signed overflow
	}
	for _, c := range cases {
		if got := c.a.Less(c.b); got != c.want {
			t.Errorf("%+v.Less(%+v) = %v, want %v", c.a, c.b, got, c.want)
		}
	}
}

func TestFeedPosition_IsZero(t *testing.T) {
	if !(FeedPosition{}).IsZero() {
		t.Error("FeedPosition{}.IsZero() = false, want true")
	}
	for _, p := range []FeedPosition{{Xact: 1}, {Seq: 1}, {Xact: 7, Seq: 3}} {
		if p.IsZero() {
			t.Errorf("%+v.IsZero() = true, want false", p)
		}
	}
}

// TestFeedPosition_Xid8TextRoundTrip pins the xid8 text codec the SQL reads
// and binds: every uint64 round-trips, including values past MaxInt64 (an
// xid8 carries a 32-bit epoch above the 32-bit xid), and a non-decimal or
// negative text is refused rather than read as zero.
func TestFeedPosition_Xid8TextRoundTrip(t *testing.T) {
	for _, v := range []uint64{0, 1, 3, 1 << 32, math.MaxInt64, math.MaxInt64 + 1, math.MaxUint64} {
		got, err := parseXid8(formatXid8(v))
		if err != nil || got != v {
			t.Errorf("parseXid8(formatXid8(%d)) = %d, %v; want %d, nil", v, got, err, v)
		}
	}
	for _, bad := range []string{"", "-1", "12a", "0x10", " 5", "18446744073709551616"} {
		if got, err := parseXid8(bad); err == nil {
			t.Errorf("parseXid8(%q) = %d, nil; want an error", bad, got)
		}
	}
}

// TestRepositoryFeed_InvalidParams refuses each malformed read with
// ErrInvalidFeedParams and its own reason, before any statement is sent.
func TestRepositoryFeed_InvalidParams(t *testing.T) {
	valid := func() RepositoryFeedParams {
		return RepositoryFeedParams{
			AccountID:  "7d3c3c6e-1111-4a8e-9f00-000000000001",
			Repo:       "o/r",
			After:      FeedPosition{Xact: 10, Seq: 3},
			Categories: []string{"pr_merged"},
			Limit:      10,
		}
	}
	cases := []struct {
		name   string
		mutate func(*RepositoryFeedParams)
		reason string
	}{
		{"empty repo", func(p *RepositoryFeedParams) { p.Repo = "" }, "repo is empty"},
		{"no categories", func(p *RepositoryFeedParams) { p.Categories = nil }, "no categories"},
		{"empty categories", func(p *RepositoryFeedParams) { p.Categories = []string{} }, "no categories"},
		{"zero limit", func(p *RepositoryFeedParams) { p.Limit = 0 }, "is not positive"},
		{"negative limit", func(p *RepositoryFeedParams) { p.Limit = -1 }, "is not positive"},
		{"over-cap limit", func(p *RepositoryFeedParams) { p.Limit = RepositoryFeedMaxLimit + 1 }, "exceeds"},
		{"malformed account", func(p *RepositoryFeedParams) { p.AccountID = "not-a-uuid" }, "is not a UUID"},
		{"zero position, empty repo", func(p *RepositoryFeedParams) { p.After = FeedPosition{}; p.Repo = "" }, "repo is empty"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			q := &countingQuerier{}
			p := valid()
			c.mutate(&p)
			_, err := (&repositoryFeedReader{db: q}).ReadRepositoryFeed(context.Background(), p)
			if !errors.Is(err, ErrInvalidFeedParams) || !strings.Contains(err.Error(), c.reason) {
				t.Fatalf("err = %v, want ErrInvalidFeedParams naming %q", err, c.reason)
			}
			if q.calls != 0 {
				t.Errorf("refused read sent %d statement(s), want 0", q.calls)
			}
		})
	}

	// Control: the boundary values are accepted and reach the database.
	for _, p := range []RepositoryFeedParams{
		func() RepositoryFeedParams { p := valid(); p.Limit = 1; return p }(),
		func() RepositoryFeedParams { p := valid(); p.Limit = RepositoryFeedMaxLimit; return p }(),
		func() RepositoryFeedParams { p := valid(); p.AccountID = ""; return p }(),
		func() RepositoryFeedParams { p := valid(); p.After = FeedPosition{}; return p }(), // the horizon-only read
	} {
		q := &countingQuerier{}
		_, err := (&repositoryFeedReader{db: q}).ReadRepositoryFeed(context.Background(), p)
		if errors.Is(err, ErrInvalidFeedParams) || q.calls != 1 {
			t.Errorf("params %+v: err = %v, statements = %d; want a database read (1 statement), not a refusal", p, err, q.calls)
		}
	}
}

// TestRepositoryFeed_AccountPredicateNeverCastsEmpty pins ADR-151 D3's
// untenanted rule in the statement text: an empty account selects
// account_id IS NULL rows only and binds no $6, so the empty string is never cast to uuid;
// a set account selects its rows plus the untenanted ones.
func TestRepositoryFeed_AccountPredicateNeverCastsEmpty(t *testing.T) {
	untenanted := feedPageSQL(false)
	if !strings.Contains(untenanted, "AND e.account_id IS NULL\n") {
		t.Errorf("untenanted statement lacks the account_id IS NULL predicate:\n%s", untenanted)
	}
	if strings.Contains(untenanted, "$6") || strings.Contains(untenanted, "e.account_id = ") {
		t.Errorf("untenanted statement binds or compares an account:\n%s", untenanted)
	}
	set := feedPageSQL(true)
	if !strings.Contains(set, "AND (e.account_id = $6::uuid OR e.account_id IS NULL)") {
		t.Errorf("tenant statement lacks the account-or-NULL predicate:\n%s", set)
	}
	for name, sql := range map[string]string{"untenanted": untenanted, "set": set} {
		if n := strings.Count(sql, "AND e.xact_id < h.horizon"); n != 1 {
			t.Errorf("%s statement carries the horizon bound %d times, want 1", name, n)
		}
	}
}
