package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
)

// TestHelperProcessAcceptanceDemotionFailure keeps the real invocation, private
// origin and signing client. Corrupt only the input to the selected rewrite
// step, after the runner has validated the keyed verdict and observed loss.
func TestHelperProcessAcceptanceDemotionFailure(t *testing.T) {
	args := flag.Args()
	if len(args) < 2 || args[0] != "local-runner-demotion" {
		return
	}
	fault := args[1]
	demote := demoteOnTargetLoss
	t.Cleanup(func() { demoteOnTargetLoss = demote })
	calls := 0
	demoteOnTargetLoss = func(body []byte, ids []string, loss *acceptanceTargetLoss) ([]byte, int, error) {
		calls++
		const normalized = `{"verdict":"passed","criteria":[{"id":"run-readable","result":"passed","observed":"widget run 101","expected":"widget run","steps_taken":"GET /runs/101"}]}`
		if string(body) != normalized || !slices.Equal(ids, []string{"run-readable"}) || loss == nil || loss.outcome != probeUnverifiable {
			t.Fatalf("expected normalized pass and confirmed identity loss, got %s ids=%v loss=%+v", body, ids, loss)
		}
		var out []byte
		var count int
		var err error
		var want string
		switch fault {
		case "decode":
			want = "decode verdict for target loss:"
			out, count, err = demote(body[:len(body)-1], ids, loss)
		case "rewrite":
			want = "rewrite verdict for target loss:"
			rewritten, n, inner := demote(body, ids, loss)
			var fields map[string]any
			if inner != nil || n != 1 || json.Unmarshal(rewritten, &fields) != nil {
				t.Fatalf("expected one demotion before encoding fault, got %d, %v", n, inner)
			}
			fields["criteria"] = json.RawMessage("[")
			out, count, err = encodeDemotedVerdict(fields, n, ids)
		case "revalidation":
			want = "revalidate verdict after target loss:"
			out, count, err = demote(body, []string{"disjoint"}, loss)
		default:
			t.Fatalf("unknown demotion fault %q", fault)
		}
		if err == nil || !strings.HasPrefix(err.Error(), want) || out != nil || count != 0 {
			t.Errorf("%s fault: want %q with nil body and zero count, got %s count=%d err=%v", fault, want, out, count, err)
		}
		return out, count, err
	}
	code := runAcceptanceWithPrivateOrigin(t, args[2:])
	fmt.Fprintf(os.Stderr, "local-runner-demotion %s: calls=%d run returned %d\n", fault, calls, code)
}
