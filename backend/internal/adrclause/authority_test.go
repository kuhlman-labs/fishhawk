package adrclause

import (
	"context"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

func approval(d string, minute int) act      { return exampleAct("approve", toolsIssue, d, "", minute) }
func batchApproval(d string, minute int) act { return exampleAct("approve", batchIssue, d, "", minute) }

func bothActOrders(t *testing.T, a Archive, p *exampleProvider, events []act, manual bool, live map[string]UseClass, gaps ...Reason) {
	t.Helper()
	for _, order := range []string{"forward", "reverse"} {
		t.Run(order, func(t *testing.T) {
			copyProvider := *p
			copyProvider.Acts = slices.Clone(events)
			if order == "reverse" {
				slices.Reverse(copyProvider.Acts)
			}
			checkProof(t, toolsProof(t, a, &copyProvider), manual, live, gaps...)
		})
	}
}

func TestApprovalFold(t *testing.T) {
	archive := loadExample(t)
	p := approvedExample(t)
	x, y := alternate(p.Catalog, "a"), alternate(p.Catalog, "b")
	dispute := map[string]UseClass{toolsDigest: Exact, x: Competitor}
	for name, events := range map[string][]act{
		"before":         {approval(x, 1), approval(toolsDigest, 2)},
		"after":          {approval(toolsDigest, 1), approval(x, 2)},
		"tie":            {approval(toolsDigest, 1), approval(x, 1)},
		"one manifest":   {batchApproval(putManifest(p.Catalog, toolsDigest, x), 1)},
		"both locations": {approval(x, 1), batchApproval(singletonDigest, 2)},
	} {
		t.Run(name, func(t *testing.T) { bothActOrders(t, archive, p, events, false, dispute) })
	}
	t.Run("no matching declaration", func(t *testing.T) {
		bothActOrders(t, archive, p, []act{approval(x, 1), approval(y, 2)}, false, map[string]UseClass{x: Competitor, y: Competitor}, missingExact())
	})
	t.Run("identical repeats", func(t *testing.T) {
		bothActOrders(t, archive, p, []act{approval(toolsDigest, 1), approval(toolsDigest, 2), batchApproval(singletonDigest, 1)}, true, exactTools())
	})
	t.Run("both markers", func(t *testing.T) {
		partial := *p
		partial.Issues = map[string]issueEvidence{toolsIssue: {p.Repo, true}, batchIssue: {p.Repo, false}}
		bothActOrders(t, archive, &partial, []act{approval(toolsDigest, 1), approval(x, 2)}, false, dispute, Reason{"incomplete_location", batchIssue})
	})
}

func TestDisplacement(t *testing.T) {
	t.Run("dominance", testProofDominance)
	archive := loadExample(t)
	p := approvedExample(t)
	x, y := alternate(p.Catalog, "c"), alternate(p.Catalog, "d")
	old := approval(x, 2)
	current := approval(toolsDigest, 2)
	batch := batchApproval(singletonDigest, 2)
	withdraw := func(d string, n int) act { return exampleAct("withdraw", toolsIssue, d, "", n) }
	replace := func(d, next string, n int) act { return exampleAct("replace", toolsIssue, d, next, n) }
	disputed := map[string]UseClass{toolsDigest: Exact, x: Competitor}
	alternative := map[string]UseClass{x: Competitor}
	for _, tc := range []struct {
		name   string
		events []act
		manual bool
		live   map[string]UseClass
		gaps   []Reason
	}{
		{"withdraw one", []act{old, current, withdraw(x, 3)}, true, exactTools(), nil},
		{"withdraw exact", []act{current, withdraw(toolsDigest, 3)}, false, nil, []Reason{missingExact()}},
		{"replace one", []act{old, replace(x, toolsDigest, 3)}, true, exactTools(), nil},
		{"withdraw earlier", []act{old, current, withdraw(x, 1)}, false, disputed, nil},
		{"replace earlier", []act{old, replace(x, toolsDigest, 1)}, false, alternative, []Reason{missingExact()}},
		{"withdraw tied", []act{old, current, withdraw(x, 2)}, false, disputed, []Reason{{"unproven_order", x}}},
		{"replace tied", []act{old, replace(x, toolsDigest, 2)}, false, alternative, []Reason{{"unproven_order", x}, missingExact()}},
		{"wrong old", []act{old, replace(y, toolsDigest, 3)}, false, alternative, []Reason{missingExact()}},
		{"withdrawn old", []act{old, withdraw(x, 3), replace(x, toolsDigest, 4)}, false, nil, []Reason{missingExact()}},
		{"wrong issue withdrawal", []act{current, exampleAct("withdraw", batchIssue, toolsDigest, "", 3)}, true, exactTools(), nil},
		{"wrong issue replacement", []act{old, exampleAct("replace", batchIssue, x, toolsDigest, 3)}, false, alternative, []Reason{missingExact()}},
		{"wrong new location", []act{old, replace(x, singletonDigest, 3)}, false, alternative, []Reason{missingExact()}},
		{"wrong old location", []act{batch, replace(singletonDigest, x, 3)}, true, exactTools(), nil},
		{"member for envelope", []act{batch, withdraw(toolsDigest, 3)}, true, exactTools(), nil},
		{"member at batch issue", []act{batch, exampleAct("withdraw", batchIssue, toolsDigest, "", 3)}, true, exactTools(), nil},
		{"deduplicate last", []act{current, batch, withdraw(toolsDigest, 3)}, true, exactTools(), nil},
		{"simultaneous alternatives", []act{old, replace(x, toolsDigest, 3), replace(x, y, 3)}, false, map[string]UseClass{toolsDigest: Exact, y: Competitor}, nil},
		{"same replacement", []act{old, replace(x, toolsDigest, 3), replace(x, toolsDigest, 3)}, true, exactTools(), nil},
		{"successive replacements", []act{old, replace(x, y, 3), replace(y, toolsDigest, 4)}, true, exactTools(), nil},
		{"second attempt against displaced old", []act{old, replace(x, toolsDigest, 3), replace(x, y, 4)}, true, exactTools(), nil},
		{"tied reapproval", []act{current, approval(toolsDigest, 3), withdraw(toolsDigest, 3)}, false, exactTools(), []Reason{{"unproven_order", toolsDigest}}},
		{"tied chain", []act{old, replace(x, y, 3), replace(y, toolsDigest, 3)}, false, map[string]UseClass{y: Competitor}, []Reason{{"unproven_order", y}, missingExact()}},
		{"reapproval", []act{old, withdraw(x, 3), approval(x, 4), current}, false, disputed, nil},
	} {
		t.Run(tc.name, func(t *testing.T) { bothActOrders(t, archive, p, tc.events, tc.manual, tc.live, tc.gaps...) })
	}
	t.Run("withdrawal has no destination", func(t *testing.T) {
		k := vote{toolsIssue, toolsDigest}
		for _, n := range []int{1, 2} {
			h, _ := groupEvents([]event{
				{action: "approve", additive: true, ordered: true, old: k, at: instant(1)},
				{action: "withdraw", ordered: true, old: k, next: vote{toolsIssue, ""}, at: instant(n)},
			}).testFold(t)
			if len(h.votes) != 2-n || h.votes[k].live != (n == 1) {
				t.Errorf("withdrawal at %d created a successor or lost its tie: %v", n, h.votes)
			}
		}
	})
	t.Run("same issue across statement and batch", func(t *testing.T) {
		shared := *p
		shared.Designation.Issue = toolsIssue
		bothActOrders(t, archive, &shared, []act{old, replace(x, singletonDigest, 3)}, true, exactTools())
	})
	t.Run("same issue different envelopes", func(t *testing.T) {
		shared := *p
		shared.Designation.Issue = toolsIssue
		bothActOrders(t, archive, &shared, []act{approval(singletonDigest, 1), withdraw(toolsDigest, 3)}, true, exactTools())
	})
	t.Run("unverified change cannot resolve conflict", func(t *testing.T) {
		change := replace(x, toolsDigest, 3)
		change.Seat.Unmarked = false
		bothActOrders(t, archive, p, []act{old, current, change}, false, disputed, Reason{"seat_mark", change.Current.ID})
	})
	t.Run("batch one changed sibling survives", func(t *testing.T) {
		sibling := putStatement(p.Catalog, exampleStatements()["ADR-003"])
		before := putManifest(p.Catalog, x, sibling)
		after := putManifest(p.Catalog, toolsDigest, sibling)
		events := []act{batchApproval(before, 1), exampleAct("replace", batchIssue, before, after, 3)}
		for range 2 {
			provider := *p
			provider.Acts = events
			got := VerifyAuthority(t.Context(), p.Repo, p.At, &provider, archive)
			checkProof(t, got["ADR-004"], true, exactTools())
			checkProof(t, got["ADR-003"], true, map[string]UseClass{sibling: Exact})
			slices.Reverse(events)
		}
	})
}

func TestMixedBatch(t *testing.T) {
	t.Run("competitor member", func(t *testing.T) {
		a, p := loadExample(t), approvedExample(t)
		other := putStatement(p.Catalog, exampleStatements()["ADR-002"])
		stale := exampleStatements()["ADR-004"]
		stale.RegionSHA256 = singletonDigest
		x := alternate(p.Catalog, "a")
		old := putManifest(p.Catalog, putStatement(p.Catalog, stale))
		next := putManifest(p.Catalog, x, other)
		move := exampleAct("replace", batchIssue, old, next, 3)
		twin := move
		twin.Current.ID = "batch twin"
		twin.Current.Author.Verified = false
		twin.Attested = twin.Current
		gap := Reason{"actor_verification", twin.Current.ID}
		p.Acts = []act{approval(toolsDigest, 1), batchApproval(old, 1), move, twin}
		for range 2 {
			all := VerifyAuthority(t.Context(), p.Repo, p.At, p, a)
			checkProof(t, all["ADR-004"], false, map[string]UseClass{toolsDigest: Exact, x: Competitor}, gap)
			checkProof(t, all["ADR-002"], false, nil, gap, Reason{"missing_exact", "ADR-002"})
			slices.Reverse(p.Acts)
		}
	})
	t.Run("twin proof", testTwinProof)
	t.Run("history", testToolsHistoryProof)
	archive := loadExample(t)
	p := approvedExample(t)
	c := p.Catalog
	x := alternate(c, "e")
	stale := exampleStatements()["ADR-004"]
	stale.RegionSHA256 = toolsDigest
	wrong := exampleStatements()["ADR-004"]
	wrong.RepoID = "43"
	staleID, mismatch := putStatement(c, stale), putStatement(c, wrong)
	other := putStatement(c, exampleStatements()["ADR-002"])
	unknown := alternate(Catalog{}, "f")
	old := putManifest(c, x, staleID, mismatch, other)
	newBatch := putManifest(c, toolsDigest, staleID, mismatch, other)
	change := func(d, next string) act { return exampleAct("replace", batchIssue, d, next, 2) }
	t.Run("stale approval replaced", func(t *testing.T) {
		bothActOrders(t, archive, p, []act{approval(staleID, 1), exampleAct("replace", toolsIssue, staleID, toolsDigest, 2)}, true, exactTools())
	})
	replace := func(old, next string, n int) act { return exampleAct("replace", toolsIssue, old, next, n) }
	first := approval(staleID, 1)
	withdraw := exampleAct("withdraw", toolsIssue, staleID, "", 2)
	withdraw.Seat.Verified = false
	seatGap := Reason{"seat_interval", withdraw.Current.ID}
	current := replace(staleID, toolsDigest, 3)
	// Only first can establish the predecessor. In particular, do not
	// include the example provider's direct approval of toolsDigest.
	t.Run("clean replacement", func(t *testing.T) {
		bothActOrders(t, archive, p, []act{first, current}, true, exactTools())
	})
	t.Run("moved withdrawal", func(t *testing.T) {
		w := exampleAct("withdraw", toolsIssue, staleID, "", 2)
		w.Current.Issue = batchIssue
		bothActOrders(t, archive, p, []act{first, w, current}, false, nil, Reason{"comment_mismatch", w.Current.ID}, missingExact())
		bothActOrders(t, archive, p, []act{first, w, approval(toolsDigest, 3)}, true, exactTools())
	})
	t.Run("tied changes", func(t *testing.T) {
		w := exampleAct("withdraw", toolsIssue, staleID, "", 3)
		order := Reason{"unproven_order", staleID}
		bothActOrders(t, archive, p, []act{first, w, current}, false, nil, order, missingExact())
		w.Seat.Verified = false
		bothActOrders(t, archive, p, []act{first, w, current}, false, nil, order, Reason{"seat_interval", w.Current.ID}, missingExact())
	})
	t.Run("renew approval", func(t *testing.T) {
		bad := approval(toolsDigest, 1)
		bad.Seat.Verified = false
		bothActOrders(t, archive, p, []act{bad, approval(toolsDigest, 2)}, true, exactTools())
		other := approval(x, 1)
		other.Seat.Verified = false
		gap := Reason{"seat_interval", other.Current.ID}
		bothActOrders(t, archive, p, []act{other, approval(toolsDigest, 2)}, false, exactTools(), gap)
		bothActOrders(t, archive, p, []act{other, approval(x, 2)}, false, map[string]UseClass{x: Competitor}, missingExact())
	})
	t.Run("renew withdrawal", func(t *testing.T) {
		w := exampleAct("withdraw", toolsIssue, toolsDigest, "", 2)
		w.Seat.Verified = false
		events := []act{approval(toolsDigest, 1), w}
		bothActOrders(t, archive, p, events, false, exactTools(), Reason{"seat_interval", w.Current.ID})
		bothActOrders(t, archive, p, append(events, approval(toolsDigest, 3)), true, exactTools())
	})
	t.Run("same time additive repeat", func(t *testing.T) {
		repeat := approval(toolsDigest, 1)
		repeat.Current.ID = "independent-repeat"
		repeat.Attested = repeat.Current
		repeat.Seat.Verified = false
		bothActOrders(t, archive, p, []act{approval(toolsDigest, 1), repeat}, true, exactTools())
	})
	t.Run("renewal with fresh doubt", func(t *testing.T) {
		earlier := approval(toolsDigest, 1)
		earlier.Seat.Verified = false
		sameTime := exampleAct("withdraw", toolsIssue, toolsDigest, "", 2)
		sameTime.Seat.Unmarked = false
		bothActOrders(t, archive, p, []act{earlier, approval(toolsDigest, 2), sameTime}, false, exactTools(), Reason{"seat_mark", sameTime.Current.ID})
	})
	t.Run("renew successor", func(t *testing.T) {
		bad := current
		bad.Seat.Verified = false
		bothActOrders(t, archive, p, []act{first, bad, approval(toolsDigest, 4)}, true, exactTools())
		bad = replace(x, toolsDigest, 2)
		bad.Seat.Verified = false
		bothActOrders(t, archive, p, []act{approval(x, 1), bad, approval(toolsDigest, 3)}, false,
			map[string]UseClass{x: Competitor, toolsDigest: Exact}, Reason{"seat_interval", bad.Current.ID})
	})
	t.Run("unordered current", func(t *testing.T) {
		repeat := approval(toolsDigest, 2)
		repeat.TimeProven = false
		bothActOrders(t, archive, p, []act{approval(toolsDigest, 1), repeat}, true, exactTools())
		bothActOrders(t, archive, p, []act{repeat}, false, nil, Reason{"act_time", repeat.Current.ID}, missingExact())
	})
	t.Run("proven withdrawal", func(t *testing.T) {
		w := exampleAct("withdraw", toolsIssue, staleID, "", 2)
		bothActOrders(t, archive, p, []act{first, w, current}, false, nil, missingExact())
	})
	t.Run("missing withdrawal time", func(t *testing.T) {
		w := exampleAct("withdraw", toolsIssue, staleID, "", 2)
		w.Current.At, w.Attested.At = time.Time{}, time.Time{}
		bothActOrders(t, archive, p, []act{first, w, current}, false, nil, Reason{"act_time", w.Current.ID}, missingExact())
	})
	t.Run("unproven withdrawal time", func(t *testing.T) {
		for name, minute := range map[string]int{"earlier": 0, "between": 2, "later": 4} {
			t.Run(name, func(t *testing.T) {
				w := exampleAct("withdraw", toolsIssue, staleID, "", minute)
				w.TimeProven = false
				bothActOrders(t, archive, p, []act{first, w, current}, false, nil, Reason{"act_time", w.Current.ID}, missingExact())
			})
		}
	})
	t.Run("unordered displacement", func(t *testing.T) {
		middle := stale
		middle.RegionSHA256 = x
		d := putStatement(c, middle)
		w := exampleAct("withdraw", toolsIssue, staleID, "", 0)
		w.TimeProven = false
		gap := Reason{"act_time", w.Current.ID}
		chain := []act{first, w, replace(staleID, d, 3), replace(d, toolsDigest, 4)}
		t.Run("distinct withdrawal causes", func(t *testing.T) {
			other := exampleAct("withdraw", toolsIssue, staleID, "", 4)
			other.TimeProven = false
			bothActOrders(t, archive, p, []act{first, w, current, other}, false, nil,
				gap, Reason{"act_time", other.Current.ID}, missingExact())
		})
		t.Run("stale chain", func(t *testing.T) {
			bothActOrders(t, archive, p, chain, false, nil, gap, missingExact())
		})
		t.Run("independent middle", func(t *testing.T) {
			bothActOrders(t, archive, p, append(chain, approval(d, 1)), true, exactTools())
		})
		t.Run("independent exact", func(t *testing.T) {
			bothActOrders(t, archive, p, []act{first, w, approval(toolsDigest, 3)}, true, exactTools())
		})
		t.Run("dated renewal", func(t *testing.T) {
			bothActOrders(t, archive, p, []act{first, w, approval(staleID, 3), replace(staleID, toolsDigest, 4)}, false, nil, gap, missingExact())
		})
		t.Run("readded", func(t *testing.T) {
			r := replace(staleID, d, 3)
			r.TimeProven = false
			events := []act{first, approval(d, 1), approval(toolsDigest, 1),
				exampleAct("withdraw", toolsIssue, d, "", 2), r, replace(d, x, 4)}
			bothActOrders(t, archive, p, events, false, exactTools(), Reason{"act_time", r.Current.ID})
		})
		t.Run("replacement", func(t *testing.T) {
			r := replace(staleID, d, 4)
			r.TimeProven = false
			reason := Reason{"act_time", r.Current.ID}
			bothActOrders(t, archive, p, []act{first, r, current}, false, nil, reason, missingExact())
			next := replace(d, toolsDigest, 3)
			bothActOrders(t, archive, p, []act{first, r, next}, false, nil, reason, missingExact())
			bothActOrders(t, archive, p, []act{first, r, approval(d, 2), next}, true, exactTools())
		})
	})
	duplicate := approval(staleID, 2)
	duplicate.Seat.Verified = false
	t.Run("unverified duplicate", func(t *testing.T) {
		bothActOrders(t, archive, p, []act{first, duplicate, current}, true, exactTools())
	})
	t.Run("unverified only", func(t *testing.T) {
		bothActOrders(t, archive, p, []act{duplicate, current}, false, nil, Reason{"seat_interval", duplicate.Current.ID}, missingExact())
	})
	t.Run("unverified duplicate cannot renew", func(t *testing.T) {
		repeat := approval(staleID, 3)
		repeat.Seat.Verified = false
		bothActOrders(t, archive, p, []act{first, withdraw, repeat, replace(staleID, toolsDigest, 4)}, false, nil, seatGap, Reason{"seat_interval", repeat.Current.ID}, missingExact())
	})
	t.Run("unverified current repeat", func(t *testing.T) {
		repeat := approval(toolsDigest, 2)
		repeat.Seat.Verified = false
		bothActOrders(t, archive, p, []act{approval(toolsDigest, 1), repeat}, true, exactTools())
	})
	t.Run("unordered additive repeat", func(t *testing.T) {
		repeat := approval(staleID, 2)
		repeat.TimeProven = false
		bothActOrders(t, archive, p, []act{first, repeat, current}, true, exactTools())
	})
	t.Run("implicit duplicate", func(t *testing.T) {
		repeat := approval(staleID, 2)
		repeat.Explicit = false
		bothActOrders(t, archive, p, []act{first, repeat, current}, false, nil, Reason{"not_explicit", repeat.Current.ID}, missingExact())
	})
	t.Run("changed duplicate", func(t *testing.T) {
		repeat := approval(staleID, 2)
		repeat.Current.Body += " changed"
		bothActOrders(t, archive, p, []act{first, repeat, current}, false, nil, Reason{"comment_mismatch", repeat.Current.ID}, missingExact())
	})
	t.Run("missing duplicate body", func(t *testing.T) {
		repeat := approval(staleID, 2)
		repeat.Current.Body, repeat.Attested.Body = "", ""
		bothActOrders(t, archive, p, []act{first, repeat, current}, false, nil, Reason{"missing_comment", repeat.Current.ID}, missingExact())
	})
	t.Run("unverified duplicate edit", func(t *testing.T) {
		repeat := approval(staleID, 2)
		repeat.Current.Edited, repeat.Attested.Edited = true, true
		bothActOrders(t, archive, p, []act{first, repeat, current}, false, nil, Reason{"edit_authorship", repeat.Current.ID}, missingExact())
	})
	t.Run("ambiguous duplicate", func(t *testing.T) {
		ambiguous := approval(staleID, 2)
		ambiguous.Replacement = staleID
		bothActOrders(t, archive, p, []act{first, ambiguous, current}, false, nil, Reason{"invalid_replacement", ambiguous.Current.ID}, missingExact())
	})
	t.Run("unverified stale withdrawal", func(t *testing.T) {
		bothActOrders(t, archive, p, []act{first, withdraw, current}, false, nil, seatGap, missingExact())
	})
	t.Run("tied stale withdrawal", func(t *testing.T) {
		tied := exampleAct("withdraw", toolsIssue, staleID, "", 1)
		bothActOrders(t, archive, p, []act{first, tied, current}, false, nil, Reason{"unproven_order", staleID}, missingExact())
	})
	t.Run("stale replacement chain", func(t *testing.T) {
		middle := stale
		middle.RegionSHA256 = x
		d := putStatement(c, middle)
		chain := []act{first, replace(staleID, d, 3), replace(d, toolsDigest, 4)}
		bothActOrders(t, archive, p, chain, true, exactTools())
		bothActOrders(t, archive, p, append(chain, withdraw), false, nil, seatGap, missingExact())
		bothActOrders(t, archive, p, append(chain, withdraw, approval(d, 1)), true, exactTools())
	})
	t.Run("independent exact approval", func(t *testing.T) {
		bothActOrders(t, archive, p, []act{first, withdraw, approval(toolsDigest, 3)}, true, exactTools())
	})
	t.Run("renewed stale approval", func(t *testing.T) {
		bothActOrders(t, archive, p, []act{first, withdraw, approval(staleID, 3), replace(staleID, toolsDigest, 4)}, true, exactTools())
	})
	t.Run("later stale uncertainty", func(t *testing.T) {
		bothActOrders(t, archive, p, []act{approval(staleID, 0), replace(staleID, toolsDigest, 1), withdraw}, true, exactTools())
	})
	t.Run("missing new against stale old", func(t *testing.T) {
		event := change(putManifest(c, staleID), "")
		bothActOrders(t, archive, p, []act{approval(toolsDigest, 1), event}, false, exactTools(), Reason{"invalid_replacement", event.Current.ID})
	})
	t.Run("unrelated tie", func(t *testing.T) {
		batch := putManifest(c, other)
		bothActOrders(t, archive, p, []act{approval(toolsDigest, 1), batchApproval(batch, 2), exampleAct("withdraw", batchIssue, batch, "", 2)}, true, exactTools())
	})
	t.Run("unverified foreign statement cannot be predecessor", func(t *testing.T) {
		bothActOrders(t, archive, p, []act{approval(mismatch, 1), exampleAct("replace", toolsIssue, mismatch, toolsDigest, 2)}, false, nil, missingExact())
	})
	t.Run("foreign manifest predecessor", func(t *testing.T) {
		foreign := putManifest(c, mismatch)
		bothActOrders(t, archive, p, []act{batchApproval(foreign, 1), change(foreign, singletonDigest)}, false, nil, missingExact())
	})
	t.Run("unresolved live old cannot grant replacement", func(t *testing.T) {
		batch := putManifest(c, x, unknown)
		bothActOrders(t, archive, p, []act{batchApproval(batch, 1), change(batch, newBatch)}, false, map[string]UseClass{x: Competitor}, Reason{"missing_preimage", unknown}, missingExact())
	})
	t.Run("combined", func(t *testing.T) {
		bothActOrders(t, archive, p, []act{batchApproval(old, 1), change(old, newBatch)}, true, exactTools())
	})
	for name, d := range map[string]string{"stale": staleID, "mismatched": mismatch, "unrelated": other} {
		t.Run(name+" only", func(t *testing.T) {
			batch := putManifest(c, d)
			event := batchApproval(batch, 1)
			event.Seat.Verified = false
			bothActOrders(t, archive, p, []act{approval(toolsDigest, 1), event}, true, exactTools())
			bothActOrders(t, archive, p, []act{batchApproval(batch, 1)}, false, nil, missingExact())
		})
		for _, side := range []string{"old", "new"} {
			t.Run(name+" unverified relevant "+side, func(t *testing.T) {
				left, right := newBatch, putManifest(c, d)
				if side == "new" {
					left, right = right, left
				}
				event := change(left, right)
				event.TimeProven = false
				bothActOrders(t, archive, p, []act{approval(toolsDigest, 1), event}, false, exactTools(), Reason{"act_time", event.Current.ID})
			})
		}
	}
	t.Run("unknown within otherwise verified batch", func(t *testing.T) {
		batch := putManifest(c, toolsDigest, unknown, staleID, mismatch, other)
		bothActOrders(t, archive, p, []act{batchApproval(batch, 1)}, false, exactTools(), Reason{"missing_preimage", unknown})
	})
	for _, side := range []string{"old", "new"} {
		for _, kind := range []string{"member", "envelope"} {
			t.Run(side+" unknown "+kind, func(t *testing.T) {
				missing := unknown
				if kind == "member" {
					missing = putManifest(c, staleID, mismatch, other, unknown, toolsDigest)
				}
				left, right := old, missing
				if side == "old" {
					left, right = missing, newBatch
				}
				events := []act{approval(toolsDigest, 1), batchApproval(old, 1), change(left, right)}
				bothActOrders(t, archive, p, events, false, map[string]UseClass{x: Competitor, toolsDigest: Exact}, Reason{"missing_preimage", unknown})
			})
		}
	}
	t.Run("wrong old issue with unknown successor", func(t *testing.T) {
		wrongIssue := exampleAct("replace", toolsIssue, singletonDigest, unknown, 2)
		bothActOrders(t, archive, p, []act{approval(toolsDigest, 1), wrongIssue}, true, exactTools())
	})
	t.Run("unplaced unknown member", func(t *testing.T) {
		missing := putManifest(c, unknown)
		for _, ambiguous := range []act{
			exampleAct("", toolsIssue, missing, staleID, 2),
			exampleAct("", toolsIssue, staleID, missing, 2),
		} {
			bothActOrders(t, archive, p, []act{approval(toolsDigest, 1), ambiguous}, true, exactTools())
		}
	})
	t.Run("unresolved removal cannot establish a successor", func(t *testing.T) {
		unresolved := putManifest(c, staleID, unknown)
		later := exampleAct("replace", batchIssue, unresolved, singletonDigest, 3)
		bothActOrders(t, archive, p, []act{batchApproval(unresolved, 1), later}, false, nil, Reason{"missing_preimage", unknown}, missingExact())
	})
	t.Run("unknown replacement with bad seat", func(t *testing.T) {
		event := change(old, unknown)
		event.Seat.Unmarked = false
		bothActOrders(t, archive, p, []act{batchApproval(old, 1), event}, false, map[string]UseClass{x: Competitor},
			Reason{"missing_preimage", unknown}, Reason{"seat_mark", event.Current.ID}, missingExact())
	})
	t.Run("unknown cannot hide behind bad seat", func(t *testing.T) {
		event := batchApproval(putManifest(c, unknown, other), 1)
		event.Seat.Unmarked = false
		bothActOrders(t, archive, p, []act{approval(toolsDigest, 1), event}, false, exactTools(), Reason{"missing_preimage", unknown}, Reason{"seat_mark", event.Current.ID})
	})
}

func testToolsHistoryProof(t *testing.T) {
	files, p := readExample(t), approvedExample(t)
	archive := loadFiles(t, files)
	reverseIndex(t, files)
	reversed := loadFiles(t, files)
	independent := slices.DeleteFunc(p.Acts, func(a act) bool { return a.Current.Issue == toolsIssue })
	expected := map[string]map[string]UseClass{}
	for id, s := range exampleStatements() {
		if id != "ADR-004" {
			expected[id] = map[string]UseClass{putStatement(Catalog{}, s): Exact}
		}
	}
	for _, row := range toolsHistories(p.Catalog) {
		for _, order := range []string{"forward", "reverse"} {
			t.Run(row.name+"/"+order, func(t *testing.T) {
				q := *p
				q.Acts = slices.Concat(independent, row.events)
				if order == "reverse" {
					slices.Reverse(q.Acts)
				}
				original := slices.Clone(q.Acts)
				for _, a := range []Archive{archive, reversed} {
					got := VerifyAuthority(t.Context(), q.Repo, q.At, &q, a)
					checkProof(t, got["ADR-004"], row.manual, row.live, row.gaps...)
					for id, live := range expected {
						checkProof(t, got[id], true, live)
					}
					if !slices.Equal(q.Acts, original) {
						t.Fatal("modified provider observations")
					}
				}
				if q.requests != 2 {
					t.Errorf("snapshot calls %d for two index orders", q.requests)
				}
			})
		}
	}
}

// toolsHistories replaces the entire ADR-004 history. Projection tests can
// append these rows to the three independent source approvals.
type toolsHistory struct {
	name   string
	events []act
	manual bool
	live   map[string]UseClass
	gaps   []Reason
}

func toolsHistories(c Catalog) []toolsHistory {
	stale := exampleStatements()["ADR-004"]
	stale.RegionSHA256 = toolsDigest
	s := putStatement(c, stale)
	stale.RegionSHA256 = singletonDigest
	d := putStatement(c, stale)
	e, x := toolsDigest, alternate(c, "a")
	first, direct := approval(s, 1), approval(e, 1)
	replace := func(a, b string, n int) act { return exampleAct("replace", toolsIssue, a, b, n) }
	withdraw := func(a string, n int) act { return exampleAct("withdraw", toolsIssue, a, "", n) }
	current := replace(s, e, 3)
	order := Reason{"unproven_order", s}
	var rows []toolsHistory
	positive := func(name string, events ...act) {
		rows = append(rows, toolsHistory{name, events, true, exactTools(), nil})
	}
	blocked := func(name string, events []act, reasons ...Reason) {
		rows = append(rows, toolsHistory{name, events, false, nil, append(slices.Clone(reasons), missingExact())})
	}
	incompleteExact := func(name string, events []act, reasons ...Reason) {
		rows = append(rows, toolsHistory{name, events, false, exactTools(), reasons})
	}
	offset := direct
	offset.Attested.At = offset.Current.At.In(time.FixedZone("offset", -5*3600))
	positive("same instant", offset)
	offset.Seat.Verified = false
	positive("same instant repeat", approval(e, 0), offset)
	future := withdraw(e, 61)
	future.Attested.At = future.Current.At.In(time.FixedZone("offset", 3600))
	positive("same instant future", direct, future)
	positive("clean", first, current)
	positive("identical", first, current, current)
	// One comment cannot supply both the predecessor and its replacement.
	collision := current
	collision.Current.ID, collision.Attested.ID = first.Current.ID, first.Current.ID
	mismatch := Reason{"comment_mismatch", first.Current.ID}
	blocked("fdd2bf40/replacement", []act{first, collision}, mismatch)
	collision.Seat.Unmarked = false
	blocked("fdd2bf40/seat", []act{first, collision}, mismatch, Reason{"seat_mark", first.Current.ID})
	for name, change := range map[string]func(*act){
		"body": func(a *act) { a.Current.Body += "!" },
		"time": func(a *act) { a.Current.At = a.Current.At.Add(time.Nanosecond) },
		"another holder": func(a *act) {
			a.Current.Author.ID++
			a.Seat.Holder = a.Current.Author
		},
		"after snapshot": func(a *act) {
			a.Current.At = instant(61)
			a.Owner.Until, a.Seat.Until = time.Time{}, time.Time{}
		},
	} {
		other := direct
		change(&other)
		other.Attested = other.Current
		blocked("fdd2bf40/"+name, []act{direct, other, direct}, Reason{"comment_mismatch", direct.Current.ID})
	}
	redelivery := current
	redelivery.Current.At = redelivery.Current.At.In(time.FixedZone("other", -5*3600))
	positive("fdd2bf40/redelivery", first, current, redelivery)
	otherIssue := batchApproval(singletonDigest, 2)
	otherIssue.Current.ID, otherIssue.Attested.ID = direct.Current.ID, direct.Current.ID
	blocked("fdd2bf40/across issues", []act{direct, otherIssue}, Reason{"comment_mismatch", direct.Current.ID})
	anonymous, another := direct, otherIssue
	anonymous.Current.ID, anonymous.Attested.ID = "", ""
	another.Current.ID, another.Attested.ID = "", ""
	blocked("fdd2bf40/no identity", []act{anonymous, another}, Reason{"missing_comment", ""})
	positive("wrong location", first, exampleAct("withdraw", batchIssue, s, "", 2), current)
	blocked("removed", []act{first, withdraw(s, 2), current})
	blocked("tied removal", []act{first, withdraw(s, 3), current}, order)
	for _, n := range []int{-1, 0, 2, 4} {
		w := withdraw(s, 2)
		if n < 0 {
			w.Current.At, w.Attested.At = time.Time{}, time.Time{}
		} else {
			w = withdraw(s, n)
			w.TimeProven = false
		}
		blocked(fmt.Sprintf("333626d1/%d", n), []act{first, w, current}, Reason{"act_time", w.Current.ID})
		positive(fmt.Sprintf("independent/%d", n), first, w, current, direct)
	}
	repeat := approval(s, 2)
	repeat.Seat.Verified = false
	positive("d8e1e1ce/repeat", first, repeat, current)
	blocked("d8e1e1ce/alone", []act{repeat, current}, Reason{"seat_interval", repeat.Current.ID})
	blocked("d8e1e1ce/withdrawn", []act{first, withdraw(s, 2), repeat, current}, Reason{"seat_interval", repeat.Current.ID}, Reason{"unproven_order", s})
	bad := withdraw(s, 3)
	bad.Action = ""
	blocked("79d8f717", []act{first, bad, current}, order, Reason{"invalid_action", bad.Current.ID})
	positive("independent of ambiguous removal", first, bad, current, direct)
	for _, verified := range []bool{true, false} {
		other := replace(s, d, 3)
		other.Seat.Verified = verified
		reasons := []Reason{order}
		if !verified {
			reasons = append(reasons, Reason{"seat_interval", other.Current.ID})
		}
		name := fmt.Sprintf("61ae1405/verified=%t", verified)
		blocked(name, []act{first, current, other}, reasons...)
		positive(name+"/independent", first, current, other, direct)
		incompleteExact(name+"/use D", []act{first, current, other, direct, replace(d, x, 4)}, reasons...)
		blocked(name+"/use E", []act{first, current, other, replace(e, x, 4)}, reasons...)
	}
	competitor := replace(s, x, 3)
	rows = append(rows, toolsHistory{"current alternatives", []act{first, current, competitor}, false, map[string]UseClass{e: Exact, x: Competitor}, nil})
	uncertain := approval(d, 1)
	uncertain.Seat.Verified = false
	incompleteExact("91deb35d/seat", []act{direct, uncertain, replace(d, x, 2)}, Reason{"seat_interval", uncertain.Current.ID})
	// 979d40a6. A verified consumer and a possible consumer agree on
	// X. The actor gap survives alongside the independently proven conflict.
	seedD, toX := approval(d, 1), replace(d, x, 3)
	twinX := toX
	twinX.Current.ID = "second-X"
	twinX.Current.Author.Verified = false
	twinX.Attested = twinX.Current
	actorGap := Reason{"actor_verification", twinX.Current.ID}
	disputed := func(name string, events []act, gaps ...Reason) {
		rows = append(rows, toolsHistory{"979d40a6/" + name, events, false, map[string]UseClass{e: Exact, x: Competitor}, gaps})
	}
	disputed("verified", []act{direct, seedD, toX})
	disputed("actor", []act{direct, seedD, toX, twinX}, actorGap)
	y := alternate(c, "b")
	onward := replace(x, y, 4)
	contest := map[string]UseClass{e: Exact, y: Competitor}
	rows = append(rows,
		toolsHistory{"dc3de001/verified", []act{direct, seedD, toX, onward}, false, contest, nil},
		toolsHistory{"dc3de001/twin", []act{direct, seedD, toX, twinX, onward}, false, contest, []Reason{actorGap}},
	)
	// The actor gap cannot erase the competition. Every order carries X
	// to Y or Z, but neither individual successor is guaranteed.
	z := alternate(c, "c")
	fork := replace(x, z, 4)
	alternatives := map[string]UseClass{e: Exact, y: Competitor, z: Competitor}
	rows = append(rows,
		toolsHistory{"tied successors/verified", []act{direct, seedD, toX, onward, fork}, false, alternatives, nil},
		toolsHistory{"tied successors/twin", []act{direct, seedD, toX, twinX, onward, fork}, false, alternatives, []Reason{actorGap}},
	)
	// At minute five either X or Z still contests E. A withdrawal tied
	// with the fork instead admits a history with E alone.
	back := replace(y, x, 5)
	survivors := map[string]UseClass{e: Exact, x: Competitor, z: Competitor}
	rows = append(rows,
		toolsHistory{"tied successors/return/verified", []act{direct, seedD, toX, onward, fork, back}, false, survivors, nil},
		toolsHistory{"tied successors/return/twin", []act{direct, seedD, toX, twinX, onward, fork, back}, false, survivors, []Reason{actorGap}},
	)
	// Two surviving names cannot rule out W retiring. Conversely, both
	// routes to Z prove competition even though only one name survives.
	w := alternate(c, "d")
	third, drop, join := replace(x, w, 4), withdraw(w, 6), replace(y, z, 5)
	xOrder := Reason{"unproven_order", x}
	incompleteExact("tied successors/37ab079b/verified", []act{direct, seedD, toX, onward, fork, third, back, drop}, xOrder)
	incompleteExact("tied successors/37ab079b/twin", []act{direct, seedD, toX, twinX, onward, fork, third, back, drop}, actorGap, xOrder)
	converged := map[string]UseClass{e: Exact, z: Competitor}
	rows = append(rows,
		toolsHistory{"tied successors/825d3b26/verified", []act{direct, seedD, toX, onward, fork, join}, false, converged, nil},
		toolsHistory{"tied successors/825d3b26/twin", []act{direct, seedD, toX, twinX, onward, fork, join}, false, converged, []Reason{actorGap}},
	)
	// The withdrawal can follow the transfer in the same instant.
	// Joining at Z later cannot revive the retired branch.
	for name, target := range map[string]string{"Y": y, "Z": z} {
		loss := withdraw(target, 4)
		order := Reason{"unproven_order", target}
		incompleteExact("tied successors/796a6f9e/"+name+"/verified", []act{direct, seedD, toX, onward, fork, loss, join}, xOrder, order)
		incompleteExact("tied successors/796a6f9e/"+name+"/twin", []act{direct, seedD, toX, twinX, onward, fork, loss, join}, actorGap, xOrder, order)
	}
	incompleteExact("tied successors/796a6f9e/chain", []act{direct, seedD, toX, onward, fork, replace(y, w, 4), withdraw(w, 4), join},
		xOrder, Reason{"unproven_order", y}, Reason{"unproven_order", w})
	retire := withdraw(x, 4)
	incompleteExact("tied successors/withdraw/verified", []act{direct, seedD, toX, onward, fork, retire}, Reason{"unproven_order", x})
	incompleteExact("tied successors/withdraw/twin", []act{direct, seedD, toX, twinX, onward, fork, retire}, actorGap, Reason{"unproven_order", x})
	// A path through a stale member or a merely possible exit cannot
	// turn an alternative into proof of continuing competition.
	unknown := alternate(Catalog{}, "f")
	incompleteExact("tied successors/unknown exit", []act{direct, seedD, toX, onward, fork, replace(x, unknown, 4)}, Reason{"missing_preimage", unknown}, xOrder)
	incompleteExact("tied successors/stale exit", []act{direct, seedD, toX, onward, fork, replace(x, d, 4)}, xOrder)
	incompleteExact("tied successors/exact exit", []act{direct, seedD, toX, onward, fork, replace(y, e, 5)}, xOrder)
	incompleteExact("tied successors/mixed transfer", []act{first, current, competitor, direct, onward}, order)
	incompleteExact("tied successors/stale hop", []act{direct, seedD, toX, onward, fork, replace(y, d, 5), replace(d, x, 6)}, Reason{"unproven_order", x})
	possible := third
	possible.Seat.Verified = false
	incompleteExact("tied successors/optional exit", []act{direct, seedD, toX, onward, fork, possible, back}, Reason{"seat_interval", possible.Current.ID}, Reason{"unproven_order", x})
	incompleteExact("tied successors/optional only", []act{direct, seedD, twinX, onward, fork}, actorGap, Reason{"unproven_order", x})
	incompleteExact("tied successors/retired branch", []act{direct, seedD, toX, twinX, onward, fork, withdraw(y, 5)}, actorGap, Reason{"unproven_order", x})
	incompleteExact("dc3de001/optional", []act{direct, seedD, twinX, onward}, actorGap)
	blocked("dc3de001/exact", []act{seedD, toX, twinX, replace(x, e, 4)}, actorGap)
	positive("dc3de001/retired", direct, seedD, toX, twinX, onward, withdraw(y, 5))
	loss := withdraw(x, 4)
	loss.Seat.Unmarked = false
	incompleteExact("tied successors/possible loss", []act{direct, seedD, toX, twinX, loss, replace(x, y, 5), replace(x, z, 5)}, actorGap, Reason{"seat_mark", loss.Current.ID}, Reason{"unproven_order", x})
	incompleteExact("dc3de001/optional withdrawal", []act{direct, seedD, twinX, loss}, actorGap, Reason{"seat_mark", loss.Current.ID})
	disputed("possible withdrawal", []act{direct, seedD, toX, twinX, loss}, actorGap, Reason{"seat_mark", loss.Current.ID})
	incompleteExact("dc3de001/possible loss", []act{direct, seedD, toX, twinX, loss, replace(x, y, 5)}, actorGap, Reason{"seat_mark", loss.Current.ID})
	incompleteExact("dc3de001/tied loss", []act{direct, seedD, toX, twinX, withdraw(x, 3), onward}, actorGap, Reason{"unproven_order", x})
	disputed("tied onward", []act{direct, seedD, toX, twinX, replace(x, y, 3)}, actorGap, Reason{"unproven_order", x})
	shifted := twinX
	shifted.Current.At = shifted.Current.At.In(time.FixedZone("other", -5*3600))
	disputed("same instant", []act{direct, seedD, toX, shifted}, actorGap)
	incompleteExact("979d40a6/optional", []act{direct, seedD, twinX}, actorGap)
	incompleteExact("979d40a6/missing", []act{direct, toX, twinX}, actorGap)
	incompleteExact("979d40a6/uncertain", []act{direct, uncertain, toX, twinX}, actorGap, Reason{"seat_interval", uncertain.Current.ID})
	maybeLost := withdraw(d, 2)
	maybeLost.Seat.Unmarked = false
	incompleteExact("979d40a6/possible loss", []act{direct, seedD, maybeLost, toX, twinX}, actorGap, Reason{"seat_mark", maybeLost.Current.ID})
	different := replace(d, s, 3)
	different.Current.ID = twinX.Current.ID
	different.Current.Author.Verified = false
	different.Attested = different.Current
	incompleteExact("979d40a6/different", []act{direct, seedD, toX, different}, actorGap, Reason{"unproven_order", d})
	unclear := twinX
	unclear.Explicit = false
	incompleteExact("979d40a6/ambiguous", []act{direct, seedD, toX, unclear}, actorGap, Reason{"not_explicit", twinX.Current.ID}, Reason{"unproven_order", d})
	positive("979d40a6/retired", direct, seedD, toX, twinX, withdraw(x, 4))
	maybeX := approval(x, 2)
	maybeX.Seat.Unmarked = false
	disputed("merge", []act{direct, seedD, maybeX, toX, twinX}, actorGap, Reason{"seat_mark", maybeX.Current.ID})
	maybeX.Current.At, maybeX.Attested.At = instant(4), instant(4)
	disputed("later merge", []act{direct, seedD, toX, twinX, maybeX}, actorGap, Reason{"seat_mark", maybeX.Current.ID})
	otherMember := putStatement(c, exampleStatements()["ADR-002"])
	oldBatch, newBatch := putManifest(c, d), putManifest(c, x, otherMember)
	// Both batches name E. Losing one in the same instant leaves doubt,
	// without a competitor or a guaranteed exact approval.
	blocked("tied successors/exact batches", []act{batchApproval(oldBatch, 1),
		exampleAct("replace", batchIssue, oldBatch, singletonDigest, 3),
		exampleAct("replace", batchIssue, oldBatch, putManifest(c, e, d), 3),
		exampleAct("withdraw", batchIssue, singletonDigest, "", 3)},
		Reason{"unproven_order", oldBatch}, Reason{"unproven_order", singletonDigest})
	disputed("batch", []act{direct, batchApproval(oldBatch, 1), exampleAct("replace", batchIssue, oldBatch, newBatch, 3)})
	positive("isolated seat", direct, uncertain)
	unordered := approval(d, 3)
	unordered.TimeProven = false
	before := []act{direct, approval(d, 1), withdraw(d, 2), unordered}
	incompleteExact("91deb35d/time", append(before, replace(d, x, 4)), Reason{"act_time", unordered.Current.ID})
	positive("isolated time", before...)
	// The middle step can fit between dated transfers, including inside a tie.
	stale.RegionSHA256 = batchDigest
	bridge := putStatement(c, stale)
	link := replace(d, bridge, 1)
	link.TimeProven = false
	incompleteExact("unordered bridge", []act{direct, first, replace(s, d, 2), link, replace(bridge, x, 2)}, Reason{"act_time", link.Current.ID}, Reason{"unproven_order", bridge})
	incompleteExact("unordered later", []act{direct, first, replace(s, d, 2), link, replace(bridge, x, 4)}, Reason{"act_time", link.Current.ID})
	positive("independent renewal", first, withdraw(s, 2), approval(s, 3), replace(s, e, 4))
	blocked("consumed disputed exact", []act{first, current, competitor, withdraw(x, 4)}, order)
	incompleteExact("consumed disputed competitor", []act{first, current, competitor, direct, replace(x, d, 4), replace(d, x, 5)}, order)
	badSeat := withdraw(s, 2)
	badSeat.Seat.Verified = false
	later := approval(s, 3)
	later.Seat.Verified = false
	blocked("multiple causes", []act{first, badSeat, later, replace(s, e, 4)}, Reason{"seat_interval", badSeat.Current.ID}, Reason{"seat_interval", later.Current.ID})
	uncertainEdit := approval(s, 2)
	uncertainEdit.Current.Edited = true
	uncertainEdit.Attested = uncertainEdit.Current
	blocked("edit", []act{first, uncertainEdit, current}, Reason{"edit_authorship", uncertainEdit.Current.ID})
	implicit := approval(s, 2)
	implicit.Explicit = false
	blocked("implicit", []act{first, implicit, current}, Reason{"not_explicit", implicit.Current.ID})
	blocked("stale chain", []act{first, badSeat, replace(s, d, 3), replace(d, e, 4)}, Reason{"seat_interval", badSeat.Current.ID})
	positive("independent middle", first, badSeat, replace(s, d, 3), approval(d, 2), replace(d, e, 4))
	positive("renewed doubt", first, badSeat, approval(s, 3), replace(s, e, 4))
	blocked("unsettled time", []act{first, link, approval(d, 3), replace(d, e, 4)}, Reason{"act_time", link.Current.ID})
	// A doubtful change may consume a predecessor. It cannot invent one.
	absent := withdraw(s, 2)
	absent.Seat.Verified = false
	positive("absent removal", direct, absent, replace(s, x, 3))
	positive("absent tied removal", direct, absent, replace(s, x, 2))
	// The batch cannot be the subject on this issue. Only D can be.
	changed := replace(singletonDigest, d, 2)
	changed.Current.Body += " changed"
	incompleteExact("changed absent transfer", []act{direct, changed, replace(d, x, 3)}, Reason{"comment_mismatch", changed.Current.ID})
	implicitRemoval := withdraw(d, 2)
	implicitRemoval.Explicit = false
	incompleteExact("implicit removal", []act{direct, implicitRemoval, replace(d, x, 3)}, Reason{"not_explicit", implicitRemoval.Current.ID})
	absent = replace(s, d, 2)
	absent.Seat.Verified = false
	positive("absent transfer", direct, absent, replace(d, x, 3))
	once := replace(s, d, 3)
	once.TimeProven = false
	single := []act{direct, first, once, withdraw(s, 2), replace(d, s, 3), replace(d, x, 4)}
	positive("one use only", single...)
	positive("one use only/repeated delivery", append(slices.Clone(single), once)...)
	// d5c6cdd9, 6fe1a75e, db985b71. A second spend could carry D
	// around the withdrawal. Change only the presentation of one instant.
	for _, offset := range []int{0, -5 * 3600} {
		for _, field := range []string{"current", "attested", "both", "owner start", "owner end", "seat start", "seat end", "all"} {
			copyAct := once
			loc := time.FixedZone("redelivery", offset)
			for name, at := range map[string]*time.Time{
				"current": &copyAct.Current.At, "attested": &copyAct.Attested.At,
				"owner start": &copyAct.Owner.From, "owner end": &copyAct.Owner.Until,
				"seat start": &copyAct.Seat.From, "seat end": &copyAct.Seat.Until,
			} {
				if field == name || field == "all" || field == "both" && (name == "current" || name == "attested") {
					*at = at.In(loc)
				}
			}
			positive(fmt.Sprintf("redelivery/%s/%d", field, offset), append(slices.Clone(single), copyAct)...)
		}
	}
	for name, change := range map[string]func(*act){
		"instant":     func(a *act) { a.Current.At = a.Current.At.Add(time.Nanosecond); a.Attested = a.Current },
		"owner start": func(a *act) { a.Owner.From = a.Owner.From.Add(time.Nanosecond) },
		"owner end":   func(a *act) { a.Owner.Until = a.Owner.Until.Add(time.Nanosecond) },
		"seat start":  func(a *act) { a.Seat.From = a.Seat.From.Add(time.Nanosecond) },
		"seat end":    func(a *act) { a.Seat.Until = a.Seat.Until.Add(time.Nanosecond) },
		"edit proof":  func(a *act) { a.EditsVerified = true },
		"bytes":       func(a *act) { a.Current.Body += "!"; a.Attested = a.Current },
	} {
		distinct := once
		change(&distinct)
		gaps := []Reason{{"act_time", once.Current.ID}}
		if name == "instant" || name == "bytes" {
			gaps = append(gaps, Reason{"comment_mismatch", once.Current.ID})
		}
		incompleteExact("distinct/"+name, append(slices.Clone(single), distinct), gaps...)
	}
	second := once
	second.Current.ID, second.Attested.ID = "second", "second"
	incompleteExact("one use only/distinct comments", append(slices.Clone(single), second),
		Reason{"act_time", once.Current.ID}, Reason{"act_time", second.Current.ID})
	conflicting := once
	conflicting.Seat.Unmarked = false
	incompleteExact("one use only/conflicting evidence", append(slices.Clone(single), conflicting),
		Reason{"act_time", once.Current.ID}, Reason{"seat_mark", once.Current.ID})
	alternativeRoute := approval(d, 2)
	alternativeRoute.Seat.Verified = false
	incompleteExact("available on independent route", []act{direct, first, once, withdraw(s, 2), alternativeRoute, replace(d, s, 3), replace(d, x, 4)}, Reason{"act_time", once.Current.ID}, Reason{"seat_interval", alternativeRoute.Current.ID})
	// A confirmed independent grant on a different envelope resolves
	// exact-only order doubt but never optional competition.
	positive("independent batch", batchApproval(singletonDigest, 1), current, approval(s, 3))
	possibleBatch := batchApproval(singletonDigest, 2)
	possibleBatch.Seat.Verified = false
	incompleteExact("separate envelope doubt", []act{direct, possibleBatch}, Reason{"seat_interval", possibleBatch.Current.ID})
	unprovedX := competitor
	unprovedX.Seat.Verified = false
	blocked("unverified current alternative", []act{first, current, unprovedX}, order, Reason{"seat_interval", unprovedX.Current.ID})
	seedApproval := approval(s, 1)
	seedApproval.Seat.Verified = false
	blocked("unverified predecessor alternatives", []act{seedApproval, current, competitor}, order, Reason{"seat_interval", seedApproval.Current.ID})
	removed := withdraw(x, 2)
	removed.Seat.Verified = false
	positive("settled pending", direct, removed, approval(x, 3), withdraw(x, 4))
	positive("settled by removal", direct, removed, withdraw(x, 4))
	positive("settled by grant", removed, approval(x, 3), replace(x, e, 4))
	absentExact := withdraw(e, 1)
	absentExact.Seat.Verified = false
	positive("renew prior absent", absentExact, approval(e, 2))
	tiedBad := withdraw(s, 1)
	tiedBad.Seat.Verified = false
	blocked("unverified tied removal", []act{first, tiedBad, current}, Reason{"seat_interval", tiedBad.Current.ID})
	badNext := current
	badNext.Seat.Verified = false
	blocked("unverified transfer", []act{first, badNext}, Reason{"seat_interval", badNext.Current.ID})
	staleBatch := putManifest(c, s)
	displaced := exampleAct("withdraw", toolsIssue, staleBatch, "", 2)
	displaced.Attested.Issue = ""
	blocked("unbound batch copy", []act{batchApproval(staleBatch, 1), displaced, exampleAct("replace", batchIssue, staleBatch, singletonDigest, 3)}, Reason{"comment_mismatch", displaced.Current.ID}, Reason{"issue_binding", ""})
	named := replace(d, s, 2)
	named.Action = ""
	invalid := []Reason{{"invalid_action", named.Current.ID}, {"invalid_replacement", named.Current.ID}}
	blocked("ambiguous second name", []act{first, named, current}, invalid...)
	incompleteExact("possible second name", []act{direct, named, replace(s, x, 3)}, invalid...)
	wrongOld := exampleAct("", toolsIssue, singletonDigest, s, 2)
	incompleteExact("only possible second name", []act{direct, wrongOld, replace(s, x, 3)}, Reason{"invalid_action", wrongOld.Current.ID}, Reason{"invalid_replacement", wrongOld.Current.ID})
	positive("independent after ambiguity", first, named, approval(s, 3), replace(s, e, 4))
	moved := withdraw(s, 2)
	moved.Attested.Issue = batchIssue
	blocked("bound current", []act{first, moved, current}, Reason{"comment_mismatch", moved.Current.ID})
	incompleteExact("independent batch competitor", []act{batchApproval(singletonDigest, 1), replace(s, x, 3), approval(s, 3)}, order)
	// A mismatched time cannot fix the order of a change.
	movedTime := withdraw(s, 4)
	movedTime.Attested.At = instant(2)
	blocked("disputed timestamp", []act{first, movedTime, current}, Reason{"comment_mismatch", movedTime.Current.ID})
	partial := withdraw(s, 2)
	partial.Current.Issue = "https://forge.example/orchard/archive/issues/999"
	partial.Attested.Issue = batchIssue
	blocked("unbound current", []act{first, partial, current}, Reason{"comment_mismatch", partial.Current.ID}, Reason{"issue_binding", partial.Current.Issue})
	partial.Current, partial.Attested = partial.Attested, partial.Current
	blocked("unbound attestation", []act{first, partial, current}, Reason{"comment_mismatch", partial.Current.ID}, Reason{"issue_binding", partial.Attested.Issue})
	for code, damage := range map[string]func(*act){
		"not_explicit":     func(a *act) { a.Explicit = false },
		"comment_mismatch": func(a *act) { a.Current.Body += " changed" },
		"missing_comment":  func(a *act) { a.Current.Body, a.Attested.Body = "", "" },
		"edit_authorship":  func(a *act) { a.Current.Edited, a.Attested.Edited = true, true },
	} {
		copyAct := current
		copyAct.Current.ID, copyAct.Attested.ID = "second", "second"
		damage(&copyAct)
		blocked("same successor "+code, []act{first, current, copyAct}, order, Reason{code, "second"})
	}
	ambiguous := current
	ambiguous.Action = ""
	blocked("ambiguous same successor", []act{first, current, ambiguous}, order, Reason{"invalid_action", ambiguous.Current.ID}, Reason{"invalid_replacement", ambiguous.Current.ID})
	// A possible addition to a stale vote can traverse a tied chain.
	seed := approval(s, 1)
	seed.Seat.Verified = false
	incompleteExact("tied chain", []act{direct, seed, replace(s, d, 3), replace(d, x, 3)}, Reason{"seat_interval", seed.Current.ID}, Reason{"unproven_order", d})
	rows = append(rows, toolsHistory{"independent with competing alternatives", []act{first, current, competitor, direct}, false, map[string]UseClass{e: Exact, x: Competitor}, nil})
	for _, issue := range []string{"", batchIssue} {
		w := withdraw(s, 2)
		w.Current.Issue, w.Attested.Issue = issue, ""
		name := "b58505be/blank"
		reasons := []Reason{{"missing_comment", w.Current.ID}, {"issue_binding", ""}}
		if issue != "" {
			name = "b58505be/partial"
			reasons = []Reason{{"comment_mismatch", w.Current.ID}, {"issue_binding", ""}}
		}
		blocked(name, []act{first, w, current}, reasons...)
		positive(name+"/independent", first, w, current, direct)
	}
	// 790859b2. The verified twin alone must settle the converging paths.
	move := replace(d, e, 3)
	optional := move
	optional.Current.ID, optional.Attested.ID = "optional", "optional"
	for name, fault := range seatFaults() {
		twin := optional
		fault(&twin.Seat)
		positive("790859b2/"+name, first, replace(s, d, 2), replace(s, e, 2), move, twin)
		var gaps []Reason
		for code := range seatFaults() {
			if code != "combined" && (name == code || name == "combined") {
				gaps = append(gaps, Reason{code, twin.Current.ID})
			}
		}
		blocked("no twin/"+name, []act{approval(d, 1), twin}, gaps...)
	}
	positive("direct twin/verified", approval(d, 1), move)
	optional.Seat.Unmarked = false
	positive("direct twin/seat only", approval(d, 1), move, optional)
	offsetTwin := optional
	offsetTwin.Current.At = offsetTwin.Current.At.In(time.FixedZone("twin", -5*3600))
	offsetTwin.Attested = offsetTwin.Current
	positive("direct twin/same instant", approval(d, 1), move, offsetTwin)
	offsetTwin.Current.At = offsetTwin.Current.At.Add(-time.Nanosecond)
	offsetTwin.Attested = offsetTwin.Current
	blocked("direct twin/nanosecond", []act{approval(d, 1), move, offsetTwin}, Reason{"seat_mark", "optional"})

	// A certain predecessor exposes lost causes in the forward pass.
	// Convergence through a doubtful predecessor tests the reverse proof.
	actor, inapplicable, unbound := optional, optional, optional
	actor.Current.Author.Verified = false
	inapplicable.Applicable = false
	unbound.Current.Issue = unboundIssue
	for reason, other := range map[Reason]act{
		{"actor_verification", "optional"}: actor,
		{"applicability", "optional"}:      inapplicable,
		{"issue_binding", unboundIssue}:    unbound,
	} {
		other.Attested = other.Current
		for _, marked := range []bool{false, true} {
			other.Seat.Unmarked = !marked
			gaps := []Reason{reason}
			if marked {
				gaps = append(gaps, Reason{"seat_mark", other.Current.ID})
			}
			name := fmt.Sprintf("%s/seat gap=%t", reason.Code, marked)
			events := []act{approval(d, 1), move, other}
			blocked("direct twin/"+name, events, gaps...)
			positive("independent twin/"+name, append(events, direct)...)
			if reason.Code == "issue_binding" {
				blocked("790859b2/"+name, []act{first, replace(s, d, 2), replace(s, e, 2), move, other}, append(gaps, order)...)
			}
		}
	}
	chain, gaps := historyChain(c, 7, false, x)
	incompleteExact("bounded/competitor", append(chain, direct), append(gaps, Reason{"history_limit", "ADR-004"})...)
	prefix, causes := historyChain(c, 7, true, e)
	blocked("bounded/discard partial", append(prefix, direct), append(causes, Reason{"history_limit", "ADR-004"})...)
	disconnected, _ := historyChain(c, 7, false, "")
	positive("bounded/disconnected", append(disconnected, direct)...)
	return rows
}

func seatFaults() map[string]func(*captainSeat) {
	return map[string]func(*captainSeat){
		"seat_interval":       func(s *captainSeat) { s.Verified = false },
		"seat_mark":           func(s *captainSeat) { s.Unmarked = false },
		"seat_subject":        func(s *captainSeat) { s.Subject = "" },
		"wrong_workspace":     func(s *captainSeat) { s.Workspace = "other" },
		"holder_verification": func(s *captainSeat) { s.Holder.Verified = false },
		"holder_provider":     func(s *captainSeat) { s.Holder.Provider = "" },
		"holder_host":         func(s *captainSeat) { s.Holder.Host = "" },
		"holder_id":           func(s *captainSeat) { s.Holder.ID = 0 },
		"combined":            func(s *captainSeat) { *s = captainSeat{} },
	}
}

// Two individually identifiable unordered transfers per link, optionally
// through distinct intermediate envelopes. K0 is independently approved.
func historyChain(c Catalog, links int, diamond bool, end string) ([]act, []Reason) {
	k := func(i int) string {
		s := exampleStatements()["ADR-004"]
		s.RegionSHA256 = fmt.Sprintf("%064x", i+1)
		return putStatement(c, s)
	}
	old := k(0)
	events := []act{approval(old, 1)}
	var gaps []Reason
	link := func(from, to string) {
		a := exampleAct("replace", toolsIssue, from, to, 2)
		a.Current.ID = fmt.Sprintf("link-%02d", len(events))
		a.Attested = a.Current
		a.TimeProven = false
		events = append(events, a)
		gaps = append(gaps, Reason{"act_time", a.Current.ID})
	}
	for i := range links {
		next := k(i + 1)
		if i == links-1 && end != "" {
			next = end
		}
		for j := range 2 {
			start := old
			if diamond {
				start = k(links + 1 + i*2 + j)
				link(old, start)
			}
			link(start, next)
		}
		old = next
	}
	return events, gaps
}

func TestHistoryBudget(t *testing.T) {
	t.Run("member costs", testForkMemberCosts)
	t.Run("fork limits", testForkLimits)
	testHistoryFailure(t)
	t.Run("allocation work", func(t *testing.T) {
		archive, p := loadExample(t), approvedExample(t)
		limits := productionLimits()
		// The first fold debit needs one operation and three slots.
		// Reject it before consuming either part of the allowance.
		limits.work = 3
		c, ok := testComponent(t, p, recordAt(t, archive, "ADR-004"), []act{approval(toolsDigest, 1)}, limits)
		if ok || c != (historyCounts{}) {
			t.Errorf("partial allocation debit %+v complete=%t", c, ok)
		}
	})
	t.Run("agreed transfer", func(t *testing.T) {
		archive, p := loadExample(t), approvedExample(t)
		d := alternate(p.Catalog, "b")
		move := exampleAct("replace", toolsIssue, d, alternate(p.Catalog, "a"), 3)
		twin := move
		twin.Current.ID = "actor"
		twin.Current.Author.Verified = false
		twin.Attested = twin.Current
		acts := []act{approval(d, 1), move, twin}
		loss := exampleAct("withdraw", toolsIssue, move.Replacement, "", 4)
		loss.Seat.Unmarked = false
		contested := append(slices.Clone(acts), loss)
		for range 2 {
			c, ok := testComponent(t, p, recordAt(t, archive, "ADR-004"), acts, productionLimits())
			if !ok || c != (historyCounts{182, 64, 2, 5, 1, 3, 6, 0, 4, 0, 1}) {
				t.Errorf("agreed transfer costs %+v complete=%t", c, ok)
			}
			c, ok = testComponent(t, p, recordAt(t, archive, "ADR-004"), contested, productionLimits())
			if !ok || c != (historyCounts{241, 86, 2, 5, 1, 3, 6, 0, 7, 0, 2}) {
				t.Errorf("contested transfer costs %+v complete=%t", c, ok)
			}
			slices.Reverse(contested)
			slices.Reverse(acts)
		}
	})
	t.Run("tied costs", testTiedCosts)
	t.Run("counts", testHistoryCounts)
	t.Run("locality", testHistoryLocality)
	archive, p := loadExample(t), approvedExample(t)
	t.Run("cancelled", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		got := VerifyAuthority(ctx, p.Repo, p.At, p, archive)["ADR-004"]
		checkProof(t, got, false, nil, Reason{"history_limit", "ADR-004"}, missingExact())
	})
	for _, diamond := range []bool{false, true} {
		t.Run(fmt.Sprintf("partial diamond=%t", diamond), func(t *testing.T) {
			acts, gaps := historyChain(p.Catalog, 7, diamond, toolsDigest)
			bothActOrders(t, archive, p, append(acts, approval(toolsDigest, 1)), false, nil, append(gaps, Reason{"history_limit", "ADR-004"}, missingExact())...)
		})
	}
}

