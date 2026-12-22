package auth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"
	"time"

	"serene/internal/chrome"
)

// Upstox and Breeze have no login API: their own login pages are filled in
// a headless Chrome, and the code or apisession is taken from the request
// that the page then sends to the app's redirect URL. The page's fields are
// found by the ids the brokers use today; when a broker changes its page the
// login fails, saying which step it got to.

// Browser says how a login's Chrome runs.
type Browser struct {
	Bin  string // Chrome's executable; chrome.Find's when empty
	Dir  string // where each login's throwaway profile goes (snap Chromium can't use /tmp or a dot directory)
	Show bool   // a window instead of headless, to watch a login
}

// session is one login's Chrome, watching for the redirect.
type session struct {
	p    *chrome.Page
	hits chan string
	dir  string
}

// open starts Chrome; match picks out the redirect from each request the
// page sends (its URL and, for a form post, its body) and returns what to
// keep of it.
func (b Browser) open(ctx context.Context, name string, match func(u, body string) (string, bool)) (*session, error) {
	if err := os.MkdirAll(b.Dir, 0o700); err != nil {
		return nil, err
	}
	dir, err := os.MkdirTemp(b.Dir, name+"-")
	if err != nil {
		return nil, err
	}
	s := &session{hits: make(chan string, 4), dir: dir}
	onEvent := func(method string, params json.RawMessage) {
		if method != "Network.requestWillBeSent" {
			return
		}
		var ev struct {
			Request struct {
				URL      string `json:"url"`
				PostData string `json:"postData"`
			} `json:"request"`
		}
		if json.Unmarshal(params, &ev) != nil {
			return
		}
		if v, ok := match(ev.Request.URL, ev.Request.PostData); ok {
			select {
			case s.hits <- v:
			default:
			}
		}
	}
	p, err := chrome.Open(ctx, chrome.Options{Bin: b.Bin, Profile: dir, Headless: !b.Show, OnEvent: onEvent,
		Args: []string{"--window-size=1280,900"}})
	if err != nil {
		os.RemoveAll(dir)
		return nil, fmt.Errorf("start Chrome: %w", err)
	}
	s.p = p
	// Some login pages turn a headless browser away by its user agent.
	var v struct {
		UserAgent string `json:"userAgent"`
	}
	if err := p.Call(ctx, "Browser.getVersion", nil, &v); err == nil && v.UserAgent != "" {
		_ = p.Call(ctx, "Network.setUserAgentOverride", map[string]any{"userAgent": strings.ReplaceAll(v.UserAgent, "HeadlessChrome", "Chrome")}, nil)
	}
	if err := p.Call(ctx, "Network.enable", nil, nil); err != nil {
		s.close()
		return nil, err
	}
	return s, nil
}

func (s *session) close() {
	s.p.Close()
	os.RemoveAll(s.dir)
}

func (s *session) navigate(ctx context.Context, u string) error {
	return s.p.Call(ctx, "Page.navigate", map[string]any{"url": u}, nil)
}

// visible is JavaScript that is true when sel is on the page and shown.
func visible(sel string) string {
	return fmt.Sprintf(`(()=>{const e=document.querySelector(%s);return !!e&&e.offsetParent!==null&&!e.disabled})()`, chrome.JSString(sel))
}

// wait polls the JavaScript condition until it is true. Failing, it says
// what step it was and what the page showed.
func (s *session) wait(ctx context.Context, step, cond string, d time.Duration) error {
	end := time.Now().Add(d)
	for {
		var ok bool
		if err := s.p.Eval(ctx, cond, &ok); err == nil && ok {
			return nil
		}
		if time.Now().After(end) {
			return fmt.Errorf("%s: not there after %s (the page says %q)", step, d, s.text(ctx))
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(300 * time.Millisecond):
		}
	}
}

