package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	"serene/internal/auth"
	"serene/internal/market"
)

// authAuto is `serene auth auto`: hearth's morning logins (serene-autologin
// timer) to every broker with credentials in .env, skipping one whose stored
// login lasts the trading day. Zerodha isn't one: its terms rule it out.
func authAuto(ctx context.Context, store auth.Store, providers map[string]auth.Provider, names []string, force, show, useSlack bool) error {
	autos, envErr := auth.AutoFromEnv(providers, auth.Browser{Dir: "data/chrome-login", Show: show})
	if len(names) > 0 {
		autos = slices.DeleteFunc(autos, func(a auth.Auto) bool { return !slices.Contains(names, a.Name()) })
		for _, n := range names {
			if !slices.ContainsFunc(autos, func(a auth.Auto) bool { return a.Name() == n }) {
				envErr = errors.Join(envErr, fmt.Errorf("%s has no automatic login: its credentials aren't in .env", n))
			}
		}
	}
	var fails []string
	if envErr != nil {
		fails = append(fails, envErr.Error())
	}
	now := time.Now()
	until := market.DateOf(now).At(15, 30)
	if later := now.Add(time.Hour); later.After(until) {
		until = later
	}
	for _, a := range autos {
		name := a.Name()
		if t, err := store.Get(ctx, name); err == nil && t.ValidThrough(until) && !force {
			fmt.Printf("%s: logged in until %s\n", name, t.ExpiresAt.In(market.IST).Format("Mon 2 Jan 15:04 IST"))
			continue
		}
		t, err := autoLogin(ctx, a)
		if err == nil {
			err = store.Put(ctx, t)
		}
		if err != nil {
			fmt.Fprintf(os.Stderr, "%s: %v\n", name, err)
			fails = append(fails, fmt.Sprintf("%s: %v", name, err))
			continue
		}
		fmt.Printf("%s: logged in as %s until %s\n", name, t.UserID, t.ExpiresAt.In(market.IST).Format("Mon 2 Jan 15:04 IST"))
	}
	if len(fails) == 0 {
		return nil
	}
	msg := strings.Join(fails, "\n")
	if useSlack {
		client, channel, err := openSlackChannel(ctx, "SLACK_ALERT_CHANNEL")
		if err == nil {
			err = client.Post(ctx, channel, ":rotating_light: auth auto: the morning login failed (log in with serene auth):\n"+msg)
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, "slack:", err)
		}
	}
	return errors.New(msg)
}

// autoLogin makes one try. It doesn't retry: a wrong password tried again
// and again can lock a broker account, so the timer's second run is the retry.
func autoLogin(ctx context.Context, a auth.Auto) (auth.Token, error) {
	c, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	return a.Auto(c)
}
