package decision

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestSpecValidate(t *testing.T) {
	t.Parallel()

	valid := []Spec{
		{Mode: ModeAuto},
		{Mode: ModeChoice, ToolPolicy: ToolPolicyNone, StructuredOutput: StructuredOutputOff},
		{Mode: ModeBool, ToolPolicy: ToolPolicyNone, StructuredOutput: StructuredOutputAuto},
		{Mode: ModeScore},
	}
	for _, spec := range valid {
		require.NoError(t, spec.Validate(), "spec %+v must be accepted", spec)
	}

	invalid := []Spec{
		{Mode: "noul"},
		{Mode: ""},
		{Mode: ModeBool, ToolPolicy: "readonly"},
		{Mode: ModeBool, ToolPolicy: "bogus"},
		{Mode: ModeBool, StructuredOutput: "always"},
	}
	for _, spec := range invalid {
		require.Error(t, spec.Validate(), "spec %+v must be rejected", spec)
	}
}

func TestSpecNormalizeFillsDefaults(t *testing.T) {
	t.Parallel()

	got := Spec{Mode: ModeChoice}.Normalize()
	require.Equal(t, ToolPolicyNone, got.ToolPolicy)
	require.Equal(t, StructuredOutputAuto, got.StructuredOutput)
	require.NoError(t, got.Validate())
}

func TestSystemPromptCoversContract(t *testing.T) {
	t.Parallel()

	auto := SystemPrompt(Spec{Mode: ModeAuto})
	require.Contains(t, auto, "[tigerAgent Decision Output Contract]")
	require.Contains(t, auto, ResultOpenTag)
	require.Contains(t, auto, "exactly once per user question")
	require.Contains(t, auto, "no prose, no markdown, no code fences")
	require.Contains(t, auto, `"type":"bool","value":true`)
	require.Contains(t, auto, `"type":"choice","selected"`)
	require.Contains(t, auto, `"type":"score","score"`)
	require.Contains(t, auto, "infer the best fit")

	require.Contains(t, SystemPrompt(Spec{Mode: ModeBool}), "Result type: bool")
	require.Contains(t, SystemPrompt(Spec{Mode: ModeChoice}), "Result type: choice")
	require.Contains(t, SystemPrompt(Spec{Mode: ModeScore}), "Result type: score")
	require.NotContains(t, SystemPrompt(Spec{Mode: ModeBool}), "Result type: choice")
	require.NotContains(t, SystemPrompt(Spec{Mode: ModeBool}), "infer the best fit")
}

func TestParseChoice(t *testing.T) {
	t.Parallel()

	res, err := Parse(`prose <agent_decision_result>{"type":"choice","selected":"approve","reason":"ok",` +
		`"candidates":[{"value":"approve","label":"批准"},{"value":"reject","label":"拒绝","rationale":"risky"}]}` +
		`</agent_decision_result> trailing`)
	require.NoError(t, err)
	require.Equal(t, KindChoice, res.Kind)
	require.Equal(t, "approve", res.Selected)
	require.Equal(t, "ok", res.Reason)
	require.Len(t, res.Candidates, 2)
	require.Equal(t, "批准", res.Candidates[0].Label)
	require.Equal(t, "risky", res.Candidates[1].Rationale)
}

func TestParseBool(t *testing.T) {
	t.Parallel()

	res, err := Parse(`<agent_decision_result>{"type":"bool","value":true,"reason":"robot"}</agent_decision_result>`)
	require.NoError(t, err)
	require.Equal(t, KindBool, res.Kind)
	require.True(t, res.Value)

	res, err = Parse("<agent_decision_result>```json\n{\"type\":\"bool\",\"value\":\"FALSE\"}\n```</agent_decision_result>")
	require.NoError(t, err)
	require.False(t, res.Value)

	_, err = Parse(`<agent_decision_result>{"type":"bool","reason":"no value"}</agent_decision_result>`)
	require.ErrorContains(t, err, "true or false")
}

