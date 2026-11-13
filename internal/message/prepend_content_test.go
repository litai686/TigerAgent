package message

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestPrependContentInsertsAtFront(t *testing.T) {
	m := Message{}
	m.AppendContent("world")
	m.PrependContent("hello ")
	require.Equal(t, "hello world", m.Content().Text)
}

func TestPrependContentOnEmptyMessage(t *testing.T) {
	m := Message{}
	m.PrependContent("first")
	require.Equal(t, "first", m.Content().Text)
	require.Len(t, m.Parts, 1)
}

func TestPrependContentPreservesOtherParts(t *testing.T) {
	m := Message{}
	m.AppendContent("body")
	m.AddToolCall(ToolCall{ID: "c1", Name: "bash"})
	m.PrependContent("lead ")
	require.Equal(t, "lead body", m.Content().Text)
	require.Len(t, m.ToolCalls(), 1)
	require.Equal(t, "c1", m.ToolCalls()[0].ID)
}
