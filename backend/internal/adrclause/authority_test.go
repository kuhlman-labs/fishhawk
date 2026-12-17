package adrclause

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"
)

func approval(d string, minute int) act      { return exampleAct("approve", toolsIssue, d, "", minute) }
func batchApproval(d string, minute int) act { return exampleAct("approve", batchIssue, d, "", minute) }

func bothOrders(t *testing.T, a Archive, p *exampleProvider, events []act, manual bool, live map[string]UseClass, gaps ...Reason) {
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
		t.Run(name, func(t *testing.T) { bothOrders(t, archive, p, events, false, dispute) })
	}
	t.Run("no matching declaration", func(t *testing.T) {
		bothOrders(t, archive, p, []act{approval(x, 1), approval(y, 2)}, false, map[string]UseClass{x: Competitor, y: Competitor}, missingExact())
	})
	t.Run("identical repeats", func(t *testing.T) {
		bothOrders(t, archive, p, []act{approval(toolsDigest, 1), approval(toolsDigest, 2), batchApproval(singletonDigest, 1)}, true, exactTools())
	})
	t.Run("both markers", func(t *testing.T) {
		partial := *p
		partial.Issues = map[string]issueEvidence{toolsIssue: {p.Repo, true}, batchIssue: {p.Repo, false}}
		bothOrders(t, archive, &partial, []act{approval(toolsDigest, 1), approval(x, 2)}, false, dispute, Reason{"incomplete_location", batchIssue})
	})
}

