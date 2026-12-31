package api

import (
	"testing"

	"dockback/internal/store"
)

// FIX-062, as the scheduler and the retention sweep see it: every member of a
// cluster gets the cluster's retention and destinations, however its own row
// spells the cluster's name.
func TestEveryMemberOfAClusterGetsItsEffectivePolicy(t *testing.T) {
	st := testStore(t)
	s := &Server{store: st}
	registered, err := st.EnsureCluster("Prod")
	if err != nil {
		t.Fatal(err)
	}
	// One member spelled as the registry spells it, one as an older version left it.
	for id, spelled := range map[string]string{"n1": "Prod", "n2": "prod"} {
		if err := st.UpsertNode(&store.Node{ID: id, Name: id, Transport: "local", Cluster: spelled}); err != nil {
			t.Fatal(err)
		}
	}
	override := store.PolicyOverride{OverrideRetention: true, Generations: 30, OverrideDestinations: true, Destinations: []string{"d1"}}
	if err := st.SetPolicyOverride(store.ClusterScope(registered), override); err != nil {
		t.Fatal(err)
	}

	for _, node := range []string{"n1", "n2"} {
		effective := s.effectivePolicy(node)
		if effective.Generations != 30 || len(effective.Destinations) != 1 || effective.Destinations[0] != "d1" {
			t.Errorf("%s: generations=%d destinations=%v, want the cluster's 30 and [d1]", node, effective.Generations, effective.Destinations)
		}
	}

	// A node's own override still wins over its cluster's.
	if err := st.SetPolicyOverride(store.NodeScope("n2"), store.PolicyOverride{OverrideRetention: true, Generations: 5}); err != nil {
		t.Fatal(err)
	}
	if own := s.effectivePolicy("n2"); own.Generations != 5 || len(own.Destinations) != 1 {
		t.Errorf("a node override must still apply over the cluster's: %+v", own)
	}
}
