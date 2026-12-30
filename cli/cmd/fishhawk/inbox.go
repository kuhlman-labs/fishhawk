package main

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"
	"golang.org/x/term"

	"github.com/kuhlman-labs/fishhawk/cli/internal/httpclient"
)

var (
	inboxStdin       io.Reader = os.Stdin
	inboxTTY                   = isInboxTerminal
	inboxRepoPattern           = regexp.MustCompile(`^[A-Za-z0-9._-]+(/[A-Za-z0-9._-]+)+$`)
	inboxIDPattern             = regexp.MustCompile(`^[DdAa][1-9][0-9]{0,17}$`)
)

func isInboxTerminal(stream any) bool {
	f, ok := stream.(*os.File)
	return ok && term.IsTerminal(int(f.Fd()))
}

func validInboxRepo(s string) bool {
	return len(s) >= 3 && len(s) <= 255 && inboxRepoPattern.MatchString(s)
}

func runInbox(args []string, stdout, stderr io.Writer) int {
	sub, rest := splitCommand(args)
	switch sub {
	case "answer", "dismiss":
		return runInboxReply(sub, rest, stdout, stderr)
	default:
		return runInboxList(args, stdout, stderr)
	}
}

func inboxUsage(stderr io.Writer, message string) int {
	_, _ = fmt.Fprintln(stderr, "fishhawk inbox:", message)
	return exitUsage
}

// A failed credential refresh never sends a request. Keep that refusal
// separate from a transport failure after submitting a reply.
func inboxClient(cf commonFlags, stderr io.Writer) *httpclient.Client {
	c := newClient(cf)
	if _, refused := c.HTTP.Transport.(credentialRefusal); refused {
		_, _ = fmt.Fprintln(stderr, "fishhawk inbox: credential unavailable, re-run fishhawk token login")
		return nil
	}
	return c
}

func runInboxList(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("fishhawk inbox", flag.ContinueOnError)
	fs.SetOutput(stderr)
	cf := bindCommonFlags(fs)
	repo := fs.String("repo", "", "limit to this repository (default all visible repositories)")
	state := fs.String("state", "open", "open, closed, all, answered, done, declined, withdrawn, dismissed or retired. Entries can change between pages. Repeat entries are shown once.")
	pos, err := parseInboxFlags(fs, args)
	if err == flag.ErrHelp {
		return exitOK
	}
	if err != nil {
		return exitUsage
	}
	if len(pos) != 0 {
		return inboxUsage(stderr, "expected no arguments for list, or use answer or dismiss")
	}
	if inboxFlagSet(fs, "repo") && !validInboxRepo(*repo) {
		return inboxUsage(stderr, "use --repo with an exact repository path (owner/name)")
	}

	c := inboxClient(cf, stderr)
	if c == nil {
		return exitFailure
	}
	filter := httpclient.ListCaptainRequestsFilter{Repository: *repo, State: *state}
	seen := make(map[string]bool)
	list := inboxList{requests: make(map[string]bool), escalations: make(map[int64]bool)}
	defer list.report(stderr)
	tty := inboxTTY(stdout)
	for {
		page, err := c.ListCaptainRequests(context.Background(), filter)
		if err != nil {
			inboxError(stderr, err, *repo)
			return exitFailure
		}
		if filter.Cursor == "" {
			_, _ = fmt.Fprintf(stderr, "%s\nclosed_escalation_count=%d\n", page.EscalationCompletenessNotice, page.ClosedEscalationCount)
		}
		list.truncated = list.truncated || page.EscalationsTruncated
		for _, raw := range page.Items {
			if err := list.writeRow(stdout, tty, raw); err != nil {
				_, _ = fmt.Fprintln(stderr, "fishhawk inbox: cannot write list")
				return exitFailure
			}
		}
		if page.NextCursor == "" {
			break
		}
		if seen[page.NextCursor] {
			_, _ = fmt.Fprintln(stderr, "fishhawk inbox: repeated pagination cursor")
			return exitFailure
		}
		seen[page.NextCursor] = true
		filter.Cursor = page.NextCursor
	}
	if list.damaged > 0 {
		return exitFailure
	}
	return exitOK
}

type inboxList struct {
	requests         map[string]bool
	escalations      map[int64]bool
	skipped, damaged int
	truncated        bool
}

