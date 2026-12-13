package usstocks

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Sectors are GICS's eleven. Nasdaq's screener has its own sectors, which
// put Walmart, Costco and P&G in Consumer Discretionary, Tesla in
// Industrials, Visa in Consumer Discretionary and GE in Technology; a stock
// gets its GICS sector instead, from (first that knows it):
//
//  1. SectorOverrides, set by hand;
//  2. State Street's holdings of the eleven Select Sector SPDRs (the S&P
//     500 by sector) and of MDY (the S&P 400, with a sector column);
//  3. Nasdaq's industry for the stock, mapped to the GICS sector most of
//     that industry's S&P stocks are in (industrySector).
const (
	InfoTech    = "Information Technology"
	CommSvc     = "Communication Services"
	ConsDisc    = "Consumer Discretionary"
	ConsStaples = "Consumer Staples"
	Energy      = "Energy"
	Financials  = "Financials"
	HealthCare  = "Health Care"
	Industrials = "Industrials"
	Materials   = "Materials"
	RealEstate  = "Real Estate"
	Utilities   = "Utilities"
)

// SectorOverrides is symbol,sector for stocks the other sources get wrong
// or don't have.
var SectorOverrides = "configs/us_sectors.csv"

// sectorFunds are the Select Sector SPDRs and their sectors.
var sectorFunds = map[string]string{
	"XLK": InfoTech, "XLC": CommSvc, "XLY": ConsDisc, "XLP": ConsStaples, "XLE": Energy, "XLF": Financials,
	"XLV": HealthCare, "XLI": Industrials, "XLB": Materials, "XLRE": RealEstate, "XLU": Utilities,
}

// HoldingsURL is State Street's daily holdings file for a fund (%s: lower
// case ticker).
var HoldingsURL = "https://www.ssga.com/us/en/intermediary/etfs/library-content/products/fund-data/etfs/us/holdings-daily-us-en-%s.xlsx"

const gicsMaxAge = 7 * 24 * time.Hour

// gicsSectors maps S&P 500 and 400 symbols to GICS sectors, kept in
// dir/gics.json and fetched again once a week; when that fails the saved
// copy is used and warn says so.
func gicsSectors(ctx context.Context, dir string, now time.Time) (map[string]string, string, error) {
	path := filepath.Join(dir, "gics.json")
	var saved map[string]string
	info, err := os.Stat(path)
	if err == nil {
		b, err := os.ReadFile(path)
		if err != nil {
			return nil, "", err
		}
		if err := json.Unmarshal(b, &saved); err != nil {
			return nil, "", fmt.Errorf("%s: %w", path, err)
		}
		if now.Sub(info.ModTime()) < gicsMaxAge && len(saved) > 0 {
			return saved, "", nil
		}
	}
	fresh, ferr := fetchGICS(ctx)
	if ferr == nil {
		return fresh, "", writeJSON(path, fresh)
	}
	if len(saved) == 0 {
		return nil, "", fmt.Errorf("GICS sectors: %w (and no saved copy)", ferr)
	}
	return saved, fmt.Sprintf("State Street's sector holdings failed (%v); used the copy from %s", ferr, info.ModTime().Format(time.DateOnly)), nil
}

func fetchGICS(ctx context.Context) (map[string]string, error) {
	out := map[string]string{}
	add := func(fund string, sectorOf func(row []string) string) error {
		body, err := getHoldings(ctx, fund)
		if err != nil {
			return fmt.Errorf("%s: %w", fund, err)
		}
		rows, err := xlsxRows(body)
		if err != nil {
			return fmt.Errorf("%s: %w", fund, err)
		}
		n := 0
		for _, r := range holdingRows(rows) {
			if s := sectorOf(r); s != "" {
				out[r[1]] = s
				n++
			}
		}
		if n < 20 {
			return fmt.Errorf("%s: only %d holdings", fund, n)
		}
		return nil
	}
	// MDY first: a stock moving up from the S&P 400 keeps the 500's sector.
	if err := add("MDY", func(r []string) string { return gicsName(r[5]) }); err != nil {
		return nil, err
	}
	for fund, sector := range sectorFunds {
		if err := add(fund, func([]string) string { return sector }); err != nil {
			return nil, err
		}
	}
	if len(out) < 800 {
		return nil, fmt.Errorf("only %d stocks in the SPDRs", len(out))
	}
	return out, nil
}

