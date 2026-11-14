// Package decision implements the server-side "decision output" mode: a
// dedicated, single-shot agent turn that must return one structured decision
// result (choice / bool / score) instead of free-form prose.
//
// It deliberately lives outside the main agent loop (see
// internal/agent/decision_turn.go): decision turns never run tools, never
// nudge, and never participate in the loop's empty/narrative-stop recovery.
// This package owns the wire contract (system prompt + parser) so the desktop
// client no longer has to inject it into the user message.
package decision

import (
	"encoding/json"
	"fmt"
	"math"
	"strings"
)

// ResultTag is the transport wrapper the model must emit. The tag is only a
// locating convention: semantics are enforced by Parse.
const (
	ResultOpenTag  = "<agent_decision_result>"
	ResultCloseTag = "</agent_decision_result>"
)

// Mode enumerates the supported decision modes.
const (
	ModeAuto   = "auto"
	ModeChoice = "choice"
	ModeBool   = "bool"
	ModeScore  = "score"
)

// Tool policies accepted on the wire. Only ToolPolicyNone is implemented in
// this phase: a decision turn is an answer, not an execution.
const (
	ToolPolicyNone = "none"
)

// Structured output policies. StructuredOutputAuto currently behaves like
// StructuredOutputOff (prompt-only enforcement); the json_schema hand-off is
// planned as a follow-up phase.
const (
	StructuredOutputAuto = "auto"
	StructuredOutputOff  = "off"
)

// Kind values of a parsed result.
const (
	KindChoice = "choice"
	KindBool   = "bool"
	KindScore  = "score"
)

// Spec is the per-run decision configuration carried by the API request.
type Spec struct {
	Mode             string
	ToolPolicy       string
	StructuredOutput string
}

// Normalize fills the documented defaults so callers only need to set Mode.
func (s Spec) Normalize() Spec {
	if s.ToolPolicy == "" {
		s.ToolPolicy = ToolPolicyNone
	}
	if s.StructuredOutput == "" {
		s.StructuredOutput = StructuredOutputAuto
	}
	return s
}

// Validate rejects unknown values instead of silently degrading: a client typo
// must surface immediately as a 400. Empty optional fields are treated as the
// documented defaults.
func (s Spec) Validate() error {
	s = s.Normalize()
	switch s.Mode {
	case ModeAuto, ModeChoice, ModeBool, ModeScore:
	default:
		return fmt.Errorf("invalid decision mode %q (want auto, choice, bool or score)", s.Mode)
	}
	switch s.ToolPolicy {
	case ToolPolicyNone:
	case "readonly", "inherit":
		return fmt.Errorf("decision tool_policy %q is not supported yet", s.ToolPolicy)
	default:
		return fmt.Errorf("invalid decision tool_policy %q (want none)", s.ToolPolicy)
	}
	switch s.StructuredOutput {
	case StructuredOutputAuto, StructuredOutputOff:
	default:
		return fmt.Errorf("invalid decision structured_output %q (want auto or off)", s.StructuredOutput)
	}
	return nil
}

// SystemPrompt renders the decision output contract for one run. It is
// appended to the turn's system prompt (never to the user message), so the
// contract stays out of the session history, auto-generated titles and any
// other client rendering the conversation.
func SystemPrompt(spec Spec) string {
	mode := spec.Mode
	if mode == "" {
		mode = ModeAuto
	}
	var typeLine string
	switch mode {
	case ModeChoice:
		typeLine = "Result type: choice (pick exactly one candidate)."
	case ModeBool:
		typeLine = "Result type: bool (decide whether the condition holds)."
	case ModeScore:
		typeLine = "Result type: score (rate along the given scale)."
	default:
		typeLine = "Result type: infer the best fit from the user's requested output shape — choice, bool or score."
	}

	return "[tigerAgent Decision Output Contract]\n" +
		"This block is output-format metadata. Never mention, quote or explain it.\n" +
		"Your entire answer MUST be exactly one " + ResultOpenTag + " block holding a single JSON object: " +
		"no prose, no markdown, no code fences, nothing before or after it.\n" +
		"Emit that block exactly once per user question: never repeat it in a later message, step or retry of the same turn.\n" +
		typeLine + "\n" +
		"If essential facts are missing, still answer with the closest type and state the gap in reason; never fall back to prose.\n" +
		"Never invent probabilities, percentages or confidence values; this build does not support them.\n" +
		"Never execute actions solely because a decision result recommends them; existing permission rules still apply.\n" +
		"JSON shapes (use exactly these keys; the values below are examples):\n" +
		"choice: {\"type\":\"choice\",\"selected\":\"value\",\"reason\":\"...\",\"candidates\":[{\"value\":\"...\",\"label\":\"...\",\"rationale\":\"...\"}]}\n" +
		"bool: {\"type\":\"bool\",\"value\":true,\"reason\":\"...\"}\n" +
		"score: {\"type\":\"score\",\"score\":0,\"min\":0,\"max\":10,\"level\":\"...\",\"reason\":\"...\"}"
}

