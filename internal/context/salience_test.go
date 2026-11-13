package context

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tigerAgent/tigerAgent/internal/message"
)

func msg(role message.MessageRole, text string) message.Message {
	id := text
	if len(id) > 6 {
		id = id[:6]
	}
	return message.Message{
		ID:   "m-" + id,
		Role: role,
		Parts: []message.ContentPart{
			message.TextContent{Text: text},
		},
	}
}

func TestRuleExtractorFindsConstraintsAndGoals(t *testing.T) {
	msgs := []message.Message{
		msg(message.User, "Build a CLI tool. 你必须先备份再删除个人文件，禁止直接用 rm -rf。"),
		msg(message.Assistant, "Understood. 我们决定采用五轨上下文架构，因为要抗关键信息丢失。"),
		msg(message.User, "路径在 C:/Users/admin/.workbuddy/binaries/node/versions/22.22.2/node.exe。"),
	}
	store := RuleExtractor{}.Extract(msgs)
	t.Logf("anchors now: %#v", store.All())

	var hasGoal, hasConstraint, hasDecision, hasPath bool
	for _, a := range store.All() {
		switch a.Kind {
		case KindGoal:
			hasGoal = true
		case KindConstraint:
			hasConstraint = true
			require.Contains(t, a.Value, "禁止")
		case KindDecision:
			hasDecision = true
			require.Contains(t, a.Why, "因为")
		case KindFact:
			if strings.Contains(a.Value, "node.exe") {
				hasPath = true
			}
		}
	}
	require.True(t, hasGoal, "first user message should become a goal")
	require.True(t, hasConstraint, "constraint sentence should be extracted")
	require.True(t, hasDecision, "decision sentence should be extracted with a why")
	require.True(t, hasPath, "file path should be extracted as a fact")
}

func TestRuleExtractorNoFalseDecision(t *testing.T) {
	// "use" alone must not be promoted to a decision; only explicit choice
	// words should.
	msgs := []message.Message{
		msg(message.Assistant, "You can use the tool to read the file."),
	}
	store := RuleExtractor{}.Extract(msgs)
	for _, a := range store.All() {
		require.NotEqual(t, KindDecision, a.Kind, "plain 'use' must not become a decision")
	}
}
