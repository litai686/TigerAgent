package agent

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestStepCapError locks the exhaustion decision: errStepCap fires only when
// the loop budget is fully spent AND no more specific terminal signal applies.
func TestStepCapError(t *testing.T) {
	t.Parallel()

	sentinel := errors.New("some other terminal error")

	t.Run("natural exhaustion surfaces errStepCap", func(t *testing.T) {
		err := stepCapError(maxAgentSteps, nil, false, nil)
		require.ErrorIs(t, err, errStepCap)
	})

	t.Run("explicit exits below the cap are not a step cap", func(t *testing.T) {
		// endTurn / stopTurn / hard tool failure / repeat loop all break with
		// stepIdx still under the budget.
		assert.NoError(t, stepCapError(maxAgentSteps-1, nil, false, nil))
		assert.NoError(t, stepCapError(1, nil, false, nil))
	})

	t.Run("a pre-existing loop error wins", func(t *testing.T) {
		// e.g. output degradation exhausted its nudge budget on the final step.
		err := stepCapError(maxAgentSteps, sentinel, false, nil)
		assert.NoError(t, err)
	})

	t.Run("summarize hand-off is not a step cap", func(t *testing.T) {
		err := stepCapError(maxAgentSteps, nil, true, nil)
		assert.NoError(t, err)
	})

	t.Run("cancelled context is not a step cap", func(t *testing.T) {
		err := stepCapError(maxAgentSteps, nil, false, context.Canceled)
		assert.NoError(t, err)
	})
}

// TestErrStepCapCarriesClassifierToken guards the stable "max_steps_reached"
// token that desktop / TUI frontends match on to render the continue prompt.
func TestErrStepCapCarriesClassifierToken(t *testing.T) {
	t.Parallel()
	require.Contains(t, errStepCap.Error(), "max_steps_reached")
}