func TestDisplacement(t *testing.T) {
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
		t.Run(tc.name, func(t *testing.T) { bothOrders(t, archive, p, tc.events, tc.manual, tc.live, tc.gaps...) })
	}
	t.Run("withdrawal has no destination", func(t *testing.T) {
		k := vote{toolsIssue, toolsDigest}
		for _, n := range []int{1, 2} {
			h, _ := groupEvents([]event{
				{action: "approve", additive: true, ordered: true, old: k, at: instant(1)},
				{action: "withdraw", ordered: true, old: k, next: vote{toolsIssue, ""}, at: instant(n)},
			}).fold()
			if len(h.votes) != 2-n || h.votes[k].live != (n == 1) {
				t.Errorf("withdrawal at %d created a successor or lost its tie: %v", n, h.votes)
			}
		}
	})
	t.Run("same issue across statement and batch", func(t *testing.T) {
		shared := *p
		shared.Designation.Issue = toolsIssue
		bothOrders(t, archive, &shared, []act{old, replace(x, singletonDigest, 3)}, true, exactTools())
	})
	t.Run("same issue different envelopes", func(t *testing.T) {
		shared := *p
		shared.Designation.Issue = toolsIssue
		bothOrders(t, archive, &shared, []act{approval(singletonDigest, 1), withdraw(toolsDigest, 3)}, true, exactTools())
	})
	t.Run("unverified change cannot resolve conflict", func(t *testing.T) {
		change := replace(x, toolsDigest, 3)
		change.Seat.Unmarked = false
		bothOrders(t, archive, p, []act{old, current, change}, false, disputed, Reason{"seat_mark", change.Current.ID})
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
	t.Run("history", func(t *testing.T) {
		archive, p := loadExample(t), approvedExample(t)
		for _, row := range toolsHistories(p.Catalog) {
			t.Run(row.name, func(t *testing.T) {
				bothOrders(t, archive, p, row.events, row.manual, row.live, row.gaps...)
			})
		}
	})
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
		bothOrders(t, archive, p, []act{approval(staleID, 1), exampleAct("replace", toolsIssue, staleID, toolsDigest, 2)}, true, exactTools())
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
		bothOrders(t, archive, p, []act{first, current}, true, exactTools())
	})
	t.Run("moved withdrawal", func(t *testing.T) {
		w := exampleAct("withdraw", toolsIssue, staleID, "", 2)
		w.Current.Issue = batchIssue
		bothOrders(t, archive, p, []act{first, w, current}, false, nil, Reason{"comment_mismatch", w.Current.ID}, missingExact())
		bothOrders(t, archive, p, []act{first, w, approval(toolsDigest, 3)}, true, exactTools())
	})
	t.Run("tied changes", func(t *testing.T) {
		w := exampleAct("withdraw", toolsIssue, staleID, "", 3)
		order := Reason{"unproven_order", staleID}
		bothOrders(t, archive, p, []act{first, w, current}, false, nil, order, missingExact())
		w.Seat.Verified = false
		bothOrders(t, archive, p, []act{first, w, current}, false, nil, order, Reason{"seat_interval", w.Current.ID}, missingExact())
	})
	t.Run("renew approval", func(t *testing.T) {
		bad := approval(toolsDigest, 1)
		bad.Seat.Verified = false
		bothOrders(t, archive, p, []act{bad, approval(toolsDigest, 2)}, true, exactTools())
		other := approval(x, 1)
		other.Seat.Verified = false
		gap := Reason{"seat_interval", other.Current.ID}
		bothOrders(t, archive, p, []act{other, approval(toolsDigest, 2)}, false, exactTools(), gap)
		bothOrders(t, archive, p, []act{other, approval(x, 2)}, false, map[string]UseClass{x: Competitor}, missingExact())
	})
	t.Run("renew withdrawal", func(t *testing.T) {
		w := exampleAct("withdraw", toolsIssue, toolsDigest, "", 2)
		w.Seat.Verified = false
		events := []act{approval(toolsDigest, 1), w}
		bothOrders(t, archive, p, events, false, exactTools(), Reason{"seat_interval", w.Current.ID})
		bothOrders(t, archive, p, append(events, approval(toolsDigest, 3)), true, exactTools())
	})
	t.Run("same time additive repeat", func(t *testing.T) {
		repeat := approval(toolsDigest, 1)
		repeat.Current.ID = "independent-repeat"
		repeat.Attested = repeat.Current
		repeat.Seat.Verified = false
		bothOrders(t, archive, p, []act{approval(toolsDigest, 1), repeat}, true, exactTools())
	})
	t.Run("renewal with fresh doubt", func(t *testing.T) {
		earlier := approval(toolsDigest, 1)
		earlier.Seat.Verified = false
		sameTime := exampleAct("withdraw", toolsIssue, toolsDigest, "", 2)
		sameTime.Seat.Unmarked = false
		bothOrders(t, archive, p, []act{earlier, approval(toolsDigest, 2), sameTime}, false, exactTools(), Reason{"seat_mark", sameTime.Current.ID})
	})
	t.Run("renew successor", func(t *testing.T) {
		bad := current
		bad.Seat.Verified = false
		bothOrders(t, archive, p, []act{first, bad, approval(toolsDigest, 4)}, true, exactTools())
		bad = replace(x, toolsDigest, 2)
		bad.Seat.Verified = false
		bothOrders(t, archive, p, []act{approval(x, 1), bad, approval(toolsDigest, 3)}, false,
			map[string]UseClass{x: Competitor, toolsDigest: Exact}, Reason{"seat_interval", bad.Current.ID})
	})
	t.Run("unordered current", func(t *testing.T) {
		repeat := approval(toolsDigest, 2)
		repeat.TimeProven = false
		bothOrders(t, archive, p, []act{approval(toolsDigest, 1), repeat}, true, exactTools())
		bothOrders(t, archive, p, []act{repeat}, false, nil, Reason{"act_time", repeat.Current.ID}, missingExact())
	})
	t.Run("proven withdrawal", func(t *testing.T) {
		w := exampleAct("withdraw", toolsIssue, staleID, "", 2)
		bothOrders(t, archive, p, []act{first, w, current}, false, nil, missingExact())
	})
	t.Run("missing withdrawal time", func(t *testing.T) {
		w := exampleAct("withdraw", toolsIssue, staleID, "", 2)
		w.Current.At, w.Attested.At = time.Time{}, time.Time{}
		bothOrders(t, archive, p, []act{first, w, current}, false, nil, Reason{"act_time", w.Current.ID}, missingExact())
	})
	t.Run("unproven withdrawal time", func(t *testing.T) {
		for name, minute := range map[string]int{"earlier": 0, "between": 2, "later": 4} {
			t.Run(name, func(t *testing.T) {
				w := exampleAct("withdraw", toolsIssue, staleID, "", minute)
				w.TimeProven = false
				bothOrders(t, archive, p, []act{first, w, current}, false, nil, Reason{"act_time", w.Current.ID}, missingExact())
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
			bothOrders(t, archive, p, []act{first, w, current, other}, false, nil,
				gap, Reason{"act_time", other.Current.ID}, missingExact())
		})
		t.Run("stale chain", func(t *testing.T) {
			bothOrders(t, archive, p, chain, false, nil, gap, missingExact())
		})
		t.Run("independent middle", func(t *testing.T) {
			bothOrders(t, archive, p, append(chain, approval(d, 1)), true, exactTools())
		})
		t.Run("independent exact", func(t *testing.T) {
			bothOrders(t, archive, p, []act{first, w, approval(toolsDigest, 3)}, true, exactTools())
		})
		t.Run("dated renewal", func(t *testing.T) {
			bothOrders(t, archive, p, []act{first, w, approval(staleID, 3), replace(staleID, toolsDigest, 4)}, false, nil, gap, missingExact())
		})
		t.Run("readded", func(t *testing.T) {
			r := replace(staleID, d, 3)
			r.TimeProven = false
			events := []act{first, approval(d, 1), approval(toolsDigest, 1),
				exampleAct("withdraw", toolsIssue, d, "", 2), r, replace(d, x, 4)}
			bothOrders(t, archive, p, events, false, exactTools(), Reason{"act_time", r.Current.ID})
		})
		t.Run("replacement", func(t *testing.T) {
			r := replace(staleID, d, 4)
			r.TimeProven = false
			reason := Reason{"act_time", r.Current.ID}
			bothOrders(t, archive, p, []act{first, r, current}, false, nil, reason, missingExact())
			next := replace(d, toolsDigest, 3)
			bothOrders(t, archive, p, []act{first, r, next}, false, nil, reason, missingExact())
			bothOrders(t, archive, p, []act{first, r, approval(d, 2), next}, true, exactTools())
		})
	})
	duplicate := approval(staleID, 2)
	duplicate.Seat.Verified = false
	t.Run("unverified duplicate", func(t *testing.T) {
		bothOrders(t, archive, p, []act{first, duplicate, current}, true, exactTools())
	})
	t.Run("unverified only", func(t *testing.T) {
		bothOrders(t, archive, p, []act{duplicate, current}, false, nil, Reason{"seat_interval", duplicate.Current.ID}, missingExact())
	})
	t.Run("unverified duplicate cannot renew", func(t *testing.T) {
		repeat := approval(staleID, 3)
		repeat.Seat.Verified = false
		bothOrders(t, archive, p, []act{first, withdraw, repeat, replace(staleID, toolsDigest, 4)}, false, nil, seatGap, Reason{"seat_interval", repeat.Current.ID}, missingExact())
	})
	t.Run("unverified current repeat", func(t *testing.T) {
		repeat := approval(toolsDigest, 2)
		repeat.Seat.Verified = false
		bothOrders(t, archive, p, []act{approval(toolsDigest, 1), repeat}, true, exactTools())
	})
	t.Run("unordered additive repeat", func(t *testing.T) {
		repeat := approval(staleID, 2)
		repeat.TimeProven = false
		bothOrders(t, archive, p, []act{first, repeat, current}, true, exactTools())
	})
	t.Run("implicit duplicate", func(t *testing.T) {
		repeat := approval(staleID, 2)
		repeat.Explicit = false
		bothOrders(t, archive, p, []act{first, repeat, current}, false, nil, Reason{"not_explicit", repeat.Current.ID}, missingExact())
	})
	t.Run("changed duplicate", func(t *testing.T) {
		repeat := approval(staleID, 2)
		repeat.Current.Body += " changed"
		bothOrders(t, archive, p, []act{first, repeat, current}, false, nil, Reason{"comment_mismatch", repeat.Current.ID}, missingExact())
	})
	t.Run("missing duplicate body", func(t *testing.T) {
		repeat := approval(staleID, 2)
		repeat.Current.Body, repeat.Attested.Body = "", ""
		bothOrders(t, archive, p, []act{first, repeat, current}, false, nil, Reason{"missing_comment", repeat.Current.ID}, missingExact())
	})
	t.Run("unverified duplicate edit", func(t *testing.T) {
		repeat := approval(staleID, 2)
		repeat.Current.Edited, repeat.Attested.Edited = true, true
		bothOrders(t, archive, p, []act{first, repeat, current}, false, nil, Reason{"edit_authorship", repeat.Current.ID}, missingExact())
	})
	t.Run("ambiguous duplicate", func(t *testing.T) {
		ambiguous := approval(staleID, 2)
		ambiguous.Replacement = staleID
		bothOrders(t, archive, p, []act{first, ambiguous, current}, false, nil, Reason{"invalid_replacement", ambiguous.Current.ID}, missingExact())
	})
	t.Run("unverified stale withdrawal", func(t *testing.T) {
		bothOrders(t, archive, p, []act{first, withdraw, current}, false, nil, seatGap, missingExact())
	})
	t.Run("tied stale withdrawal", func(t *testing.T) {
		tied := exampleAct("withdraw", toolsIssue, staleID, "", 1)
		bothOrders(t, archive, p, []act{first, tied, current}, false, nil, Reason{"unproven_order", staleID}, missingExact())
	})
	t.Run("stale replacement chain", func(t *testing.T) {
		middle := stale
		middle.RegionSHA256 = x
		d := putStatement(c, middle)
		chain := []act{first, replace(staleID, d, 3), replace(d, toolsDigest, 4)}
		bothOrders(t, archive, p, chain, true, exactTools())
		bothOrders(t, archive, p, append(chain, withdraw), false, nil, seatGap, missingExact())
		bothOrders(t, archive, p, append(chain, withdraw, approval(d, 1)), true, exactTools())
	})
	t.Run("independent exact approval", func(t *testing.T) {
		bothOrders(t, archive, p, []act{first, withdraw, approval(toolsDigest, 3)}, true, exactTools())
	})
	t.Run("renewed stale approval", func(t *testing.T) {
		bothOrders(t, archive, p, []act{first, withdraw, approval(staleID, 3), replace(staleID, toolsDigest, 4)}, true, exactTools())
	})
	t.Run("later stale uncertainty", func(t *testing.T) {
		bothOrders(t, archive, p, []act{approval(staleID, 0), replace(staleID, toolsDigest, 1), withdraw}, true, exactTools())
	})
	t.Run("missing new against stale old", func(t *testing.T) {
		event := change(putManifest(c, staleID), "")
		bothOrders(t, archive, p, []act{approval(toolsDigest, 1), event}, false, exactTools(), Reason{"invalid_replacement", event.Current.ID})
	})
	t.Run("unrelated tie", func(t *testing.T) {
		batch := putManifest(c, other)
		bothOrders(t, archive, p, []act{approval(toolsDigest, 1), batchApproval(batch, 2), exampleAct("withdraw", batchIssue, batch, "", 2)}, true, exactTools())
	})
	t.Run("unverified foreign statement cannot be predecessor", func(t *testing.T) {
		bothOrders(t, archive, p, []act{approval(mismatch, 1), exampleAct("replace", toolsIssue, mismatch, toolsDigest, 2)}, false, nil, missingExact())
	})
	t.Run("foreign manifest predecessor", func(t *testing.T) {
		foreign := putManifest(c, mismatch)
		bothOrders(t, archive, p, []act{batchApproval(foreign, 1), change(foreign, singletonDigest)}, false, nil, missingExact())
	})
	t.Run("unresolved live old cannot grant replacement", func(t *testing.T) {
		batch := putManifest(c, x, unknown)
		bothOrders(t, archive, p, []act{batchApproval(batch, 1), change(batch, newBatch)}, false, map[string]UseClass{x: Competitor}, Reason{"missing_preimage", unknown}, missingExact())
	})
	t.Run("combined", func(t *testing.T) {
		bothOrders(t, archive, p, []act{batchApproval(old, 1), change(old, newBatch)}, true, exactTools())
	})
	for name, d := range map[string]string{"stale": staleID, "mismatched": mismatch, "unrelated": other} {
		t.Run(name+" only", func(t *testing.T) {
			batch := putManifest(c, d)
			event := batchApproval(batch, 1)
			event.Seat.Verified = false
			bothOrders(t, archive, p, []act{approval(toolsDigest, 1), event}, true, exactTools())
			bothOrders(t, archive, p, []act{batchApproval(batch, 1)}, false, nil, missingExact())
		})
		for _, side := range []string{"old", "new"} {
			t.Run(name+" unverified relevant "+side, func(t *testing.T) {
				left, right := newBatch, putManifest(c, d)
				if side == "new" {
					left, right = right, left
				}
				event := change(left, right)
				event.TimeProven = false
				bothOrders(t, archive, p, []act{approval(toolsDigest, 1), event}, false, exactTools(), Reason{"act_time", event.Current.ID})
			})
		}
	}
	t.Run("unknown within otherwise verified batch", func(t *testing.T) {
		batch := putManifest(c, toolsDigest, unknown, staleID, mismatch, other)
		bothOrders(t, archive, p, []act{batchApproval(batch, 1)}, false, exactTools(), Reason{"missing_preimage", unknown})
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
				bothOrders(t, archive, p, events, false, map[string]UseClass{x: Competitor, toolsDigest: Exact}, Reason{"missing_preimage", unknown})
			})
		}
	}
	t.Run("wrong old issue with unknown successor", func(t *testing.T) {
		wrongIssue := exampleAct("replace", toolsIssue, singletonDigest, unknown, 2)
		bothOrders(t, archive, p, []act{approval(toolsDigest, 1), wrongIssue}, true, exactTools())
	})
	t.Run("unplaced unknown member", func(t *testing.T) {
		missing := putManifest(c, unknown)
		for _, ambiguous := range []act{
			exampleAct("", toolsIssue, missing, staleID, 2),
			exampleAct("", toolsIssue, staleID, missing, 2),
		} {
			bothOrders(t, archive, p, []act{approval(toolsDigest, 1), ambiguous}, true, exactTools())
		}
	})
	t.Run("unresolved removal cannot establish a successor", func(t *testing.T) {
		unresolved := putManifest(c, staleID, unknown)
		later := exampleAct("replace", batchIssue, unresolved, singletonDigest, 3)
		bothOrders(t, archive, p, []act{batchApproval(unresolved, 1), later}, false, nil, Reason{"missing_preimage", unknown}, missingExact())
	})
	t.Run("unknown replacement with bad seat", func(t *testing.T) {
		event := change(old, unknown)
		event.Seat.Unmarked = false
		bothOrders(t, archive, p, []act{batchApproval(old, 1), event}, false, map[string]UseClass{x: Competitor},
			Reason{"missing_preimage", unknown}, Reason{"seat_mark", event.Current.ID}, missingExact())
	})
	t.Run("unknown cannot hide behind bad seat", func(t *testing.T) {
		event := batchApproval(putManifest(c, unknown, other), 1)
		event.Seat.Unmarked = false
		bothOrders(t, archive, p, []act{approval(toolsDigest, 1), event}, false, exactTools(), Reason{"missing_preimage", unknown}, Reason{"seat_mark", event.Current.ID})
	})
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
	positive("one use only", direct, first, once, withdraw(s, 2), replace(d, s, 3), replace(d, x, 4))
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
	return rows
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
	})
	t.Run("bounded", testBoundedHistory)
	t.Run("guarantees", testGuaranteedHistory)
	t.Run("convergence", func(t *testing.T) {
		check(t, []oracleAct{{1, "", "S", ""}, {2, "S", "D", ""}, {2, "S", "E", ""}, {3, "D", "E", ""}}, true)
		check(t, []oracleAct{{1, "", "s", ""}, {2, "s", "d", ""}, {2, "s", "e", ""}, {3, "d", "e", ""}}, true)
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
				bothOrders(t, archive, p, acts, want, exactTools(), gaps...)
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
		h, visits := groupEvents(events).fold()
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
		h, visits := groupEvents(events).fold()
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
				h, _ := groupEvents(events).fold()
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
			h, visits := groupEvents(events).fold()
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
			h, visits := groupEvents(events).fold()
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
		if grant, visits := groupEvents(events).guaranteesExact(uses); grant || visits != 2 {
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
				if got, _ := groupEvents(tc.events).guaranteesExact(uses); got != tc.want {
					t.Errorf("guaranteed=%t want %t", got, tc.want)
				}
				slices.Reverse(tc.events)
			}
		})
	}
}