// The oracle works with letters and a set of approvals. Capitals name
// statements on the source issue, lowercase letters singleton manifests on
// the batch issue. Empty from means approval and empty to means withdrawal.
// The fault describes the evidence withheld from the production verifier.
type oracleAct struct {
	minute   int
	from, to string
	fault    string
}

// Try each eligible act exactly once, optionally omitting uncertain acts.
// Never call the production verifier, sort, placement or transition logic.
func unanimous(remaining []oracleAct, live map[string]bool) bool {
	if len(remaining) == 0 {
		return (live["E"] || live["e"]) && !live["X"] && !live["x"]
	}
	for i, a := range remaining {
		if a.fault != "time" && slices.ContainsFunc(remaining, func(b oracleAct) bool {
			return b.fault != "time" && b.minute < a.minute
		}) {
			continue
		}
		rest := slices.Concat(remaining[:i], remaining[i+1:])
		if a.fault != "" && !unanimous(rest, live) {
			return false
		}
		next := maps.Clone(live)
		if a.from == "" || next[a.from] {
			delete(next, a.from)
			if a.to != "" {
				next[a.to] = true
			}
		}
		if !unanimous(rest, next) {
			return false
		}
		if a.fault == "action" {
			also := maps.Clone(live)
			also[a.from] = true
			if !unanimous(rest, also) {
				return false
			}
		}
	}
	return true
}

