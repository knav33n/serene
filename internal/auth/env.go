package auth

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"
)

// LoadDotEnv sets variables from a file, leaving any already set alone. A
// missing file is fine. Errors give the line number, never the line, because
// the file holds secrets.
func LoadDotEnv(path string) error {
	f, err := os.Open(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for n := 1; sc.Scan(); n++ {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, value, ok := strings.Cut(strings.TrimPrefix(line, "export "), "=")
		key = strings.TrimSpace(key)
		if !ok || key == "" {
			return fmt.Errorf("%s line %d: expected NAME=value", path, n)
		}
		value = strings.TrimSpace(value)
		if len(value) >= 2 && (value[0] == '"' || value[0] == '\'') && value[len(value)-1] == value[0] {
			value = value[1 : len(value)-1]
		}
		if _, set := os.LookupEnv(key); !set {
			if err := os.Setenv(key, value); err != nil {
				return err
			}
		}
	}
	return sc.Err()
}

// Brokers lists every broker in display order.
var Brokers = []struct{ Name, Label string }{{"upstox", "Upstox"}, {"zerodha", "Zerodha"}, {"breeze", "Breeze"}, {"fyers", "Fyers"}}

// upstoxRedirect is sent on every Upstox login and must exactly match the URI
// registered on the app. Zerodha takes its redirect from its console instead.
func upstoxRedirect(baseURL string) string {
	if v := os.Getenv("UPSTOX_REDIRECT_URI"); v != "" {
		return v
	}
	return baseURL + "/callback/upstox"
}

// fyersRedirect must exactly match the redirect URL registered on the Fyers app.
func fyersRedirect(baseURL string) string {
	if v := os.Getenv("FYERS_REDIRECT_URI"); v != "" {
		return v
	}
	return baseURL + "/callback/fyers"
}

// ProvidersFromEnv builds a provider for each broker with keys set.
func ProvidersFromEnv(baseURL string) map[string]Provider {
	out := map[string]Provider{}
	if k, s := os.Getenv("UPSTOX_API_KEY"), os.Getenv("UPSTOX_API_SECRET"); k != "" && s != "" {
		out["upstox"] = &Upstox{APIKey: k, APISecret: Secret(s), RedirectURI: upstoxRedirect(baseURL)}
	}
	if k, s := os.Getenv("ZERODHA_API_KEY"), os.Getenv("ZERODHA_API_SECRET"); k != "" && s != "" {
		out["zerodha"] = &Zerodha{APIKey: k, APISecret: Secret(s)}
	}
	if k, s := os.Getenv("FYERS_APP_ID"), os.Getenv("FYERS_SECRET"); k != "" && s != "" {
		out["fyers"] = &Fyers{AppID: k, Secret: Secret(s), RedirectURI: fyersRedirect(baseURL)}
	}
	if k := os.Getenv("BREEZE_API_KEY"); k != "" {
		out["breeze"] = &Breeze{APIKey: k}
	}
	return out
}

// Auto is a broker login that needs no one at the browser.
type Auto interface {
	Name() string
	Auto(ctx context.Context) (Token, error)
}

// AutoFromEnv builds the automatic logins whose credentials are all set,
// in Brokers order. A broker with some but not all of them set is an error,
// so a half-filled .env doesn't pass for "not wanted". Zerodha has none:
// Kite Connect's terms don't allow an automated login.
func AutoFromEnv(providers map[string]Provider, b Browser) ([]Auto, error) {
	var out []Auto
	var errs []error
	creds := func(broker string, names ...string) (map[string]string, bool) {
		v, missing := map[string]string{}, []string{}
		for _, n := range names {
			if v[n] = strings.TrimSpace(os.Getenv(n)); v[n] == "" {
				missing = append(missing, n)
			}
		}
		if len(missing) == len(names) {
			return nil, false
		}
		if len(missing) > 0 {
			errs = append(errs, fmt.Errorf("%s's automatic login needs %s too", broker, strings.Join(missing, ", ")))
			return nil, false
		}
		if providers[broker] == nil {
			errs = append(errs, fmt.Errorf("%s's automatic login needs its API keys too", broker))
			return nil, false
		}
		return v, true
	}
	totp := func(broker, name, v string) []byte {
		k, err := ParseTOTPSecret(v)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %s: %w", broker, name, err))
		}
		return k
	}
	for _, br := range Brokers {
		switch br.Name {
		case "upstox":
			if v, ok := creds("upstox", "UPSTOX_MOBILE", "UPSTOX_PIN", "UPSTOX_TOTP_KEY"); ok {
				if k := totp("upstox", "UPSTOX_TOTP_KEY", v["UPSTOX_TOTP_KEY"]); k != nil {
					out = append(out, &UpstoxAuto{Login: providers["upstox"].(*Upstox), Mobile: v["UPSTOX_MOBILE"],
						PIN: Secret(v["UPSTOX_PIN"]), TOTP: k, Browser: b})
				}
			}
		case "breeze":
			if v, ok := creds("breeze", "BREEZE_USER_ID", "BREEZE_PASSWORD", "BREEZE_TOTP_KEY"); ok {
				if k := totp("breeze", "BREEZE_TOTP_KEY", v["BREEZE_TOTP_KEY"]); k != nil {
					out = append(out, &BreezeAuto{Login: providers["breeze"].(*Breeze), UserID: v["BREEZE_USER_ID"],
						Password: Secret(v["BREEZE_PASSWORD"]), TOTP: k, Browser: b})
				}
			}
		case "fyers":
			if v, ok := creds("fyers", "FYERS_CLIENT_ID", "FYERS_PIN", "FYERS_TOTP_KEY"); ok {
				if k := totp("fyers", "FYERS_TOTP_KEY", v["FYERS_TOTP_KEY"]); k != nil {
					out = append(out, &FyersAuto{Login: providers["fyers"].(*Fyers), ClientID: v["FYERS_CLIENT_ID"],
						PIN: Secret(v["FYERS_PIN"]), TOTP: k})
				}
			}
		}
	}
	return out, errors.Join(errs...)
}