func (l *inboxList) report(stderr io.Writer) {
	if l.truncated {
		_, _ = fmt.Fprintln(stderr, "fishhawk inbox: escalation references truncated")
	}
	if l.skipped > 0 {
		_, _ = fmt.Fprintf(stderr, "fishhawk inbox: skipped %d unsupported rows\n", l.skipped)
	}
	if l.damaged > 0 {
		_, _ = fmt.Fprintf(stderr, "fishhawk inbox: omitted %d damaged requests\n", l.damaged)
	}
}

func (l *inboxList) writeRow(out io.Writer, tty bool, raw json.RawMessage) error {
	var row map[string]json.RawMessage
	if json.Unmarshal(raw, &row) != nil {
		l.skipped++
		return nil
	}
	discriminators := 0
	for _, key := range []string{"kind", "request", "sent_sequence"} {
		if _, present := row[key]; present {
			discriminators++
		}
	}
	if discriminators != 1 {
		l.skipped++
		return nil
	}
	if request, ok := row["request"]; ok {
		// Identify the kind independently of rendered.text: a type error
		// there damages this request, not the whole page.
		var view httpclient.CaptainRequestView
		err := json.Unmarshal(request, &view)
		if view.Kind != "decision" && view.Kind != "action" {
			l.skipped++
			return nil
		}
		form, valid := readInboxForm(view.Rendered.Text)
		if err != nil || !valid || !validInboxIdentity(view) || form.reference != view.Reference {
			l.damaged++
			return nil
		}
		key := view.Reference
		if key == "" {
			key = view.Kind + ":" + view.ID // account-scoped, disjoint from qualified refs
		}
		if l.requests[key] {
			return nil
		}
		l.requests[key] = true
		return form.write(out, tty)
	}
	if _, ok := row["sent_sequence"]; ok {
		var ref httpclient.EscalationReference
		if json.Unmarshal(raw, &ref) == nil {
			if anchor, valid := inboxAnchor(ref, row["anchor"]); valid {
				if l.escalations[ref.SentSequence] {
					return nil
				}
				l.escalations[ref.SentSequence] = true
				return writeInbox(out, fmt.Sprintf("Escalation %d · %s · %s · %ds\n", ref.SentSequence, ref.SenderRole, anchor, *ref.AgeSeconds))
			}
		}
	}
	l.skipped++
	return nil
}

func validInboxIdentity(v httpclient.CaptainRequestView) bool {
	if !inboxIDPattern.MatchString(v.ID) || v.Kind != inboxKind(v.ID) || v.ID != strings.ToUpper(v.ID) {
		return false
	}
	if v.Reference == "" {
		return v.Repository == ""
	}
	return validInboxRepo(v.Repository) && v.Reference == v.Repository+" "+v.ID
}

