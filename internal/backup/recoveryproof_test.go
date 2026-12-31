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
	const wholeServerDump, subsetDump = holdingDatabasePrefix + "db/postgres", holdingDatabasePrefix + "db/postgres/app/wiki"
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
		// MOD-007, DBC-001 scope: every mount is not everything. The last backup
		// that holds a dump, an export, a bundled image or the project's files
		// stays until a newer one holds that kind too.
		{"every mount but no dump does not replace the last dump", proofHolding(contentProven, true, config, data), proofHolding(contentProven, true, config, data, wholeServerDump), false},
		{"every mount and a dump replaces an older dump", proofHolding(contentProven, true, config, wholeServerDump), proofHolding(contentProven, true, config, data, wholeServerDump), true},
		{"every mount and a dump of other databases replaces an older dump", proofHolding(contentProven, true, config, subsetDump), proofHolding(contentProven, true, config, wholeServerDump), true},
		{"a partial backup with a dump of other databases does not", proofHolding(contentProven, false, config, subsetDump), proofHolding(contentProven, true, config, wholeServerDump), false},
		{"every mount but no export does not replace the last export", proofHolding(contentProven, true, config), proofHolding(contentProven, true, config, holdingAppExport), false},
		{"every mount but no bundled image does not replace the last one", proofHolding(contentProven, true, config), proofHolding(contentProven, true, config, holdingBundledImage), false},
		{"every mount but no project files does not replace the last copy", proofHolding(contentProven, true, config), proofHolding(contentProven, true, config, holdingProjectFiles), false},
		{"every mount and each of those kinds replaces it", proofHolding(contentProven, true, config, wholeServerDump, holdingAppExport, holdingBundledImage, holdingProjectFiles), proofHolding(contentProven, true, config, data, subsetDump, holdingAppExport, holdingBundledImage, holdingProjectFiles), true},
		{"a dump alone does not stand in for an export", proofHolding(contentProven, true, config, wholeServerDump), proofHolding(contentProven, true, config, holdingAppExport), false},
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

func TestTheProjectsOwnFilesAreAHolding(t *testing.T) {
	cases := []struct {
		what     string
		manifest *Manifest
		want     bool
	}{
		{"the operator's compose file", &Manifest{HasOriginalCompose: true}, true},
		{"files of the project folder", &Manifest{ProjectFolder: &ProjectFolderRef{Entries: 3}}, true},
		{"a project folder recorded with nothing in it", &Manifest{ProjectFolder: &ProjectFolderRef{Mode: "755"}}, false},
		{"neither", &Manifest{Volumes: []VolumeRef{{Destination: "/data"}}}, false},
	}
	for _, c := range cases {
		if got := holdingsOf(c.manifest)[holdingProjectFiles]; got != c.want {
			t.Errorf("%s: held = %v, want %v", c.what, got, c.want)
		}
	}
}