func TestPossibleHistories(t *testing.T) {
	archive, p := loadExample(t), approvedExample(t)
	archive.Records = map[string]*Record{"ADR-004": archive.Records["ADR-004"]}
	keys := map[string]string{"E": toolsDigest, "X": alternate(p.Catalog, "a")}
	statement := exampleStatements()["ADR-004"]
	for letter, region := range map[string]string{"S": toolsDigest, "D": singletonDigest} {
		statement.RegionSHA256 = region
		keys[letter] = putStatement(p.Catalog, statement)
	}
	for _, letter := range []string{"S", "D", "E", "X"} {
		keys[strings.ToLower(letter)] = putManifest(p.Catalog, keys[letter])
	}
	materialize := func(steps []oracleAct) ([]act, bool) {
		var acts []act
		complete := true
		for _, step := range steps {
			action, issue, d, next := "replace", toolsIssue, keys[step.from], keys[step.to]
			if strings.ToLower(step.from+step.to) == step.from+step.to {
				issue = batchIssue
			}
			if d == "" {
				action, d, next = "approve", next, ""
			} else if next == "" {
				action = "withdraw"
			}
			a := exampleAct(action, issue, d, next, step.minute)
			complete = complete && step.fault == ""
			switch step.fault {
			case "seat":
				a.Seat.Verified = false
			case "identity":
				a.Current.Author.ID = 0
				a.Attested = a.Current
			case "location":
				a.Current.Issue = ""
				a.Attested.Issue = ""
			case "action":
				a.Action = ""
			case "time":
				a.TimeProven = false
			default:
				if f := seatFaults()[step.fault]; f != nil {
					a.Current.ID, a.Attested.ID = "optional", "optional"
					f(&a.Seat)
				}
			}
			acts = append(acts, a)
		}
		return acts, complete
	}
	check := func(t *testing.T, steps []oracleAct, independent bool) {
		t.Helper()
		acts, complete := materialize(steps)
		want := unanimous(steps, map[string]bool{})
		if independent && !want {
			t.Errorf("independent exact outcome lost in oracle for %v", steps)
		}
		for range 2 {
			p.Acts = acts
			got := toolsProof(t, archive, p)
			if got.Manual && !want || (complete || independent) && got.Manual != want {
				t.Errorf("history %v unanimous=%t complete=%t independent=%t got %+v", steps, want, complete, independent, got)
			}
			slices.Reverse(acts)
		}
	}
	t.Run("complete", func(t *testing.T) {
		// Include absent, stale, exact, competing and independently
		// supported predecessors. Compare grants AND refusals.
		var operations []oracleAct
		for _, from := range []string{"", "S", "D", "E", "X"} {
			for _, to := range []string{"", "S", "D", "E", "X"} {
				if from != to {
					operations = append(operations, oracleAct{2, from, to, ""})
				}
			}
		}
		operations = append(operations, oracleAct{2, "", "e", ""}, oracleAct{2, "", "x", ""}, oracleAct{2, "x", "e", ""}, oracleAct{2, "e", "", ""})
		for _, seed := range []string{"", "S", "E", "X", "SD", "SE", "EX", "e", "xE"} {
			var start []oracleAct
			for _, k := range seed {
				start = append(start, oracleAct{1, "", string(k), ""})
			}
			for _, a := range operations {
				for _, b := range operations {
					for _, b.minute = range []int{2, 3} {
						check(t, append(start, a, b), false)
					}
				}
			}
		}
	})
	t.Run("uncertain", func(t *testing.T) {
		for _, fault := range []string{"seat", "identity", "location", "action", "time"} {
			for _, seed := range []string{"", "S", "E", "SE", "e"} {
				var start []oracleAct
				for _, k := range seed {
					start = append(start, oracleAct{1, "", string(k), ""})
				}
				for _, when := range []int{1, 2, 3, 4} {
					change := oracleAct{when, "S", "", fault}
					check(t, append(start, change, oracleAct{3, "S", "E", ""}), false)
					check(t, append(start, change, oracleAct{3, "S", "D", ""}, oracleAct{4, "D", "X", ""}), false)
					check(t, append(start, change, oracleAct{3, "S", "D", ""}, oracleAct{4, "D", "E", ""}, oracleAct{5, "", "E", ""}), true)
					if fault != "action" {
						check(t, append(start, oracleAct{when, "", "D", fault}, oracleAct{3, "D", "X", ""}), false)
						check(t, append(start, oracleAct{when, "s", "x", fault}, oracleAct{2, "", "s", ""}), false)
					}
				}
			}
		}
	})
	t.Run("redundant transfer", func(t *testing.T) {
		check(t, []oracleAct{{1, "", "S", ""}, {2, "S", "D", ""}, {2, "S", "E", ""}, {3, "D", "E", ""}, {3, "D", "E", "seat"}}, true)
		for name := range seatFaults() {
			t.Run(name, func(t *testing.T) {
				for _, letters := range []string{"SDE", "sde"} {
					s, d, e := letters[:1], letters[1:2], letters[2:]
					check(t, []oracleAct{{1, "", s, ""}, {2, s, d, ""}, {2, s, e, ""}, {3, d, e, ""}, {3, d, e, name}}, true)
				}
			})
		}
	})
	t.Run("bounded", testBoundedHistory)
	t.Run("guarantees", testGuaranteedHistory)
	t.Run("convergence", func(t *testing.T) {
		check(t, []oracleAct{{1, "", "S", ""}, {2, "S", "D", ""}, {2, "S", "E", ""}, {3, "D", "E", ""}}, true)
		check(t, []oracleAct{{1, "", "s", ""}, {2, "s", "d", ""}, {2, "s", "e", ""}, {3, "d", "e", ""}}, true)
	})
	t.Run("small budget oracle", func(t *testing.T) {
		for _, end := range []string{"X", "S"} {
			steps := []oracleAct{{1, "", "E", ""}, {2, "", "S", ""}, {3, "S", "D", "time"}, {4, "S", "D", "time"}, {5, "D", end, ""}}
			acts, _ := materialize(steps)
			want := unanimous(steps, map[string]bool{})
			if want != (end == "S") {
				t.Fatal("unexpected oracle competition", end)
			}
			check(t, steps, want)
			p.Acts = acts
			got := toolsProof(t, archive, p)
			if _, exhausted := got.Incomplete[Reason{"history_limit", "ADR-004"}]; exhausted || got.Manual != want {
				t.Errorf("default proof %+v, unanimous=%v", got, want)
			}
			limits := productionLimits()
			limits.routes = 1
			limited := verifyWithLimits(t.Context(), p.Repo, p.At, p, archive, limits)["ADR-004"]
			if _, exhausted := limited.Incomplete[Reason{"history_limit", "ADR-004"}]; exhausted != (end == "X") || limited.Manual != want {
				t.Errorf("localized limit %+v, unanimous=%v", limited, want)
			}
		}
	})
	t.Run("one use after convergence", func(t *testing.T) {
		for i, letter := range []string{"S", "A", "B", "C", "D"} {
			statement.RegionSHA256 = strings.Repeat(fmt.Sprint(i+1), 64)
			keys[letter] = putStatement(p.Catalog, statement)
		}
		// Reaching C spends U or V. From there B needs U and D needs both.
		for _, last := range []string{"D", "B"} {
			t.Run(last+" to X", func(t *testing.T) {
				steps := []oracleAct{
					{1, "", "E", ""}, {2, "", "S", ""}, {3, "", "B", ""},
					{14, "S", "A", "time"}, {15, "B", "D", "time"},
					{4, "A", "C", ""}, {5, "D", "C", ""},
					{6, "S", "", ""}, {7, "A", "", ""}, {8, "B", "", ""}, {9, "D", "", ""},
					{10, "C", "S", ""}, {11, "A", "B", ""}, {12, last, "X", ""},
				}
				want := unanimous(steps, map[string]bool{})
				if want != (last == "D") {
					t.Fatalf("oracle grants %s to X history: %t", last, want)
				}
				acts, _ := materialize(steps)
				var gaps []Reason
				if !want {
					gaps = []Reason{{"act_time", acts[3].Current.ID}, {"act_time", acts[4].Current.ID}}
				}
				bothActOrders(t, archive, p, acts, want, exactTools(), gaps...)
			})
		}
	})
}

