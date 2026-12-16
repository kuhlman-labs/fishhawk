package adrclause

import (
	"slices"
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
		bothOrders(t, archive, p, []act{duplicate, current}, false, nil, missingExact())
	})
	t.Run("unverified duplicate cannot renew", func(t *testing.T) {
		repeat := approval(staleID, 3)
		repeat.Seat.Verified = false
		bothOrders(t, archive, p, []act{first, withdraw, repeat, replace(staleID, toolsDigest, 4)}, false, nil, seatGap, missingExact())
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
