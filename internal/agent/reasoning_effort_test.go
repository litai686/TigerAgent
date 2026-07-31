package agent

import (
	"testing"

	"github.com/admAgent/admAgent/internal/config"
)

func reasoningModel(selected, defaultEffort string, levels []string, canReason bool) Model {
	return Model{
		ModelInfo: config.ModelInfo{
			CanReason:              canReason,
			DefaultReasoningEffort: defaultEffort,
			ReasoningLevels:        levels,
		},
		ModelCfg: config.SelectedModel{ReasoningEffort: selected},
	}
}

// TestEffectiveReasoningEffort covers the selection/fallback chain, including
// backward compatibility with the legacy stored values "" and "auto" that
// older ADM frontends wrote (both must behave as "not selected").
func TestEffectiveReasoningEffort(t *testing.T) {
	t.Parallel()
	std := []string{"low", "medium", "high"}

	cases := []struct {
		name string
		m    Model
		want string
	}{
		{"non-reasoning model always empty", reasoningModel("high", "medium", std, false), ""},
		{"user selection wins", reasoningModel("high", "medium", std, true), "high"},
		{"legacy empty falls back to model default", reasoningModel("", "low", std, true), "low"},
		{"legacy auto falls back to model default", reasoningModel("auto", "low", std, true), "low"},
		{"no selection no default prefers medium", reasoningModel("", "", std, true), "medium"},
		{"no medium in levels takes first", reasoningModel("", "", []string{"minimal", "max"}, true), "minimal"},
		{"selection outside levels rejected", reasoningModel("high", "", []string{"minimal", "max"}, true), "minimal"},
		{"no levels accepts standard selection", reasoningModel("high", "", nil, true), "high"},
		{"no levels no selection omits parameter", reasoningModel("", "", nil, true), ""},
		{"no levels legacy auto omits parameter", reasoningModel("auto", "", nil, true), ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := effectiveReasoningEffort(tc.m); got != tc.want {
				t.Fatalf("effectiveReasoningEffort() = %q, want %q", got, tc.want)
			}
		})
	}
}