// holdingRows are the stock rows of a holdings sheet, the ticker in Alpaca's
// form: Name, Ticker, Identifier, SEDOL, Weight, Sector, ...
func holdingRows(rows [][]string) [][]string {
	var out [][]string
	head := -1
	for i, r := range rows {
		if len(r) > 5 && r[0] == "Name" && r[1] == "Ticker" && r[5] == "Sector" {
			head = i
			break
		}
	}
	if head < 0 {
		return nil
	}
	for _, r := range rows[head+1:] {
		if len(r) < 6 {
			continue
		}
		t := strings.NewReplacer("/", ".", " ", ".").Replace(strings.TrimSpace(r[1]))
		if t == "" || strings.ContainsAny(t, "_0123456789") || r[3] == "Unassigned" {
			continue // cash, futures
		}
		r = append([]string(nil), r...)
		r[1] = t
		out = append(out, r)
	}
	return out
}

// gicsName is a GICS sector name as State Street writes it, or "".
func gicsName(s string) string {
	switch s = strings.TrimSpace(s); s {
	case InfoTech, CommSvc, ConsDisc, ConsStaples, Energy, Financials, HealthCare, Industrials, Materials, RealEstate, Utilities:
		return s
	}
	return ""
}

func getHoldings(ctx context.Context, fund string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf(HoldingsURL, strings.ToLower(fund)), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0 Safari/537.36")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return io.ReadAll(io.LimitReader(resp.Body, 32<<20))
}

