// Package context implements the five-rail context architecture that keeps
// low-frequency / high-stakes information (constraints, goals, decisions,
// facts, open states) safe across lossy context compression.
//
// Rails:
//   - Rail 0  Protected Anchors  (never compressed; always re-injected)
//   - Rail 1  Working Memory     (recent K turns, full fidelity)  -- owned by caller
//   - Rail 2  Episodic Summary   (rolling abstractive summary)    -- owned by caller
//   - Rail 3  Retrieval Index    (archived history, on-demand recall)
//   - Rail 4  Externalized State (handles/creds/task IDs by stable ref)
//
// The Salience Gate (see salience.go) runs before every compression event and
// promotes the right blocks from Rail 1/2 into Rail 0 so they never get lost.
package context

import (
	"encoding/json"
	"regexp"
	"sort"
	"strings"
	"sync"

	"github.com/tigerAgent/tigerAgent/internal/tokencount"
)

// Kind classifies a protected anchor by the type of information it carries.
type Kind string

const (
	KindConstraint Kind = "constraint"
	KindGoal       Kind = "goal"
	KindDecision   Kind = "decision"
	KindPreference Kind = "preference"
	KindFact       Kind = "fact"
	KindOpenState  Kind = "open_state"
)

// kindSalience is the default salience assigned to a kind when re-parsing a
// rendered anchor block. Higher means more important when budgeting.
func kindSalience(k Kind) float64 {
	switch k {
	case KindConstraint:
		return 1.0
	case KindDecision:
		return 0.9
	case KindFact:
		return 0.85
	case KindGoal:
		return 0.95
	case KindPreference:
		return 0.7
	case KindOpenState:
		return 0.8
	default:
		return 0.5
	}
}

// Anchor is a single structured, durable fact that must survive compression.
// Anchors form Rail 0. The same Key merges on Upsert.
type Anchor struct {
	Kind      Kind    `json:"kind"`
	Key       string  `json:"key"`              // dedupe key; same key merges
	Value     string  `json:"value"`            // the durable statement
	Why       string  `json:"why,omitempty"`    // rationale, kept when present
	Source    string  `json:"source,omitempty"` // originating message id
	Salience  float64 `json:"salience,omitempty"`
	UpdatedAt int64   `json:"updated_at,omitempty"`
}

// AnchorStore holds the protected anchors for a session. Safe for concurrent
// use.
type AnchorStore struct {
	mu    sync.Mutex
	items map[string]Anchor
}

// NewAnchorStore returns an empty store.
func NewAnchorStore() *AnchorStore {
	return &AnchorStore{items: make(map[string]Anchor)}
}

func anchorKey(kind Kind, value string) string {
	return string(kind) + ":" + strings.TrimSpace(value)
}

// Upsert inserts or merges an anchor. On a key collision the richer/newer
// fields win and the higher salience is kept.
func (s *AnchorStore) Upsert(a Anchor) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if a.Key == "" {
		a.Key = anchorKey(a.Kind, a.Value)
	}
	if existing, ok := s.items[a.Key]; ok {
		merged := a
		if merged.Why == "" {
			merged.Why = existing.Why
		}
		if merged.Source == "" {
			merged.Source = existing.Source
		}
		if merged.Salience < existing.Salience {
			merged.Salience = existing.Salience
		}
		if existing.UpdatedAt > merged.UpdatedAt {
			merged.UpdatedAt = existing.UpdatedAt
		}
		s.items[a.Key] = merged
		return
	}
	s.items[a.Key] = a
}

// Merge adds every anchor from other into this store (dedupe by Key).
func (s *AnchorStore) Merge(other *AnchorStore) {
	if other == nil {
		return
	}
	other.mu.Lock()
	src := make([]Anchor, 0, len(other.items))
	for _, a := range other.items {
		src = append(src, a)
	}
	other.mu.Unlock()
	for _, a := range src {
		s.Upsert(a)
	}
}

// All returns a snapshot of every anchor.
func (s *AnchorStore) All() []Anchor {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Anchor, 0, len(s.items))
	for _, a := range s.items {
		out = append(out, a)
	}
	return out
}

// Len returns the number of anchors.
func (s *AnchorStore) Len() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.items)
}

// anchorHeader marks the start of the protected-anchor block inside a context
// message. ParseAnchorsFromText relies on this exact string.
const anchorHeader = "## Persistent Anchors (protected, never compress)"

// Render produces the compact text block injected into the context so the
// model always sees the protected anchors. Returns "" when empty.
func (s *AnchorStore) Render() string {
	return renderAnchors(s.All())
}

// renderAnchors renders an explicit list of anchors (used by Render and by
// CompactToBudget, which must size a candidate set without mutating the store).
func renderAnchors(all []Anchor) string {
	if len(all) == 0 {
		return ""
	}
	sort.Slice(all, func(i, j int) bool {
		if all[i].Kind != all[j].Kind {
			return all[i].Kind < all[j].Kind
		}
		return all[i].Key < all[j].Key
	})
	var sb strings.Builder
	sb.WriteString(anchorHeader + "\n")
	for _, a := range all {
		sb.WriteString(anchorLine(a))
		sb.WriteString("\n")
	}
	return sb.String()
}

