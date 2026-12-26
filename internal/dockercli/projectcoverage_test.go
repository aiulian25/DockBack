package dockercli

import "testing"

func TestProjectEntrySizesKeepsNamesAndCountsOnlyFilePayload(t *testing.T) {
	names := []string{"folder", "small file.toml", "link"}
	sizes, err := projectEntrySizes(names, "4096 41ed\n17 81a4\n90 a1ff\n")
	if err != nil || sizes["folder"] != 0 || sizes["small file.toml"] != 17 || sizes["link"] != 0 {
		t.Fatalf("sizes=%v err=%v", sizes, err)
	}
	for _, broken := range []string{"4096 41ed\n", "4096 41ed\n-1 81a4\n90 a1ff\n", "4096 41ed\n17 unknown\n90 a1ff\n"} {
		if _, err := projectEntrySizes(names, broken); err == nil {
			t.Fatalf("incomplete measurement accepted: %q", broken)
		}
	}
}
