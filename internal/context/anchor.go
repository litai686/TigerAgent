package context

import (
	"encoding/json"
	"regexp"
	"sort"
	"strings"
	"sync"

	"github.com/tigerAgent/tigerAgent/internal/tokencount"
)

type Kind string

const (
	KindConstraint Kind = "constraint"
	KindGoal       Kind = "goal"
	KindDecision   Kind = "decision"
	KindPreference Kind = "preference"
	KindFact       Kind = "fact"
	KindOpenState  Kind = "open_state"
)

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

type Anchor struct {
	Kind      Kind    `json:"kind"`
	Key       string  `json:"key"`
	Value     string  `json:"value"`
	Why       string  `json:"why,omitempty"`
	Source    string  `json:"source,omitempty"`
	Salience  float64 `json:"salience,omitempty"`
	UpdatedAt int64   `json:"updated_at,omitempty"`
}

type AnchorStore struct {
	mu    sync.Mutex
	items map[string]Anchor
}

func NewAnchorStore() *AnchorStore {
	return &AnchorStore{items: make(map[string]Anchor)}
}

func anchorKey(kind Kind, value string) string {
	return string(kind) + ":" + strings.TrimSpace(value)
}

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

func (s *AnchorStore) All() []Anchor {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Anchor, 0, len(s.items))
	for _, a := range s.items {
		out = append(out, a)
	}
	return out
}

func (s *AnchorStore) Len() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.items)
}

const anchorHeader = "## Persistent Anchors (protected, never compress)"

func (s *AnchorStore) Render() string {
	return renderAnchors(s.All())
}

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
		return "- [" + string(a.Kind) + "] " + a.Value
	}
}

func (s *AnchorStore) CompactToBudget(maxTokens int) []Anchor {
	if maxTokens <= 0 {
		return nil
	}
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

func (s *AnchorStore) ToJSON() ([]byte, error) {
	return json.Marshal(s.All())
}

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
