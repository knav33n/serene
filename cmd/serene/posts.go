package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"serene/internal/auth"
	"serene/internal/market"
)

// `serene posts pull` saves the followed channels' posts and photos after each
// NSE session: We trade from Telegram, Traders Edge and Multi-Asset Trading
// with SD from WhatsApp. The serene-posts-pull timer runs it on this machine
// at 15:45 IST. It only saves them; the trades are still read by hand.

// postsReady is when a session's posts are pulled, in minutes of the day.
const postsReady = 15*60 + 45

type postsSource struct {
	Name  string
	Tries int
	Pull  func(ctx context.Context, day market.Date) error
}

func postsSources() []postsSource {
	// From the trading day before: its evening posts came after its own pull.
	whatsapp := func(only string) func(context.Context, market.Date) error {
		return func(ctx context.Context, day market.Date) error {
			return runWhatsApp(ctx, "all", []string{"--only", only, "--since", prevTradingDay(day).String()})
		}
	}
	return []postsSource{
		{"wetrade", 2, func(ctx context.Context, day market.Date) error {
			return wetradeDayCmd(ctx, []string{day.String()})
		}},
		// WhatsApp Web can still be syncing on the first try.
		{"traders-edge", 3, whatsapp("traders-edge")},
		{"multi-asset-sd", 3, whatsapp("multi-asset-sd")},
	}
}

func prevTradingDay(d market.Date) market.Date {
	for d = d.AddDays(-1); !market.NSETradingDay(d); d = d.AddDays(-1) {
	}
	return d
}

// postsSession is the latest trading day whose posts are ready at now.
func postsSession(now time.Time) market.Date {
	d := market.DateOf(now)
	if market.NSETradingDay(d) && !now.Before(d.At(postsReady/60, postsReady%60)) {
		return d
	}
	return prevTradingDay(d)
}

func runPosts(ctx context.Context, args []string) error {
	if len(args) == 0 || args[0] != "pull" {
		return errors.New("usage: serene posts pull [--force] [--slack]")
	}
	fs := flag.NewFlagSet("posts pull", flag.ContinueOnError)
	force := fs.Bool("force", false, "pull again what this session's pull already saved")
	useSlack := fs.Bool("slack", false, "post failures to SLACK_ALERT_CHANNEL")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected %v", fs.Args())
	}
	if err := auth.LoadDotEnv(".env"); err != nil {
		return err
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	state := filepath.Join(home, ".local/state/serene/posts-pull.json")
	warned, err := postsPull(ctx, postsSources(), state, postsSession(time.Now()), *force, time.Minute)
	var said []string
	if err != nil {
		said = append(said, ":rotating_light: posts pull failed (again: serene posts pull):\n"+err.Error())
	}
	if len(warned) > 0 {
		said = append(said, ":warning: posts pull saved, with a gap (the next pull reads it again):\n"+strings.Join(warned, "\n"))
	}
	if len(said) > 0 && *useSlack {
		client, channel, serr := openSlackChannel(ctx, "SLACK_ALERT_CHANNEL")
		if serr == nil {
			serr = client.Post(ctx, channel, strings.Join(said, "\n"))
		}
		if serr != nil {
			fmt.Fprintln(os.Stderr, "slack:", serr)
		}
	}
	return err
}

// postsPull pulls each source not yet pulled for the session. The state file
// holds each source's last session, so a run on a holiday finds nothing to do,
// and a run after a failure or a day off does only what is missing. A source
// that still has a few unread messages after its last try counts as pulled and
// is in warned: WhatsApp is read from the trading day before, so the next pull
// covers them.
func postsPull(ctx context.Context, sources []postsSource, state string, day market.Date, force bool, wait time.Duration) (warned []string, err error) {
	done := map[string]string{}
	if _, err := readJSONFile(state, &done); err != nil {
		return nil, err
	}
	var fails []string
	for _, s := range sources {
		if done[s.Name] == day.String() && !force {
			fmt.Printf("%s: %s already pulled\n", s.Name, day)
			continue
		}
		var err error
		for try := range s.Tries {
			if try > 0 {
				fmt.Fprintf(os.Stderr, "%s: %v; trying again\n", s.Name, err)
				select {
				case <-ctx.Done():
					return warned, ctx.Err()
				case <-time.After(wait):
				}
			}
			if err = s.Pull(ctx, day); err == nil {
				break
			}
		}
		var few *waUnread
		if errors.As(err, &few) {
			warned = append(warned, fmt.Sprintf("%s: %v", s.Name, err))
			fmt.Fprintln(os.Stderr, "warning:", warned[len(warned)-1])
			err = nil
		}
		if err != nil {
			fails = append(fails, fmt.Sprintf("%s: %v", s.Name, err))
			continue
		}
		done[s.Name] = day.String()
		if err := os.MkdirAll(filepath.Dir(state), 0o755); err != nil {
			return warned, err
		}
		if err := writeJSONFile(state, done); err != nil {
			return warned, err
		}
	}
	if len(fails) > 0 {
		return warned, errors.New(strings.Join(fails, "\n"))
	}
	return warned, nil
}
