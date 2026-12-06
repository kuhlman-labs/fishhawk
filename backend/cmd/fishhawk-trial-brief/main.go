// Command fishhawk-trial-brief renders one experimental implement prompt offline.
package main

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/kuhlman-labs/fishhawk/backend/internal/plan"
	"github.com/kuhlman-labs/fishhawk/backend/internal/prompt"
)

func render(args []string, in io.Reader, out io.Writer) error {
	if len(args) != 1 {
		return errors.New("usage: fishhawk-trial-brief current|short < trigger.json")
	}
	var trigger prompt.Trigger
	dec := json.NewDecoder(in)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&trigger); err != nil {
		return err
	}
	if err := dec.Decode(new(any)); !errors.Is(err, io.EOF) {
		return errors.New("expected a single trigger")
	}
	brief, err := prompt.BuildImplementTrial(trigger, args[0])
	if err != nil {
		return err
	}
	return json.NewEncoder(out).Encode(struct {
		Arm        string                     `json:"arm"`
		SHA        string                     `json:"sha256"`
		Prompt     string                     `json:"prompt"`
		Acceptance []plan.AcceptanceCriterion `json:"acceptance_criteria"`
	}{args[0], fmt.Sprintf("%x", sha256.Sum256([]byte(brief))), brief, trigger.ApprovedPlan.Verification.AcceptanceCriteria})
}

func main() {
	if err := render(os.Args[1:], os.Stdin, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
