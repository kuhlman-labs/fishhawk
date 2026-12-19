package orchestrator

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	jsonv1 "encoding/json"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"io"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/bundle"
)

// ADR-174. Only these loss facts may accompany ChildPushedPRBodyKey in
// public audit data. Neither a positive match nor its inputs belong there.
const (
	ChildPRStatusKey           = "pr_body_status"
	ChildPRRawBytesKey         = "pr_body_raw_bytes"
	ChildPRPriorStatusKey      = "pr_body_prior_status"
	ChildPRPriorBytesKey       = "pr_body_prior_bytes"
	ChildPRTraceUnavailableKey = "pr_body_trace_unavailable"

	ChildPRAbsent    = "absent"
	ChildPRWithheld  = "withheld"
	ChildPRRecorded  = "recorded"
	ChildPRTruncated = "truncated"
	ChildPRDropped   = "dropped_over_cap"

	ChildPRCopyMatched     = "matched"
	ChildPRCopyUnavailable = "unavailable"
	ChildPRCopyUnknown     = "unknown"

	ChildPRCutSuffix = "\n\n_[Child PR text cut. Use the child reference to check the authorized redacted trace. Recover only if both comparisons match.]_"
	// #5192 and the #2570 checkpoint fitter share this marker.
	legacyChildPRCutSuffix = "\n\n_[truncated by the runner to fit the report size cap]_"
	ChildPRBodyKind        = "child_pr_body"
)

// ValidChildPRStatus recognizes only the five report dispositions.
func ValidChildPRStatus(status string) bool {
	switch status {
	case ChildPRAbsent, ChildPRWithheld, ChildPRRecorded, ChildPRTruncated, ChildPRDropped:
		return true
	}
	return false
}

// ValidChildPRCopy checks a runner claim independently of the disposition.
func ValidChildPRCopy(state string) bool {
	return state == ChildPRCopyMatched || state == ChildPRCopyUnavailable || state == ChildPRCopyUnknown
}

// ChildPRAuditMetadata validates each field independently. A known zero
// survives, whereas absent or rejected counts stay absent.
func ChildPRAuditMetadata(status string, rawBytes *int, prior string, priorBytes *int, copyState string) map[string]any {
	fields := make(map[string]any)
	if ValidChildPRStatus(status) {
		fields[ChildPRStatusKey] = status
	}
	if rawBytes != nil && *rawBytes >= 0 {
		fields[ChildPRRawBytesKey] = *rawBytes
	}
	if ValidChildPRStatus(prior) {
		fields[ChildPRPriorStatusKey] = prior
	}
	if priorBytes != nil && *priorBytes >= 0 {
		fields[ChildPRPriorBytesKey] = *priorBytes
	}
	if copyState == ChildPRCopyUnavailable {
		fields[ChildPRTraceUnavailableKey] = true
	}
	return fields
}

// StripChildPRCut removes one exact terminal marker before Markdown
// extraction. Any marker can indicate loss; none can prove recovery.
func StripChildPRCut(body string) (string, bool) {
	for _, suffix := range []string{ChildPRCutSuffix, legacyChildPRCutSuffix, childPushedPRBodyTruncationMarker} {
		if prefix, ok := strings.CutSuffix(body, suffix); ok {
			return prefix, true
		}
	}
	return body, false
}

// ChildPRRecovery is the result of a live comparison, distinct from the
// runner's copy claim. Only this disposition may leave the private reader.
type ChildPRRecovery string

// Unknown means the comparison lacks trusted inputs. Unavailable means
// the selected copy is absent or fails a check. Verified is point-in-time.
const (
	ChildPRUnknown     ChildPRRecovery = "unknown"
	ChildPRUnavailable ChildPRRecovery = "unavailable"
	ChildPRVerified    ChildPRRecovery = "verified"
)

var childPRHash = regexp.MustCompile("^[0-9a-f]{64}$")

// ValidChildPRSHA256 requires a complete, lowercase hex digest.
func ValidChildPRSHA256(s string) bool { return childPRHash.MatchString(s) }

