package backup

import (
	"reflect"
	"strings"
	"testing"
)

// The proof is built from manifest fields read by their JSON key. A key that no
// longer exists would read as "not recorded" for every backup, and retention
// would take that for a complete, self-contained archive.
func TestRecoveryManifestFieldsAreManifestKeys(t *testing.T) {
	manifestKeys := map[string]bool{}
	manifestType := reflect.TypeOf(Manifest{})
	for i := 0; i < manifestType.NumField(); i++ {
		key, _, _ := strings.Cut(manifestType.Field(i).Tag.Get("json"), ",")
		manifestKeys[key] = true
	}

	for _, field := range recoveryManifestFields {
		if !manifestKeys[field] {
			t.Errorf("%q is not a key the manifest writes", field)
		}
	}
}

func proofHolding(strength proofStrength, wholeWorkload bool, holdings ...string) recoveryProof {
	proof := recoveryProof{strength: strength, wholeWorkload: wholeWorkload, holdings: map[string]bool{}}
	for _, holding := range holdings {
		proof.holdings[holding] = true
	}
	return proof
}

func TestWhatCanReplaceWhat(t *testing.T) {
	const config, data = holdingMountPrefix + "/config", holdingMountPrefix + "/data"
	cases := []struct {
		name        string
		kept, older recoveryProof
		want        bool
	}{
		{"a whole-workload backup replaces another", proofHolding(contentProven, true, config), proofHolding(contentProven, true, config, data), true},
		{"a whole-workload backup replaces a partial one", proofHolding(contentProven, true, config, data), proofHolding(contentProven, false, config), true},
		{"a partial backup does not replace one holding more", proofHolding(contentProven, false, config), proofHolding(contentProven, true, config, data), false},
		{"a partial backup replaces one it fully covers", proofHolding(contentProven, false, config, data), proofHolding(contentProven, true, config), true},
		{"two partial backups holding different things", proofHolding(contentProven, false, config), proofHolding(contentProven, false, data), false},
		{"custody does not replace a read-back backup", proofHolding(custodyProven, true, config), proofHolding(contentProven, true, config), false},
		{"a read-back backup replaces custody", proofHolding(contentProven, true, config), proofHolding(custodyProven, true, config), true},
		{"custody replaces custody", proofHolding(custodyProven, true, config), proofHolding(custodyProven, true, config), true},
		{"an unproven backup replaces nothing", proofHolding(unproven, true, config, data), proofHolding(custodyProven, false), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.kept.canReplace(tc.older); got != tc.want {
				t.Errorf("canReplace = %v, want %v", got, tc.want)
			}
		})
	}
}

// A dump of chosen databases does not hold what a dump of the whole server does.
func TestDatabaseHoldingsTellASubsetFromTheWholeServer(t *testing.T) {
	wholeServer := holdingsOf(&Manifest{Databases: []DBDump{{Service: "db", Engine: "postgres"}}})
	subset := holdingsOf(&Manifest{Databases: []DBDump{{Service: "db", Engine: "postgres", Databases: []string{"wiki", "app"}}}})
	sameSubsetReordered := holdingsOf(&Manifest{Databases: []DBDump{{Service: "db", Engine: "postgres", Databases: []string{"app", "wiki"}}}})

	if reflect.DeepEqual(wholeServer, subset) {
		t.Errorf("a subset dump reads as the whole server: %v", subset)
	}
	if !reflect.DeepEqual(subset, sameSubsetReordered) {
		t.Errorf("the same databases in another order read as different holdings: %v vs %v", subset, sameSubsetReordered)
	}
}
