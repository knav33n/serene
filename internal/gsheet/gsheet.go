// Package gsheet updates rows of a Google Sheet with a service account.
package gsheet

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

const scope = "https://www.googleapis.com/auth/spreadsheets"

// Client edits one spreadsheet.
type Client struct {
	ID      string
	BaseURL string
	HTTP    *http.Client
	token   string
}

const tokenURL = "https://oauth2.googleapis.com/token"

// Key is a service account's email and its private key: the PEM body on one
// line (base64 PKCS#8), so that it fits in a .env.
type Key struct{ Email, Private string }

// ReadKey takes the Key out of the JSON file Google gives for it.
func ReadKey(path string) (Key, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return Key{}, err
	}
	var k struct {
		Email string `json:"client_email"`
		Key   string `json:"private_key"`
	}
	if err := json.Unmarshal(b, &k); err != nil {
		return Key{}, fmt.Errorf("%s: %w", path, err)
	}
	block, _ := pem.Decode([]byte(k.Key))
	if block == nil || k.Email == "" {
		return Key{}, fmt.Errorf("%s is not a service account key", path)
	}
	return Key{k.Email, base64.StdEncoding.EncodeToString(block.Bytes)}, nil
}

// Open signs in to one spreadsheet, which must be shared with k.Email.
func Open(ctx context.Context, k Key, spreadsheet string) (*Client, error) {
	der, err := base64.StdEncoding.DecodeString(k.Private)
	if err != nil {
		return nil, errors.New("service account key is not base64")
	}
	parsed, err := x509.ParsePKCS8PrivateKey(der)
	if err != nil {
		return nil, errors.New("service account key is not PKCS#8")
	}
	key, ok := parsed.(*rsa.PrivateKey)
	if !ok {
		return nil, errors.New("service account key is not RSA")
	}
	now := time.Now().Unix()
	claims, err := json.Marshal(map[string]any{"iss": k.Email, "scope": scope, "aud": tokenURL, "iat": now, "exp": now + 3600})
	if err != nil {
		return nil, err
	}
	enc := base64.RawURLEncoding.EncodeToString
	msg := enc([]byte(`{"alg":"RS256","typ":"JWT"}`)) + "." + enc(claims)
	sum := sha256.Sum256([]byte(msg))
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, sum[:])
	if err != nil {
		return nil, err
	}
	c := &Client{ID: spreadsheet, BaseURL: "https://sheets.googleapis.com/v4/spreadsheets/", HTTP: &http.Client{Timeout: 30 * time.Second}}
	form := url.Values{"grant_type": {"urn:ietf:params:oauth:grant-type:jwt-bearer"}, "assertion": {msg + "." + enc(sig)}}
	var tok struct {
		Token string `json:"access_token"`
	}
	if err := c.do(ctx, "POST", tokenURL, "application/x-www-form-urlencoded", []byte(form.Encode()), &tok); err != nil {
		return nil, fmt.Errorf("google sign-in: %w", err)
	}
	c.token = tok.Token
	return c, nil
}

func (c *Client) do(ctx context.Context, method, u, ctype string, body []byte, out any) error {
	req, err := http.NewRequestWithContext(ctx, method, u, bytes.NewReader(body))
	if err != nil {
		return err
	}
	if ctype != "" {
		req.Header.Set("Content-Type", ctype)
	}
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	res, err := c.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	b, err := io.ReadAll(res.Body)
	if err != nil {
		return err
	}
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("google sheets: %s: %.300s", res.Status, b)
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(b, out)
}

func (c *Client) call(ctx context.Context, method, path string, in, out any) error {
	var body []byte
	if in != nil {
		var err error
		if body, err = json.Marshal(in); err != nil {
			return err
		}
	}
	return c.do(ctx, method, c.BaseURL+c.ID+path, "application/json", body, out)
}

// Table is one tab: a header row, then rows known by their first cell, or by
// their first Keys cells together when the first alone repeats.
type Table struct {
	Tab    string
	Header []string
	Rows   [][]any
	Keys   int // leading cells that tell rows apart; 0 is 1
}

// key is what tells row r from the others.
func (t Table) key(r []any) string {
	k := make([]string, max(t.Keys, 1))
	for i := range k {
		if i < len(r) {
			k[i] = fmt.Sprint(r[i])
		}
	}
	return strings.Join(k, "\x00")
}

