package server

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"testing"

	"github.com/kuhlman-labs/fishhawk/backend/internal/captainrequest"
	"github.com/kuhlman-labs/fishhawk/backend/internal/identity"
)

// Pure tests of the captain-request route layer (#5934); the pg tests in
// captain_request_pg_test.go drive the handlers over the real Desk.

func TestParseCaptainRequestReply_Table(t *testing.T) {
	allowed := []string{"choice", "text", "reason"}
	for name, c := range map[string]struct {
		body, field, rule string
	}{
		"ok":             {`{"choice":"A","reason":"r"}`, "", ""},
		"unknown member": {`{"choice":"A","sneaky":"x"}`, "body", captainrequest.RuleUnknown},
		"case variant":   {`{"Choice":"A"}`, "body", captainrequest.RuleUnknown},
		"duplicate":      {`{"choice":"A","choice":"B"}`, "choice", captainrequest.RuleDuplicateMember},
		"null":           {`{"choice":null}`, "choice", captainrequest.RuleEmpty},
		"empty":          {`{"choice":""}`, "choice", captainrequest.RuleEmpty},
		"non-string":     {`{"choice":1}`, "choice", captainrequest.RuleMalformed},
		"trailing":       {`{"choice":"A"}x`, "body", captainrequest.RuleMalformed},
		"two objects":    {`{"choice":"A"}{}`, "body", captainrequest.RuleMalformed},
		"array":          {`["choice"]`, "body", captainrequest.RuleMalformed},
		"invalid utf8":   {"{\"choice\":\"\xff\"}", "body", captainrequest.RuleMalformed},
		"empty body":     {``, "body", captainrequest.RuleMalformed},
	} {
		got, err := parseCaptainRequestReply([]byte(c.body), allowed...)
		if c.rule == "" {
			if err != nil || got["choice"] != "A" {
				t.Errorf("%s: %v %v", name, got, err)
			}
			continue
		}
		var fe *captainrequest.FieldError
		if !errors.As(err, &fe) || fe.Field != c.field || fe.Rule != c.rule || captainrequest.Code(err) != captainrequest.CodeInvalid {
			t.Errorf("%s: err = %v, want %s/%s", name, err, c.field, c.rule)
		}
		if err != nil && strings.Contains(err.Error(), "sneaky") {
			t.Errorf("%s: error names the undeclared member", name)
		}
	}
}

func TestDeriveCaptainRequestConfirmation_Matrix(t *testing.T) {
	kinds := []string{identity.CredentialSession, identity.CredentialStatic, identity.CredentialDeviceFlow,
		identity.CredentialOAuthAS, identity.CredentialMCPRun, identity.CredentialUnrecorded, identity.CredentialUnknown}
	for _, k := range kinds {
		session := k == identity.CredentialSession
		for _, c := range []struct {
			header        string
			confirmed, ok bool
		}{
			{"", false, true},
			{captainRequestConfirmWebUI, session, session},
			{captainRequestConfirmCLI, !session, !session},
			{"yes", false, false},
			{"WEB_UI", false, false},
		} {
			confirmed, ok := deriveCaptainRequestConfirmation(k, c.header)
			if confirmed != c.confirmed || ok != c.ok {
				t.Errorf("%s / %q = (%v, %v), want (%v, %v)", k, c.header, confirmed, ok, c.confirmed, c.ok)
			}
		}
	}
}

func TestCaptainRequestErrorStatus_Table(t *testing.T) {
	want := map[string]int{
		captainrequest.CodeInvalid: 422, captainrequest.CodeIDNotSettable: 422, captainrequest.CodePredicateMet: 422,
		captainrequest.CodeReferenceNotFound: 422, captainrequest.CodeListTooBroad: 422,
		captainrequest.CodeNotFound: 404, captainrequest.CodeClosed: 409, captainrequest.CodeCapReached: 409,
		captainrequest.CodeTopicOpen: 409, captainrequest.CodeNotRaiser: 403,
		// Deliberately 500: a rebuild-only sentinel at a route is chain corruption.
		captainrequest.CodeDuplicateID: 500, "": 500,
	}
	for code, status := range want {
		if got := captainRequestErrorStatus(code); got != status {
			t.Errorf("%q = %d, want %d", code, got, status)
		}
	}
}

// Every mapped error body is fixed text: none echoes the Desk's message.
func TestWriteCaptainRequestError_NoInternalText(t *testing.T) {
	s := New(Config{Addr: "127.0.0.1:0"})
	for _, sentinel := range []error{captainrequest.ErrClosed, captainrequest.ErrCapReached, captainrequest.ErrTopicOpen,
		captainrequest.ErrNotRaiser, captainrequest.ErrPredicateMet, captainrequest.ErrReferenceNotFound,
		captainrequest.ErrDuplicateID, captainrequest.ErrListTooBroad, captainrequest.ErrNotFound, errors.New("boom")} {
		err := fmt.Errorf("%w: SECRET-REQUEST-TEXT", sentinel)
		w := httptest.NewRecorder()
		s.writeCaptainRequestError(w, httptest.NewRequest("POST", "/v0/captain-requests", nil), err)
		if strings.Contains(w.Body.String(), "SECRET-REQUEST-TEXT") {
			t.Errorf("%v: body echoes internal text: %s", sentinel, w.Body.String())
		}
		if errors.Is(sentinel, captainrequest.ErrDuplicateID) && w.Code != http.StatusInternalServerError {
			t.Errorf("duplicate id = %d, want 500", w.Code)
		}
	}
}

// The fixed 404 bytes.
func TestCaptainRequestNotFound_FixedBytes(t *testing.T) {
	s := New(Config{Addr: "127.0.0.1:0"})
	w := httptest.NewRecorder()
	s.writeCaptainRequestNotFound(w, httptest.NewRequest("GET", "/v0/captain-requests/D1?repository=a/b", nil))
	want := `{"error":{"code":"captain_request_not_found","message":"captain request not found"}}` + "\n"
	if w.Code != 404 || w.Body.String() != want {
		t.Errorf("404 = %d %q, want %q", w.Code, w.Body.String(), want)
	}
}

// The refusal payload carries exactly four fixed-set members.
func TestCaptainRequestRefusedPayload_NoCallerValue(t *testing.T) {
	p := captainRequestRefusedPayload(refusedActorRunToken, codeCaptainRequestIdentityRefused, "POST", captainRequestVerbRaise)
	var keys []string
	for k := range p {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	if strings.Join(keys, ",") != "code,method,refused_actor,verb" {
		t.Errorf("payload keys = %v", keys)
	}
}

// The D6 renderer selection: only a session credential gets the structured
// record.
func TestCaptainRequestSession_RendererSelection(t *testing.T) {
	for _, c := range []struct {
		id   Identity
		want bool
	}{
		{Identity{Subject: "github:a", SessionID: "s"}, true},
		{Identity{Subject: "github:a", TokenID: "t", AuthMethod: "static"}, false},
		{Identity{Subject: "github:a", TokenID: "t", AuthMethod: "oauth"}, false},
		{Identity{Subject: "github:a", TokenID: "t", OAuthAudience: "aud"}, false},
		{Identity{Subject: "github:a", SessionID: "s", TokenID: "t"}, false},
		{Identity{Subject: operatorAgentSubject, TokenID: "t"}, false},
	} {
		if got := captainRequestSession(c.id); got != c.want {
			t.Errorf("%+v = %v, want %v", c.id, got, c.want)
		}
	}
}