// Escalations are displayed outside the request envelope. Only the crew
// sender vocabulary (operator is recipient-only) and one typed anchor can
// appear there. Count anchor members before decoding collapses nulls.
func inboxAnchor(ref httpclient.EscalationReference, raw json.RawMessage) (string, bool) {
	if ref.SentSequence <= 0 || ref.AgeSeconds == nil || *ref.AgeSeconds < 0 {
		return "", false
	}
	switch ref.SenderRole {
	case "captain", "planner", "architect", "historian", "security", "reviewer", "implementer", "first_officer", "watch":
	default:
		return "", false
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil || len(fields) != 1 {
		return "", false
	}
	a := ref.Anchor
	switch {
	case fields["run_id"] != nil:
		return a.RunID, len(a.RunID) == 36 && uuid.Validate(a.RunID) == nil
	case fields["repository"] != nil:
		return a.Repository, validInboxRepo(a.Repository)
	case fields["issue_ref"] != nil:
		repo, n, _ := strings.Cut(a.IssueRef, "#")
		_, err := strconv.ParseUint(n, 10, 63)
		return a.IssueRef, err == nil && !strings.HasPrefix(n, "0") && strings.Count(repo, "/") == 1 && validInboxRepo(repo)
	}
	return "", false
}

func inboxFlagSet(fs *flag.FlagSet, name string) bool {
	set := false
	fs.Visit(func(f *flag.Flag) { set = set || f.Name == name })
	return set
}

type inboxTarget struct{ repository, id string }

func inboxKind(id string) string {
	if strings.HasPrefix(id, "D") {
		return "decision"
	}
	return "action"
}

type inboxReply struct {
	answer  httpclient.AnswerCaptainRequestInput
	dismiss httpclient.DismissCaptainRequestInput
}

func (r inboxReply) state() string {
	switch r.answer.Choice {
	case "":
		return "dismissed"
	case "done", "declined":
		return r.answer.Choice
	default:
		return "answered"
	}
}

type inboxReplyFlags struct {
	reason, text, note string
}

func (opts inboxReplyFlags) parse(fs *flag.FlagSet, verb string, pos []string) (inboxReply, error) {
	var reply inboxReply
	if verb == "answer" && len(pos) != 2 {
		return reply, errors.New("answer requires <ID> <choice>")
	}
	if verb == "dismiss" && len(pos) != 1 {
		return reply, errors.New("dismiss requires <ID>")
	}
	if !inboxIDPattern.MatchString(pos[0]) {
		return reply, errors.New("expected a decision or action ID such as D7 or A3")
	}
	reason, text, note := opts.reason, opts.text, opts.note
	if !utf8.ValidString(reason) || !utf8.ValidString(text) || !utf8.ValidString(note) {
		return reply, errors.New("reply fields must be valid UTF-8")
	}
	if verb == "dismiss" {
		switch reason {
		case "moot", "duplicate", "answered_elsewhere", "misaddressed":
		default:
			return reply, errors.New("dismiss requires --reason moot, duplicate, answered_elsewhere or misaddressed")
		}
		if !inboxFlagSet(fs, "note") {
			note = reason
		}
		if strings.TrimSpace(note) == "" {
			return reply, errors.New("--note must be nonblank")
		}
		reply.dismiss = httpclient.DismissCaptainRequestInput{Reason: reason, Note: note}
		return reply, nil
	}

	choice := strings.ToLower(pos[1])
	if choice != "other" && inboxFlagSet(fs, "text") {
		return reply, errors.New("--text is only valid for other")
	}
	switch choice {
	case "done", "declined":
		if pos[0][0] != 'A' && pos[0][0] != 'a' {
			return reply, errors.New("done and declined require an action ID")
		}
		if choice == "declined" && strings.TrimSpace(reason) == "" {
			return reply, errors.New("declined requires a nonblank --reason")
		}
	default:
		if pos[0][0] != 'D' && pos[0][0] != 'd' {
			return reply, errors.New("a letter or other requires a decision ID")
		}
		if choice == "other" {
			if strings.TrimSpace(text) == "" {
				return reply, errors.New("other requires nonblank --text")
			}
		} else if len(pos[1]) == 1 && choice >= "a" && choice <= "z" {
			choice = strings.ToUpper(choice)
		} else {
			return reply, errors.New("expected a single letter, other, done or declined")
		}
	}
	reply.answer = httpclient.AnswerCaptainRequestInput{Choice: choice, Text: text, Reason: reason}
	return reply, nil
}

func runInboxReply(verb string, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("fishhawk inbox "+verb, flag.ContinueOnError)
	fs.SetOutput(stderr)
	cf := bindCommonFlags(fs)
	repo := fs.String("repo", "", "exact repository path (default git origin)")
	var yes bool
	fs.BoolVar(&yes, "yes", false, "required when stdin or stdout is redirected. Two terminals always prompt")
	var opts inboxReplyFlags
	if verb == "answer" {
		fs.StringVar(&opts.text, "text", "", "answer <ID> <choice> accepts a decision letter, other --text TEXT, done or declined --reason REASON")
		fs.StringVar(&opts.reason, "reason", "", "required for declined, optional for a letter, other or done")
	} else {
		fs.StringVar(&opts.reason, "reason", "", "dismiss <ID> requires moot, duplicate, answered_elsewhere or misaddressed")
		fs.StringVar(&opts.note, "note", "", "override the default note (the dismissal reason code)")
	}
	pos, err := parseInboxFlags(fs, args)
	if err == flag.ErrHelp {
		return exitOK
	}
	if err != nil {
		return exitUsage
	}
	reply, err := opts.parse(fs, verb, pos)
	if err != nil {
		return inboxUsage(stderr, err.Error())
	}
	target := inboxTarget{repository: *repo, id: strings.ToUpper(pos[0])}
	if !inboxFlagSet(fs, "repo") {
		if remote, err := gitRemoteOriginURL("."); err == nil {
			_, target.repository, _ = gitOrigin(remote)
		}
	}
	if !validInboxRepo(target.repository) {
		return inboxUsage(stderr, "use --repo with an exact repository path (owner/name)")
	}

	stdin := inboxStdin
	stdinTTY, stdoutTTY := inboxTTY(stdin), inboxTTY(stdout)
	interactive := stdinTTY && stdoutTTY
	if !interactive && !yes {
		return inboxUsage(stderr, "use --yes when stdin or stdout is redirected")
	}

	c := inboxClient(cf, stderr)
	if c == nil {
		return exitFailure
	}
	ctx := context.Background()
	if interactive {
		res, err := c.GetCaptainRequest(ctx, target.repository, target.id)
		if err != nil {
			inboxError(stderr, err, target.repository)
			return exitFailure
		}
		if err := previewInbox(stdout, target, reply, res.Request); err != nil {
			_, _ = fmt.Fprintln(stderr, "fishhawk inbox:", err)
			return exitFailure
		}
		// Discard typeahead on the same terminal we are about to read.
		if f, ok := stdin.(*os.File); ok && flushInboxInput(int(f.Fd())) != nil {
			_, _ = fmt.Fprintln(stderr, "fishhawk inbox: cannot discard pending terminal input")
			return exitFailure
		}
		if err := writeInbox(stdout, "Send reply? [y/N] "); err != nil {
			_, _ = fmt.Fprintln(stderr, "fishhawk inbox: cannot write prompt")
			return exitFailure
		}
		line, err := bufio.NewReader(stdin).ReadString('\n')
		answer := strings.ToLower(strings.TrimSpace(line))
		accepted := err == nil && (answer == "y" || answer == "yes")
		if !accepted {
			_, _ = fmt.Fprintln(stderr, "fishhawk inbox: cancelled")
			return exitFailure
		}
	}

	var receipt *httpclient.CaptainRequestResponse
	if verb == "answer" {
		receipt, err = c.AnswerCaptainRequest(ctx, target.repository, target.id, reply.answer, interactive)
	} else {
		receipt, err = c.DismissCaptainRequest(ctx, target.repository, target.id, reply.dismiss, interactive)
	}
	if err != nil {
		inboxError(stderr, err, target.repository)
		var api *httpclient.APIError
		if errors.As(err, &api) && api.StatusCode >= 400 && api.StatusCode < 500 {
			return exitFailure
		}
	} else if err := writeInboxReceipt(stdout, stderr, stdoutTTY, target, reply, receipt); err != nil {
		_, _ = fmt.Fprintln(stderr, "fishhawk inbox:", err)
	} else {
		return exitOK
	}
	_, _ = fmt.Fprintf(stderr, "fishhawk inbox: reply may have been recorded. Inspect history for %s %s before doing anything else.\n", target.repository, target.id)
	return exitFailure
}

// A decoder error may contain bytes from a rejected request. Never include
// it in diagnostics. API codes are the stable identifiers for refusals.
func inboxError(stderr io.Writer, err error, repo string) {
	var api *httpclient.APIError
	var cert *tls.CertificateVerificationError
	var op *net.OpError
	switch {
	case errors.As(err, &api):
		_, _ = fmt.Fprintln(stderr, api)
		if api.Code == "captain_request_not_found" {
			_, _ = fmt.Fprintf(stderr, "Repository used: %s. Use --repo with spelling and case matching exactly.\n", repo)
		}
	case errors.Is(err, context.DeadlineExceeded):
		_, _ = fmt.Fprintln(stderr, "fishhawk inbox: request timed out")
	case errors.As(err, &cert):
		_, _ = fmt.Fprintln(stderr, "fishhawk inbox: certificate not trusted")
	case errors.As(err, &op) && op.Op == "dial":
		_, _ = fmt.Fprintln(stderr, "fishhawk inbox: connection failed")
	default:
		_, _ = fmt.Fprintln(stderr, "fishhawk inbox: request failed or response unreadable")
	}
}

func previewInbox(out io.Writer, target inboxTarget, reply inboxReply, view httpclient.CaptainRequestView) error {
	if view.Repository != target.repository {
		return errors.New("preview repository mismatch")
	}
	if view.ID != target.id {
		return errors.New("preview ID mismatch")
	}
	if view.Kind != inboxKind(view.ID) {
		return errors.New("preview kind mismatch")
	}
	if view.State != "open" {
		return errors.New("preview request is not open")
	}
	if view.Reference != view.Repository+" "+view.ID {
		return errors.New("preview reference mismatch")
	}
	form, ok := readInboxForm(view.Rendered.Text)
	if !ok || form.reference != view.Reference {
		return errors.New("invalid preview envelope or attribution")
	}
	return form.preview(out, view, reply)
}
