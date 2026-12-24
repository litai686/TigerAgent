package agent

import (
	"testing"

	"github.com/tigerAgent/tigerAgent/internal/llm"
)

func TestContextLimit_SmallWindowRatio(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name  string
		cw    int64
		ratio float64
	}{
		{"small window 65536", 65536, smallContextLimitRatio},
		{"small window 32768", 32768, smallContextLimitRatio},
		{"normal window 200000", 200000, contextLimitRatio},
	}
	for _, tc := range cases {
		want := int64(float64(tc.cw) * tc.ratio)
		if got := contextLimit(tc.cw); got != want {
			t.Fatalf("%s: contextLimit(%d) = %d, want %d", tc.name, tc.cw, got, want)
		}
	}
	if got, want := contextLimit(0), contextLimit(65536); got != want {
		t.Fatalf("contextLimit(0) = %d, want %d", got, want)
	}
}

func TestCrossTurnAnchorCompensation(t *testing.T) {
	t.Parallel()
	userPrompt := "please continue with the remaining work"
	assistantReply := "here is the long final answer from the previous turn"
	messages := []llm.Message{
		{Role: llm.RoleUser, RawText: "original task"},
		{Role: llm.RoleAssistant, RawText: "intermediate step"},
		{Role: llm.RoleTool, RawText: "tool result"},
		{Role: llm.RoleAssistant, RawText: assistantReply},
		{Role: llm.RoleUser, RawText: userPrompt},
	}
	want := approxTokenCount(userPrompt) + approxTokenCount(assistantReply)
	if got := crossTurnAnchorCompensation(messages); got != want {
		t.Fatalf("crossTurnAnchorCompensation = %d, want %d", got, want)
	}
}

func TestCrossTurnAnchorCompensation_Edges(t *testing.T) {
	t.Parallel()
	userPrompt := "first ever prompt"
	messages := []llm.Message{{Role: llm.RoleUser, RawText: userPrompt}}
	if got, want := crossTurnAnchorCompensation(messages), approxTokenCount(userPrompt); got != want {
		t.Fatalf("crossTurnAnchorCompensation(user only) = %d, want %d", got, want)
	}
	if got := crossTurnAnchorCompensation(nil); got != 0 {
		t.Fatalf("crossTurnAnchorCompensation(nil) = %d, want 0", got)
	}
}
