package gsheet

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"time"
)

// A service account has no Drive storage, so a new spreadsheet is made as the
// user and then shared with the service account, which does all the writing.
// The login reaches only the files this app makes and the one folder picked
// while signing in, which they go into.

const (
	driveScope = "https://www.googleapis.com/auth/drive.file"
	authURL    = "https://accounts.google.com/o/oauth2/v2/auth"
	sheetMIME  = "application/vnd.google-apps.spreadsheet"
)

// OAuthClient is the app's "Desktop app" client from Google Cloud.
type OAuthClient struct{ ID, Secret string }

// ReadOAuthClient takes the client out of the JSON file Google gives for it.
func ReadOAuthClient(path string) (OAuthClient, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return OAuthClient{}, err
	}
	var f struct {
		Installed struct {
			ID     string `json:"client_id"`
			Secret string `json:"client_secret"`
		} `json:"installed"`
	}
	if err := json.Unmarshal(b, &f); err != nil {
		return OAuthClient{}, fmt.Errorf("%s: %w", path, err)
	}
	if f.Installed.ID == "" {
		return OAuthClient{}, fmt.Errorf("%s is not a Desktop app OAuth client", path)
	}
	return OAuthClient{f.Installed.ID, f.Installed.Secret}, nil
}

// Login signs the user in with their browser, where they also pick folder to
// let the app into it, and returns a refresh token. show is given the address
// to open; Google sends the answer back to a port on this machine.
func Login(ctx context.Context, oc OAuthClient, folder string, show func(address string)) (string, error) {
	return login(ctx, oc, folder, tokenURL, show)
}

func login(ctx context.Context, oc OAuthClient, folder, tokenAt string, show func(string)) (string, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", err
	}
	state, verifier := random(), random()
	sum := sha256.Sum256([]byte(verifier))
	back := "http://" + ln.Addr().String()
	type answer struct {
		code, picked string
		err          error
	}
	got := make(chan answer, 1)
	srv := &http.Server{ReadHeaderTimeout: 10 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		// anything else that finds the port is not the answer
		if r.URL.Path != "/" || subtle.ConstantTimeCompare([]byte(q.Get("state")), []byte(state)) != 1 {
			http.NotFound(w, r)
			return
		}
		a := answer{code: q.Get("code"), picked: q.Get("picked_file_ids")}
		if a.code == "" {
			a.err = fmt.Errorf("google sign-in was refused: %q", q.Get("error"))
			fmt.Fprintln(w, "serene was not signed in. You can close this page.")
		} else {
			fmt.Fprintln(w, "Back to the terminal: serene is finishing the sign-in. You can close this page.")
		}
		select {
		case got <- a:
		default:
		}
	})}
	go srv.Serve(ln)
	defer func() {
		stop, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(stop)
	}()
	show(authURL + "?" + url.Values{"client_id": {oc.ID}, "redirect_uri": {back}, "response_type": {"code"}, "scope": {driveScope},
		"state": {state}, "code_challenge": {base64.RawURLEncoding.EncodeToString(sum[:])}, "code_challenge_method": {"S256"},
		"access_type": {"offline"}, "prompt": {"consent"},
		"trigger_onepick": {"true"}, "allow_folder_selection": {"true"}, "file_ids": {folder}}.Encode())
	var a answer
	select {
	case <-ctx.Done():
		return "", fmt.Errorf("google sign-in: %w", ctx.Err())
	case a = <-got:
	}
	if a.err != nil {
		return "", a.err
	}
	if !slices.Contains(strings.Split(a.picked, ","), folder) {
		return "", errors.New("the folder wasn't picked: sign in again and select it")
	}
	var tok struct {
		Refresh string `json:"refresh_token"`
		Scope   string `json:"scope"`
	}
	if err := postToken(ctx, tokenAt, url.Values{"grant_type": {"authorization_code"}, "code": {a.code}, "redirect_uri": {back},
		"client_id": {oc.ID}, "client_secret": {oc.Secret}, "code_verifier": {verifier}}, &tok); err != nil {
		return "", err
	}
	if !strings.Contains(" "+tok.Scope+" ", " "+driveScope+" ") {
		return "", errors.New("the Google Drive permission wasn't ticked: sign in again and allow it")
	}
	if tok.Refresh == "" {
		return "", errors.New("google sign-in gave no refresh token")
	}
	return tok.Refresh, nil
}

