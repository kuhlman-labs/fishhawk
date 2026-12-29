package spec

import (
	"strings"
	"time"
	"unicode"
)

const forgeWaitMessage = "forge_checks.wait must be a duration from 1m through 24h inclusive"

// Mirrored in backend/internal/spec. The schema has already checked the
// unsigned number/unit pairs. Bound each term before addition so even a
// repeated huge term cannot wrap the total back into range.
func validForgeWait(raw any) bool {
	root, _ := raw.(map[string]any)
	checks, _ := root["forge_checks"].(map[string]any)
	wait, present := checks["wait"].(string)
	if !present {
		return true
	}
	var total time.Duration
	for wait != "" {
		unit := strings.TrimLeft(wait, "0123456789")
		rest := strings.TrimLeftFunc(unit, unicode.IsLetter)
		part, err := time.ParseDuration(wait[:len(wait)-len(rest)])
		if err != nil || part > 24*time.Hour-total {
			return false
		}
		total += part
		wait = rest
	}
	return total >= time.Minute
}