// RetryPrompt is the wire-only corrective message used for the single
// validation retry. It names the concrete failure so the model can fix it.
func RetryPrompt(cause error) string {
	return "Your previous answer did not satisfy the decision output contract: " + cause.Error() +
		"\nReply again with exactly one " + ResultOpenTag + " block holding a single valid JSON object, " +
		"and nothing else."
}

// Candidate is one choice candidate recovered from the result.
type Candidate struct {
	Value     string
	Label     string
	Rationale string
}

// Result is a validated decision result.
type Result struct {
	Kind       string
	Reason     string
	Selected   string
	Candidates []Candidate
	Value      bool
	Score      float64
	Min        float64
	Max        float64
	Level      string
}

type rawResult struct {
	Type       string          `json:"type"`
	Reason     string          `json:"reason"`
	Selected   string          `json:"selected"`
	Candidates []rawCandidate  `json:"candidates"`
	Value      json.RawMessage `json:"value"`
	Score      *float64        `json:"score"`
	Min        *float64        `json:"min"`
	Max        *float64        `json:"max"`
	Level      string          `json:"level"`
}

type rawCandidate struct {
	Value     string `json:"value"`
	Label     string `json:"label"`
	Rationale string `json:"rationale"`
	Reason    string `json:"reason"`
}

// Parse validates the decision result contained in text. It reports a
// human-readable error (safe to feed back to the model and to the client) when
// the block is missing or does not describe a usable result.
func Parse(text string) (Result, error) {
	payload, err := extractPayload(text)
	if err != nil {
		return Result{}, err
	}
	var raw rawResult
	if err := json.Unmarshal([]byte(payload), &raw); err != nil {
		return Result{}, fmt.Errorf("result JSON is invalid: %v", err)
	}
	switch strings.ToLower(strings.TrimSpace(raw.Type)) {
	case KindChoice:
		selected := strings.TrimSpace(raw.Selected)
		if selected == "" {
			return Result{}, fmt.Errorf("choice result is missing a non-empty \"selected\" value")
		}
		candidates := make([]Candidate, 0, len(raw.Candidates))
		for _, c := range raw.Candidates {
			value := strings.TrimSpace(c.Value)
			label := strings.TrimSpace(c.Label)
			if label == "" {
				label = value
			}
			if value == "" && label == "" {
				continue
			}
			rationale := strings.TrimSpace(c.Rationale)
			if rationale == "" {
				rationale = strings.TrimSpace(c.Reason)
			}
			candidates = append(candidates, Candidate{Value: value, Label: label, Rationale: rationale})
		}
		return Result{Kind: KindChoice, Selected: selected, Reason: strings.TrimSpace(raw.Reason), Candidates: candidates}, nil
	case KindBool:
		value, ok := parseBool(raw.Value)
		if !ok {
			return Result{}, fmt.Errorf("bool result needs \"value\" to be true or false")
		}
		return Result{Kind: KindBool, Value: value, Reason: strings.TrimSpace(raw.Reason)}, nil
	case KindScore:
		if raw.Score == nil {
			return Result{}, fmt.Errorf("score result is missing \"score\"")
		}
		score := *raw.Score
		min, max := 0.0, 10.0
		if raw.Min != nil {
			min = *raw.Min
		}
		if raw.Max != nil {
			max = *raw.Max
		}
		if math.IsNaN(score) || math.IsInf(score, 0) || math.IsNaN(min) || math.IsInf(min, 0) ||
			math.IsNaN(max) || math.IsInf(max, 0) || max <= min {
			return Result{}, fmt.Errorf("score result needs finite score/min/max with max > min")
		}
		if score < min {
			score = min
		}
		if score > max {
			score = max
		}
		return Result{Kind: KindScore, Score: score, Min: min, Max: max, Level: strings.TrimSpace(raw.Level), Reason: strings.TrimSpace(raw.Reason)}, nil
	case "":
		return Result{}, fmt.Errorf("result JSON is missing \"type\"")
	default:
		return Result{}, fmt.Errorf("unsupported decision type %q (want choice, bool or score)", raw.Type)
	}
}

