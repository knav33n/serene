package auth

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strings"
	"testing"
	"time"
)

var totpKey, _ = ParseTOTPSecret("JBSWY3DPEHPK3PXPJBSWY3DPEHPK3PXP")

func fixedNow() time.Time { return time.Date(2026, 12, 23, 7, 40, 10, 0, time.UTC) }

func TestFreshTOTPWaitsOutAStepEnd(t *testing.T) {
	at := time.Date(2026, 12, 23, 7, 40, 27, 0, time.UTC) // 3s left
	var slept time.Duration
	code := freshTOTP(totpKey, func() time.Time { return at.Add(slept) }, func(d time.Duration) { slept = d })
	if slept < 3*time.Second {
		t.Fatalf("slept %s, want past the step's end", slept)
	}
	if want := TOTPCode(totpKey, at.Add(slept).Unix()/30); code != want {
		t.Fatalf("code %s, want the next step's %s", code, want)
	}
	slept = 0
	freshTOTP(totpKey, fixedNow, func(d time.Duration) { slept = d })
	if slept != 0 {
		t.Fatalf("slept %s with 20s left", slept)
	}
}

func TestFyersAuto(t *testing.T) {
	code := TOTPCode(totpKey, fixedNow().Unix()/30)
	b64 := func(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var in map[string]any
		_ = json.NewDecoder(r.Body).Decode(&in)
		reply := func(v map[string]any) { v["s"] = "ok"; _ = json.NewEncoder(w).Encode(v) }
		switch r.URL.Path {
		case "/vagator/send_login_otp_v2":
			if in["fy_id"] != b64("XA12345") || in["app_id"] != "2" {
				t.Errorf("send_login_otp_v2 got %v", in)
			}
			reply(map[string]any{"request_key": "k1"})
		case "/vagator/verify_otp":
			if in["request_key"] != "k1" || in["otp"] != code {
				w.WriteHeader(400)
				_ = json.NewEncoder(w).Encode(map[string]any{"s": "error", "code": -1, "message": "bad otp"})
				return
			}
			reply(map[string]any{"request_key": "k2"})
		case "/vagator/verify_pin_v2":
			if in["request_key"] != "k2" || in["identifier"] != b64("1234") || in["identity_type"] != "pin" {
				t.Errorf("verify_pin_v2 got %v", in)
			}
			reply(map[string]any{"data": map[string]any{"access_token": "session"}})
		case "/api/token":
			if r.Header.Get("Authorization") != "Bearer session" || in["app_id"] != "ABCD" || in["appType"] != "100" ||
				in["redirect_uri"] != "https://x.test/cb" || in["fyers_id"] != "XA12345" {
				t.Errorf("token got %v %q", in, r.Header.Get("Authorization"))
			}
			w.WriteHeader(http.StatusPermanentRedirect)
			reply(map[string]any{"code": 308, "Url": "https://x.test/cb?s=ok&code=200&auth_code=AC&state=serene"})
		case "/api/validate-authcode":
			if in["code"] != "AC" || in["appIdHash"] != appIDHash("ABCD-100", "sec") {
				t.Errorf("validate-authcode got %v", in)
			}
			reply(map[string]any{"access_token": "TOKEN"})
		default:
			t.Errorf("unexpected %s", r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	defer srv.Close()
	f := &FyersAuto{Login: &Fyers{AppID: "ABCD-100", Secret: "sec", RedirectURI: "https://x.test/cb", BaseURL: srv.URL + "/api", Now: fixedNow},
		ClientID: "XA12345", PIN: "1234", TOTP: totpKey, LoginURL: srv.URL + "/vagator", Now: fixedNow}
	tok, err := f.Auto(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if tok.AccessToken.Reveal() != "TOKEN" || tok.Broker != "fyers" {
		t.Fatalf("got %+v", tok)
	}

	f.TOTP, _ = ParseTOTPSecret("GEZDGNBVGY3TQOJQGEZDGNBVGY3TQOJQ")
	if _, err := f.Auto(context.Background()); err == nil || !strings.Contains(err.Error(), "fyers TOTP: bad otp") {
		t.Fatalf("a wrong TOTP gave %v", err)
	}
}

func TestBreezeSession(t *testing.T) {
	for _, c := range []struct {
		url, body, want string
	}{
		{"http://127.0.0.1:8080/callback/breeze?apisession=123", "", "123"},
		{"https://x.test/cb", "apisession=456&x=1", "456"},
		{"https://api.icicidirect.com/apiuser/login?api_key=k", "", ""},
	} {
		got, ok := breezeSession(c.url, c.body)
		if got != c.want || ok != (c.want != "") {
			t.Errorf("breezeSession(%q, %q) = %q, %v", c.url, c.body, got, ok)
		}
	}
}

func TestAutoFromEnv(t *testing.T) {
	providers := map[string]Provider{"fyers": &Fyers{AppID: "A-100"}, "upstox": &Upstox{}, "breeze": &Breeze{}}
	for _, n := range []string{"UPSTOX_MOBILE", "UPSTOX_PIN", "UPSTOX_TOTP_KEY", "BREEZE_USER_ID", "BREEZE_PASSWORD", "BREEZE_TOTP_KEY"} {
		t.Setenv(n, "")
	}
	t.Setenv("FYERS_CLIENT_ID", "XA1")
	t.Setenv("FYERS_PIN", "1234")
	t.Setenv("FYERS_TOTP_KEY", "JBSWY3DPEHPK3PXP")
	t.Setenv("BREEZE_USER_ID", "me") // the rest missing
	autos, err := AutoFromEnv(providers, Browser{})
	if len(autos) != 1 || autos[0].Name() != "fyers" {
		t.Fatalf("got %d logins", len(autos))
	}
	if err == nil || !strings.Contains(err.Error(), "BREEZE_PASSWORD, BREEZE_TOTP_KEY") {
		t.Fatalf("a half-set ICICI gave %v", err)
	}
}

// A fake of Upstox's login page, with its field ids, driven by a real
// headless Chrome when one is installed.
const fakeUpstox = `<!doctype html><body>
<div id=s1><input id=mobileNum><button id=getOtp disabled>Get OTP</button></div>
<div id=s2 style=display:none><input id=otpNum><button id=continueBtn>Continue</button></div>
<div id=s3 style=display:none><input id=pinCode type=password><button id=pinContinueBtn>Continue</button></div>
<script>
const $=id=>document.getElementById(id), show=n=>{for(const i of [1,2,3])$("s"+i).style.display=i==n?"":"none"};
$("mobileNum").addEventListener("input",e=>{$("getOtp").disabled=e.target.value.length!=10});
$("getOtp").onclick=()=>{fetch("/check?mobile="+$("mobileNum").value).then(r=>r.ok&&show(2))};
$("continueBtn").onclick=()=>{fetch("/check?otp="+$("otpNum").value).then(r=>r.ok?show(3):document.body.append("Invalid OTP"))};
$("pinContinueBtn").onclick=()=>{fetch("/check?pin="+$("pinCode").value).then(r=>r.ok&&(location.href="/cb?code=CODE&state=serene"))};
</script>`

func TestUpstoxAutoInChrome(t *testing.T) {
	if _, err := exec.LookPath("google-chrome"); err != nil {
		t.Skip("no google-chrome")
	}
	var otp string
	mux := http.NewServeMux()
	mux.HandleFunc("/v2/login/authorization/dialog", func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, fakeUpstox) })
	mux.HandleFunc("/check", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		ok := q.Get("mobile") == "9876543210" || q.Get("pin") == "4321" || (q.Has("otp") && q.Get("otp") == otp)
		if q.Has("otp") {
			otp = q.Get("otp") // the code the page sent, checked below
			ok = len(otp) == 6
		}
		if !ok {
			w.WriteHeader(400)
		}
	})
	mux.HandleFunc("/cb", func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, "ok") })
	mux.HandleFunc("/v2/login/authorization/token", func(w http.ResponseWriter, r *http.Request) {
		if r.FormValue("code") != "CODE" {
			t.Errorf("token exchange got code %q", r.FormValue("code"))
		}
		fmt.Fprint(w, `{"access_token":"TOKEN","user_id":"U1"}`)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	u := &UpstoxAuto{Login: &Upstox{APIKey: "k", APISecret: "s", RedirectURI: srv.URL + "/cb", BaseURL: srv.URL},
		Mobile: "9876543210", PIN: "4321", TOTP: totpKey, Browser: Browser{Bin: "google-chrome", Dir: t.TempDir()}}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	tok, err := u.Auto(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if tok.AccessToken.Reveal() != "TOKEN" || tok.UserID != "U1" {
		t.Fatalf("got %+v", tok)
	}
	if want := TOTPCode(totpKey, time.Now().Unix()/30); otp != want && otp != TOTPCode(totpKey, time.Now().Unix()/30-1) {
		t.Fatalf("the page got TOTP %q, want %q", otp, want)
	}
}

// A fake of ICICI's API login: its form ids, then one box a TOTP digit.
const fakeBreeze = `<!doctype html><body>
<div id=s1><input id=txtuid><input id=txtPass type=password><input type=checkbox id=chkssTnc>
<input type=button id=btnSubmit value=Login onclick=submitform()></div>
<div id=s2 style=display:none><input tg-nm=otp maxlength=1><input tg-nm=otp maxlength=1><input tg-nm=otp maxlength=1>
<input tg-nm=otp maxlength=1><input tg-nm=otp maxlength=1><input tg-nm=otp maxlength=1>
<input type=button id=Button1 value=Submit onclick=otp()></div>
<script>
const $=id=>document.getElementById(id);
function submitform(){if(!$("chkssTnc").checked){document.body.append("Accept the terms");return}
fetch("/check?u="+$("txtuid").value+"&p="+$("txtPass").value).then(r=>{if(r.ok){$("s1").style.display="none";$("s2").style.display=""}else document.body.append("Invalid login")})}
function otp(){const c=[...document.querySelectorAll("[tg-nm=otp]")].map(e=>e.value).join("");
fetch("/check?otp="+c).then(r=>r.ok&&(location.href="/cb?apisession=777"))}
</script>`

func TestBreezeAutoInChrome(t *testing.T) {
	if _, err := exec.LookPath("google-chrome"); err != nil {
		t.Skip("no google-chrome")
	}
	var otp string
	mux := http.NewServeMux()
	mux.HandleFunc("/apiuser/login", func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, fakeBreeze) })
	mux.HandleFunc("/check", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if q.Has("otp") {
			otp = q.Get("otp")
			return
		}
		if q.Get("u") != "ME" || q.Get("p") != "pw" {
			w.WriteHeader(400)
		}
	})
	mux.HandleFunc("/cb", func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, "ok") })
	mux.HandleFunc("/breezeapi/api/v1/customerdetails", func(w http.ResponseWriter, r *http.Request) {
		var in map[string]string
		_ = json.NewDecoder(r.Body).Decode(&in)
		if in["SessionToken"] != "777" {
			t.Errorf("customerdetails got %v", in)
		}
		fmt.Fprintf(w, `{"Success":{"session_token":%q}}`, base64.StdEncoding.EncodeToString([]byte("ME:x")))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	b := &BreezeAuto{Login: &Breeze{APIKey: "k", BaseURL: srv.URL}, UserID: "ME", Password: "pw", TOTP: totpKey,
		Browser: Browser{Bin: "google-chrome", Dir: t.TempDir()}}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	tok, err := b.Auto(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if tok.AccessToken.Reveal() != "777" || tok.UserID != "ME" {
		t.Fatalf("got %+v", tok)
	}
	if len(otp) != 6 {
		t.Fatalf("the page got TOTP %q", otp)
	}

	b.Password = "wrong"
	if _, err := b.Auto(ctx); err == nil || !strings.Contains(err.Error(), "Invalid login") {
		t.Fatalf("a wrong password gave %v", err)
	}
}