// A source arrives at the instant of all transfers. Repeated and
// branching edges may multiply paths, never distinct facts. Exercise the
// acyclic bound separately so disabling deduplication fails without a hang.
func testBoundedHistory(t *testing.T) {
	key := func(i int) vote { return vote{toolsIssue, fmt.Sprintf("v%d", i)} }
	seed := event{ordered: true, at: instant(1), action: "approve", additive: true, old: key(0)}
	edge := func(i, j int) event {
		return event{ordered: true, at: instant(1), action: "replace", old: key(i), next: key(j)}
	}
	t.Run("duplicate", func(t *testing.T) {
		events := []event{seed, edge(1, 2)}
		for range 32 {
			events = append(events, edge(0, 1))
		}
		h, visits := groupEvents(events).testFold(t)
		if visits != 2 || len(h.votes[key(2)].doubt) != 2 {
			t.Errorf("duplicate transfers visited %d facts, want 2 with both causes at end, got %v", visits, h.votes[key(2)])
		}
	})
	t.Run("merged", func(t *testing.T) {
		events := []event{seed, edge(1, 2)}
		for range 32 {
			e := edge(0, 1)
			e.gaps = ReasonSet{{"seat_interval", "missing"}: {}}
			events = append(events, e)
		}
		h, visits := groupEvents(events).testFold(t)
		if visits > 3 || len(h.votes[key(2)].doubt) != 2 {
			t.Errorf("merged changes visited %d facts, want at most 3 with both causes at end, got %v", visits, h.votes[key(2)])
		}
	})
	t.Run("minimal prerequisites", func(t *testing.T) {
		transfer := edge(0, 1)
		transfer.ordered = false
		transfer.gaps = ReasonSet{{"act_time", "transfer"}: {}}
		independent := seed
		independent.old = key(1)
		independent.gaps = ReasonSet{{"seat_interval", "grant"}: {}}
		// An independent route subsumes the transfer, in either arrival order.
		for _, minute := range []int{0, 2} {
			independent.at = instant(minute)
			events := []event{seed, transfer, independent}
			for range 2 {
				h, _ := groupEvents(events).testFold(t)
				if routes := h.votes[key(1)].routes; len(routes) != 1 || len(routes[0]) != 0 {
					t.Errorf("independent grant at %d retained redundant prerequisites %v", minute, routes)
				}
				slices.Reverse(events)
			}
		}
	})
	t.Run("unordered cycle", func(t *testing.T) {
		const n = 12
		events := []event{seed}
		want := ReasonSet{}
		for i := range n {
			reason := Reason{"act_time", key(i).digest}
			want[reason] = struct{}{}
			e := edge(i, (i+1)%n)
			e.ordered = false
			e.id = i + 1
			e.gaps = ReasonSet{reason: {}}
			events = append(events, e)
		}
		for range 2 {
			h, visits := groupEvents(events).testFold(t)
			// One dated group and its two adjacent intervals. Each key
			// admits a first visit, n original causes and at most n
			// discoveries of an alternative route to an unordered edge.
			if visits < n || visits > 3*n*(1+2*n) || !maps.Equal(h.votes[key(n-1)].doubt, want) {
				t.Errorf("unordered visits=%d, last causes %v want %v", visits, h.votes[key(n-1)].doubt, want)
			}
			slices.Reverse(events)
		}
	})
	t.Run("cycle", func(t *testing.T) {
		const n = 36
		events := []event{seed}
		want := ReasonSet{}
		for i := range n {
			want[Reason{"unproven_order", key(i).digest}] = struct{}{}
			events = append(events, edge(i, (i+1)%n), edge(i, (i+1)%n), edge(i, (i+3)%n))
		}
		for range 2 {
			h, visits := groupEvents(events).testFold(t)
			if visits < n || visits > n*len(want) {
				t.Errorf("cycle visited %d facts, want between %d and %d", visits, n, n*len(want))
			}
			for i := range n {
				if !maps.Equal(h.votes[key(i)].doubt, want) {
					t.Fatalf("cycle key %d has %d causes, want %d", i, len(h.votes[key(i)].doubt), len(want))
				}
			}
			slices.Reverse(events)
		}
	})
}