// Upsert writes each table's rows over the sheet's rows with the same key
// cells, wherever they are now, and adds the ones it lacks below the rest. It
// makes a missing tab, taking over an empty "Sheet1" for the first. Columns
// right of the header are never touched, and a tab whose header differs is an
// error, so it can't write over somebody's other data.
func (c *Client) Upsert(ctx context.Context, tables []Table) error {
	for _, t := range tables {
		if err := c.upsert(ctx, t); err != nil {
			return fmt.Errorf("tab %s: %w", t.Tab, err)
		}
	}
	return nil
}

func (c *Client) upsert(ctx context.Context, t Table) error {
	id, err := c.tab(ctx, t)
	if err != nil {
		return err
	}
	end := column(len(t.Header))
	have, err := c.values(ctx, t.Tab, "A1:"+end)
	if err != nil {
		return err
	}
	type rng struct {
		Range  string  `json:"range"`
		Values [][]any `json:"values"`
	}
	var data []rng
	row := func(n int, v []any) {
		data = append(data, rng{fmt.Sprintf("%s!A%d:%s%d", quote(t.Tab), n, end, n), [][]any{v}})
	}
	next := len(have) + 1
	if len(have) == 0 {
		h := make([]any, len(t.Header))
		for i, s := range t.Header {
			h[i] = s
		}
		row(1, h)
		next = 2
	} else if err := t.matches(have[0]); err != nil {
		return err
	}
	at := map[string]int{}
	for i, r := range have {
		if i > 0 && len(r) > 0 {
			at[t.key(r)] = i + 1
		}
	}
	for _, r := range t.Rows {
		if len(r) != len(t.Header) {
			return fmt.Errorf("row %v has %d cells, header %d", r[0], len(r), len(t.Header))
		}
		n, ok := at[t.key(r)]
		if !ok {
			n = next
			next++
		}
		row(n, r)
	}
	if len(data) == 0 {
		return nil
	}
	// RAW: text stays text and can't turn into a formula
	if err := c.call(ctx, "POST", "/values:batchUpdate", map[string]any{"valueInputOption": "RAW", "data": data}, nil); err != nil || len(have) > 0 {
		return err
	}
	return c.call(ctx, "POST", ":batchUpdate", map[string]any{"requests": []any{map[string]any{"autoResizeDimensions": map[string]any{
		"dimensions": map[string]any{"sheetId": id, "dimension": "COLUMNS", "startIndex": 0, "endIndex": len(t.Header)}}}}}, nil)
}

// Replace makes t's rows the only ones under its header: old rows past the
// new ones are blanked in the same write. It makes a missing tab, with a
// filter on the header. Columns right of the header are never touched, and a
// tab whose header differs is an error.
func (c *Client) Replace(ctx context.Context, t Table) error {
	if err := c.replace(ctx, t); err != nil {
		return fmt.Errorf("tab %s: %w", t.Tab, err)
	}
	return nil
}

func (c *Client) replace(ctx context.Context, t Table) error {
	id, err := c.tab(ctx, t)
	if err != nil {
		return err
	}
	end := column(len(t.Header))
	have, err := c.values(ctx, t.Tab, "A1:"+end)
	if err != nil {
		return err
	}
	if len(have) > 0 {
		if err := t.matches(have[0]); err != nil {
			return err
		}
	}
	h := make([]any, len(t.Header))
	for i, s := range t.Header {
		h[i] = s
	}
	rows := [][]any{h}
	for _, r := range t.Rows {
		if len(r) != len(t.Header) {
			return fmt.Errorf("row %v has %d cells, header %d", r[0], len(r), len(t.Header))
		}
		rows = append(rows, r)
	}
	for len(rows) < len(have) {
		blank := make([]any, len(t.Header))
		for i := range blank {
			blank[i] = ""
		}
		rows = append(rows, blank)
	}
	if len(rows) > 1000 { // a new tab's size; a write past the end is refused
		if err := c.call(ctx, "POST", ":batchUpdate", map[string]any{"requests": []any{map[string]any{"updateSheetProperties": map[string]any{
			"properties": map[string]any{"sheetId": id, "gridProperties": map[string]any{"rowCount": len(rows)}},
			"fields":     "gridProperties.rowCount"}}}}, nil); err != nil {
			return err
		}
	}
	if err := c.call(ctx, "POST", "/values:batchUpdate", map[string]any{"valueInputOption": "RAW", "data": []any{map[string]any{
		"range": fmt.Sprintf("%s!A1:%s%d", quote(t.Tab), end, len(rows)), "values": rows}}}, nil); err != nil || len(have) > 0 {
		return err
	}
	cols := map[string]any{"sheetId": id, "startColumnIndex": 0, "endColumnIndex": len(t.Header), "startRowIndex": 0}
	return c.call(ctx, "POST", ":batchUpdate", map[string]any{"requests": []any{
		map[string]any{"setBasicFilter": map[string]any{"filter": map[string]any{"range": cols}}},
		map[string]any{"autoResizeDimensions": map[string]any{
			"dimensions": map[string]any{"sheetId": id, "dimension": "COLUMNS", "startIndex": 0, "endIndex": len(t.Header)}}}}}, nil)
}

