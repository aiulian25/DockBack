package dockercli

import "testing"

// The names are written out, and not built from the drill's own constants. A
// catalog that holds policy under a drill's name was written by an earlier
// build, and this is what that build named the container.
func TestADrillsNameIsToldFromEveryOtherName(t *testing.T) {
	names := []struct {
		name      string
		isADrills bool
		whatItIs  string
	}{
		{"dockback-drill-0123456789ab", true, "what a drill names its container"},
		{"dockback-drill-ffffffffffff", true, "what a drill names its container, in letters only"},
		{"dockback-drill-sergeant", false, "a container of the operator's own that begins the same way"},
		{"dockback-drill-", false, "the beginning alone"},
		{"dockback-drill-0123456789", false, "shorter than a drill's"},
		{"dockback-drill-0123456789abcd", false, "longer than a drill's"},
		{"dockback-drill-0123456789zz", false, "the right length, and not what a drill appends"},
		{"dockback-drill-0123456789AB", false, "in capitals, which a drill never writes"},
		{"my-dockback-drill-0123456789ab", false, "a drill's name inside a longer one"},
		{"web", false, "an ordinary name"},
		{"", false, "no name"},
	}
	for _, named := range names {
		if IsDrillContainerName(named.name) != named.isADrills {
			t.Errorf("%q is %s: a drill's name = %v, want %v", named.name, named.whatItIs, !named.isADrills, named.isADrills)
		}
	}
}
