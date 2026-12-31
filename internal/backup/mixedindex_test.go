package backup

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

// An index can carry a content hash for some files and not for others. The
// comparison checks only the ones with a hash; about the rest it knows nothing,
// and has to say exactly that instead of "checked by size and time", which it
// never did.

var mixedIndex = VolIndex{Entries: []FileEntry{
	{Path: "data/a.db", MD5: "aaa"},
	{Path: "data/b.bin"},
}}

func TestAFileWithoutAHashIsReportedAsUncheckedWhateverBecameOfIt(t *testing.T) {
	restoredAs := map[string]map[string]string{
		"it arrived and matches":       {"data/a.db": "aaa", "data/b.bin": "bbb"},
		"it arrived changed":           {"data/a.db": "aaa", "data/b.bin": "something else"},
		"it did not arrive":            {"data/a.db": "aaa"},
		"it could not be read back":    {"data/a.db": "aaa"},
		"it arrived among other files": {"data/a.db": "aaa", "data/b.bin": "bbb", "data/c.new": "ccc"},
	}
	for name, restored := range restoredAs {
		t.Run(name, func(t *testing.T) {
			verdict := CompareFileHashes(mixedIndex, restored)

			if verdict.DurableTotal != 1 || verdict.DurableIdentical != 1 {
				t.Fatalf("only the hashed file may be in the totals: %+v", verdict)
			}
			if verdict.Unhashed != 1 || len(verdict.UnhashedNamed) != 1 || verdict.UnhashedNamed[0] != "data/b.bin" {
				t.Fatalf("the unchecked file must be counted and named: %+v", verdict)
			}
			if len(verdict.DurableMissing) != 0 || len(verdict.DurableDifferent) != 0 {
				t.Fatalf("nothing is known about the unchecked file, so it is neither missing nor different: %+v", verdict)
			}
			if headline := verdict.Headline(); !strings.Contains(headline, "1/1 durable identical") || !strings.Contains(headline, "1 not checked") {
				t.Fatalf("headline %q", headline)
			}
			proved := verdict.Proved()
			if !strings.Contains(proved, "files that carry a recorded content hash") || !strings.Contains(proved, "The 1 without one was not checked at all") {
				t.Fatalf("a mixed index must not be summed up as every file proved: %q", proved)
			}
			notice := verdict.UncheckedNotice()
			for _, want := range []string{"1 restored file", "NOT checked", "not whether it arrived", "data/b.bin"} {
				if !strings.Contains(notice, want) {
					t.Errorf("the notice should say %q: %q", want, notice)
				}
			}
			if strings.Contains(notice, "checked by size") {
				t.Errorf("no size or time check is made: %q", notice)
			}
		})
	}
}

func TestAFullyHashedIndexSaysNothingAboutUncheckedFiles(t *testing.T) {
	verdict := CompareFileHashes(VolIndex{Entries: []FileEntry{{Path: "a", MD5: "aaa"}, {Path: "b", MD5: "bbb"}}}, map[string]string{"a": "aaa", "b": "bbb"})
	if verdict.UncheckedNotice() != "" || verdict.Unhashed != 0 {
		t.Fatalf("%+v", verdict)
	}
	if verdict.Headline() != "2/2 durable identical" || verdict.Proved() != "every one came back byte-for-byte, not merely the same size" {
		t.Fatalf("%q / %q", verdict.Headline(), verdict.Proved())
	}
}

// What is stored for the restore's page is what was found, the unchecked files
// included.
func TestTheStoredVerdictKeepsTheUncheckedFiles(t *testing.T) {
	stored, err := json.Marshal(CompareFileHashes(mixedIndex, map[string]string{"data/a.db": "aaa"}))
	if err != nil {
		t.Fatal(err)
	}
	var read FileVerdict
	if err := json.Unmarshal(stored, &read); err != nil {
		t.Fatal(err)
	}
	if read.Unhashed != 1 || len(read.UnhashedNamed) != 1 || read.DurableTotal != 1 {
		t.Fatalf("read back as %+v from %s", read, stored)
	}
}

func TestManyUncheckedFilesAreCountedInFullAndNamedInPart(t *testing.T) {
	const unhashed = 5000
	index := VolIndex{Entries: []FileEntry{{Path: "hashed", MD5: "aaa"}}}
	for file := 0; file < unhashed; file++ {
		index.Entries = append(index.Entries, FileEntry{Path: fmt.Sprintf("big/%05d", file)})
	}

	verdict := CompareFileHashes(index, map[string]string{"hashed": "aaa"})

	if verdict.Unhashed != unhashed || len(verdict.UnhashedNamed) != maxNamedUnchecked {
		t.Fatalf("counted %d, named %d", verdict.Unhashed, len(verdict.UnhashedNamed))
	}
	if verdict.UnhashedNamed[0] != "big/00000" {
		t.Fatalf("the names should be the first in path order: %v", verdict.UnhashedNamed[:2])
	}
	if notice := verdict.UncheckedNotice(); !strings.Contains(notice, fmt.Sprintf("and %d more", unhashed-maxNamedUnchecked)) || !strings.Contains(notice, "were NOT checked") {
		t.Fatalf("%q", notice)
	}
}

// An index from before content hashing has no hash at all. It is not compared,
// so no verdict of any kind is drawn from it.
func TestAnIndexWithNoHashesIsNotCompared(t *testing.T) {
	old := VolIndex{Entries: []FileEntry{{Path: "a"}, {Path: "b"}}}
	if indexHasHashes(old) {
		t.Fatal("an index with no hashes must not be treated as one that has them")
	}
	verdict := CompareFileHashes(old, map[string]string{"a": "x"})
	if verdict.DurableTotal != 0 || verdict.Unhashed != 2 {
		t.Fatalf("%+v", verdict)
	}
	if proved := verdict.Proved(); !strings.Contains(proved, "The 2 without one were not checked at all") {
		t.Fatalf("%q", proved)
	}
}

// A SQLite database restored from its consistent snapshot is checked as a
// database. It is taken out of the comparison, so it is not listed as unchecked.
func TestASQLiteDatabaseCheckedAsADatabaseIsNotListedAsUnchecked(t *testing.T) {
	index := VolIndex{Entries: []FileEntry{
		{Path: "data/a.db", MD5: "aaa"},
		{Path: "data/app.sqlite"},
		{Path: "data/b.bin"},
	}}

	verdict := CompareFileHashes(withoutPaths(index, map[string]bool{"data/app.sqlite": true}), map[string]string{"data/a.db": "aaa"})

	if verdict.Unhashed != 1 || verdict.UnhashedNamed[0] != "data/b.bin" {
		t.Fatalf("%+v", verdict)
	}
}
