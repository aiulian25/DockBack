package backup

import (
	"encoding/json"
	"strings"
	"testing"
)

// How many of a Redis snapshot's keys carried an expiry decides whether a
// shortfall at restore is a time-to-live doing its job or real loss. A zero that
// was measured and a count that was never taken used to be the same thing in the
// manifest, so a Redis with no expiring keys at all that came back short was
// waved through as "normal for a cache".

// roundTrip is what a restore reads: the record as capture wrote it into the
// manifest, serialized and read back, turned into the expectation the verdict
// is given.
func roundTrip(t *testing.T, before, after redisKeys) DumpExpect {
	t.Helper()
	var captured DumpExpect
	captured.Keys, captured.VolatileKeys, captured.VolatileKnown, captured.KeysUnsteady = redisExpectation(before, after)
	return readBack(t, DBDump{Engine: "redis", DumpKeys: captured.Keys, DumpVolatileKeys: captured.VolatileKeys,
		DumpVolatileKnown: captured.VolatileKnown, DumpKeysUnsteady: captured.KeysUnsteady})
}

func readBack(t *testing.T, record DBDump) DumpExpect {
	t.Helper()
	stored, err := json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	var read DBDump
	if err := json.Unmarshal(stored, &read); err != nil {
		t.Fatal(err)
	}
	return expectedFor(&read, DumpExpect{})
}

// steadyRoundTrip is roundTrip for a Redis whose counts did not move while the
// snapshot was taken.
func steadyRoundTrip(t *testing.T, keys, volatile int64) DumpExpect {
	t.Helper()
	reading := redisKeys{read: true, keys: keys, volatile: volatile, volatileRead: true}
	return roundTrip(t, reading, reading)
}

func TestRedisVerdictAcrossTheManifest(t *testing.T) {
	type outcome struct {
		fails    bool
		contains string
	}
	cases := []struct {
		name     string
		expect   func(t *testing.T) DumpExpect
		restored int64
		want     outcome
	}{
		{"a measured zero: every key was persistent, three of eight came back",
			func(t *testing.T) DumpExpect { return steadyRoundTrip(t, 8, 0) }, 3,
			outcome{true, "8 were captured WITHOUT an expiry"}},
		{"a measured zero: all eight came back",
			func(t *testing.T) DumpExpect { return steadyRoundTrip(t, 8, 0) }, 8,
			outcome{false, ""}},
		{"mixed: as many came back as could not expire",
			func(t *testing.T) DumpExpect { return steadyRoundTrip(t, 8, 5) }, 3,
			outcome{false, "what expiry alone would leave"}},
		{"mixed: fewer came back than could not expire",
			func(t *testing.T) DumpExpect { return steadyRoundTrip(t, 8, 5) }, 2,
			outcome{true, "at least 1 key(s) are genuinely missing"}},
		{"every key carried an expiry and nothing came back",
			func(t *testing.T) DumpExpect { return steadyRoundTrip(t, 8, 8) }, 0,
			outcome{false, "cannot tell the two apart"}},
		{"every key carried an expiry and some came back",
			func(t *testing.T) DumpExpect { return steadyRoundTrip(t, 8, 8) }, 3,
			outcome{false, "what expiry alone would leave"}},
		{"a backup from before the marker, with a count above zero, is still split",
			func(t *testing.T) DumpExpect {
				return readBack(t, DBDump{Engine: "redis", DumpKeys: 8, DumpVolatileKeys: 5})
			}, 2,
			outcome{true, "genuinely missing"}},
		{"a backup from before the marker, with no count: a shortfall is allowed",
			func(t *testing.T) DumpExpect { return readBack(t, DBDump{Engine: "redis", DumpKeys: 8}) }, 3,
			outcome{false, "does not record how many of its keys carried an expiry"}},
		{"a backup from before the marker, with no count: empty still fails",
			func(t *testing.T) DumpExpect { return readBack(t, DBDump{Engine: "redis", DumpKeys: 8}) }, 0,
			outcome{true, "the snapshot did not load"}},
		{"a count larger than the keys is not used",
			func(t *testing.T) DumpExpect {
				return readBack(t, DBDump{Engine: "redis", DumpKeys: 8, DumpVolatileKeys: 11, DumpVolatileKnown: true})
			}, 3,
			outcome{false, "does not record how many of its keys carried an expiry"}},
		{"a negative count is not used",
			func(t *testing.T) DumpExpect {
				return readBack(t, DBDump{Engine: "redis", DumpKeys: 8, DumpVolatileKeys: -1, DumpVolatileKnown: true})
			}, 3,
			outcome{false, "does not record how many of its keys carried an expiry"}},
		{"a key was written while the snapshot was taken: a shortfall is allowed and says why",
			func(t *testing.T) DumpExpect {
				return roundTrip(t, redisKeys{read: true, keys: 8, volatile: 0, volatileRead: true}, redisKeys{read: true, keys: 9, volatile: 0, volatileRead: true})
			}, 8,
			outcome{false, "while this backup was taken"}},
		{"counts moved during the snapshot: empty still fails",
			func(t *testing.T) DumpExpect {
				return roundTrip(t, redisKeys{read: true, keys: 8, volatile: 2, volatileRead: true}, redisKeys{read: true, keys: 9, volatile: 3, volatileRead: true})
			}, 0,
			outcome{true, "the snapshot did not load"}},
		{"the volatile count could not be read: a shortfall is allowed",
			func(t *testing.T) DumpExpect {
				reading := redisKeys{read: true, keys: 8}
				return roundTrip(t, reading, reading)
			}, 3,
			outcome{false, "does not record how many of its keys carried an expiry"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			fail, note := redisImportVerdict(c.expect(t), c.restored)
			if (fail != nil) != c.want.fails {
				t.Fatalf("fail=%v note=%q; want fails=%v", fail, note, c.want.fails)
			}
			said := note
			if fail != nil {
				said = fail.Error()
			}
			if c.want.contains == "" && said != "" {
				t.Fatalf("a whole restore says nothing, got %q", said)
			}
			if !strings.Contains(said, c.want.contains) {
				t.Fatalf("the message should contain %q, got %q", c.want.contains, said)
			}
			if fail == nil && strings.Contains(said, "nothing was lost") {
				t.Fatalf("a count cannot show nothing was lost: %q", said)
			}
		})
	}
}

