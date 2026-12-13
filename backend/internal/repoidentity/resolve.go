package repoidentity

import (
	"cmp"
	"maps"
	"slices"

	"github.com/google/uuid"
)

const excluded = "no repository text"

type scopedName struct {
	provider, host, fold string
}

func (id identityKey) name(fold string) scopedName {
	return scopedName{id.Provider, id.Host, fold}
}

// The indexes cover the whole collection, including facts that only disprove
// uniqueness. A row still needs affirmative evidence on its own routes.
type resolver struct {
	lockedCatalog
	scopes                  []scopeEvidence
	facts                   map[identityKey]sourceFact
	owners                  map[identityKey]*uuid.UUID
	inconsistent, contested map[identityKey]bool
	names                   map[scopedName]identityKey
	ambiguous               map[scopedName]bool
	claims                  map[scopedName]uuid.UUID
	reused                  map[scopedName]bool
	live                    map[uuid.UUID]string
	failures                []string
}

func newResolver(s inventory, scopes []scopeEvidence) *resolver {
	r := &resolver{
		lockedCatalog: indexCatalog(s), scopes: slices.Clone(scopes),
		facts: make(map[identityKey]sourceFact), owners: make(map[identityKey]*uuid.UUID),
		inconsistent: make(map[identityKey]bool), contested: make(map[identityKey]bool),
		names: make(map[scopedName]identityKey), ambiguous: make(map[scopedName]bool),
		claims: make(map[scopedName]uuid.UUID), reused: make(map[scopedName]bool),
		live: make(map[uuid.UUID]string),
	}
	for _, c := range s.Claims {
		k := scopedName{c.Provider, c.ForgeHost, c.NameFolded}
		if prior, ok := r.claims[k]; ok && prior != c.RepositoryID {
			r.reused[k] = true
		}
		r.claims[k] = c.RepositoryID
		if !c.SupersededAt.Valid {
			r.live[c.RepositoryID] = c.NameFolded
		}
	}
	slices.SortFunc(r.scopes, func(a, b scopeEvidence) int {
		return cmp.Or(cmp.Compare(a.Provider, b.Provider), cmp.Compare(a.Scope.Ref(), b.Scope.Ref()))
	})
	for _, sc := range r.scopes {
		if sc.Failure != "" {
			r.failures = append(r.failures, sc.failure(sc.Failure))
			continue
		}
		for fold, f := range sc.Listed {
			r.observe(sc, fold, f)
		}
		for _, fold := range slices.Sorted(maps.Keys(sc.ByName)) {
			f := sc.ByName[fold]
			if f.Failure != "" {
				r.failures = append(r.failures, sc.failure(f.Failure))
				continue
			}
			r.observe(sc, fold, f)
		}
	}
	return r
}

func (sc scopeEvidence) failure(reason string) string {
	return sc.Provider + "[" + sc.Scope.Ref() + "] " + reason
}

func (r *resolver) observe(sc scopeEvidence, fold string, f sourceFact) {
	id := f.Identity
	if id == (identityKey{}) {
		return
	}
	if prior, ok := r.facts[id]; ok && !prior.agrees(f) {
		r.inconsistent[id] = true
	}
	r.facts[id] = f
	if f.Proven {
		if prior, ok := r.owners[id]; ok && !sameUUID(prior, sc.AccountID) {
			r.contested[id] = true
		}
		r.owners[id] = sc.AccountID
	}
	for _, k := range []scopedName{id.name(fold), id.name(foldName(f.DisplayName))} {
		if prior, ok := r.names[k]; ok && prior != id {
			r.ambiguous[k] = true
		}
		r.names[k] = id
	}
}

// Scan every compatible scope, even after a hit. Failures precede
// ambiguity, which precedes missing proof. Equal priorities use scope order.
func (r *resolver) match(h rowHints, fold string) (bindingProof, string) {
	var p bindingProof
	var provider, relevant, multiple bool
	var failure, refusal string
	for _, sc := range r.scopes {
		if h.Provider != "" && sc.Provider != h.Provider {
			continue
		}
		provider = true
		if !sc.relevant(h) || !validSourceName(sc.Provider, fold) {
			continue
		}
		relevant = true
		f, ok := sc.ByName[fold]
		switch {
		case sc.Failure != "":
			failure = cmp.Or(failure, sc.failure(sc.Failure))
		case !ok:
			missing := sc.failure("incomplete lookup")
			r.failures = append(r.failures, missing)
			failure = cmp.Or(failure, missing)
		case f.Failure != "":
			failure = cmp.Or(failure, sc.failure(f.Failure))
		default:
			if f.Reason != "not found or invisible" {
				refusal = cmp.Or(refusal, f.Reason)
			}
			if f.Identity == (identityKey{}) {
				continue
			}
			if p.Identity != (identityKey{}) && p.Identity != f.Identity {
				multiple = true
			}
			if p.Identity == (identityKey{}) {
				p.Identity, p.DisplayName = f.Identity, f.DisplayName
			}
			if f.Proven && p.Scope.IsZero() {
				p = bindingProof{
					Identity: f.Identity, DisplayName: f.DisplayName,
					Scope: sc.Scope, Endpoint: sc.Endpoint, AccountID: sc.AccountID,
				}
			}
		}
	}
	id := p.Identity
	switch {
	case !provider:
		return p, "missing provider"
	case !relevant:
		return p, "no matching registration"
	case failure != "":
		return p, failure
	case id == (identityKey{}):
		return p, cmp.Or(refusal, "not found or invisible")
	case multiple || r.ambiguous[id.name(fold)] || r.ambiguous[id.name(foldName(p.DisplayName))]:
		return p, "ambiguous repository"
	case r.inconsistent[id]:
		return p, "inconsistent repository identity"
	case p.Scope.IsZero():
		return p, cmp.Or(refusal, "unproven installation")
	case r.contested[id]:
		return p, "conflicting owners"
	}
	return p, ""
}