// Isolate the support calculation. Live alternatives or independent
// incomplete reasons could otherwise mask a spurious proof.
func testGuaranteedHistory(t *testing.T) {
	s, d, e := vote{toolsIssue, "S"}, vote{toolsIssue, "D"}, vote{toolsIssue, "E"}
	uses := map[string][]DigestUse{"S": {{Class: Stale}}, "D": {{Class: Stale}}, "E": {{Class: Exact}}}
	grant := func(k vote, n int) event {
		return event{old: k, ordered: true, additive: true, at: instant(n), action: "approve"}
	}
	move := func(from, to vote, n int) event {
		return event{old: from, next: to, ordered: true, at: instant(n), action: "replace"}
	}
	remove := func(k vote, n int) event { return event{old: k, ordered: true, at: instant(n), action: "withdraw"} }
	doubt := func(e event) event { e.gaps = ReasonSet{{"seat_interval", "unverified"}: {}}; return e }
	t.Run("bounded reverse", func(t *testing.T) {
		events := []event{grant(s, 1), remove(d, 2), move(d, e, 3)}
		for range 32 {
			events = append(events, move(s, d, 2))
		}
		if grant, visits := groupEvents(events).testGuarantees(t, uses); grant || visits != 2 {
			t.Errorf("reverse grant=%t visited %d keys, want false and 2", grant, visits)
		}
	})
	unordered := doubt(remove(s, 1))
	unordered.ordered = false
	for _, tc := range []struct {
		name   string
		events []event
		want   bool
	}{
		{"direct", []event{grant(e, 1)}, true},
		{"stale", []event{grant(s, 1)}, false},
		{"unverified", []event{doubt(grant(e, 1))}, false},
		{"absent", []event{move(s, e, 1)}, false},
		{"absent exact", []event{move(e, e, 1)}, false},
		{"transfer", []event{grant(s, 1), move(s, e, 2)}, true},
		{"wrong issue", []event{grant(s, 1), move(vote{batchIssue, "S"}, e, 2)}, false},
		{"optional transfer", []event{grant(s, 1), doubt(move(s, e, 2))}, false},
		{"unordered", []event{grant(s, 1), unordered, move(s, e, 2)}, false},
		{"lost before transfer", []event{grant(s, 1), remove(s, 2), move(s, e, 3)}, false},
		{"tied loss", []event{grant(s, 1), move(s, e, 2), remove(e, 2)}, false},
		{"tied addition", []event{grant(e, 1), remove(e, 1)}, false},
		{"later loss", []event{grant(e, 1), remove(e, 2)}, false},
		{"stale option", []event{grant(s, 1), move(s, e, 2), move(s, d, 2)}, false},
		{"joined routes", []event{grant(s, 1), move(s, e, 2), move(s, d, 2), move(d, e, 3)}, true},
		{"optional repeat", []event{grant(e, 1), doubt(grant(e, 2))}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for range 2 {
				if got, _ := groupEvents(tc.events).testGuarantees(t, uses); got != tc.want {
					t.Errorf("guaranteed=%t want %t", got, tc.want)
				}
				slices.Reverse(tc.events)
			}
		})
	}
}

func (line timeline) testFold(t *testing.T) (reconciliation, int) {
	b := historyBudget{ctx: t.Context(), limits: productionLimits()}
	h := line.fold(&b, nil)
	return h, b.queued
}

func (line timeline) testGuarantees(t *testing.T, uses resolvedUses) (bool, int) {
	b := historyBudget{ctx: t.Context(), limits: productionLimits()}
	ok := line.guaranteesExact(&b, uses)
	return ok, b.reverse
}

func testComponent(t *testing.T, p *exampleProvider, r *Record, acts []act, limits historyLimits) (historyCounts, bool) {
	t.Helper()
	q := *p
	q.Acts = acts
	uses, events := q.events(r, &Authority{Markers: Markers{Incomplete: ReasonSet{}}})
	parts := components(events)
	if len(parts) != 1 {
		t.Fatalf("expected single proof, got %d parts", len(parts))
	}
	b := historyBudget{ctx: t.Context(), limits: limits}
	h, grant, ok := groupEvents(parts[0]).prove(&b, uses)
	if !ok && (grant || len(h.votes) != 0 || len(h.pending) != 0 || len(h.certain) != 0 || len(h.forks) != 0 || len(h.alternatives) != 0) {
		t.Errorf("leaked partial proof grant=%t votes=%d pending=%d alternatives=%d", grant, len(h.votes), len(h.pending), len(h.alternatives))
	}
	if b.work > limits.work || b.slots > limits.slots || b.peakRoutes > limits.routes {
		t.Errorf("exceeded %+v with %+v", limits, b.historyCounts)
	}
	return b.historyCounts, ok
}

func testHistoryCounts(t *testing.T) {
	a, p := loadExample(t), approvedExample(t)
	r := recordAt(t, a, "ADR-004")
	limits := productionLimits()
	if limits != (historyLimits{64, 1 << 18, 1 << 22}) {
		t.Fatalf("history limits %+v, update adrclause/README.md", limits)
	}
	// Pairs of duplicate-link and diamond counts. Order follows
	// historyCounts. These are logical operations, independent of timing.
	want := [4][2]historyCounts{
		{{8688, 1478, 16, 178, 86, 1649, 3414, 112, 452, 10, 4}, {13367, 3048, 16, 298, 146, 2046, 4298, 202, 1196, 26, 12}},
		{{28254, 2715, 32, 370, 182, 6721, 13686, 240, 660, 13, 5}, {39505, 5408, 32, 618, 306, 8366, 17162, 426, 1786, 33, 15}},
		{{101240, 4976, 64, 754, 374, 27105, 54710, 496, 900, 16, 6}, {133745, 9651, 64, 1258, 626, 33806, 68490, 874, 2488, 40, 18}},
		{{28636, 2734, 64, 189, 124, 6950, 14278, 376, 486, 13, 0}, {42639, 5452, 64, 317, 252, 9746, 20252, 758, 1123, 27, 0}},
	}
	for n := 4; n <= 7; n++ {
		for j, diamond := range []bool{false, true} {
			t.Run(fmt.Sprintf("%d/diamond=%t", n, diamond), func(t *testing.T) {
				acts, _ := historyChain(p.Catalog, n, diamond, toolsDigest)
				got, ok := testComponent(t, p, r, acts, limits)
				if got != want[n-4][j] {
					t.Errorf("history counts %+v want %+v, check adrclause/README.md", got, want[n-4][j])
				}
				slices.Reverse(acts)
				rev, again := testComponent(t, p, r, acts, limits)
				if rev != got || ok != again {
					t.Errorf("order changed counts %+v to %+v", got, rev)
				}
				if ok != (n <= 6) || got.peakRoutes != min(64, 1<<n) {
					t.Errorf("0fbb6a11 routes=%d complete=%t", got.peakRoutes, ok)
				}
				if got.comparisons > 100000 {
					t.Errorf("0f7656fd comparisons=%d", got.comparisons)
				}
				if got.copies > 4096 {
					t.Errorf("73ac2aa0 copies=%d", got.copies)
				}
			})
		}
	}
	acts, gaps := historyChain(p.Catalog, 2, false, toolsDigest)
	acts = append(acts, approval(toolsDigest, 1))
	// Exercise exact cutoffs independently, including the final reverse
	// step. The unbounded result here has an independent direct approval.
	c, ok := testComponent(t, p, r, acts, limits)
	if c != (historyCounts{906, 348, 4, 22, 6, 43, 106, 16, 116, 4, 2}) {
		t.Errorf("small proof counts %+v", c)
	}
	if !ok {
		t.Fatal("small proof exhausted")
	}
	for _, field := range []string{"routes", "work", "slots"} {
		for delta := -1; delta <= 1; delta++ {
			t.Run(fmt.Sprintf("%s/%d", field, delta), func(t *testing.T) {
				l := limits
				switch field {
				case "routes":
					l.routes = c.peakRoutes + delta
				case "slots":
					l.slots = c.slots + delta
				case "work":
					l.work = c.work + delta
				}
				counts, complete := testComponent(t, p, r, acts, l)
				if complete != (delta >= 0) || complete && counts != c {
					t.Errorf("complete=%t counts=%+v at %+v", complete, counts, l)
				}
				q := *p
				q.Acts = acts
				got := verifyWithLimits(t.Context(), q.Repo, q.At, &q, a, l)["ADR-004"]
				if delta < 0 {
					checkProof(t, got, false, nil, append(slices.Clone(gaps), Reason{"history_limit", "ADR-004"}, missingExact())...)
				} else {
					checkProof(t, got, true, exactTools())
				}
			})
		}
	}
}

