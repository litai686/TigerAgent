package context

import (
	"regexp"
	"strings"

	"github.com/tigerAgent/tigerAgent/internal/message"
)

type Extractor interface {
	Extract(msgs []message.Message) *AnchorStore
}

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

func splitSentences(s string) []string {
	return reSplitSentences.Split(s, -1)
}

func firstSentence(s string) string {
	for _, p := range splitSentences(s) {
		if t := strings.TrimSpace(p); t != "" {
			return t
		}
	}
	return strings.TrimSpace(s)
}
