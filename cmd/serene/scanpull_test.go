package main

import (
	"archive/tar"
	"compress/gzip"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestScanCSVRoundTrip(t *testing.T) {
	src, dest := t.TempDir(), t.TempDir()
	now := time.Date(2026, 12, 11, 9, 31, 0, 0, time.UTC)
	path, err := writeScanCSV(filepath.Join(src, "scans"), "open", now, [][]string{
		{"2026-12-11", "09:31", "open", "open_low", "CIPLA", "1496.00", "0.27", "vs_open_pct", "0.89", "", "Healthcare"}})
	if err != nil || filepath.Base(path) != "2026-12-11-open.csv" {
		t.Fatal(path, err)
	}
	pack := filepath.Join(src, "p.tgz")
	f, _ := os.Create(pack)
	gz := gzip.NewWriter(f)
	tw := tar.NewWriter(gz)
	b, _ := os.ReadFile(path)
	for _, name := range []string{"scans/2026-12-11-open.csv", "../evil.csv", "scans/.scan-x"} {
		tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(b)), Typeflag: tar.TypeReg})
		tw.Write(b)
	}
	tw.Close()
	gz.Close()
	f.Close()
	for i, want := range []int{1, 0} { // the second pull changes nothing
		n, changed, err := unpackCSVs(pack, "scans", dest)
		if err != nil || n != 1 || changed != want {
			t.Fatalf("pull %d: n %d changed %d err %v", i, n, changed, err)
		}
	}
	got, err := os.ReadFile(filepath.Join(dest, "2026-12-11-open.csv"))
	if err != nil || string(got) != string(b) {
		t.Fatalf("%q %v", got, err)
	}
	if ents, _ := os.ReadDir(dest); len(ents) != 1 {
		t.Errorf("%d files in dest", len(ents))
	}
	t.Log(string(b))
}