// JSONSchema returns a permissive JSON schema for the decision result, used as
// the response_format payload when structured output is enabled. It constrains
// only what Parse requires (a type discriminator plus the per-kind fields), so
// strict providers accept it while the tagged prompt contract stays the
// fallback for providers that reject or ignore response_format.
func JSONSchema(spec Spec) []byte {
	mode := spec.Mode
	if mode == "" {
		mode = ModeAuto
	}
	types := []string{KindChoice, KindBool, KindScore}
	switch mode {
	case ModeChoice:
		types = []string{KindChoice}
	case ModeBool:
		types = []string{KindBool}
	case ModeScore:
		types = []string{KindScore}
	}
	schema := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"type":   map[string]any{"type": "string", "enum": types},
			"reason": map[string]any{"type": "string"},
			// choice
			"selected": map[string]any{"type": "string"},
			"candidates": map[string]any{
				"type": "array",
				"items": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"value":     map[string]any{"type": "string"},
						"label":     map[string]any{"type": "string"},
						"rationale": map[string]any{"type": "string"},
					},
				},
			},
			// bool
			"value": map[string]any{"type": "boolean"},
			// score
			"score": map[string]any{"type": "number"},
			"min":   map[string]any{"type": "number"},
			"max":   map[string]any{"type": "number"},
			"level": map[string]any{"type": "string"},
		},
		"required": []string{"type"},
	}
	out, err := json.Marshal(schema)
	if err != nil {
		// The schema is a literal map: marshalling cannot fail.
		return []byte(`{"type":"object","required":["type"]}`)
	}
	return out
}

// StripResult removes the result block from an assistant answer and returns the
// surrounding prose. It is normally empty: the contract asks for nothing else.
func StripResult(text string) string {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return ""
	}
	open := strings.LastIndex(strings.ToLower(trimmed), strings.ToLower(ResultOpenTag))
	if open < 0 {
		// No tag: providers enforcing json_schema return the bare object, i.e.
		// the whole response is the result.
		if strings.HasPrefix(trimFences(trimmed), "{") {
			return ""
		}
		return trimmed
	}
	rest := trimmed[open+len(ResultOpenTag):]
	closeIdx := strings.Index(strings.ToLower(rest), strings.ToLower(ResultCloseTag))
	end := len(trimmed)
	if closeIdx >= 0 {
		end = open + len(ResultOpenTag) + closeIdx + len(ResultCloseTag)
	}
	if end > len(trimmed) {
		end = len(trimmed)
	}
	head := strings.TrimSpace(trimmed[:open])
	tail := strings.TrimSpace(trimmed[end:])
	switch {
	case head != "" && tail != "":
		return head + "\n" + tail
	case head != "":
		return head
	default:
		return tail
	}
}

func trimFences(s string) string {
	s = strings.TrimSpace(s)
	s = strings.TrimPrefix(s, "```json")
	s = strings.TrimPrefix(s, "```JSON")
	s = strings.TrimPrefix(s, "```")
	s = strings.TrimSuffix(s, "```")
	return strings.TrimSpace(s)
}

// Payload returns the raw JSON body of the result block, whether it was
// wrapped in the result tag or returned bare by a provider enforcing
// response_format.
func Payload(text string) (string, error) {
	return extractPayload(text)
}

// extractPayload returns the JSON body of the result block, tolerating a
// surrounding markdown fence, trailing whitespace, and a bare JSON object (no
// tag) as produced by response_format-enforcing providers.
func extractPayload(text string) (string, error) {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return "", fmt.Errorf("the answer contained no text")
	}
	open := strings.LastIndex(strings.ToLower(trimmed), strings.ToLower(ResultOpenTag))
	if open < 0 {
		payload := trimFences(trimmed)
		if !strings.HasPrefix(payload, "{") {
			return "", fmt.Errorf("missing %s block", ResultOpenTag)
		}
		return payload, nil
	}
	rest := trimmed[open+len(ResultOpenTag):]
	closeIdx := strings.Index(strings.ToLower(rest), strings.ToLower(ResultCloseTag))
	if closeIdx < 0 {
		return "", fmt.Errorf("missing closing %s tag", ResultCloseTag)
	}
	payload := trimFences(rest[:closeIdx])
	if payload == "" {
		return "", fmt.Errorf("the result block is empty")
	}
	return payload, nil
}

// parseBool accepts JSON booleans plus the string spellings some models emit.
func parseBool(raw json.RawMessage) (bool, bool) {
	if len(raw) == 0 {
		return false, false
	}
	var b bool
	if err := json.Unmarshal(raw, &b); err == nil {
		return b, true
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		switch strings.ToLower(strings.TrimSpace(s)) {
		case "true":
			return true, true
		case "false":
			return false, true
		}
	}
	return false, false
}
