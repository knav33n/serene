package gsheet

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestColumn(t *testing.T) {
	for n, want := range map[int]string{1: "A", 26: "Z", 27: "AA", 52: "AZ", 53: "BA"} {
		if got := column(n); got != want {
			t.Errorf("column(%d) = %s, want %s", n, got, want)
		}
	}
}

func TestUpsert(t *testing.T) {
	header := `["ID","Net"]`
	var wrote string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.Contains(r.URL.Path, "/values/"):
			io.WriteString(w, `{"values":[`+header+`,["2",5],["1",7]]}`)
		case strings.HasSuffix(r.URL.Path, "/values:batchUpdate"):
			b, _ := io.ReadAll(r.Body)
			var x struct{ Data any }
			_ = json.Unmarshal(b, &x)
			d, _ := json.Marshal(x.Data)
			wrote = string(d)
			io.WriteString(w, `{}`)
		default:
			io.WriteString(w, `{"sheets":[{"properties":{"sheetId":0,"title":"T"}}]}`)
		}
	}))
	defer srv.Close()
	c := &Client{ID: "x", BaseURL: srv.URL + "/", HTTP: srv.Client()}
	tb := []Table{{Tab: "T", Header: []string{"ID", "Net"}, Rows: [][]any{{"1", 8}, {"3", 9}}}}
	// 1 was moved to row 3 by a sort and is updated there; 3 is new
	if err := c.Upsert(context.Background(), tb); err != nil {
		t.Fatal(err)
	}
	if want := `[{"range":"'T'!A3:B3","values":[["1",8]]},{"range":"'T'!A4:B4","values":[["3",9]]}]`; wrote != want {
		t.Errorf("wrote %s\nwant  %s", wrote, want)
	}
	header, wrote = `["ID","Mine"]`, ""
	if err := c.Upsert(context.Background(), tb); err == nil || wrote != "" {
		t.Errorf("other header: err %v, wrote %q", err, wrote)
	}
}

// Two rows of one day are each updated in their own place.
func TestUpsertTwoKeys(t *testing.T) {
	var wrote string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.Contains(r.URL.Path, "/values/"):
			io.WriteString(w, `{"values":[["Day","Rank","Status"],["d1","1","Open"],["d1","2","Open"]]}`)
		case strings.HasSuffix(r.URL.Path, "/values:batchUpdate"):
			b, _ := io.ReadAll(r.Body)
			var x struct{ Data any }
			_ = json.Unmarshal(b, &x)
			d, _ := json.Marshal(x.Data)
			wrote = string(d)
			io.WriteString(w, `{}`)
		default:
			io.WriteString(w, `{"sheets":[{"properties":{"sheetId":0,"title":"T"}}]}`)
		}
	}))
	defer srv.Close()
	c := &Client{ID: "x", BaseURL: srv.URL + "/", HTTP: srv.Client()}
	tb := []Table{{Tab: "T", Keys: 2, Header: []string{"Day", "Rank", "Status"},
		Rows: [][]any{{"d1", 1, "Closed"}, {"d1", 2, "Closed"}, {"d2", 1, "Open"}}}}
	if err := c.Upsert(context.Background(), tb); err != nil {
		t.Fatal(err)
	}
	if want := `[{"range":"'T'!A2:C2","values":[["d1",1,"Closed"]]},{"range":"'T'!A3:C3","values":[["d1",2,"Closed"]]},{"range":"'T'!A4:C4","values":[["d2",1,"Open"]]}]`; wrote != want {
		t.Errorf("wrote %s\nwant  %s", wrote, want)
	}
}

func TestReplaceBlanksOldRows(t *testing.T) {
	header := `["Stock","Sector"]`
	var wrote string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.Contains(r.URL.Path, "/values/"):
			io.WriteString(w, `{"values":[`+header+`,["A","x"],["B","y"],["C","z"]]}`)
		case strings.HasSuffix(r.URL.Path, "/values:batchUpdate"):
			b, _ := io.ReadAll(r.Body)
			var x struct{ Data any }
			_ = json.Unmarshal(b, &x)
			d, _ := json.Marshal(x.Data)
			wrote = string(d)
			io.WriteString(w, `{}`)
		case r.Method == "POST":
			io.WriteString(w, `{}`)
		default:
			io.WriteString(w, `{"sheets":[{"properties":{"sheetId":0,"title":"T"}}]}`)
		}
	}))
	defer srv.Close()
	c := &Client{ID: "x", BaseURL: srv.URL + "/", HTTP: srv.Client()}
	tb := Table{Tab: "T", Header: []string{"Stock", "Sector"}, Rows: [][]any{{"D", "x"}}}
	if err := c.Replace(context.Background(), tb); err != nil {
		t.Fatal(err)
	}
	if want := `[{"range":"'T'!A1:B4","values":[["Stock","Sector"],["D","x"],["",""],["",""]]}]`; wrote != want {
		t.Errorf("wrote %s\nwant  %s", wrote, want)
	}
	header, wrote = `["Mine"]`, ""
	if err := c.Replace(context.Background(), tb); err == nil || wrote != "" {
		t.Errorf("other header: err %v, wrote %q", err, wrote)
	}
}
