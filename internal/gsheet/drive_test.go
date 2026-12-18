package gsheet

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestLogin(t *testing.T) {
	var challenge string
	scope, picked := driveScope, "F"
	tok := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sum := sha256.Sum256([]byte(r.FormValue("code_verifier")))
		if r.FormValue("code") != "C" || base64.RawURLEncoding.EncodeToString(sum[:]) != challenge {
			t.Errorf("token request %v", r.Form)
		}
		io.WriteString(w, `{"refresh_token":"R","scope":"`+scope+`"}`)
	}))
	defer tok.Close()
	browser := func(address string) {
		u, _ := url.Parse(address)
		q := u.Query()
		challenge = q.Get("code_challenge")
		get := func(v url.Values) int {
			res, err := http.Get(q.Get("redirect_uri") + "/?" + v.Encode())
			if err != nil {
				t.Error(err)
				return 0
			}
			res.Body.Close()
			return res.StatusCode
		}
		if s := get(url.Values{"code": {"forged"}, "state": {"x"}}); s != http.StatusNotFound {
			t.Errorf("a wrong state got %d", s)
		}
		get(url.Values{"code": {"C"}, "state": {q.Get("state")}, "picked_file_ids": {picked}})
	}
	if r, err := login(context.Background(), OAuthClient{"id", "s"}, "F", tok.URL, browser); err != nil || r != "R" {
		t.Errorf("login = %q, %v", r, err)
	}
	picked = "G"
	if _, err := login(context.Background(), OAuthClient{"id", "s"}, "F", tok.URL, browser); err == nil {
		t.Error("a login with another folder was taken")
	}
	scope, picked = "openid", "F"
	if _, err := login(context.Background(), OAuthClient{"id", "s"}, "F", tok.URL, browser); err == nil {
		t.Error("a login without the Drive permission was taken")
	}
}

func TestSpreadsheet(t *testing.T) {
	for _, tc := range []struct {
		name, files  string
		made, shares bool
		fails        bool
	}{
		{"new", `[]`, true, true, false},
		{"shared already", `[{"id":"S","permissions":[{"emailAddress":"bot@x","role":"writer"}]}]`, false, false, false},
		{"left unshared", `[{"id":"S","permissions":[{"emailAddress":"me@x","role":"owner"}]}]`, false, true, false},
		{"two", `[{"id":"S"},{"id":"T"}]`, false, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var made, shared bool
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				b, _ := io.ReadAll(r.Body)
				switch {
				case r.Method == "GET":
					if q := r.URL.Query().Get("q"); !strings.HasPrefix(q, `name = 'Bob\'s' and 'F' in parents and `) {
						t.Errorf("query %s", q)
					}
					io.WriteString(w, `{"files":`+tc.files+`}`)
				case r.URL.Path == "/files":
					made = strings.Contains(string(b), `"parents":["F"]`)
					io.WriteString(w, `{"id":"S"}`)
				case r.URL.Path == "/files/S/permissions":
					shared = strings.Contains(string(b), `"bot@x"`)
					io.WriteString(w, `{}`)
				}
			}))
			defer srv.Close()
			d := &Drive{Folder: "F", BaseURL: srv.URL, c: &Client{HTTP: srv.Client()}}
			id, isNew, err := d.Spreadsheet(context.Background(), "Bob's", "bot@x")
			if (err != nil) != tc.fails || isNew != tc.made || made != tc.made || shared != tc.shares || (!tc.fails && id != "S") {
				t.Errorf("id %q new %v made %v shared %v err %v", id, isNew, made, shared, err)
			}
		})
	}
}