func testHistoryLocality(t *testing.T) {
	a, p := loadExample(t), approvedExample(t)
	limit := Reason{"history_limit", "ADR-004"}
	x, y := alternate(p.Catalog, "a"), alternate(p.Catalog, "b")
	chain, gaps := historyChain(p.Catalog, 7, false, x)
	gaps = append(gaps, limit)
	t.Run("conflict and independent member", func(t *testing.T) {
		other := putStatement(p.Catalog, exampleStatements()["ADR-003"])
		mixed := putManifest(p.Catalog, other, toolsDigest)
		p.Acts = slices.Concat(chain, []act{batchApproval(mixed, 1), approval(y, 2)})
		for range 2 {
			got := VerifyAuthority(t.Context(), p.Repo, p.At, p, a)
			checkProof(t, got["ADR-004"], false, map[string]UseClass{toolsDigest: Exact, y: Competitor}, gaps...)
			checkProof(t, got["ADR-003"], true, map[string]UseClass{other: Exact})
			slices.Reverse(p.Acts)
		}
	})
	t.Run("disconnected", func(t *testing.T) {
		stale, _ := historyChain(p.Catalog, 7, false, "")
		bothActOrders(t, a, p, append(stale, approval(toolsDigest, 1)), true, exactTools())
	})
	t.Run("reachable through verified bridge", func(t *testing.T) {
		stale, causes := historyChain(p.Catalog, 7, true, "")
		last := stale[len(stale)-1].Replacement
		events := append(stale, exampleAct("replace", toolsIssue, last, x, 4), approval(toolsDigest, 1))
		bothActOrders(t, a, p, events, false, exactTools(), append(causes, limit)...)
	})
	t.Run("ambiguous component", func(t *testing.T) {
		v, w := vote{toolsIssue, x}, vote{batchIssue, x}
		empty := vote{toolsIssue, ""}
		pair := []event{{source: 1, old: empty}, {source: 2, old: v, next: empty}}
		for _, order := range []string{"forward", "reverse"} {
			t.Run(order, func(t *testing.T) {
				if n := len(components(pair)); n != 2 {
					t.Errorf("empty destination joined components, got %d", n)
				}
			})
			slices.Reverse(pair)
		}
		parts := components([]event{{source: 1, old: v}, {source: 1, old: w}, {source: 2, old: v}, {source: 3, old: w}, {source: 4, old: vote{batchIssue, y}}})
		if len(parts) != 2 || len(parts[0]) != 4 {
			t.Fatalf("ambiguous placements in %d components, first has %d events", len(parts), len(parts[0]))
		}
	})
}

const unboundIssue = "https://forge.example/orchard/archive/issues/999"

// A seat-only duplicate cannot be extended to a different predecessor,
// destination, instant or issue. Both passes consume the same grouped acts.
func testTwinProof(t *testing.T) {
	a, p := loadExample(t), approvedExample(t)
	s := exampleStatements()["ADR-004"]
	s.RegionSHA256 = toolsDigest
	d := putStatement(p.Catalog, s)
	x := alternate(p.Catalog, "c")
	move := exampleAct("replace", toolsIssue, d, toolsDigest, 3)
	optional := move
	optional.Current.ID, optional.Attested.ID = "optional", "optional"
	optional.Seat.Unmarked = false
	gap := Reason{"seat_mark", "optional"}
	t.Run("no twin", func(t *testing.T) {
		bothActOrders(t, a, p, []act{approval(d, 1), optional}, false, nil, gap, missingExact())
	})
	t.Run("different successor", func(t *testing.T) {
		other := optional
		other.Replacement = x
		bothActOrders(t, a, p, []act{approval(d, 1), move, other}, false, nil, gap, Reason{"unproven_order", d}, missingExact())
	})
	t.Run("different predecessor", func(t *testing.T) {
		other := optional
		other.Digest = x
		bothActOrders(t, a, p, []act{approval(x, 1), move, other}, false, map[string]UseClass{x: Competitor}, gap, missingExact())
	})
	t.Run("different instant", func(t *testing.T) {
		other := optional
		other.Current.At, other.Attested.At = instant(2), instant(2)
		bothActOrders(t, a, p, []act{approval(d, 1), move, other}, false, nil, gap, missingExact())
	})
	t.Run("different issue", func(t *testing.T) {
		old, next := vote{toolsIssue, d}, vote{toolsIssue, toolsDigest}
		one := event{action: "replace", old: old, next: next, ordered: true, at: instant(3)}
		two := one
		two.old.issue, two.next.issue = batchIssue, batchIssue
		two.seatOnly, two.gaps = true, ReasonSet{gap: {}}
		group := groupEvents([]event{one, two}).groups[0]
		if len(group) != 2 {
			t.Errorf("lost distinct issue, retained %d", len(group))
		}
	})
	for _, tc := range []struct {
		code   string
		change func(*act)
	}{
		{"not_explicit", func(a *act) { a.Explicit = false }},
		{"comment_mismatch", func(a *act) { a.Current.Body += "!" }},
		{"edit_authorship", func(a *act) { a.Current.Edited = true; a.Attested = a.Current }},
		{"actor_verification", func(a *act) { a.Current.Author.Verified = false; a.Attested = a.Current }},
		{"ownership", func(a *act) { a.Owner.Verified = false }},
		{"applicability", func(a *act) { a.Applicable = false }},
		{"issue_binding", func(a *act) { a.Current.Issue = unboundIssue; a.Attested = a.Current }},
		{"act_time", func(a *act) { a.TimeProven = false }},
	} {
		t.Run(tc.code, func(t *testing.T) {
			other := optional
			tc.change(&other)
			fault := Reason{tc.code, "optional"}
			if tc.code == "issue_binding" {
				fault.CauseID = unboundIssue
			} else if p.verifyAct(other).seatOnly {
				t.Error("coalesced non-seat uncertainty", tc.code)
			}
			// Indirection through a tied alternative exposes a false
			// backwards proof even if the direct successor is exact.
			stale := s
			stale.RegionSHA256 = singletonDigest
			seed := putStatement(p.Catalog, stale)
			events := []act{approval(seed, 1), exampleAct("replace", toolsIssue, seed, d, 2), exampleAct("replace", toolsIssue, seed, toolsDigest, 2), move, other}
			for range 2 {
				p.Acts = events
				got := toolsProof(t, a, p)
				for _, cause := range []Reason{gap, fault, missingExact()} {
					if _, ok := got.Incomplete[cause]; !ok || got.Manual {
						t.Errorf("lost %v in %+v", cause, got)
					}
				}
				slices.Reverse(events)
			}
		})
	}
}

func testTiedCosts(t *testing.T) {
	a, p := loadExample(t), approvedExample(t)
	x, y := alternate(p.Catalog, "a"), alternate(p.Catalog, "b")
	pending := exampleAct("withdraw", toolsIssue, x, "", 1)
	pending.Seat.Unmarked = false
	acts := []act{pending, approval(x, 2), exampleAct("replace", toolsIssue, x, y, 3), exampleAct("replace", toolsIssue, x, toolsDigest, 3), exampleAct("withdraw", toolsIssue, y, "", 3)}
	c, ok := testComponent(t, p, recordAt(t, a, "ADR-004"), acts, productionLimits())
	if !ok || c != (historyCounts{418, 151, 1, 6, 0, 0, 5, 0, 3, 3, 6}) {
		t.Errorf("tied costs %+v complete=%t", c, ok)
	}
	// X can go to Y and retire in this instant, leaving neither member.
	bothActOrders(t, a, p, acts, false, nil, missingExact(), Reason{"unproven_order", x}, Reason{"unproven_order", y})

	// Measure the fork component alone. The independent exact approval
	// in toolsHistories has its own allowance.
	z, w := alternate(p.Catalog, "c"), alternate(p.Catalog, "d")
	back := exampleAct("replace", toolsIssue, y, x, 5)
	fork := []act{approval(x, 1), exampleAct("replace", toolsIssue, x, y, 4), exampleAct("replace", toolsIssue, x, z, 4)}
	for _, tc := range []struct {
		name string
		last []act
		want historyCounts
	}{
		{"return", []act{back}, historyCounts{495, 178, 1, 8, 0, 0, 6, 0, 1, 3, 5}},
		{"withdraw", []act{exampleAct("withdraw", toolsIssue, x, "", 4)}, historyCounts{308, 109, 1, 4, 0, 0, 2, 0, 0, 0, 3}},
		{"37ab079b", []act{exampleAct("replace", toolsIssue, x, w, 4), back, exampleAct("withdraw", toolsIssue, w, "", 6)}, historyCounts{672, 223, 1, 10, 0, 0, 8, 0, 1, 4, 8}},
		{"796a6f9e", []act{exampleAct("withdraw", toolsIssue, y, "", 4), exampleAct("replace", toolsIssue, y, z, 5)}, historyCounts{429, 155, 1, 8, 1, 1, 6, 0, 4, 3, 5}},
		{"cycle", []act{exampleAct("replace", toolsIssue, y, w, 4), exampleAct("replace", toolsIssue, w, y, 4)}, historyCounts{673, 232, 1, 11, 3, 3, 19, 2, 14, 6, 12}},
		{"30709701", []act{exampleAct("replace", toolsIssue, y, w, 4), exampleAct("replace", toolsIssue, y, z, 5), exampleAct("withdraw", toolsIssue, w, "", 6)}, historyCounts{644, 213, 1, 11, 1, 1, 9, 1, 6, 5, 7}},
		{"diamond", []act{exampleAct("replace", toolsIssue, y, w, 4), exampleAct("replace", toolsIssue, z, w, 4)}, historyCounts{662, 229, 2, 11, 1, 5, 18, 2, 6, 6, 10}},
		{"825d3b26", []act{exampleAct("replace", toolsIssue, y, z, 5)}, historyCounts{432, 151, 1, 9, 1, 1, 6, 0, 2, 3, 2}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			events := slices.Concat(fork, tc.last)
			for range 2 {
				got, complete := testComponent(t, p, recordAt(t, a, "ADR-004"), events, productionLimits())
				if !complete || got != tc.want {
					t.Errorf("fork costs %+v complete=%t, check adrclause/README.md", got, complete)
				}
				slices.Reverse(events)
			}
		})
	}
}

type failingHistoryContext struct{ context.Context }

func (failingHistoryContext) Err() error { panic("unexpected context failure") }

func testHistoryFailure(t *testing.T) {
	a, p := loadExample(t), approvedExample(t)
	limits := productionLimits()
	limits.work = 0
	limit := Reason{"history_limit", "ADR-004"}
	t.Run("unexpected", func(t *testing.T) {
		defer func() {
			if got := recover(); got != "unexpected context failure" {
				t.Errorf("unrelated panic swallowed as exhaustion: %v", got)
			}
		}()
		VerifyAuthority(failingHistoryContext{t.Context()}, p.Repo, p.At, p, a)
	})
	t.Run("pending needs proven removal", func(t *testing.T) {
		w := exampleAct("withdraw", toolsIssue, toolsDigest, "", 1)
		w.Seat.Unmarked = false
		other := exampleAct("withdraw", toolsIssue, toolsDigest, "", 2)
		other.Applicable = false
		bothActOrders(t, a, p, []act{w, other}, false, nil, missingExact(), Reason{"seat_mark", w.Current.ID}, Reason{"applicability", other.Current.ID})
	})
	t.Run("pending", func(t *testing.T) {
		w := exampleAct("withdraw", toolsIssue, toolsDigest, "", 1)
		w.Seat.Unmarked = false
		q := *p
		q.Acts = []act{w}
		got := verifyWithLimits(t.Context(), q.Repo, q.At, &q, a, limits)
		checkProof(t, got["ADR-004"], false, nil, limit, missingExact(), Reason{"seat_mark", w.Current.ID})
	})
	t.Run("absent", func(t *testing.T) {
		files := readExample(t)
		delete(files, "policy/log/clauses/004.json")
		archive := loadFiles(t, files)
		for _, kind := range []string{"current", "stale"} {
			s := exampleStatements()["ADR-004"]
			code := "unknown_declaration"
			if kind == "stale" {
				s.RegionSHA256 = toolsDigest
				code = "stale_region"
			}
			q := *p
			d := putStatement(q.Catalog, s)
			q.Acts = []act{approval(d, 1)}
			got := verifyWithLimits(t.Context(), q.Repo, q.At, &q, archive, limits)
			checkProof(t, got["ADR-004"], false, nil, limit, missingExact(), Reason{code, d})
		}
	})
	t.Run("no reachable predecessor", func(t *testing.T) {
		q := *p
		q.Acts = []act{exampleAct("replace", toolsIssue, alternate(q.Catalog, "b"), toolsDigest, 2)}
		got := verifyWithLimits(t.Context(), q.Repo, q.At, &q, a, limits)
		checkProof(t, got["ADR-004"], false, nil, missingExact())
	})
	t.Run("word boundary", func(t *testing.T) {
		b := historyBudget{ctx: t.Context(), limits: productionLimits()}
		one := b.spend(nil, 63)
		two := b.spend(one, 64)
		three := b.spend(two, 65)
		if !b.has(two, 63) || !b.has(two, 64) || b.has(two, 65) || b.has(one, 64) || !b.subset(one, two) || b.subset(three, two) || b.subset(two, one) {
			t.Errorf("immutable routes changed across word boundary: %v %v %v", one, two, three)
		}
	})
}

func testProofDominance(t *testing.T) {
	a, p := loadExample(t), approvedExample(t)
	t.Run("doubt first", func(t *testing.T) {
		optional := approval(toolsDigest, 1)
		optional.Current.ID, optional.Attested.ID = "0-first", "0-first"
		optional.Seat.Verified = false
		bothActOrders(t, a, p, []act{optional, approval(toolsDigest, 1)}, true, exactTools())
	})
	t.Run("one transfer", func(t *testing.T) {
		s := exampleStatements()["ADR-004"]
		s.RegionSHA256 = toolsDigest
		d := putStatement(p.Catalog, s)
		move := exampleAct("replace", toolsIssue, d, toolsDigest, 2)
		other := move
		other.Current.ID, other.Attested.ID = "also", "also"
		// Equivalent verified consumers must use just one route even
		// before the dated bits are discarded at the group boundary.
		limits := productionLimits()
		limits.routes = 1
		q := *p
		q.Acts = []act{approval(d, 1), move, other}
		for range 2 {
			got := verifyWithLimits(t.Context(), q.Repo, q.At, &q, a, limits)
			checkProof(t, got["ADR-004"], true, exactTools())
			slices.Reverse(q.Acts)
		}
	})
	t.Run("verified around optional", func(t *testing.T) {
		x := alternate(p.Catalog, "a")
		d := alternate(p.Catalog, "b")
		move := exampleAct("replace", toolsIssue, d, x, 3)
		optional, repeat := move, move
		optional.Current.ID = "middle"
		optional.Current.Author.Verified = false
		optional.Attested = optional.Current
		repeat.Current.ID, repeat.Attested.ID = "repeat", "repeat"
		// The optional act cannot erase the first verified destination.
		// A second verified consumer therefore needs no third route.
		limits := productionLimits()
		limits.routes = 2
		q := *p
		q.Acts = []act{approval(toolsDigest, 1), approval(d, 1), move, optional, repeat}
		for range 2 {
			got := verifyWithLimits(t.Context(), q.Repo, q.At, &q, a, limits)
			checkProof(t, got["ADR-004"], false, map[string]UseClass{toolsDigest: Exact, x: Competitor}, Reason{"actor_verification", "middle"})
			slices.Reverse(q.Acts)
		}
	})
	t.Run("spent first consumer", func(t *testing.T) {
		s := exampleStatements()["ADR-004"]
		s.RegionSHA256 = toolsDigest
		d := putStatement(p.Catalog, s)
		// D may return the vote to E, but E's consumer is then spent.
		// Only D's order is in doubt.
		events := []act{approval(toolsDigest, 1), exampleAct("replace", toolsIssue, toolsDigest, d, 2), exampleAct("replace", toolsIssue, d, toolsDigest, 2)}
		bothActOrders(t, a, p, events, false, nil, Reason{"unproven_order", d}, missingExact())
	})
	t.Run("disjoint event IDs", func(t *testing.T) {
		s := exampleStatements()["ADR-004"]
		stale := func(region string) string { s.RegionSHA256 = region; return putStatement(p.Catalog, s) }
		k, d, y := stale(toolsDigest), stale(singletonDigest), stale(batchDigest)
		first := exampleAct("replace", toolsIssue, d, y, 3)
		second := exampleAct("replace", toolsIssue, d, alternate(p.Catalog, "e"), 4)
		first.TimeProven, second.TimeProven = false, false
		// The second dated act consumes neither unordered transfer.
		events := []act{approval(k, 1), exampleAct("replace", toolsIssue, k, d, 2), first, second, approval(toolsDigest, 1)}
		bothActOrders(t, a, p, events, false, exactTools(), Reason{"act_time", first.Current.ID}, Reason{"act_time", second.Current.ID})
	})
	t.Run("minimal sets", func(t *testing.T) {
		b := historyBudget{ctx: t.Context(), limits: productionLimits()}
		v := support{}
		for _, bits := range []uint64{3, 4, 1, 5, 7} {
			v.mergeRoute(&b, spent{bits})
		}
		if len(v.routes) != 2 || v.routes[0][0] != 4 || v.routes[1][0] != 1 || b.discarded != 2 {
			t.Errorf("minimal sets %v discarded %d", v.routes, b.discarded)
		}
	})
}

