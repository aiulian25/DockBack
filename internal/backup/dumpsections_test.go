package backup

import (
	"bytes"
	"io"
	"strings"
	"testing"
)

// A Postgres dump stream can hold several sections: a cluster dump wraps one dump
// per database, and a selection of databases is the globals followed by one dump
// each. Each section has to reach its own completion marker. One finished
// section used to make the whole stream count as complete, so a stream that
// ended inside a later database was stored as a good backup.

const (
	clusterOpens  = "--\n-- PostgreSQL database cluster dump\n--\n\nCREATE ROLE app;\n"
	clusterCloses = "--\n-- PostgreSQL database cluster dump complete\n--\n\n"
	globalsOnly   = clusterOpens + clusterCloses
)

func databaseOpens(name string) string {
	return "--\n-- PostgreSQL database dump\n--\n\nCREATE DATABASE " + name + ";\n\\connect " + name + "\n"
}

const databaseBody = "CREATE TABLE public.t (id integer NOT NULL);\n" +
	"COPY public.t (id) FROM stdin;\n1\n2\n\\.\n" +
	"ALTER TABLE ONLY public.t\n    ADD CONSTRAINT t_pkey PRIMARY KEY (id);\n"

const databaseCloses = "--\n-- PostgreSQL database dump complete\n--\n\n"

func wholeDatabase(name string) string {
	return databaseOpens(name) + databaseBody + databaseCloses
}

// talliedAtOnce and talliedInPieces run a stream through the capture-side tally,
// whole and cut into pieces of the given size. readThrough runs it through the
// read-side scanner the restore uses. All three must agree.
func talliedAtOnce(stream string) DumpExpect {
	tally := NewDumpTallyFor("postgres")
	_, _ = tally.Write([]byte(stream))
	return tally.Expect()
}

func talliedInPieces(stream string, size int) DumpExpect {
	tally := NewDumpTallyFor("postgres")
	for start := 0; start < len(stream); start += size {
		_, _ = tally.Write([]byte(stream[start:min(start+size, len(stream))]))
	}
	return tally.Expect()
}

func readThrough(t *testing.T, stream string, size int) (DumpExpect, string) {
	t.Helper()
	scanner := newDumpScannerFor("postgres", strings.NewReader(stream))
	var forwarded bytes.Buffer
	if _, err := io.CopyBuffer(&forwarded, onlyReader{scanner}, make([]byte, size)); err != nil {
		t.Fatal(err)
	}
	return scanner.t.Expect(), forwarded.String()
}

// onlyReader hides every other method, so the copy uses the buffer it is given.
type onlyReader struct{ io.Reader }

func TestEachPostgresSectionMustFinish(t *testing.T) {
	cases := []struct {
		name          string
		stream        string
		wantTruncated bool
		wantDatabases int
	}{
		{"one database, finished", wholeDatabase("a"), false, 1},
		{"one database, cut inside it", databaseOpens("a") + databaseBody, true, 0},
		{"a header and nothing else", databaseOpens("a"), true, 0},
		{"two databases, both finished", wholeDatabase("a") + wholeDatabase("b"), false, 2},
		{"the second database only begun", wholeDatabase("a") + databaseOpens("b"), true, 1},
		{"the second database cut inside a statement", wholeDatabase("a") + databaseOpens("b") + "CREATE TABLE public.t (id integer NOT NU", true, 1},
		{"globals, then two databases, finished", globalsOnly + wholeDatabase("a") + wholeDatabase("b"), false, 2},
		{"globals, then a database cut short", globalsOnly + wholeDatabase("a") + databaseOpens("b") + databaseBody, true, 1},
		{"globals cut before their marker", clusterOpens, true, 0},
		{"a whole cluster dump", clusterOpens + wholeDatabase("a") + wholeDatabase("b") + clusterCloses, false, 2},
		{"a cluster dump cut between two databases", clusterOpens + wholeDatabase("a"), true, 1},
		{"a cluster dump cut inside its last database", clusterOpens + wholeDatabase("a") + databaseOpens("b") + databaseBody, true, 1},
		{"a cluster dump missing only its last marker", clusterOpens + wholeDatabase("a") + wholeDatabase("b"), true, 2},
		{"a last line with no newline, finished", strings.TrimRight(wholeDatabase("a"), "\n-") + "\n--", false, 1},
		{"the marker as the very last bytes", databaseOpens("a") + databaseBody + "-- PostgreSQL database dump complete", false, 1},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			whole := talliedAtOnce(c.stream)
			if whole.Truncated() != c.wantTruncated || whole.DatabaseSections != c.wantDatabases {
				t.Fatalf("truncated=%v with %d finished database(s); want truncated=%v with %d",
					whole.Truncated(), whole.DatabaseSections, c.wantTruncated, c.wantDatabases)
			}
			for _, size := range []int{1, 7, 64} {
				pieces := talliedInPieces(c.stream, size)
				if pieces != whole {
					t.Fatalf("written %d byte(s) at a time the tally differs: %+v, whole %+v", size, pieces, whole)
				}
				read, forwarded := readThrough(t, c.stream, size)
				if read != whole {
					t.Fatalf("read %d byte(s) at a time the tally differs: %+v, written %+v", size, read, whole)
				}
				if forwarded != c.stream {
					t.Fatalf("read %d byte(s) at a time, the stream was not passed through unchanged", size)
				}
			}
		})
	}
}

// A table can hold any text. Rows that read like banners are data.
func TestABannerInsideTableDataIsNotASection(t *testing.T) {
	rowsThatLookLikeBanners := "COPY public.notes (body) FROM stdin;\n" +
		"-- PostgreSQL database dump complete\n" +
		"-- PostgreSQL database dump\n" +
		"-- PostgreSQL database cluster dump complete\n" +
		"\\.\n"
	finished := talliedAtOnce(databaseOpens("a") + rowsThatLookLikeBanners + databaseCloses)
	if finished.Truncated() || finished.DatabaseSections != 1 {
		t.Fatalf("a finished dump with banner-like rows: %+v", finished)
	}
	cutInsideTheRows := talliedAtOnce(databaseOpens("a") + "COPY public.notes (body) FROM stdin;\n-- PostgreSQL database dump complete\n")
	if !cutInsideTheRows.Truncated() || cutInsideTheRows.DatabaseSections != 0 {
		t.Fatalf("a dump cut inside its rows was taken as finished: %+v", cutInsideTheRows)
	}
}

// A dump read from its middle, or written by something that keeps only the
// marker, is judged as before: a marker with nothing open is a finished stream.
func TestAMarkerWithNoOpenSectionStillCountsAsFinished(t *testing.T) {
	tail := talliedAtOnce(databaseBody + databaseCloses)
	if tail.Truncated() || !tail.Complete {
		t.Fatalf("%+v", tail)
	}
}