// matches is an error when a tab's first row isn't t's header.
func (t Table) matches(first []any) error {
	for i, s := range t.Header {
		if i >= len(first) || fmt.Sprint(first[i]) != s {
			return fmt.Errorf("its header row doesn't match at column %s (want %q), so nothing was written", column(i+1), s)
		}
	}
	return nil
}

func (c *Client) values(ctx context.Context, tab, cells string) ([][]any, error) {
	var out struct {
		Values [][]any `json:"values"`
	}
	err := c.call(ctx, "GET", "/values/"+url.PathEscape(quote(tab)+"!"+cells), nil, &out)
	return out.Values, err
}

// tab is the id of t's tab, made with a bold frozen header if it isn't there.
func (c *Client) tab(ctx context.Context, t Table) (int64, error) {
	var meta struct {
		Sheets []struct {
			Properties struct {
				ID    int64  `json:"sheetId"`
				Title string `json:"title"`
			} `json:"properties"`
		} `json:"sheets"`
	}
	if err := c.call(ctx, "GET", "?fields=sheets.properties(sheetId,title)", nil, &meta); err != nil {
		return 0, err
	}
	for _, s := range meta.Sheets {
		if s.Properties.Title == t.Tab {
			return s.Properties.ID, nil
		}
	}
	id := time.Now().UnixNano() % 1e9
	first := map[string]any{"addSheet": map[string]any{"properties": map[string]any{"sheetId": id, "title": t.Tab}}}
	if len(meta.Sheets) == 1 && meta.Sheets[0].Properties.Title == "Sheet1" {
		v, err := c.values(ctx, "Sheet1", "A1:ZZ")
		if err != nil {
			return 0, err
		}
		if len(v) == 0 {
			id = meta.Sheets[0].Properties.ID
			first = map[string]any{"updateSheetProperties": map[string]any{"properties": map[string]any{"sheetId": id, "title": t.Tab}, "fields": "title"}}
		}
	}
	return id, c.call(ctx, "POST", ":batchUpdate", map[string]any{"requests": []any{first,
		map[string]any{"updateSheetProperties": map[string]any{"properties": map[string]any{"sheetId": id,
			"gridProperties": map[string]any{"frozenRowCount": 1}}, "fields": "gridProperties.frozenRowCount"}},
		map[string]any{"repeatCell": map[string]any{"range": map[string]any{"sheetId": id, "startRowIndex": 0, "endRowIndex": 1},
			"cell":   map[string]any{"userEnteredFormat": map[string]any{"textFormat": map[string]any{"bold": true}, "wrapStrategy": "WRAP", "verticalAlignment": "MIDDLE"}},
			"fields": "userEnteredFormat(textFormat.bold,wrapStrategy,verticalAlignment)"}},
	}}, nil)
}

func quote(tab string) string { return "'" + strings.ReplaceAll(tab, "'", "''") + "'" }

// column is a 1-based column's letters.
func column(n int) string {
	s := ""
	for ; n > 0; n = (n - 1) / 26 {
		s = string(rune('A'+(n-1)%26)) + s
	}
	return s
}
