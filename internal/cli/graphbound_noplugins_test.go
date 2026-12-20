package cli

import "testing"

func TestGraphBoundWithoutPluginsWalkedSelectsWhatSelectorsSelect(t *testing.T) {
	t.Parallel()

	graphBoundEquivalence(t, false, 0, graphBoundHalf)
}
