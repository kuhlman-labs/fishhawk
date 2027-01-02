package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/githuboidc"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/signing"
)

// CategorySigningKeyIssued records one run signing-key issuance. INTERNAL:
// not an issue-comment surface.
const CategorySigningKeyIssued = "signing_key_issued"

// The auth_method values of a signing_key_issued row.
const (
	signingKeyAuthOIDC = "oidc"
	// signingKeyAuthLocalUnverified marks a key issued with OIDC verification
	// off: only the caller's network position was checked, not who it is.
	signingKeyAuthLocalUnverified = "local_unverified"

	// signingKeyCallerGitHubOIDC is the caller_kind of a verified token.
	signingKeyCallerGitHubOIDC = "github_oidc"
)

// forwardingHeaders are the headers, beside the X-Forwarded-* family, that a
// reverse proxy adds. A request carrying one did not come directly from the
// peer in RemoteAddr.
var forwardingHeaders = []string{"Forwarded", "Via", "X-Real-Ip"}

// browserHeaders are set by a browser and by no Fishhawk client. A web page
// open on this machine is not a local caller.
var browserHeaders = []string{"Origin", "Sec-Fetch-Site"}

// directLocalRequest reports whether r came directly from a process on this
// machine. It trusts RemoteAddr, which net/http sets from the connection, and
// reads headers only to refuse. An address that does not parse is not
// loopback; an IPv4-mapped loopback address (::ffff:127.0.0.1) is. Host must
// name this machine too, so a page whose DNS name was rebound to 127.0.0.1 is
// refused.
//
// Limits: the client chooses Host, so that check stops DNS rebinding and not a
// remote caller behind a proxy. Any proxy or port forward on this machine that
// adds no header is indistinguishable from a local process, and so is a
// container that sets a local Host over a connection the container runtime
// relays from loopback.
func directLocalRequest(r *http.Request) bool {
	if forwardedRequest(r) {
		return false
	}
	for name := range r.Header {
		if slices.Contains(browserHeaders, name) {
			return false
		}
	}
	peer, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil || !isLoopbackIP(peer) {
		return false
	}
	host := r.Host
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.TrimSuffix(strings.TrimPrefix(host, "["), "]")
	return strings.EqualFold(host, "localhost") || isLoopbackIP(host)
}

// forwardedRequest reports whether r carries a header that a reverse proxy
// adds. False proves nothing: a proxy may add none.
func forwardedRequest(r *http.Request) bool {
	for name := range r.Header {
		if strings.HasPrefix(name, "X-Forwarded-") || slices.Contains(forwardingHeaders, name) {
			return true
		}
	}
	return false
}

func isLoopbackIP(s string) bool {
	addr, err := netip.ParseAddr(s)
	return err == nil && addr.IsLoopback()
}

// signingKeyCaller is what admission established about the requester.
type signingKeyCaller struct {
	authMethod, kind, subject string
	claims                    *githuboidc.Claims // set only on the OIDC path
}

// admitSigningKeyRequest decides whether r may have a signing key for runID
// and returns the caller to record. With a verifier configured the
// caller must present a GitHub Actions OIDC token bound to the run (ADR-008).
// Without one nobody can be verified, so only a direct request from this
// machine is admitted. On refusal the response is already written.
func (s *Server) admitSigningKeyRequest(w http.ResponseWriter, r *http.Request, runID uuid.UUID) (signingKeyCaller, bool) {
	if s.cfg.OIDCVerifier != nil {
		claims, ok := s.verifyOIDC(w, r, runID)
		if !ok {
			return signingKeyCaller{}, false
		}
		caller := signingKeyCaller{authMethod: signingKeyAuthOIDC, kind: signingKeyCallerGitHubOIDC, claims: claims}
		if claims != nil {
			caller.subject = claims.Subject
		}
		return caller, true
	}
	if !directLocalRequest(r) {
		// Not audited: a refused caller could otherwise grow any run's chain.
		s.cfg.Logger.LogAttrs(r.Context(), slog.LevelWarn,
			"signing-key request refused: OIDC verification is off and the caller is not a direct local peer",
			slog.String("run_id", runID.String()),
			slog.String("remote_addr", r.RemoteAddr))
		s.writeError(w, r, http.StatusForbidden, "signing_key_local_only",
			"OIDC verification is not configured, so signing keys are issued only to direct requests from this machine; "+
				"call fishhawkd on its plain loopback address (http://localhost:<port>), without a proxy. "+
				"GitHub Actions and other remote runners are not supported yet, with or without OIDC verification", nil)
		return signingKeyCaller{}, false
	}
	id := IdentityFrom(r.Context())
	return signingKeyCaller{
		authMethod: signingKeyAuthLocalUnverified, kind: approvalCredentialKind(id), subject: id.Subject,
	}, true
}

// authorizeSigningKeyRun checks that the run exists and that the caller's
// account may act on it, and returns it. The route wrapper skips its account
// check when its own run lookup fails, so this lookup and this check are the
// deciding ones: without both, no key is issued. On refusal the response is
// already written.
func (s *Server) authorizeSigningKeyRun(w http.ResponseWriter, r *http.Request, runID uuid.UUID) (*run.Run, bool) {
	runRow, err := s.cfg.RunRepo.GetRun(r.Context(), runID)
	switch {
	case errors.Is(err, run.ErrNotFound):
		s.writeError(w, r, http.StatusNotFound, "run_not_found",
			"no run with that id", map[string]any{"run_id": runID.String()})
		return nil, false
	case err != nil:
		s.writeError(w, r, http.StatusServiceUnavailable, "service_unavailable",
			"run lookup failed; retry shortly", map[string]any{internalCauseKey: err.Error()})
		return nil, false
	}
	return runRow, s.enforceAccount(w, r, adminWrite, runRow)
}

// recordSigningKeyIssued appends the signing_key_issued row. It names the key
// by the SHA-256 of its public half and never carries the private half.
func (s *Server) recordSigningKeyIssued(ctx context.Context, r *http.Request, issued *signing.IssuedKey, caller signingKeyCaller) error {
	fingerprint := sha256.Sum256(issued.PublicKey)
	fields := map[string]any{
		"run_id":            issued.RunID.String(),
		"auth_method":       caller.authMethod,
		"caller_kind":       caller.kind,
		"caller_subject":    caller.subject,
		"remote_addr":       r.RemoteAddr,
		"public_key_sha256": hex.EncodeToString(fingerprint[:]),
		"issued_at":         issued.IssuedAt,
		"expires_at":        issued.ExpiresAt,
	}
	if c := caller.claims; c != nil {
		fields["oidc_repository"] = c.Repository
		fields["oidc_workflow"] = c.Workflow
		fields["oidc_event_name"] = c.EventName
		fields["oidc_ref"] = c.Ref
		fields["oidc_run_id"] = c.RunID
	}
	payload, err := json.Marshal(fields)
	if err != nil {
		return err
	}
	systemKind := audit.ActorKind("system")
	_, err = s.cfg.AuditRepo.AppendChained(ctx, audit.ChainAppendParams{
		RunID:     issued.RunID,
		Timestamp: time.Now().UTC(),
		Category:  CategorySigningKeyIssued,
		ActorKind: &systemKind,
		Payload:   payload,
	})
	return err
}
