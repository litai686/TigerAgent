package context

import (
	"regexp"
	"strings"

	"github.com/tigerAgent/tigerAgent/internal/message"
)

// Extractor pulls protected anchors (Rail 0 candidates) from the history that
// is about to be compressed. The default RuleExtractor is offline and fast; a
// higher-recall LLM-backed extractor can be supplied instead.
type Extractor interface {
	Extract(msgs []message.Message) *AnchorStore
}

// RuleExtractor is the offline, heuristic implementation of Extractor. It
// scores each sentence by importance signals (constraint words, decision
// words, "why" rationale, durable entities such as paths/IDs/errors) rather
// than by recency or frequency -- which is exactly what prevents the
// low-frequency / high-stakes facts from being dropped.
type RuleExtractor struct{}

var (
	reConstraint = regexp.MustCompile(`(?i)(必须|禁止|务必|永远|不可|never|must not|must|always|do not|don'?t|required|严禁)`)
	reDecision   = regexp.MustCompile(`(?i)(决定|选定|采用|我们(将|决定|要)用|decided to|chose|going with|settle on|settled on)`)
	rePreference = regexp.MustCompile(`(?i)(记住|偏好|我偏好|remember to|prefer|i prefer|always)`)
	rePath       = regexp.MustCompile(`(?:[A-Za-z]:[\\/]|[\\/])[\w./:\\-]+`)
	reID         = regexp.MustCompile(`\b[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}\b`)
	reErr        = regexp.MustCompile(`(?i)\b(error|failed|panic|exception|拒绝|失败)\b`)
	reWhy        = regexp.MustCompile(`(?i)(因为|由于|原因是|because|since|so that|to avoid|in order to)`)
)

// Extract scans compressible history and returns the protected anchors. The
// first user message is treated as the primary task goal; every subsequent
// sentence is tested for constraint/decision/preference/fact signals.
func (RuleExtractor) Extract(msgs []message.Message) *AnchorStore {
	store := NewAnchorStore()
	firstUser := true
	for _, m := range msgs {
		text := m.Content().Text
		if text == "" {
			continue
		}
		if m.Role == message.User && firstUser {
			store.Upsert(Anchor{
				Kind:     KindGoal,
				Value:    firstSentence(text),
				Salience: 0.95,
				Source:   m.ID,
			})
			firstUser = false
		}
		for _, raw := range splitSentences(text) {
			s := strings.TrimSpace(raw)
			if s == "" {
				continue
			}
			if reConstraint.MatchString(s) {
				store.Upsert(Anchor{Kind: KindConstraint, Value: s, Salience: 1.0, Source: m.ID})
			}
			if reDecision.MatchString(s) {
				why := ""
				if loc := reWhy.FindStringIndex(s); loc != nil {
					why = strings.TrimSpace(s[loc[0]:])
				}
				store.Upsert(Anchor{Kind: KindDecision, Value: s, Why: why, Salience: 0.9, Source: m.ID})
			}
			if rePreference.MatchString(s) {
				store.Upsert(Anchor{Kind: KindPreference, Value: s, Salience: 0.7, Source: m.ID})
			}
			// Durable entities are easy to lose in abstractive summaries.
			if p := rePath.FindString(s); p != "" {
				store.Upsert(Anchor{Kind: KindFact, Value: "path: " + p, Salience: 0.85, Source: m.ID})
			}
			if id := reID.FindString(s); id != "" {
				store.Upsert(Anchor{Kind: KindFact, Value: "id: " + id, Salience: 0.8, Source: m.ID})
			}
			if reErr.MatchString(s) && (rePath.MatchString(s) || reID.MatchString(s)) {
				store.Upsert(Anchor{Kind: KindFact, Value: s, Salience: 0.8, Source: m.ID})
			}
		}
	}
	return store
}

var reSplitSentences = regexp.MustCompile(`[。！？!?\n]+`)

// splitSentences breaks text on sentence/line boundaries. It deliberately does
// NOT split on the ASCII period ('.') so that file paths (node.exe), version
// numbers (22.22.2) and dotted identifiers survive intact for fact extraction.
func splitSentences(s string) []string {
	return reSplitSentences.Split(s, -1)
}

// firstSentence returns the first non-empty sentence of s.
func firstSentence(s string) string {
	for _, p := range splitSentences(s) {
		if t := strings.TrimSpace(p); t != "" {
			return t
		}
	}
	return strings.TrimSpace(s)
}
