package devin

import (
	"path/filepath"
	"testing"
)

func TestResolveSessionFile_SanitizesSessionID(t *testing.T) {
	t.Parallel()
	d := New()
	sessionDir := t.TempDir()

	got := d.ResolveSessionFile(sessionDir, "../../etc/passwd")
	if filepath.Dir(got) != sessionDir {
		t.Errorf("resolved path escapes sessionDir: %q", got)
	}

	got = d.ResolveSessionFile(sessionDir, "")
	want := filepath.Join(sessionDir, "unknown.jsonl")
	if got != want {
		t.Errorf("ResolveSessionFile empty = %q, want %q", got, want)
	}
}

func TestSafePathSessionID(t *testing.T) {
	if got := safePathSessionID("snowy-efraasia"); got != "snowy-efraasia" {
		t.Errorf("Devin's own ID changed to %q", got)
	}
	seen := map[string]string{}
	for _, id := range []string{"a/b", "a b", "a:b", "a_b"} {
		got := safePathSessionID(id)
		if other, ok := seen[got]; ok {
			t.Errorf("%q and %q share %q", id, other, got)
		}
		seen[got] = id
	}
}

func TestFormatResumeCommand(t *testing.T) {
	for id, want := range map[string]string{
		"":               "devin -c",
		"snowy-efraasia": "devin -r snowy-efraasia",
		"a; rm -rf x":    "devin -r 'a; rm -rf x'",
		"it's":           "devin -r 'it'" + "\\" + "''s'",
		"-p":             "devin --resume=-p",
		"--x; y":         "devin --resume='--x; y'",
		"a\x1b[0m":       "devin -r 'a\x1b[0m'",
	} {
		if got := New().FormatResumeCommand(id); got != want {
			t.Errorf("FormatResumeCommand(%q) = %q, want %q", id, got, want)
		}
	}
}

func TestSqliteURI(t *testing.T) {
	for path, want := range map[string]string{
		"/data dir/100%/s.db": "file:/data%20dir/100%25/s.db",
		"C:/Users/a/s.db":     "file:C:/Users/a/s.db",
		"//server/share/s.db": "file:////server/share/s.db",
	} {
		if got := sqliteURI(path); got != want {
			t.Errorf("sqliteURI(%q) = %q, want %q", path, got, want)
		}
	}
}
