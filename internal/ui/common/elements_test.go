package common

import (
	"strings"
	"testing"

	"github.com/admAgent/admAgent/internal/ui/styles"
	"github.com/charmbracelet/x/ansi"
	"github.com/stretchr/testify/require"
)

func TestFormatTokensAndCostPrefixesEstimatedUsage(t *testing.T) {
	t.Parallel()

	sty := styles.CharmtonePantera()

	rendered := formatTokensAndCost(&sty, 120, 1000, 0, true)
	actual := ansi.Strip(rendered)

	require.Contains(t, actual, "120 / 1K")
	require.Contains(t, actual, "~")
	require.True(t, strings.Contains(rendered, sty.ModelInfo.EstimatedUsagePrefix.Render("~")))
}

func TestModelInfoDoesNotDuplicateProvider(t *testing.T) {
	t.Parallel()

	sty := styles.CharmtonePantera()
	rendered := ModelInfo(&sty, "gpt-4", "OpenAI", "", nil, 100)
	actual := ansi.Strip(rendered)

	// The provider name should appear exactly once, regardless of the
	// active language (the "via" prefix is localized).
	require.Equal(t, 1, strings.Count(actual, "OpenAI"))
}

func TestFormatTokensAndCostOmitsEstimatedPrefix(t *testing.T) {
	t.Parallel()

	sty := styles.CharmtonePantera()

	actual := ansi.Strip(formatTokensAndCost(&sty, 120, 1000, 0, false))

	require.Contains(t, actual, "120 / 1K")
	require.NotContains(t, actual, "~")
}
