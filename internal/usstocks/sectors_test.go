package usstocks

import (
	"archive/zip"
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

// workbook builds an xlsx whose first sheet is sheetXML, with shared strings.
func workbook(t *testing.T, shared []string, sheetXML string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	sst := `<?xml version="1.0"?><sst xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main">`
	for _, s := range shared {
		sst += "<si><t>" + s + "</t></si>"
	}
	sst += "</sst>"
	for name, body := range map[string]string{
		"xl/sharedStrings.xml":     sst,
		"xl/worksheets/sheet1.xml": `<?xml version="1.0"?><worksheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main"><sheetData>` + sheetXML + `</sheetData></worksheet>`,
	} {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		w.Write([]byte(body))
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestHoldingsSheet(t *testing.T) {
	shared := []string{"Name", "Ticker", "Identifier", "SEDOL", "Weight", "Sector", "ATI Inc", "ATI", "Industrials", "U.S. Dollar", "CASH_USD", "Unassigned", "MOOG INC CL A", "MOG/A"}
	sheet := `<row r="1"><c r="A1" t="inlineStr"><is><t>Fund Name:</t></is></c></row>` +
		`<row r="4"><c r="A4" t="s"><v>0</v></c><c r="B4" t="s"><v>1</v></c><c r="C4" t="s"><v>2</v></c><c r="D4" t="s"><v>3</v></c><c r="E4" t="s"><v>4</v></c><c r="F4" t="s"><v>5</v></c></row>` +
		`<row r="5"><c r="A5" t="s"><v>6</v></c><c r="B5" t="s"><v>7</v></c><c r="D5" t="inlineStr"><is><t>2526117</t></is></c><c r="E5"><v>0.83</v></c><c r="F5" t="s"><v>8</v></c></row>` +
		`<row r="6"><c r="A6" t="s"><v>9</v></c><c r="B6" t="s"><v>10</v></c><c r="D6" t="s"><v>11</v></c><c r="F6" t="s"><v>11</v></c></row>` +
		`<row r="7"><c r="A7" t="s"><v>12</v></c><c r="B7" t="s"><v>13</v></c><c r="D7" t="inlineStr"><is><t>X</t></is></c><c r="F7" t="inlineStr"><is><t>-</t></is></c></row>`
	rows, err := xlsxRows(workbook(t, shared, sheet))
	if err != nil {
		t.Fatal(err)
	}
	if rows[2][5] != "Industrials" || rows[2][2] != "" {
		t.Fatalf("row 5 = %q (column C blank, F the sector)", rows[2])
	}
	hs := holdingRows(rows)
	if len(hs) != 2 || hs[0][1] != "ATI" || hs[1][1] != "MOG.A" {
		t.Fatalf("holdings %q: want ATI and MOG.A, no cash", hs)
	}
	if gicsName(hs[0][5]) != Industrials || gicsName(hs[1][5]) != "" {
		t.Errorf("sectors %q %q", hs[0][5], hs[1][5])
	}
	if colIndex("AB12") != 27 {
		t.Errorf("AB = %d", colIndex("AB12"))
	}
}

func TestClassify(t *testing.T) {
	stocks := []Stock{
		{Symbol: "WMT", Sector: "Consumer Discretionary", Industry: "Department/Specialty Retail Stores"},
		{Symbol: "BRK.A", Sector: "", Industry: ""},
		{Symbol: "TSM", Sector: "Technology", Industry: "Semiconductors"},
		{Symbol: "ASML", Sector: "Technology", Industry: "Industrial Machinery/Components"},
		{Symbol: "SYM", Sector: "Industrials", Industry: "Industrial Machinery/Components"},
		{Symbol: "VOD", Sector: "Telecommunications", Industry: "Telecommunications Equipment"},
		{Symbol: "BTI", Sector: "Health Care", Industry: "Medicinal Chemicals and Botanical Products"},
		{Symbol: "HEI", Sector: "Industrials", Industry: "Aerospace"},
		{Symbol: "HEI.A", Sector: "", Industry: ""},
		{Symbol: "XYZ", Sector: "Basic Materials", Industry: "Something New"},
		{Symbol: "MISC", Sector: "Miscellaneous", Industry: ""},
	}
	gics := map[string]string{"WMT": ConsStaples, "BRK.B": Financials}
	classify(stocks, map[string]string{"BTI": ConsStaples}, gics)
	want := []string{ConsStaples, Financials, InfoTech, InfoTech, Industrials, CommSvc, ConsStaples, Industrials, Industrials, Materials, ""}
	for i, s := range stocks {
		if s.Sector != want[i] {
			t.Errorf("%s: %q, want %q", s.Symbol, s.Sector, want[i])
		}
	}
}

func TestReadOverrides(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "o.csv")
	os.WriteFile(p, []byte("# note\nsymbol,sector\nBTI, Consumer Staples\n"), 0o644)
	o, err := readOverrides(p)
	if err != nil || o["BTI"] != ConsStaples || len(o) != 1 {
		t.Fatalf("%v %v", o, err)
	}
	os.WriteFile(p, []byte("symbol,sector\nBTI,Staples\n"), 0o644)
	if _, err := readOverrides(p); err == nil {
		t.Error("a non-GICS sector should fail")
	}
	if o, err := readOverrides(filepath.Join(dir, "none.csv")); err != nil || len(o) != 0 {
		t.Errorf("missing file: %v %v", o, err)
	}
}

func TestOverridesFile(t *testing.T) {
	if _, err := readOverrides("../../configs/us_sectors.csv"); err != nil {
		t.Fatal(err)
	}
}