func postToken(ctx context.Context, at string, form url.Values, out any) error {
	c := &Client{HTTP: &http.Client{Timeout: 30 * time.Second}}
	if err := c.do(ctx, "POST", at, "application/x-www-form-urlencoded", []byte(form.Encode()), out); err != nil {
		return fmt.Errorf("google sign-in: %w", err)
	}
	return nil
}

func random() string {
	b := make([]byte, 32)
	rand.Read(b) // never fails
	return base64.RawURLEncoding.EncodeToString(b)
}

// Drive makes spreadsheets in one folder of the user's Drive.
type Drive struct {
	Folder  string
	BaseURL string
	c       *Client
}

// OpenDrive signs in with the refresh token Login gave.
func OpenDrive(ctx context.Context, oc OAuthClient, refresh, folder string) (*Drive, error) {
	var tok struct {
		Token string `json:"access_token"`
	}
	if err := postToken(ctx, tokenURL, url.Values{"grant_type": {"refresh_token"}, "refresh_token": {refresh},
		"client_id": {oc.ID}, "client_secret": {oc.Secret}}, &tok); err != nil {
		return nil, err
	}
	return &Drive{Folder: folder, BaseURL: "https://www.googleapis.com/drive/v3", c: &Client{HTTP: &http.Client{Timeout: 30 * time.Second}, token: tok.Token}}, nil
}

// Check is the folder's name, or an error when the app can't add files to it.
func (d *Drive) Check(ctx context.Context) (string, error) {
	var f struct {
		Name string `json:"name"`
		Can  struct {
			Add bool `json:"canAddChildren"`
		} `json:"capabilities"`
	}
	if err := d.call(ctx, "GET", "/files/"+url.PathEscape(d.Folder)+"?fields=name,capabilities(canAddChildren)&supportsAllDrives=true", nil, &f); err != nil {
		return "", fmt.Errorf("drive folder %s: %w", d.Folder, err)
	}
	if !f.Can.Add {
		return "", fmt.Errorf("serene may not add files to the Drive folder %q", f.Name)
	}
	return f.Name, nil
}

// Spreadsheet is the id of the spreadsheet called name, which editor can
// write to. It makes what is missing, so a run that failed halfway can be
// repeated; made says whether the spreadsheet is new.
func (d *Drive) Spreadsheet(ctx context.Context, name, editor string) (id string, made bool, err error) {
	q := fmt.Sprintf("name = '%s' and '%s' in parents and mimeType = '%s' and trashed = false", strings.NewReplacer(`\`, `\\`, `'`, `\'`).Replace(name), d.Folder, sheetMIME)
	var found struct {
		Files []struct {
			ID          string `json:"id"`
			Permissions []struct {
				Email string `json:"emailAddress"`
				Role  string `json:"role"`
			} `json:"permissions"`
		} `json:"files"`
	}
	if err := d.call(ctx, "GET", "/files?"+url.Values{"q": {q}, "fields": {"files(id,permissions(emailAddress,role))"}}.Encode(), nil, &found); err != nil {
		return "", false, err
	}
	switch len(found.Files) {
	case 0:
		var f struct {
			ID string `json:"id"`
		}
		if err := d.call(ctx, "POST", "/files?fields=id", map[string]any{"name": name, "mimeType": sheetMIME, "parents": []string{d.Folder}}, &f); err != nil {
			return "", false, err
		}
		id, made = f.ID, true
	case 1:
		id = found.Files[0].ID
		for _, p := range found.Files[0].Permissions {
			if strings.EqualFold(p.Email, editor) && (p.Role == "writer" || p.Role == "owner") {
				return id, false, nil
			}
		}
	default:
		return "", false, fmt.Errorf("serene made %d sheets called %q: rename one", len(found.Files), name)
	}
	if err := d.call(ctx, "POST", "/files/"+url.PathEscape(id)+"/permissions?sendNotificationEmail=false&fields=id",
		map[string]any{"type": "user", "role": "writer", "emailAddress": editor}, nil); err != nil {
		return id, made, fmt.Errorf("sheet %s is there but isn't shared with the service account (run this again): %w", id, err)
	}
	return id, made, nil
}

func (d *Drive) call(ctx context.Context, method, path string, in, out any) error {
	var body []byte
	if in != nil {
		var err error
		if body, err = json.Marshal(in); err != nil {
			return err
		}
	}
	return d.c.do(ctx, method, d.BaseURL+path, "application/json", body, out)
}