// anchorLine renders one anchor as its canonical "- [kind] value" list line.
// It is also the text form used when an evicted anchor is downgraded into the
// Rail 3 archive, so the kind tag survives into recall results.
func anchorLine(a Anchor) string {
	switch a.Kind {
	case KindConstraint:
		return "- [constraint] " + a.Value
	case KindGoal:
		return "- [goal] " + a.Value
	case KindDecision:
		if a.Why != "" {
			return "- [decision] " + a.Value + " (why: " + a.Why + ")"
		}
		return "- [decision] " + a.Value
	case KindPreference:
		return "- [preference] " + a.Value
	case KindFact:
		return "- [fact] " + a.Value
	case KindOpenState:
		return "- [open] " + a.Value
	default:
		if a.Kind == "" {
			return "- " + a.Value
		}
		// Tag unknown kinds too so any Kind round-trips through
		// render -> ParseAnchorsFromText without being dropped.
		return "- [" + string(a.Kind) + "] " + a.Value
	}
}

// CompactToBudget drops the lowest-salience anchors until the rendered block
// fits within maxTokens (approximate byte/4 estimate) and returns the evicted
// anchors so the caller can downgrade them into the Rail 3 archive instead of
// losing them outright. Anchors are only trimmed as a last resort; the
// critical ones (constraints, goals) survive longest because they carry the
// highest salience. If even the single most important anchor cannot fit, it
// is still kept so Rail 0 is never emptied of something critical.
func (s *AnchorStore) CompactToBudget(maxTokens int) []Anchor {
	if maxTokens <= 0 {
		return nil
	}
	// Hold the lock for the whole compact cycle so a concurrent Upsert cannot
	// land between the snapshot and the rebuild and be silently overwritten.
	s.mu.Lock()
	defer s.mu.Unlock()
	all := make([]Anchor, 0, len(s.items))
	for _, a := range s.items {
		all = append(all, a)
	}
	if len(all) <= 1 {
		return nil
	}
	sort.Slice(all, func(i, j int) bool {
		if all[i].Salience != all[j].Salience {
			return all[i].Salience > all[j].Salience
		}
		return all[i].Key < all[j].Key
	})
	kept := make([]Anchor, 0, len(all))
	for _, a := range all {
		trial := append(kept, a)
		if tokencount.Count(renderAnchors(trial)) <= int64(maxTokens) {
			kept = trial
			continue
		}
		if len(kept) == 0 {
			// The most important anchor alone exceeds the budget; keep it.
			kept = []Anchor{a}
		}
		break
	}
	keptKeys := make(map[string]bool, len(kept))
	for _, a := range kept {
		keptKeys[a.Key] = true
	}
	var evicted []Anchor
	for _, a := range all {
		if !keptKeys[a.Key] {
			evicted = append(evicted, a)
		}
	}
	s.items = make(map[string]Anchor, len(kept))
	for _, a := range kept {
		s.items[a.Key] = a
	}
	return evicted
}

// ToJSON serializes the store for external persistence.
func (s *AnchorStore) ToJSON() ([]byte, error) {
	return json.Marshal(s.All())
}

// FromJSON loads anchors previously produced by ToJSON.
func (s *AnchorStore) FromJSON(data []byte) error {
	var list []Anchor
	if err := json.Unmarshal(data, &list); err != nil {
		return err
	}
	for _, a := range list {
		s.Upsert(a)
	}
	return nil
}

var (
	reAnchorLine = regexp.MustCompile(`^- \[(\w+)\] (.+)$`)
	reAnchorWhy  = regexp.MustCompile(` \(why: (.+)\)$`)
)

// ParseAnchorsFromText extracts a previously rendered anchor block back into a
// store. Used on session resume to repopulate Rail 0 from the persisted
// summary message. Returns an empty store when no block is present.
func ParseAnchorsFromText(text string) *AnchorStore {
	store := NewAnchorStore()
	idx := strings.Index(text, anchorHeader)
	if idx < 0 {
		return store
	}
	body := text[idx+len(anchorHeader):]
	if sep := strings.Index(body, "\n---\n"); sep >= 0 {
		body = body[:sep]
	}
	for _, line := range strings.Split(body, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "- [") {
			continue
		}
		m := reAnchorLine.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		kind := Kind(m[1])
		if kind == "open" {
			// anchorLine renders KindOpenState as "[open]"; map it back so
			// the kind (and its salience) survives repeated compressions.
			kind = KindOpenState
		}
		val := m[2]
		why := ""
		if w := reAnchorWhy.FindStringSubmatch(val); w != nil {
			why = w[1]
			val = strings.TrimSuffix(val, w[0])
		}
		store.Upsert(Anchor{Kind: kind, Value: val, Why: why, Salience: kindSalience(kind)})
	}
	return store
}

// StripAnchorBlock removes a previously rendered anchor block — including the
// surrounding "---" fences added when the block was pinned onto a summary
// message — from text, returning the remaining content. The parsed anchors
// live in the AnchorStore and are re-rendered onto the next summary, so the
// stale in-text copy must not be carried forward or archived twice. Text
// without a block is returned unchanged.
func StripAnchorBlock(text string) string {
	idx := strings.Index(text, anchorHeader)
	if idx < 0 {
		return text
	}
	head := strings.TrimSuffix(text[:idx], "---\n")
	rest := text[idx:]
	if end := strings.Index(rest, "\n---\n"); end >= 0 {
		rest = rest[end+len("\n---\n"):]
	} else {
		rest = ""
	}
	return head + rest
}
