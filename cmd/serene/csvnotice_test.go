package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCSVNotice(t *testing.T) {
	scans, levels := t.TempDir(), t.TempDir()
	put := func(dir, name string, rows int) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("h\n"+strings.Repeat("x\n", rows)), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	put(scans, "2026-12-24-open.csv", 3)
	put(scans, "2026-12-24-close.csv", 0)
	put(scans, "2026-12-23-us-close.csv", 5)
	put(scans, "2026-12-24-us-open.csv", 5) // still trading: not told of
	put(levels, "2026-12-24-alerts.csv", 7)
	text, told := csvNotice(scans, levels, map[string]string{})
	for _, want := range []string{"*India, 2026-12-24*", "*US, 2026-12-23*",
		"Key-level events, 7 rows: `" + filepath.Join(levels, "2026-12-24-alerts.csv"), "Open screen, 3 rows", "Close screen, 0 rows",
		"Key-level events: no file (`" + filepath.Join(levels, "us-2026-12-23-alerts.csv")} {
		if !strings.Contains(text, want) {
			t.Errorf("no %q in:\n%s", want, text)
		}
	}
	if again, _ := csvNotice(scans, levels, told); again != "" {
		t.Errorf("told twice:\n%s", again)
	}
	put(scans, "2026-12-24-us-close.csv", 1)
	text, told = csvNotice(scans, levels, told)
	if strings.Contains(text, "India") || !strings.Contains(text, "*US, 2026-12-24*") || told["india"] != "2026-12-24" {
		t.Errorf("next session: %v\n%s", told, text)
	}
}
