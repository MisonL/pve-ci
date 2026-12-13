package supervisor

import "testing"

func TestParseJournalTimestamp(t *testing.T) {
	cases := []string{
		"2026-12-14T10:00:00+0800", // journalctl short-iso 实际格式
		"2026-12-14T10:00:00+08:00",
		"2026-12-14T10:00:00Z",
	}
	for _, c := range cases {
		if _, ok := ParseJournalTimestamp(c); !ok {
			t.Errorf("must parse %q", c)
		}
	}
	if _, ok := ParseJournalTimestamp("garbage"); ok {
		t.Error("garbage must not parse")
	}
}