func TestParseScoreClampsAndValidates(t *testing.T) {
	t.Parallel()

	res, err := Parse(`<agent_decision_result>{"type":"score","score":12,"min":0,"max":10,"level":"high"}</agent_decision_result>`)
	require.NoError(t, err)
	require.Equal(t, KindScore, res.Kind)
	require.Equal(t, 10.0, res.Score)

	_, err = Parse(`<agent_decision_result>{"type":"score","score":1,"min":5,"max":5}</agent_decision_result>`)
	require.ErrorContains(t, err, "max > min")
}

func TestParseLastBlockWins(t *testing.T) {
	t.Parallel()

	// A model that repeats the block: the final one is authoritative.
	res, err := Parse(`<agent_decision_result>{"type":"bool","value":false}</agent_decision_result>` +
		`<agent_decision_result>{"type":"bool","value":true}</agent_decision_result>`)
	require.NoError(t, err)
	require.True(t, res.Value)
}

func TestParseRejectsMalformed(t *testing.T) {
	t.Parallel()

	cases := map[string]string{
		"empty text":        "",
		"missing block":     "just prose",
		"unterminated tag":  "<agent_decision_result>{\"type\":\"bool\",\"value\":true}",
		"invalid json":      "<agent_decision_result>{not json}</agent_decision_result>",
		"missing type":      "<agent_decision_result>{\"value\":true}</agent_decision_result>",
		"unknown type":      "<agent_decision_result>{\"type\":\"noul\",\"reason\":\"x\"}</agent_decision_result>",
		"choice no target":  "<agent_decision_result>{\"type\":\"choice\",\"candidates\":[]}</agent_decision_result>",
		"empty result body": "<agent_decision_result>   </agent_decision_result>",
	}
	for name, text := range cases {
		_, err := Parse(text)
		require.Error(t, err, "case %q must fail", name)
	}
}

func TestParseBareJSONWithoutTag(t *testing.T) {
	t.Parallel()

	// Providers enforcing response_format return the bare object.
	res, err := Parse(`{"type":"bool","value":true,"reason":"bare"}`)
	require.NoError(t, err)
	require.Equal(t, KindBool, res.Kind)
	require.True(t, res.Value)

	res, err = Parse("```json\n{\"type\":\"score\",\"score\":7,\"min\":0,\"max\":10}\n```")
	require.NoError(t, err)
	require.Equal(t, KindScore, res.Kind)
	require.Equal(t, 7.0, res.Score)

	// Prose that merely contains a brace is still rejected.
	_, err = Parse("答案是 {不确定} 的")
	require.Error(t, err)
}

func TestStripResult(t *testing.T) {
	t.Parallel()

	cases := map[string]string{
		`<agent_decision_result>{"type":"bool","value":true}</agent_decision_result>`:        "",
		`开场白 <agent_decision_result>{"type":"bool","value":true}</agent_decision_result> 收尾`: "开场白\n收尾",
		`{"type":"bool","value":true}`: "",
		`普通回答`:                         "普通回答",
		``:                             "",
	}
	for input, want := range cases {
		require.Equal(t, want, StripResult(input), "input %q", input)
	}
}

func TestJSONSchema(t *testing.T) {
	t.Parallel()

	var auto map[string]any
	require.NoError(t, json.Unmarshal(JSONSchema(Spec{Mode: ModeAuto}), &auto))
	require.Equal(t, "object", auto["type"])
	props := auto["properties"].(map[string]any)
	require.ElementsMatch(t, []any{"choice", "bool", "score"}, props["type"].(map[string]any)["enum"])
	require.Equal(t, []any{"type"}, auto["required"])

	var boolOnly map[string]any
	require.NoError(t, json.Unmarshal(JSONSchema(Spec{Mode: ModeBool}), &boolOnly))
	require.Equal(t, []any{"bool"}, boolOnly["properties"].(map[string]any)["type"].(map[string]any)["enum"])
}

func TestRetryPromptNamesTheCause(t *testing.T) {
	t.Parallel()

	_, err := Parse("no block here")
	require.Error(t, err)
	prompt := RetryPrompt(err)
	require.Contains(t, prompt, "did not satisfy the decision output contract")
	require.Contains(t, prompt, ResultOpenTag)
	require.True(t, strings.Contains(prompt, "single valid JSON object"))
}