// MatchChildPRBundle compares one already selected redacted object against
// protected expectations. The caller must establish authorization, signature,
// dispatch and final-push binding. Never look up another object on mismatch.
func MatchChildPRBundle(gz []byte, runID, stageID uuid.UUID, expectedBundle, expectedBody string) ChildPRRecovery {
	if runID == uuid.Nil || stageID == uuid.Nil || !ValidChildPRSHA256(expectedBundle) || !ValidChildPRSHA256(expectedBody) {
		return ChildPRUnknown
	}
	// The digest reader bounds the input before any hashing or inflation.
	if ChildPRBundleDigest(gz, runID, stageID) != expectedBody {
		return ChildPRUnavailable
	}
	sum := sha256.Sum256(gz)
	if hex.EncodeToString(sum[:]) != expectedBundle {
		return ChildPRUnavailable
	}
	return ChildPRVerified
}

// ChildPRBundleDigest returns the body digest or "" for an invalid or absent
// handoff. The body itself never leaves this reader. Presence
// alone is never an expectation. Keep the compressed cap aligned with
// server.maxTraceBundleBytes; ReadEvents enforces both decompressed caps.
func ChildPRBundleDigest(gz []byte, runID, stageID uuid.UUID) string {
	return childPRBundleDigest(gz, runID, stageID, 64<<20)
}

func childPRBundleDigest(gz []byte, runID, stageID uuid.UUID, maxCompressed int) string {
	if len(gz) > maxCompressed {
		return ""
	}
	lines, err := bundle.ReadEvents(gz)
	if err != nil || !childPRFrames(gz, lines) {
		return ""
	}
	var m bundle.Manifest
	if json.Unmarshal(lines[0].Data, &m, json.RejectUnknownMembers(true)) != nil ||
		strings.TrimSpace(m.Agent) == "" || m.BundleSchema != "v1" || m.RunID != runID.String() || m.StageID != stageID.String() ||
		!m.PushToSharedBranch || m.PushAndOpenPR || m.PushFixup || m.AmendmentParkPending || m.AgentFailed {
		return ""
	}
	if _, err := time.Parse(time.RFC3339Nano, m.GeneratedAt); err != nil {
		return ""
	}
	var digest string
	for _, line := range lines[1 : len(lines)-1] {
		switch line.Kind {
		case bundle.EventKindManifest, "trailer":
			return ""
		case "event_elided":
			var data map[string]any
			if jsonv1.Unmarshal(line.Data, &data) != nil || data["elided_kind"] == ChildPRBodyKind {
				return ""
			}
		case ChildPRBodyKind:
			// Strict frame validation has already ruled out duplicate names
			// and invalid Unicode. A map requires the exact lowercase key.
			var data map[string]any
			if digest != "" || jsonv1.Unmarshal(line.Data, &data) != nil || len(data) != 1 {
				return ""
			}
			body, _ := data["body"].(string)
			if strings.TrimSpace(body) == "" || strings.HasPrefix(body, "Opened by Fishhawk for run `") {
				return ""
			}
			sum := sha256.Sum256([]byte(body))
			digest = hex.EncodeToString(sum[:])
		}
	}
	return digest
}

// ReadEvents accepts unterminated lines and uses encoding/json's permissive
// decoder. Re-read the same bounded bytes for strict envelopes (including
// unique names and valid UTF-8) and hash original frames, never re-marshaled
// lines. Keep only one extra frame in memory.
func childPRFrames(gz []byte, lines []bundle.Line) bool {
	if len(lines) < 3 || lines[0].Kind != bundle.EventKindManifest || lines[len(lines)-1].Kind != "trailer" {
		return false
	}
	z, err := gzip.NewReader(bytes.NewReader(gz))
	if err != nil {
		return false
	}
	defer func() { _ = z.Close() }()
	r := bufio.NewReader(io.LimitReader(z, bundle.MaxDecompressedBytes))
	h := sha256.New()
	for i, line := range lines {
		frame, err := r.ReadBytes('\n')
		if err != nil || line.Seq != i+1 || line.Timestamp.IsZero() || line.Kind == "" ||
			json.Unmarshal(frame, new(bundle.Line), json.RejectUnknownMembers(true)) != nil {
			return false
		}
		if i < len(lines)-1 {
			_, _ = h.Write(frame)
		}
	}
	var trailer map[string]jsontext.Value
	return json.Unmarshal(lines[len(lines)-1].Data, &trailer) == nil && len(trailer) == 2 &&
		string(trailer["event_count"]) == strconv.Itoa(len(lines)-2) &&
		string(trailer["content_hash"]) == strconv.Quote(hex.EncodeToString(h.Sum(nil)))
}