// forkHistories supplies the complete ADR-004 act list and separate expected
// markers for VerifyAuthority and Check. Never infer conflict from Live.
type forkHistory struct {
	name    string
	events  []act
	missing bool
	want    Authority
}

func forkDigests(c Catalog) map[string]string {
	stale := exampleStatements()["ADR-004"]
	stale.RegionSHA256 = singletonDigest
	return map[string]string{
		"E": toolsDigest, "D": putStatement(c, stale),
		"X": alternate(c, "a"), "Y": alternate(c, "b"), "Z": alternate(c, "c"), "W": alternate(c, "d"),
	}
}

func forkHistories(c Catalog) []forkHistory {
	d := forkDigests(c)
	var rows []forkHistory
	for _, mode := range []string{"verified", "twin"} {
		move := func(from, to string, minute int) act {
			return exampleAct("replace", toolsIssue, d[from], d[to], minute)
		}
		start := []act{approval(toolsDigest, 1), approval(d["D"], 1), move("D", "X", 3)}
		if mode == "twin" {
			twin := start[2]
			twin.Current.ID = "second-X"
			twin.Current.Author.Verified = false
			twin.Attested = twin.Current
			start = append(start, twin)
		}
		start = append(start, move("X", "Y", 4), move("X", "Z", 4))
		join := move("Y", "Z", 5)
		for _, tc := range []struct {
			name     string
			suffix   []act
			conflict bool
			orders   []string
		}{
			{"fc0dc4a8", []act{join}, true, nil},
			{"30709701", []act{move("Y", "W", 4), join, exampleAct("withdraw", toolsIssue, d["W"], "", 6)}, false, []string{"X", "Y"}},
		} {
			for _, missing := range []bool{false, true} {
				want := Authority{Live: exactTools(), Markers: Markers{Conflict: ReasonSet{}, Incomplete: ReasonSet{}}}
				if tc.conflict {
					want.Live[d["Z"]] = Competitor
					want.Conflict[Reason{"competing_approval", toolsDigest}] = struct{}{}
					want.Conflict[Reason{"competing_approval", d["Z"]}] = struct{}{}
				}
				if mode == "twin" {
					want.Incomplete[Reason{"actor_verification", "second-X"}] = struct{}{}
				}
				for _, from := range tc.orders {
					want.Incomplete[Reason{"unproven_order", d[from]}] = struct{}{}
				}
				if missing {
					want.Live = nil
					want.Incomplete[missingExact()] = struct{}{}
					want.Incomplete[Reason{"unknown_declaration", toolsDigest}] = struct{}{}
					want.Incomplete[Reason{"unknown_declaration", d["Z"]}] = struct{}{}
				}
				rows = append(rows, forkHistory{fmt.Sprintf("%s/%s/missing=%t", tc.name, mode, missing), slices.Concat(start, tc.suffix), missing, want})
			}
		}
	}
	return rows
}

func checkForkAuthority(t *testing.T, got, want Authority) {
	t.Helper()
	if !maps.Equal(got.Conflict, want.Conflict) {
		t.Errorf("conflict %v want %v", got.Conflict, want.Conflict)
	}
	if !maps.Equal(got.Incomplete, want.Incomplete) {
		t.Errorf("incomplete %v want %v", got.Incomplete, want.Incomplete)
	}
	if got.Manual != want.Manual || !maps.Equal(got.Live, want.Live) {
		t.Errorf("manual=%t live=%v want %t %v", got.Manual, got.Live, want.Manual, want.Live)
	}
}

func TestForkEvidence(t *testing.T) {
	t.Run("members", testForkMembers)
	p := approvedExample(t)
	runForkRows(t, p, forkHistories(p.Catalog))
}

func runForkRows(t *testing.T, p *exampleProvider, rows []forkHistory) {
	t.Helper()
	independent := slices.DeleteFunc(slices.Clone(p.Acts), func(a act) bool { return a.Current.Issue == toolsIssue })
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			files := readExample(t)
			if row.missing {
				delete(files, "policy/log/clauses/004.json")
			}
			for index := range 2 {
				a := loadFiles(t, files)
				for events := range 2 {
					t.Run(fmt.Sprintf("index%d/events%d", index, events), func(t *testing.T) {
						q := *p
						q.Acts = slices.Concat(independent, row.events)
						if events == 1 {
							slices.Reverse(q.Acts)
						}
						before := slices.Clone(q.Acts)
						all := VerifyAuthority(t.Context(), q.Repo, q.At, &q, a)
						checkForkAuthority(t, all["ADR-004"], row.want)
						for id, s := range exampleStatements() {
							if id != "ADR-004" {
								checkProof(t, all[id], true, map[string]UseClass{putStatement(Catalog{}, s): Exact})
							}
						}
						if q.requests != 1 || !slices.Equal(before, q.Acts) {
							t.Error("history was reread or modified")
						}
					})
				}
				reverseIndex(t, files)
			}
		})
	}
}

// Enumerate only the small, ordered groups below. Keys are literal issue
// and envelope pairs. No production classification or grouping is involved.
type oracleKey struct{ issue, envelope string }
type forkResult struct {
	total, alone int
	possible     map[string]bool
}

// Lowercase keys denote one-member batches on the designated issue.
func (a oracleAct) forkIssue() string {
	if key := a.from + a.to; key == strings.ToLower(key) {
		return batchIssue
	}
	return toolsIssue
}

func enumerateFork(groups [][]oracleAct) forkResult {
	result := forkResult{possible: map[string]bool{}}
	var replay func([][]oracleAct, map[oracleKey]bool)
	replay = func(groups [][]oracleAct, live map[oracleKey]bool) {
		if len(groups) == 0 {
			result.total++
			opposed := false
			for k := range live {
				member := strings.ToUpper(k.envelope)
				result.possible[member] = true
				switch member {
				case "X", "Y", "Z", "W":
					opposed = true
				}
			}
			if !opposed {
				result.alone++
			}
			return
		}
		group := groups[0]
		for i, a := range group {
			rest := groups[1:]
			if len(group) > 1 {
				rest = append([][]oracleAct{slices.Concat(group[:i], group[i+1:])}, rest...)
			}
			if a.fault != "" {
				replay(rest, live)
			}
			next := maps.Clone(live)
			from := oracleKey{a.forkIssue(), a.from}
			if a.from == "" || next[from] {
				delete(next, from)
				if a.to != "" {
					next[oracleKey{from.issue, a.to}] = true
				}
			}
			replay(rest, next)
		}
	}
	replay(groups, map[oracleKey]bool{})
	return result
}

func forkActs(t *testing.T, groups [][]oracleAct, d map[string]string) []act {
	t.Helper()
	var acts []act
	for _, group := range groups {
		if len(group) > 4 {
			t.Fatal("fork oracle exceeds four tied actions")
		}
		for _, a := range group {
			action, from, to := "replace", d[a.from], d[a.to]
			if a.from == "" {
				action, from, to = "approve", to, ""
			} else if a.to == "" {
				action = "withdraw"
			}
			event := exampleAct(action, a.forkIssue(), from, to, a.minute)
			if a.fault != "" {
				event.Current.ID = "second-X"
				event.Current.Author.Verified = false
				event.Attested = event.Current
			}
			acts = append(acts, event)
		}
	}
	return acts
}

// The explicit order causes distinguish a lost fork from a surviving fork
// with residual uncertainty about a subsequent tied transfer. D alone is
// stale. X, Y, Z and W have E's region and distinct declaration bytes.
func forkOracleRows(t *testing.T, c Catalog) []forkHistory {
	t.Helper()
	d := forkDigests(c)
	var rows []forkHistory
	for _, tc := range []struct {
		name            string
		tied, five, six []string // AB replaces A with B, A withdraws A
		orders          string
	}{
		{"two", []string{"XY", "XZ"}, nil, nil, ""},
		{"three", []string{"XY", "XZ", "XW"}, nil, nil, ""},
		{"55a9712c", []string{"XY", "XZ"}, []string{"YX"}, nil, ""},
		{"fc0dc4a8", []string{"XY", "XZ"}, []string{"YZ"}, nil, ""},
		{"30709701", []string{"XY", "XZ", "YW"}, []string{"YZ"}, []string{"W"}, "XY"},
		{"chain", []string{"XY", "XZ", "YW"}, []string{"YZ"}, nil, "Y"},
		{"return tied", []string{"XY", "XZ", "YX"}, nil, nil, "Y"},
		{"multi hop", []string{"XY", "XZ", "YW", "WX"}, nil, []string{"X"}, "XYW"},
		{"self before retirement", []string{"XX", "XY", "XZ"}, nil, []string{"X"}, ""},
		{"retire return", []string{"XY", "XZ", "YX"}, nil, []string{"X"}, "XY"},
		{"796a6f9e Y", []string{"XY", "XZ", "Y"}, []string{"YZ"}, nil, "XY"},
		{"796a6f9e Z", []string{"XY", "XZ", "Z"}, []string{"YZ"}, nil, "XZ"},
		{"796a6f9e W", []string{"XY", "XZ", "YW", "W"}, []string{"YZ"}, nil, "XYW"},
		{"7fc2ff42", []string{"XY", "XZ", "X"}, nil, nil, "X"},
		{"37ab079b", []string{"XY", "XZ", "XW"}, []string{"YX"}, []string{"W"}, "X"},
		{"partial retirement", []string{"XY", "XZ"}, nil, []string{"Z"}, "X"},
		{"retired", []string{"XY", "XZ"}, []string{"YZ"}, []string{"Z"}, ""},
		{"stale", []string{"XY", "XZ", "XD"}, nil, nil, "X"},
		{"singleton", nil, nil, nil, ""},
		{"only E", nil, nil, nil, ""},
	} {
		for _, mode := range []string{"verified", "twin", "doubtful"} {
			groups := [][]oracleAct{{{1, "", "E", ""}}}
			if tc.name != "only E" {
				groups[0] = append(groups[0], oracleAct{1, "", "D", ""})
				var seed []oracleAct
				if mode != "doubtful" {
					seed = append(seed, oracleAct{3, "D", "X", ""})
				}
				if mode != "verified" {
					seed = append(seed, oracleAct{3, "D", "X", "actor"})
				}
				groups = append(groups, seed)
			} else if mode != "verified" {
				continue
			}
			for i, edges := range [][]string{tc.tied, tc.five, tc.six} {
				var group []oracleAct
				for _, edge := range edges {
					group = append(group, oracleAct{4 + i, edge[:1], edge[1:], ""})
				}
				if len(group) > 0 {
					groups = append(groups, group)
				}
			}
			acts := forkActs(t, groups, d)
			out := enumerateFork(groups)
			// Two seed orders times six permutations of the tied group.
			if !out.possible["E"] || tc.name == "30709701" && mode == "verified" && (out.total != 12 || out.alone != 4) {
				t.Fatalf("unexpected replay for %s/%s: %+v", tc.name, mode, out)
			}
			for _, missing := range []bool{false, true} {
				want := Authority{Live: exactTools(), Markers: Markers{Conflict: ReasonSet{}, Incomplete: ReasonSet{}}}
				if missing {
					want.Live = nil
					want.Incomplete[missingExact()] = struct{}{}
				}
				for key := range out.possible {
					if key == "D" {
						if missing {
							want.Incomplete[Reason{"stale_region", d[key]}] = struct{}{}
						}
						continue
					}
					if missing {
						want.Incomplete[Reason{"unknown_declaration", d[key]}] = struct{}{}
					}
					if out.alone == 0 {
						want.Conflict[Reason{"competing_approval", d[key]}] = struct{}{}
						if !missing && key != "E" {
							want.Live[d[key]] = Competitor
						}
					}
				}
				if mode != "verified" && (out.alone < out.total || missing && out.possible["D"]) {
					want.Incomplete[Reason{"actor_verification", "second-X"}] = struct{}{}
				}
				orders := tc.orders
				if mode == "doubtful" && len(tc.tied) > 1 && out.alone < out.total {
					orders += "X"
				}
				for _, key := range orders {
					want.Incomplete[Reason{"unproven_order", d[string(key)]}] = struct{}{}
				}
				want.Manual = !missing && out.alone == out.total
				rows = append(rows, forkHistory{fmt.Sprintf("%s/%s/missing=%t", tc.name, mode, missing), acts, missing, want})
			}
		}
	}
	return rows
}

func TestForkOracle(t *testing.T) {
	p := approvedExample(t)
	runForkRows(t, p, forkOracleRows(t, p.Catalog))
}

// Cancel on the first debit after the first fork arrival. No timer, sleep
// or scheduling assumption can accidentally cancel before the search.
type cancelForkContext struct {
	context.Context
	cancel context.CancelFunc
	b      *historyBudget
}

func (c cancelForkContext) Err() error {
	if c.b.queued > 0 {
		c.cancel()
	}
	return c.Context.Err()
}

func testForkLimits(t *testing.T) {
	p := approvedExample(t)
	d := forkDigests(p.Catalog)
	files := readExample(t)
	delete(files, "policy/log/clauses/004.json")
	a := loadFiles(t, files)
	r := recordAt(t, a, "ADR-004")
	// Two incomparable tied arrivals at W. A route limit of one
	// interrupts this fork but permits each disconnected approval.
	move := func(from, to string) act { return exampleAct("replace", toolsIssue, d[from], d[to], 4) }
	acts := []act{approval(d["X"], 1), move("X", "Y"), move("X", "Z"), move("Y", "W"), move("Z", "W")}
	p.Acts = acts
	uses, events := p.events(r, &Authority{Markers: Markers{Incomplete: ReasonSet{}}})
	line := groupEvents(events)
	t.Run("stable order", func(t *testing.T) {
		// Lexical issue, then envelope, then tied destination. Use
		// deliberately different input and digest order.
		a, b, c := vote{"A", "Z"}, vote{"B", "X"}, vote{"B", "Y"}
		in := []event{
			{old: c, next: a, ordered: true}, {old: b, next: c, ordered: true},
			{old: b, next: a, ordered: true}, {old: a, next: b, ordered: true},
		}
		for range 2 {
			got := groupEvents(slices.Clone(in))
			if !slices.Equal(got.keys, []vote{a, b, c}) || got.groups[0][1].next != a || got.groups[0][2].next != c {
				t.Errorf("unstable keys or tied consumers: %+v", got)
			}
			slices.Reverse(in)
		}
	})
	t.Run("cancel during expansion", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		b := historyBudget{limits: productionLimits()}
		b.ctx = cancelForkContext{ctx, cancel, &b}
		h, grant, complete := line.prove(&b, uses)
		if ctx.Err() != context.Canceled || b.queued != 1 || grant || complete || len(h.votes)+len(h.forks)+len(h.alternatives) != 0 {
			t.Fatalf("cancel after arrival: queued=%d grant=%t complete=%t proof=%+v", b.queued, grant, complete, h)
		}
	})
	for _, field := range []string{"routes", "slots", "work"} {
		for delta := -1; delta <= 1; delta++ {
			t.Run(fmt.Sprintf("%s/%d", field, delta), func(t *testing.T) {
				l := productionLimits()
				switch field {
				case "routes":
					l.routes = 2 + delta
				case "slots":
					l.slots = 229 + delta
				case "work":
					l.work = 662 + delta
				}
				for range 2 {
					c, ok := testComponent(t, p, r, acts, l)
					if ok != (delta >= 0) || ok && (c.work != 662 || c.slots != 229 || c.peakRoutes != 2) {
						t.Errorf("diamond limits %+v got %+v complete=%t", l, c, ok)
					}
					slices.Reverse(acts)
				}
			})
		}
	}
	t.Run("absent exhausted fork", func(t *testing.T) {
		partial := move("X", "Y")
		partial.Current.ID = "optional-Y"
		partial.Current.Author.Verified = false
		partial.Attested = partial.Current
		q := approvedExample(t)
		q.Catalog = p.Catalog
		q.Acts = append(q.Acts, acts...)
		q.Acts = append(q.Acts, partial)
		limits := productionLimits()
		limits.routes = 1
		gaps := []Reason{missingExact(), {"history_limit", "ADR-004"}, {"actor_verification", "optional-Y"}}
		for _, key := range []string{"E", "X", "Y", "Z", "W"} {
			gaps = append(gaps, Reason{"unknown_declaration", d[key]})
		}
		for range 2 {
			got := verifyWithLimits(t.Context(), q.Repo, q.At, q, a, limits)
			checkProof(t, got["ADR-004"], false, nil, gaps...)
			for id, s := range exampleStatements() {
				if id != "ADR-004" {
					checkProof(t, got[id], true, map[string]UseClass{putStatement(Catalog{}, s): Exact})
				}
			}
			slices.Reverse(q.Acts)
		}
	})
}

