package cli

import "testing"

func TestGraphBoundWithoutPluginsWalkedSelectsWhatSelectorsSelectLater(t *testing.T) {
	t.Parallel()

	graphBoundEquivalence(t, false, graphBoundHalf, len(graphBoundChanges()))
}