// A missing identity has no live name, even if the catalog contains a
// different repository whose primary key is the zero UUID.
func (r *resolver) liveName(id identityKey) string {
	if old, ok := r.identities[id]; ok {
		return r.live[old.ID]
	}
	return ""
}

// owner checks the registration independently of route selection. D5
// permits a historical link across namespaces only within a proven
// partition. A missing prior owner cannot be enriched during such a move.
func (r *resolver) owner(h rowHints, fold string, p *bindingProof) string {
	id := p.Identity
	reg, registered := r.installs[installationKey{id.Provider, p.Scope.Ref()}]
	if registered != (p.AccountID != nil) || (registered && reg.AccountID != *p.AccountID) {
		return "unproven registered owner"
	}
	if h.AccountID != nil && !sameUUID(h.AccountID, p.AccountID) {
		return "account mismatch"
	}
	old, known := r.identities[id]
	if old.AccountID != nil && !sameUUID(old.AccountID, p.AccountID) {
		return "recorded owner differs"
	}
	ns := namespace(p.DisplayName)
	live := r.liveName(id)
	moved := namespace(fold) != ns || (known && namespace(old.DisplayName) != ns) || (live != "" && namespace(live) != ns)
	p.Enrich = known && old.AccountID == nil && p.AccountID != nil
	if moved && (p.Enrich || !sameUUID(h.AccountID, p.AccountID)) {
		return "unproven namespace move"
	}
	p.SameAccountMove = moved
	return ""
}

func (r *resolver) history(fold string, p bindingProof) string {
	id := p.Identity
	old, known := r.identities[id]
	// A previous live name will be closed by the write. Check it too,
	// including a competing proposal seen only under another alias.
	for _, name := range []string{fold, foldName(p.DisplayName), foldName(old.DisplayName), r.liveName(id)} {
		k := id.name(name)
		if claim, ok := r.claims[k]; r.reused[k] || ok && (!known || claim != old.ID) {
			return "repository name reused"
		}
		if candidate, ok := r.names[k]; r.ambiguous[k] || ok && candidate != id {
			return "repository name reused"
		}
	}
	return ""
}

func (r *resolver) decide(o observation, parents map[rowKey]identityKey, blocked string) (bindingProof, string) {
	h := o.effectiveHints()
	var p bindingProof
	if o.Repo != nil && *o.Repo != "" && !validSourceName(h.Provider, *o.Repo) {
		return p, "invalid repository name"
	}
	if h.Reason != "" {
		return p, h.Reason
	}
	if h.Provider != "" && h.Provider != "github" && h.Provider != "gitlab" {
		return p, "unsupported provider"
	}
	parent := o.Parent
	var expected identityKey
	if parent != nil && parent.RepositoryID == nil {
		expected = parents[parent.Key]
		if parent.Key.Table == "runs" && expected == (identityKey{}) {
			return p, "unresolved parent"
		}
	}
	if blocked != "" {
		return p, blocked
	}
	fold := foldName(*o.Repo)
	p, reason := r.match(h, fold)
	if p.Identity != (identityKey{}) && parent != nil {
		old, known := r.identities[p.Identity]
		if (parent.RepositoryID != nil && (!known || *parent.RepositoryID != old.ID)) ||
			(expected != (identityKey{}) && expected != p.Identity) {
			return p, "different parent binding"
		}
	}
	if reason != "" {
		return p, reason
	}
	if reason = r.owner(h, fold, &p); reason != "" {
		return p, reason
	}
	if reason = r.history(fold, p); reason != "" {
		return p, reason
	}
	if o.At.Before(r.facts[p.Identity].CreatedAt) {
		return p, "row predates repository"
	}
	return p, ""
}