// xlsxRows reads the first sheet of a workbook as text cells, each in its
// column (A=0) so blank cells keep their place.
func xlsxRows(body []byte) ([][]string, error) {
	zr, err := zip.NewReader(bytes.NewReader(body), int64(len(body)))
	if err != nil {
		return nil, err
	}
	read := func(name string) ([]byte, error) {
		f, err := zr.Open(name)
		if err != nil {
			return nil, err
		}
		defer f.Close()
		return io.ReadAll(f)
	}
	var strs []string
	if b, err := read("xl/sharedStrings.xml"); err == nil {
		var sst struct {
			SI []struct {
				T string `xml:"t"`
				R []struct {
					T string `xml:"t"`
				} `xml:"r"`
			} `xml:"si"`
		}
		if err := xml.Unmarshal(b, &sst); err != nil {
			return nil, fmt.Errorf("shared strings: %w", err)
		}
		for _, si := range sst.SI {
			s := si.T
			for _, r := range si.R {
				s += r.T
			}
			strs = append(strs, s)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	b, err := read("xl/worksheets/sheet1.xml")
	if err != nil {
		return nil, err
	}
	var sheet struct {
		Rows []struct {
			C []struct {
				R  string `xml:"r,attr"`
				T  string `xml:"t,attr"`
				V  string `xml:"v"`
				IS struct {
					T string `xml:"t"`
				} `xml:"is"`
			} `xml:"c"`
		} `xml:"sheetData>row"`
	}
	if err := xml.Unmarshal(b, &sheet); err != nil {
		return nil, fmt.Errorf("sheet: %w", err)
	}
	out := make([][]string, len(sheet.Rows))
	for i, row := range sheet.Rows {
		for j, c := range row.C {
			col := j
			if c.R != "" {
				col = colIndex(c.R)
			}
			v := c.V
			switch c.T {
			case "s":
				k, err := strconv.Atoi(v)
				if err != nil || k < 0 || k >= len(strs) {
					return nil, fmt.Errorf("cell %s: bad shared string %q", c.R, v)
				}
				v = strs[k]
			case "inlineStr":
				v = c.IS.T
			}
			for len(out[i]) <= col {
				out[i] = append(out[i], "")
			}
			out[i][col] = v
		}
	}
	return out, nil
}

// colIndex is the column of a cell reference: "F12" is 5.
func colIndex(ref string) int {
	n := 0
	for _, ch := range ref {
		if ch < 'A' || ch > 'Z' {
			break
		}
		n = n*26 + int(ch-'A'+1)
	}
	return n - 1
}

// readOverrides reads symbol,sector lines; a missing file is no overrides.
func readOverrides(path string) (map[string]string, error) {
	out := map[string]string{}
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return out, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	r := csv.NewReader(f)
	r.Comment = '#'
	r.FieldsPerRecord = -1
	recs, err := r.ReadAll()
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	for i, rec := range recs {
		if len(rec) < 2 || (i == 0 && rec[0] == "symbol") {
			continue
		}
		sym, sec := strings.TrimSpace(rec[0]), strings.TrimSpace(rec[1])
		if gicsName(sec) == "" {
			return nil, fmt.Errorf("%s: %s: %q is not a GICS sector", path, sym, sec)
		}
		out[sym] = sec
	}
	return out, nil
}

// classify gives each stock its GICS sector, keeping Nasdaq's industry. A
// share class outside the S&P lists (BRK.A) takes its listed sibling's.
func classify(stocks []Stock, overrides, gics map[string]string) {
	byBase := map[string]string{}
	for sym, sec := range gics {
		if base, _, ok := strings.Cut(sym, "."); ok {
			byBase[base] = sec
		} else {
			byBase[sym] = sec
		}
	}
	for i := range stocks {
		s := &stocks[i]
		base, _, _ := strings.Cut(s.Symbol, ".")
		if v, ok := overrides[s.Symbol]; ok {
			s.Sector = v
		} else if v, ok := gics[s.Symbol]; ok {
			s.Sector = v
		} else if v, ok := byBase[base]; ok && base != s.Symbol {
			s.Sector = v
		} else {
			s.Sector = industrySector(s.Industry, s.Sector)
		}
	}
	// HEI.A has no industry of its own at Nasdaq: take HEI's.
	bySym := map[string]string{}
	for _, s := range stocks {
		bySym[s.Symbol] = s.Sector
	}
	for i := range stocks {
		s := &stocks[i]
		if base, _, ok := strings.Cut(s.Symbol, "."); ok && s.Sector == "" {
			s.Sector = bySym[base]
		}
	}
}

// industrySector maps Nasdaq's industry, and for a few industries that
// straddle sectors Nasdaq's sector too, to a GICS sector.
func industrySector(industry, nasdaqSector string) string {
	switch industry {
	case "Industrial Machinery/Components", "Electrical Products":
		if nasdaqSector == "Technology" {
			return InfoTech
		}
		return Industrials
	case "Telecommunications Equipment":
		if nasdaqSector == "Telecommunications" {
			return CommSvc
		}
		return InfoTech
	case "Industrial Specialties":
		if nasdaqSector == "Health Care" {
			return HealthCare
		}
		return Industrials
	case "Business Services": // payments, marketplaces, outsourcing
		switch nasdaqSector {
		case "Finance":
			return Financials
		case "Technology":
			return InfoTech
		case "Industrials":
			return Industrials
		}
		return ConsDisc
	case "":
		return nasdaqSectorGICS[nasdaqSector]
	}
	if s, ok := industryGICS[industry]; ok {
		return s
	}
	return nasdaqSectorGICS[nasdaqSector]
}

var nasdaqSectorGICS = map[string]string{
	"Technology": InfoTech, "Telecommunications": CommSvc, "Consumer Discretionary": ConsDisc,
	"Consumer Staples": ConsStaples, "Energy": Energy, "Finance": Financials, "Health Care": HealthCare,
	"Industrials": Industrials, "Basic Materials": Materials, "Real Estate": RealEstate, "Utilities": Utilities,
}

var industryGICS = map[string]string{
	// Information Technology
	"Computer Software: Prepackaged Software": InfoTech,
	"EDP Services":                      InfoTech,
	"Semiconductors":                    InfoTech,
	"Electronic Components":             InfoTech,
	"Computer peripheral equipment":     InfoTech,
	"Computer Communications Equipment": InfoTech,
	"Computer Manufacturing":            InfoTech,
	"Radio And Television Broadcasting And Communications Equipment": InfoTech,
	"Retail: Computer Software & Peripheral Equipment":               InfoTech,
	"Precision Instruments":                                          InfoTech,
	"Electronics Distribution":                                       InfoTech,
	// Communication Services
	"Computer Software: Programming Data Processing": CommSvc,
	"Cable & Other Pay Television Services":          CommSvc,
	"Broadcasting":                                   CommSvc,
	"Advertising":                                    CommSvc,
	"Movies/Entertainment":                           CommSvc,
	"Publishing":                                     CommSvc,
	"Newspapers/Magazines":                           CommSvc,
	"Books":                                          CommSvc,
	// Consumer Discretionary
	"Services-Misc. Amusement & Recreation": ConsDisc,
	"Restaurants":                           ConsDisc,
	"Other Consumer Services":               ConsDisc,
	"Other Specialty Stores":                ConsDisc,
	"Hotels/Resorts":                        ConsDisc,
	"Auto Parts:O.E.M.":                     ConsDisc,
	"Auto Manufacturing":                    ConsDisc,
	"Motor Vehicles":                        ConsDisc,
	"Automotive Aftermarket":                ConsDisc,
	"Catalog/Specialty Distribution":        ConsDisc,
	"Homebuilding":                          ConsDisc,
	"Apparel":                               ConsDisc,
	"Garments and Clothing":                 ConsDisc,
	"Textiles":                              ConsDisc,
	"Shoe Manufacturing":                    ConsDisc,
	"Clothing/Shoe/Accessory Stores":        ConsDisc,
	"Recreational Games/Products/Toys":      ConsDisc,
	"Retail-Auto Dealers and Gas Stations":  ConsDisc,
	"Auto & Home Supply Stores":             ConsDisc,
	"Home Furnishings":                      ConsDisc,
	"RETAIL: Building Materials":            ConsDisc,
	"Department/Specialty Retail Stores":    ConsDisc,
	"Consumer Specialties":                  ConsDisc,
	"Consumer Electronics/Appliances":       ConsDisc,
	"Consumer Electronics/Video Chains":     ConsDisc,
	"Durable Goods":                         ConsDisc,
	// Consumer Staples
	"Packaged Foods":                            ConsStaples,
	"Beverages (Production/Distribution)":       ConsStaples,
	"Farming/Seeds/Milling":                     ConsStaples,
	"Package Goods/Cosmetics":                   ConsStaples,
	"Food Chains":                               ConsStaples,
	"Food Distributors":                         ConsStaples,
	"Specialty Foods":                           ConsStaples,
	"Meat/Poultry/Fish":                         ConsStaples,
	"Retail-Drug Stores and Proprietary Stores": ConsStaples,
	"Tobacco":                                   ConsStaples,
	// Energy
	"Oil & Gas Production":        Energy,
	"Integrated oil Companies":    Energy,
	"Oilfield Services/Equipment": Energy,
	"Oil and Gas Field Machinery": Energy,
	"Oil/Gas Transmission":        Energy,
	"Oil Refining/Marketing":      Energy,
	"Coal Mining":                 Energy,
	"Natural Gas Distribution":    Energy, // mostly pipelines; gas utilities are in the S&P lists
	// Financials
	"Blank Checks":               Financials,
	"Major Banks":                Financials,
	"Commercial Banks":           Financials,
	"Savings Institutions":       Financials,
	"Banks":                      Financials,
	"Finance: Consumer Services": Financials,
	"Investment Managers":        Financials,
	"Trusts Except Educational Religious and Charitable": Financials,
	"Finance/Investors Services":                         Financials,
	"Property-Casualty Insurers":                         Financials,
	"Investment Bankers/Brokers/Service":                 Financials,
	"Finance Companies":                                  Financials,
	"Specialty Insurers":                                 Financials,
	"Life Insurance":                                     Financials,
	"Accident &Health Insurance":                         Financials,
	"Diversified Financial Services":                     Financials,
	// Health Care
	"Biotechnology: Pharmaceutical Preparations":                    HealthCare,
	"Biotechnology: Biological Products (No Diagnostic Substances)": HealthCare,
	"Medical/Dental Instruments":                                    HealthCare,
	"Medical Specialities":                                          HealthCare,
	"Medical/Nursing Services":                                      HealthCare,
	"Medicinal Chemicals and Botanical Products":                    HealthCare,
	"Biotechnology: Electromedical & Electrotherapeutic Apparatus":  HealthCare,
	"Biotechnology: Laboratory Analytical Instruments":              HealthCare,
	"Biotechnology: In Vitro & In Vivo Diagnostic Substances":       HealthCare,
	"Biotechnology: Commercial Physical & Biological Resarch":       HealthCare,
	"Hospital/Nursing Management":                                   HealthCare,
	"Misc Health and Biotechnology Services":                        HealthCare,
	"Ophthalmic Goods":                                              HealthCare,
	"Other Pharmaceuticals":                                         HealthCare,
	"Medical Electronics":                                           HealthCare,
	"Managed Health Care":                                           HealthCare,
	"Pharmaceuticals and Biotechnology":                             HealthCare,
	// Industrials
	"Professional Services":                               Industrials,
	"Metal Fabrications":                                  Industrials,
	"Military/Government/Technical":                       Industrials,
	"Aerospace":                                           Industrials,
	"Diversified Commercial Services":                     Industrials,
	"Transportation Services":                             Industrials,
	"Air Freight/Delivery Services":                       Industrials,
	"Trucking Freight/Courier Services":                   Industrials,
	"Integrated Freight & Logistics":                      Industrials,
	"Railroads":                                           Industrials,
	"Other Transportation":                                Industrials,
	"Engineering & Construction":                          Industrials,
	"General Bldg Contractors - Nonresidential Bldgs":     Industrials,
	"Water Sewer Pipeline Comm & Power Line Construction": Industrials,
	"Construction/Ag Equipment/Trucks":                    Industrials,
	"Multi-Sector Companies":                              Industrials,
	"Environmental Services":                              Industrials,
	"Pollution Control Equipment":                         Industrials,
	"Miscellaneous manufacturing industries":              Industrials,
	"Fluid Controls":                                      Industrials,
	"Ordnance And Accessories":                            Industrials,
	"Rental/Leasing Companies":                            Industrials,
	"Misc Corporate Leasing Services":                     Industrials,
	"Building Products":                                   Industrials,
	"Office Equipment/Supplies/Services":                  Industrials,
	"Wholesale Distributors":                              Industrials,
	"Professional and commerical equipment":               Industrials,
	"Tools/Hardware":                                      Industrials,
	// Materials
	"Precious Metals":           Materials,
	"Metal Mining":              Materials,
	"Other Metals and Minerals": Materials,
	"Steel/Iron Ore":            Materials,
	"Aluminum":                  Materials,
	"Mining & Quarrying of Nonmetallic Minerals (No Fuels)": Materials,
	"Major Chemicals":        Materials,
	"Specialty Chemicals":    Materials,
	"Agricultural Chemicals": Materials,
	"Paints/Coatings":        Materials,
	"Containers/Packaging":   Materials,
	"Paper":                  Materials,
	"Forest Products":        Materials,
	"Building Materials":     Materials,
	"Plastic Products":       Materials,
	// Real Estate
	"Real Estate Investment Trusts": RealEstate,
	"Real Estate":                   RealEstate,
	"Building operators":            RealEstate,
	// Utilities
	"Electric Utilities: Central": Utilities,
	"Power Generation":            Utilities,
	"Water Supply":                Utilities,
}