// A measured zero is written to the manifest as a marker, because the zero
// itself is left out of the JSON.
func TestAMeasuredZeroSurvivesTheManifest(t *testing.T) {
	stored, err := json.Marshal(DBDump{Engine: "redis", DumpKeys: 8, DumpVolatileKnown: true})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(stored), `"dump_volatile_known":true`) || strings.Contains(string(stored), "dump_volatile_keys") {
		t.Fatalf("the record should carry the marker and omit the zero: %s", stored)
	}
	expected := readBack(t, DBDump{Engine: "redis", DumpKeys: 8, DumpVolatileKnown: true})
	if !expected.VolatileKnown || expected.VolatileKeys != 0 {
		t.Fatalf("read back as %+v", expected)
	}
	legacy := readBack(t, DBDump{Engine: "redis", DumpKeys: 8})
	if legacy.VolatileKnown {
		t.Fatal("a record with no marker and no count must read as unknown")
	}
}

func TestTheCountCommandsOutputIsReadAsAReading(t *testing.T) {
	cases := map[string]redisKeys{
		"keys|8\nvolatile|5\n":         {read: true, keys: 8, volatile: 5, volatileRead: true},
		"keys|3\nvolatile|0\n":         {read: true, keys: 3, volatile: 0, volatileRead: true},
		"keys|3\n":                     {read: true, keys: 3},
		"keys|3\nvolatile|9\n":         {read: true, keys: 3, volatile: 9},
		"keys|3\nvolatile|many\n":      {read: true, keys: 3},
		"(error) NOAUTH\n":             {},
		"banner\nkeys|0\nvolatile|0\n": {read: true, volatileRead: true},
	}
	for output, want := range cases {
		if got := parseRedisKeys(output); got != want {
			t.Errorf("%q read as %+v, want %+v", output, got, want)
		}
	}
}