// text is the start of the page's visible text, for an error. Typed values
// aren't in it.
func (s *session) text(ctx context.Context) string {
	var t string
	_ = s.p.Eval(ctx, `(document.body&&document.body.innerText||"").replace(/\s+/g," ").trim()`, &t)
	if r := []rune(t); len(r) > 200 {
		t = string(r[:200]) + "…"
	}
	return t
}

// fill focuses the field and types into it, as a person would, so that the
// page's own scripts see the input.
func (s *session) fill(ctx context.Context, sel, text string) error {
	var ok bool
	if err := s.p.Eval(ctx, fmt.Sprintf(`(()=>{const e=document.querySelector(%s);if(!e)return false;e.focus();return true})()`, chrome.JSString(sel)), &ok); err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("no %s on the page", sel)
	}
	return s.p.Type(ctx, text)
}

func (s *session) click(ctx context.Context, sel string) error {
	var ok bool
	if err := s.p.Eval(ctx, fmt.Sprintf(`(()=>{const e=document.querySelector(%s);if(!e)return false;e.click();return true})()`, chrome.JSString(sel)), &ok); err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("no %s on the page", sel)
	}
	return nil
}

// redirect waits for the request to the app's redirect URL.
func (s *session) redirect(ctx context.Context, step string, d time.Duration) (string, error) {
	select {
	case v := <-s.hits:
		return v, nil
	case <-time.After(d):
		return "", fmt.Errorf("%s: no redirect to the app after %s (the page says %q)", step, d, s.text(ctx))
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

// UpstoxAuto logs in on Upstox's login page: mobile number, TOTP, PIN.
type UpstoxAuto struct {
	Login   *Upstox
	Mobile  string
	PIN     Secret
	TOTP    []byte
	Browser Browser
	Now     func() time.Time
	Sleep   func(time.Duration)
}

func (u *UpstoxAuto) Name() string { return "upstox" }

// Auto logs in.
func (u *UpstoxAuto) Auto(ctx context.Context) (Token, error) {
	s, err := u.Browser.open(ctx, "upstox", func(raw, _ string) (string, bool) {
		return raw, strings.HasPrefix(raw, u.Login.RedirectURI) && strings.Contains(raw, "code=")
	})
	if err != nil {
		return Token{}, err
	}
	defer s.close()
	if err := s.navigate(ctx, u.Login.LoginURL("serene")); err != nil {
		return Token{}, err
	}
	steps := []struct {
		name, field, value, button string
	}{
		{"mobile number", "#mobileNum", u.Mobile, "#getOtp"},
		{"TOTP", "#otpNum", "", "#continueBtn"},
		{"PIN", "#pinCode", u.PIN.Reveal(), "#pinContinueBtn"},
	}
	for _, st := range steps {
		if err := s.wait(ctx, "upstox "+st.name, visible(st.field), 30*time.Second); err != nil {
			return Token{}, err
		}
		v := st.value
		if st.name == "TOTP" {
			v = freshTOTP(u.TOTP, func() time.Time { return now(u.Now) }, sleeper(u.Sleep))
		}
		if err := s.fill(ctx, st.field, v); err != nil {
			return Token{}, fmt.Errorf("upstox %s: %w", st.name, err)
		}
		if err := s.wait(ctx, "upstox "+st.name+" button", visible(st.button), 10*time.Second); err != nil {
			return Token{}, err
		}
		if err := s.click(ctx, st.button); err != nil {
			return Token{}, fmt.Errorf("upstox %s: %w", st.name, err)
		}
	}
	raw, err := s.redirect(ctx, "upstox after the PIN", 40*time.Second)
	if err != nil {
		return Token{}, err
	}
	back, err := url.Parse(raw)
	if err != nil {
		return Token{}, errors.New("upstox's redirect isn't a URL")
	}
	return u.Login.Exchange(ctx, back.Query())
}

// BreezeAuto logs in on ICICI Direct's API login page: user ID, password,
// then the TOTP.
type BreezeAuto struct {
	Login    *Breeze
	UserID   string
	Password Secret
	TOTP     []byte
	Browser  Browser
	Now      func() time.Time
	Sleep    func(time.Duration)
}

func (b *BreezeAuto) Name() string { return "breeze" }

// breezeSession finds the apisession in a request's URL or form body.
func breezeSession(raw, body string) (string, bool) {
	if u, err := url.Parse(raw); err == nil {
		if v := u.Query().Get("apisession"); v != "" {
			return v, true
		}
	}
	if q, err := url.ParseQuery(body); err == nil {
		if v := q.Get("apisession"); v != "" {
			return v, true
		}
	}
	return "", false
}

// The OTP step's boxes and its submit button. ICICI shows one box a digit.
const breezeOTPBoxes = `[...document.querySelectorAll('input[tg-nm="otp"],input[id^="otp"],input[name^="otp"]')].filter(e=>e.offsetParent!==null)`

const breezeOTPSubmit = `(()=>{const b=document.querySelector("#Button1");if(b&&b.offsetParent!==null){b.click();return true}
for(const e of document.querySelectorAll('input[type=button],input[type=submit],button')){
const t=(e.value||e.innerText||"").trim();if(e.offsetParent!==null&&/submit|verify|proceed|login/i.test(t)){e.click();return true}}return false})()`

// Auto logs in.
func (b *BreezeAuto) Auto(ctx context.Context) (Token, error) {
	s, err := b.Browser.open(ctx, "breeze", breezeSession)
	if err != nil {
		return Token{}, err
	}
	defer s.close()
	if err := s.navigate(ctx, b.Login.LoginURL("")); err != nil {
		return Token{}, err
	}
	if err := s.wait(ctx, "icici login page", visible("#txtuid"), 30*time.Second); err != nil {
		return Token{}, err
	}
	if err := s.fill(ctx, "#txtuid", b.UserID); err != nil {
		return Token{}, fmt.Errorf("icici user ID: %w", err)
	}
	if err := s.fill(ctx, "#txtPass", b.Password.Reveal()); err != nil {
		return Token{}, fmt.Errorf("icici password: %w", err)
	}
	if err := s.p.Eval(ctx, `(()=>{const c=document.querySelector("#chkssTnc");if(c&&!c.checked)c.click()})()`, nil); err != nil {
		return Token{}, err
	}
	if err := s.click(ctx, "#btnSubmit"); err != nil {
		return Token{}, fmt.Errorf("icici login: %w", err)
	}
	if err := s.wait(ctx, "icici TOTP", breezeOTPBoxes+`.length>0`, 30*time.Second); err != nil {
		return Token{}, err
	}
	code := freshTOTP(b.TOTP, func() time.Time { return now(b.Now) }, sleeper(b.Sleep))
	var boxes int
	if err := s.p.Eval(ctx, breezeOTPBoxes+`.length`, &boxes); err != nil {
		return Token{}, err
	}
	for i := range boxes {
		v := code
		if boxes > 1 {
			if i >= len(code) {
				break
			}
			v = code[i : i+1]
		}
		if err := s.p.Eval(ctx, fmt.Sprintf(`%s[%d].focus()`, breezeOTPBoxes, i), nil); err != nil {
			return Token{}, err
		}
		if err := s.p.Type(ctx, v); err != nil {
			return Token{}, err
		}
		if boxes == 1 {
			break
		}
	}
	var clicked bool
	if err := s.p.Eval(ctx, breezeOTPSubmit, &clicked); err != nil {
		return Token{}, err
	}
	if !clicked {
		return Token{}, fmt.Errorf("icici TOTP: no submit button (the page says %q)", s.text(ctx))
	}
	session, err := s.redirect(ctx, "icici after the TOTP", 40*time.Second)
	if err != nil {
		return Token{}, err
	}
	return b.Login.Exchange(ctx, url.Values{"apisession": {session}})
}

func sleeper(f func(time.Duration)) func(time.Duration) {
	if f != nil {
		return f
	}
	return time.Sleep
}
