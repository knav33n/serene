package auth

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// FyersAuto logs in to Fyers with no browser, the way Fyers's own TOTP
// sample does: the client ID, then the TOTP, then the PIN give a login
// session, which asks for the app's auth code; Exchange turns that into the
// day's token as a browser login would.
type FyersAuto struct {
	Login    *Fyers
	ClientID string // the Fyers ID, e.g. XA12345
	PIN      Secret
	TOTP     []byte // ParseTOTPSecret's
	// LoginURL is Fyers's login service, https://api-t2.fyers.in/vagator/v2 by default.
	LoginURL string
	Now      func() time.Time
	Sleep    func(time.Duration)
}

func (f *FyersAuto) Name() string { return "fyers" }

func (f *FyersAuto) loginBase() string {
	if f.LoginURL != "" {
		return f.LoginURL
	}
	return "https://api-t2.fyers.in/vagator/v2"
}

// fyersPost posts JSON and decodes the reply; bearer, if set, authorizes it.
func fyersPost(ctx context.Context, u, bearer string, body any, out any) error {
	b, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(b))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	status, resp, err := send(req)
	if err != nil {
		return err
	}
	var r struct {
		S       string `json:"s"`
		Code    int    `json:"code"`
		Message string `json:"message"`
	}
	_ = json.Unmarshal(resp, &r)
	// The auth code comes back with code 308 and s ok.
	if r.S != "ok" || (status != http.StatusOK && status != http.StatusPermanentRedirect) {
		return errors.New(fyersError(status, r.Code, r.Message))
	}
	return json.Unmarshal(resp, out)
}

// Auto logs in.
func (f *FyersAuto) Auto(ctx context.Context) (Token, error) {
	b64 := func(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }
	var step struct {
		RequestKey string `json:"request_key"`
	}
	if err := fyersPost(ctx, f.loginBase()+"/send_login_otp_v2", "", map[string]string{"fy_id": b64(f.ClientID), "app_id": "2"}, &step); err != nil {
		return Token{}, fmt.Errorf("fyers client ID: %w", err)
	}
	code := freshTOTP(f.TOTP, func() time.Time { return now(f.Now) }, sleeper(f.Sleep))
	if err := fyersPost(ctx, f.loginBase()+"/verify_otp", "", map[string]string{"request_key": step.RequestKey, "otp": code}, &step); err != nil {
		return Token{}, fmt.Errorf("fyers TOTP: %w", err)
	}
	var pin struct {
		Data struct {
			AccessToken string `json:"access_token"`
		} `json:"data"`
	}
	if err := fyersPost(ctx, f.loginBase()+"/verify_pin_v2", "", map[string]string{"request_key": step.RequestKey,
		"identity_type": "pin", "identifier": b64(f.PIN.Reveal())}, &pin); err != nil {
		return Token{}, fmt.Errorf("fyers PIN: %w", err)
	}
	if pin.Data.AccessToken == "" {
		return Token{}, errors.New("fyers PIN: no login session came back")
	}
	app, kind, ok := strings.Cut(f.Login.AppID, "-")
	if !ok {
		return Token{}, fmt.Errorf("FYERS_APP_ID %q isn't APPID-TYPE", f.Login.AppID)
	}
	var auth struct {
		URL string `json:"Url"`
	}
	if err := fyersPost(ctx, f.Login.base()+"/token", pin.Data.AccessToken, map[string]any{"fyers_id": f.ClientID,
		"app_id": app, "redirect_uri": f.Login.RedirectURI, "appType": kind, "code_challenge": "", "state": "serene",
		"scope": "", "nonce": "", "response_type": "code", "create_cookie": true}, &auth); err != nil {
		return Token{}, fmt.Errorf("fyers app auth code: %w", err)
	}
	u, err := url.Parse(auth.URL)
	if err != nil || u.Query().Get("auth_code") == "" {
		return Token{}, errors.New("fyers app auth code: none in its redirect")
	}
	return f.Login.Exchange(ctx, u.Query())
}
