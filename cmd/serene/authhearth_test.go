package main

import (
	"context"
	"encoding/base64"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"serene/internal/auth"
)

type oneStore struct{ t auth.Token }

func (s *oneStore) Put(_ context.Context, t auth.Token) error { s.t = t; return nil }
func (s *oneStore) Get(context.Context, string) (auth.Token, error) {
	return s.t, nil
}
func (s *oneStore) Delete(context.Context, string) error { return nil }

func TestPushedLoginOpensOnlyWithHearthsKey(t *testing.T) {
	hearth := base64.StdEncoding.EncodeToString([]byte(strings.Repeat("h", 32)))
	other := base64.StdEncoding.EncodeToString([]byte(strings.Repeat("o", 32)))
	tok := auth.Token{Broker: "zerodha", UserID: "UF1", AccessToken: "THE-TOKEN",
		IssuedAt: time.Now().Add(-time.Hour).Truncate(time.Second), ExpiresAt: time.Now().Add(time.Hour).Truncate(time.Second)}
	args, err := putArgs(tok, hearth)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(strings.Join(args, " "), "THE-TOKEN") {
		t.Fatal("the token is in the command in the clear")
	}
	t.Setenv("SERENE_TOKEN_KEY", other)
	if err := authPut(context.Background(), &oneStore{}, args); err == nil {
		t.Fatal("opened with another key")
	}
	t.Setenv("SERENE_TOKEN_KEY", hearth)
	s := &oneStore{}
	if err := authPut(context.Background(), s, args); err != nil {
		t.Fatal(err)
	}
	if s.t.AccessToken.Reveal() != "THE-TOKEN" || s.t.UserID != "UF1" || !s.t.ExpiresAt.Equal(tok.ExpiresAt) {
		t.Errorf("%+v", s.t)
	}
	// Sealed for zerodha, it won't open as another broker's
	args[0] = "upstox"
	if err := authPut(context.Background(), &oneStore{}, args); err == nil {
		t.Error("opened as upstox")
	}
}

func TestEnvValue(t *testing.T) {
	p := filepath.Join(t.TempDir(), "env")
	os.WriteFile(p, []byte("# c\nA=1\nSERENE_TOKEN_KEY=\"abc=\"\n"), 0o600)
	if v, err := envValue(p, "SERENE_TOKEN_KEY"); err != nil || v != "abc=" {
		t.Errorf("%q %v", v, err)
	}
	if _, err := envValue(p, "B"); err == nil {
		t.Error("missing name found")
	}
}

func TestPulledLogins(t *testing.T) {
	ctx := context.Background()
	key := base64.StdEncoding.EncodeToString([]byte(strings.Repeat("h", 32)))
	now := time.Now().Truncate(time.Second)
	row := func(broker, token string, issued, expires time.Time) string {
		args, err := putArgs(auth.Token{Broker: broker, UserID: "U1", AccessToken: auth.Secret(token), IssuedAt: issued, ExpiresAt: expires}, key)
		if err != nil {
			t.Fatal(err)
		}
		return strings.Join(args, "\t") + "\n"
	}
	fresh := row("fyers", "NEW", now.Add(-time.Hour), now.Add(time.Hour))

	s := &oneStore{}
	if pulled, err := storePulled(ctx, s, fresh, key, nil, now); err != nil || !slices.Equal(pulled, []string{"fyers"}) {
		t.Fatal(pulled, err)
	}
	if s.t.AccessToken.Reveal() != "NEW" || s.t.Broker != "fyers" || !s.t.ExpiresAt.Equal(now.Add(time.Hour)) {
		t.Errorf("stored %+v", s.t)
	}

	// A newer valid login here stays; an expired one is replaced
	s.t = auth.Token{Broker: "fyers", AccessToken: "MINE", IssuedAt: now.Add(-time.Minute), ExpiresAt: now.Add(time.Hour)}
	if pulled, err := storePulled(ctx, s, fresh, key, nil, now); err != nil || len(pulled) != 0 || s.t.AccessToken.Reveal() != "MINE" {
		t.Errorf("a newer login was replaced: %v", err)
	}
	s.t.ExpiresAt = now.Add(-time.Second)
	if _, err := storePulled(ctx, s, fresh, key, nil, now); err != nil || s.t.AccessToken.Reveal() != "NEW" {
		t.Errorf("an expired login was kept: %v", err)
	}

	// Expired on hearth, not on hearth, or sealed with another key: an error, nothing stored
	s = &oneStore{}
	if _, err := storePulled(ctx, s, row("fyers", "OLD", now.Add(-2*time.Hour), now.Add(-time.Hour)), key, nil, now); err == nil {
		t.Error("an expired login was pulled")
	}
	if _, err := storePulled(ctx, s, fresh, key, []string{"upstox"}, now); err == nil {
		t.Error("a missing broker passed")
	}
	other := base64.StdEncoding.EncodeToString([]byte(strings.Repeat("o", 32)))
	if _, err := storePulled(ctx, s, fresh, other, nil, now); err == nil {
		t.Error("opened with another key")
	}
	if s.t.Broker != "" {
		t.Errorf("stored %+v", s.t)
	}
}