func terminalHistories(t *testing.T, c Catalog) []forkHistory {
	t.Helper()
	d := forkDigests(c)
	d["x"], d["e"] = putManifest(c, d["X"]), singletonDigest
	d["z"], d["w"] = putManifest(c, d["Z"]), putManifest(c, d["W"])
	batch := []oracleAct{{4, "x", "e", ""}, {4, "x", "z", ""}}
	self := oracleAct{4, "X", "X", ""}
	drop := oracleAct{4, "X", "", ""}
	var rows []forkHistory
	for _, tc := range []struct {
		name, seed   string
		tied, later  []oracleAct
		total, alone int
		members      string
		gaps         []Reason
	}{
		{"moved singleton", "x", batch, []oracleAct{{5, "e", "w", ""}}, 4, 0, "EWZ", nil},
		{"terminal singleton", "x", batch, []oracleAct{{5, "z", "w", ""}}, 4, 2, "EW", []Reason{{"unproven_order", d["x"]}}},
		{"retired singleton", "x", batch, []oracleAct{{5, "e", "", ""}}, 4, 2, "EZ", []Reason{{"unproven_order", d["x"]}}},
		{"self and withdrawal", "X", []oracleAct{self, drop}, nil, 4, 4, "E", nil},
		{"withdrawal only", "X", []oracleAct{drop}, nil, 2, 2, "E", nil},
		{"self only", "X", []oracleAct{self}, nil, 2, 0, "EX", nil},
		{"unverified self", "X", []oracleAct{{4, "X", "X", "actor"}}, nil, 4, 0, "EX", []Reason{{"actor_verification", "second-X"}}},
		{"unverified exit", "X", []oracleAct{self, drop, {4, "X", "Z", "actor"}}, nil, 24, 18, "EZ", []Reason{{"unproven_order", d["X"]}, {"actor_verification", "second-X"}}},
		{"competing exit", "X", []oracleAct{self, drop, {4, "X", "Z", ""}}, nil, 12, 6, "EZ", []Reason{{"unproven_order", d["X"]}}},
	} {
		groups := [][]oracleAct{{{1, "", "E", ""}, {1, "", tc.seed, ""}}, tc.tied}
		if len(tc.later) > 0 {
			groups = append(groups, tc.later)
		}
		acts := forkActs(t, groups, d)
		out := enumerateFork(groups)
		if out.total != tc.total || out.alone != tc.alone || strings.Join(slices.Sorted(maps.Keys(out.possible)), "") != tc.members {
			t.Fatalf("unexpected terminal histories for %s: %+v", tc.name, out)
		}
		for _, missing := range []bool{false, true} {
			want := Authority{Manual: !missing && out.alone == out.total, Live: exactTools(), Markers: Markers{Conflict: ReasonSet{}, Incomplete: ReasonSet{}}}
			for _, gap := range tc.gaps {
				want.Incomplete[gap] = struct{}{}
			}
			for member := range out.possible {
				if out.alone == 0 {
					want.Conflict[Reason{"competing_approval", d[member]}] = struct{}{}
					if member != "E" {
						want.Live[d[member]] = Competitor
					}
				}
				if missing {
					want.Incomplete[Reason{"unknown_declaration", d[member]}] = struct{}{}
				}
			}
			if missing {
				want.Live = nil
				want.Incomplete[missingExact()] = struct{}{}
			}
			rows = append(rows, forkHistory{fmt.Sprintf("%s/missing=%t", tc.name, missing), acts, missing, want})
		}
	}
	return rows
}

func testForkMembers(t *testing.T) {
	p := approvedExample(t)
	runForkRows(t, p, terminalHistories(t, p.Catalog))
	d := forkDigests(p.Catalog)
	x, y, z, w := d["X"], d["Y"], d["Z"], d["W"]
	batch := func(members ...string) string { return putManifest(p.Catalog, members...) }
	move := func(from, to string, n int) act { return exampleAct("replace", batchIssue, from, to, n) }
	old := batch(x)
	t.Run("two independent members", func(t *testing.T) {
		acts := []act{approval(toolsDigest, 1), approval(w, 1), approval(x, 1),
			exampleAct("replace", toolsIssue, x, y, 4), exampleAct("replace", toolsIssue, x, z, 4), exampleAct("replace", toolsIssue, y, z, 5)}
		bothActOrders(t, loadExample(t), p, acts, false, map[string]UseClass{toolsDigest: Exact, w: Competitor, z: Competitor})
	})
	t.Run("one current member", func(t *testing.T) {
		files := readExample(t)
		delete(files, "policy/log/clauses/004.json")
		acts := []act{batchApproval(old, 1), move(old, singletonDigest, 4), move(old, batch(toolsDigest, putStatement(p.Catalog, exampleStatements()["ADR-001"])), 4)}
		a := loadFiles(t, files)
		// Order cannot affect membership. Only the independent reverse
		// proof can settle it, so a damaged actor still leaves both gaps.
		bothActOrders(t, a, p, acts, false, nil, missingExact(), Reason{"unknown_declaration", toolsDigest})
		twin := acts[1]
		twin.Current.ID = "another"
		twin.Current.Author.Verified = false
		twin.Attested = twin.Current
		bothActOrders(t, a, p, append(acts, twin), false, nil, missingExact(), Reason{"unknown_declaration", toolsDigest}, Reason{"unproven_order", old}, Reason{"actor_verification", "another"})
	})
	t.Run("independent exact convergence", func(t *testing.T) {
		// The reverse proof establishes E even though neither of its
		// two routes is individually certain.
		stale := exampleStatements()["ADR-004"]
		stale.RegionSHA256 = toolsDigest
		s := putStatement(p.Catalog, stale)
		acts := []act{approval(x, 1), approval(d["D"], 1), exampleAct("replace", toolsIssue, d["D"], s, 3),
			exampleAct("replace", toolsIssue, d["D"], toolsDigest, 3), exampleAct("replace", toolsIssue, s, toolsDigest, 4)}
		bothActOrders(t, loadExample(t), p, acts, false, map[string]UseClass{toolsDigest: Exact, x: Competitor})
		files := readExample(t)
		delete(files, "policy/log/clauses/004.json")
		a := loadFiles(t, files)
		want := Authority{Markers: Markers{
			Conflict:   ReasonSet{{"competing_approval", toolsDigest}: {}, {"competing_approval", x}: {}},
			Incomplete: ReasonSet{missingExact(): {}, {"unknown_declaration", toolsDigest}: {}, {"unknown_declaration", x}: {}},
		}}
		for range 2 {
			q := *p
			q.Acts = acts
			checkForkAuthority(t, toolsProof(t, a, &q), want)
			slices.Reverse(acts)
		}
	})
	foreign := exampleStatements()["ADR-004"]
	foreign.RepoID = "43"
	unknown := alternate(Catalog{}, "f")
	// After Z moves, every branch needs a member distinct from E.
	// An unrelated sibling, foreign identity or unresolved preimage
	// cannot provide that member. A verified sibling Y can.
	for _, tc := range []struct {
		name, other string
		competes    bool
	}{
		{"same member", singletonDigest, false},
		{"also Y", batch(toolsDigest, y), true},
		{"foreign", batch(putStatement(p.Catalog, foreign)), false},
		{"other record", batch(putStatement(p.Catalog, exampleStatements()["ADR-001"])), false},
		{"unresolved", batch(unknown), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			acts := []act{approval(toolsDigest, 1), batchApproval(old, 1), move(old, tc.other, 4), move(old, batch(z), 4), move(batch(z), batch(w), 5)}
			want := Authority{Live: exactTools(), Markers: Markers{Conflict: ReasonSet{}, Incomplete: ReasonSet{}}}
			if tc.competes {
				want.Live[y], want.Live[w] = Competitor, Competitor
				for _, member := range []string{toolsDigest, y, w} {
					want.Conflict[Reason{"competing_approval", member}] = struct{}{}
				}
			} else {
				want.Incomplete[Reason{"unproven_order", old}] = struct{}{}
				if tc.name == "unresolved" {
					want.Incomplete[Reason{"missing_preimage", unknown}] = struct{}{}
				}
			}
			files := readExample(t)
			for _, missing := range []bool{false, true} {
				if missing {
					delete(files, "policy/log/clauses/004.json")
					want.Live = nil
					want.Incomplete[missingExact()] = struct{}{}
					want.Incomplete[Reason{"unknown_declaration", toolsDigest}] = struct{}{}
					want.Incomplete[Reason{"unknown_declaration", w}] = struct{}{}
					if tc.competes {
						want.Incomplete[Reason{"unknown_declaration", y}] = struct{}{}
					}
				}
				a := loadFiles(t, files)
				for range 2 {
					q := *p
					q.Acts = acts
					checkForkAuthority(t, toolsProof(t, a, &q), want)
					slices.Reverse(acts)
				}
			}
		})
	}
}

func testForkMemberCosts(t *testing.T) {
	a, p := loadExample(t), approvedExample(t)
	r := recordAt(t, a, "ADR-004")
	d := forkDigests(p.Catalog)
	move := func(from, to string, n int) act { return exampleAct("replace", toolsIssue, d[from], d[to], n) }
	sibling := putStatement(p.Catalog, exampleStatements()["ADR-002"])
	old := putManifest(p.Catalog, d["X"])
	batch := func(members ...string) act {
		return exampleAct("replace", batchIssue, old, putManifest(p.Catalog, members...), 4)
	}
	for _, tc := range []struct {
		name string
		acts []act
		want historyCounts
	}{
		{"moved singleton", []act{batchApproval(old, 1), batch(toolsDigest), batch(d["Z"]), exampleAct("replace", batchIssue, singletonDigest, putManifest(p.Catalog, d["W"]), 5)}, historyCounts{533, 181, 1, 8, 0, 0, 6, 0, 1, 3, 5}},
		{"self and withdrawal", []act{approval(d["X"], 1), move("X", "X", 4), exampleAct("withdraw", toolsIssue, d["X"], "", 4)}, historyCounts{100, 41, 1, 2, 0, 0, 0, 0, 0, 0, 1}},
		{"stale terminal", []act{approval(d["X"], 1), move("X", "D", 4), move("X", "Y", 4)}, historyCounts{289, 100, 1, 6, 0, 0, 4, 0, 0, 2, 2}},
		{"repeated member", []act{batchApproval(old, 1), batch(d["Y"]), batch(d["Y"], sibling)}, historyCounts{321, 112, 1, 6, 0, 0, 4, 0, 0, 2, 1}},
		{"two forks", []act{approval(d["X"], 1), approval(d["W"], 1), move("X", "Y", 4), move("X", "Z", 4), move("W", "Z", 5), move("W", "Y", 5)}, historyCounts{681, 239, 1, 14, 2, 2, 8, 0, 2, 4, 6}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for range 2 {
				got, ok := testComponent(t, p, r, tc.acts, productionLimits())
				if !ok || got != tc.want {
					t.Errorf("member costs %+v complete=%t", got, ok)
				}
				slices.Reverse(tc.acts)
			}
		})
	}
}

func TestAuthorityCheckIsolation(t *testing.T) {
	const id = "ADR-001"
	archive := loadExample(t)
	repo, at := exampleRepository(), instant(60)
	for _, tc := range []struct {
		name, gap string
		change    func(*exampleProvider, *Archive)
	}{
		{"valid", "", func(*exampleProvider, *Archive) {}},
		{"unauthenticated", "unauthenticated_snapshot", func(p *exampleProvider, _ *Archive) { p.Authenticated = false }},
		{"dependent", "dependent_snapshot", func(p *exampleProvider, _ *Archive) { p.Independent = false }},
		{"repository", "wrong_repository", func(p *exampleProvider, _ *Archive) { p.Repo.RepoID = "43" }},
		{"instant", "wrong_snapshot", func(p *exampleProvider, _ *Archive) { p.At = instant(59) }},
		{"archive ID", "wrong_repository", func(_ *exampleProvider, a *Archive) { a.repo.ID = "43" }},
		{"archive host", "wrong_repository", func(_ *exampleProvider, a *Archive) { a.repo.Host = "other.example" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, a := approvedExample(t), archive
			tc.change(p, &a)
			want := VerifyAuthority(t.Context(), repo, at, p, a)
			for _, checks := range [][]checkObservation{nil, {importPass()}} {
				p.Checks = checks
				got, snapshot, gaps := verifySnapshot(t.Context(), repo, at, p, a, productionLimits())
				observations := snapshot.Checks
				if !reflect.DeepEqual(got, want) || !reflect.DeepEqual(VerifyAuthority(t.Context(), repo, at, p, a), want) {
					t.Fatal("observations changed approval evidence")
				}
				if tc.gap == "" {
					checkProof(t, got[id], true, map[string]UseClass{importPass().MemberDigest: Exact})
					if !slices.Equal(observations, checks) || len(gaps) != 0 {
						t.Fatalf("lost observations %v, gaps %v", observations, gaps)
					}
				} else {
					checkProof(t, got[id], false, nil, Reason{tc.gap, id}, Reason{"missing_exact", id})
					if !reflect.DeepEqual(snapshot, evidenceSnapshot{}) || !slices.Equal(gaps, []string{tc.gap}) {
						t.Fatalf("%s must return a zero snapshot and one gap, got repo=%v acts=%d checks=%d gaps=%v", tc.gap, snapshot.Repo, len(snapshot.Acts), len(observations), gaps)
					}
				}
			}
		})
	}
}

func TestAuthoritySnapshotParity(t *testing.T) {
	for _, tc := range rejectedSnapshots() {
		t.Run("empty_archive/"+tc.name, func(t *testing.T) {
			q, p := rulingQuery(), rulingExample(t)
			provider := tc.apply(&q, p)
			a := Archive{repo: q.Index.Repo}
			got, s, gaps := verifySnapshot(t.Context(), q.Repository, q.Snapshot, provider, a, productionLimits())
			if len(got) != 0 || !slices.Equal(gaps, []string{tc.code}) || !reflect.DeepEqual(s, evidenceSnapshot{}) {
				t.Fatalf("want zero snapshot and %s, got gaps=%v checks=%d bodies=%d records=%d", tc.code, gaps, len(s.Checks), len(s.Rulings.Bodies), len(got))
			}
		})
	}
	for _, name := range []string{"exact", "three_routes", "four_routes", "competing_approval", "cancelled", "comment_mismatch"} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			if name == "cancelled" {
				var cancel context.CancelFunc
				ctx, cancel = context.WithCancel(ctx)
				cancel()
			}
			limits := productionLimits()
			switch name {
			case "three_routes":
				limits.routes = 3
			case "four_routes":
				limits.routes = 4
			}
			a := loadExample(t)
			provider := func(withRuling bool) *exampleProvider {
				p := rulingExample(t)
				if !withRuling {
					p.Rulings = rulingInventory{}
				}
				direct := approval(toolsDigest, 1)
				p.Acts = []act{direct}
				switch name {
				case "three_routes", "four_routes":
					chain, _ := historyChain(p.Catalog, 2, false, toolsDigest)
					p.Acts = append(chain, direct)
				case "competing_approval":
					p.Acts = append(p.Acts, approval(alternate(p.Catalog, "a"), 2))
				case "comment_mismatch":
					other := direct
					other.Current.Body += " changed"
					other.Attested = other.Current
					p.Acts = append(p.Acts, other)
				}
				return p
			}
			repo, at := exampleRepository(), instant(60)
			public := VerifyAuthority(ctx, repo, at, provider(false), a)
			limited := verifyWithLimits(ctx, repo, at, provider(false), a, limits)
			checkSnapshotApproval(t, name, public["ADR-004"], false)
			checkSnapshotApproval(t, name, limited["ADR-004"], true)
			for _, withRuling := range []bool{false, true} {
				p := provider(withRuling)
				got, s, gaps := verifySnapshot(ctx, repo, at, p, a, limits)
				want := p.evidenceSnapshot
				want.conflicting = map[string]bool{}
				if name == "comment_mismatch" {
					want.conflicting[approval(toolsDigest, 1).Current.ID] = true
				}
				if p.requests != 1 || len(gaps) != 0 || !reflect.DeepEqual(s, want) {
					t.Fatalf("lost pinned snapshot: reads=%d gaps=%v checks=%v bodies=%d", p.requests, gaps, s.Checks, len(s.Rulings.Bodies))
				}
				checkSnapshotApproval(t, name, got["ADR-004"], true)
				if !reflect.DeepEqual(got, limited) || !reflect.DeepEqual(verifyWithLimits(ctx, repo, at, provider(withRuling), a, limits), limited) ||
					!reflect.DeepEqual(VerifyAuthority(ctx, repo, at, provider(withRuling), a), public) {
					t.Fatal("ruling inventory or private snapshot changed approval evaluation")
				}
			}
		})
	}
}

func checkSnapshotApproval(t *testing.T, name string, got Authority, limited bool) {
	t.Helper()
	limit := Reason{"history_limit", "ADR-004"}
	switch {
	case name == "three_routes" && limited:
		checkProof(t, got, false, nil, limit, missingExact(), Reason{"act_time", "link-01"}, Reason{"act_time", "link-02"},
			Reason{"act_time", "link-03"}, Reason{"act_time", "link-04"})
	case name == "cancelled":
		checkProof(t, got, false, nil, limit, missingExact())
	case name == "competing_approval":
		checkProof(t, got, false, map[string]UseClass{toolsDigest: Exact, alternate(Catalog{}, "a"): Competitor})
	case name == "comment_mismatch":
		checkProof(t, got, false, nil, Reason{"comment_mismatch", approval(toolsDigest, 1).Current.ID}, missingExact())
	default:
		checkProof(t, got, true, exactTools())
	}
}
