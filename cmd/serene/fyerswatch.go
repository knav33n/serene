package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	"serene/internal/auth"
	"serene/internal/market"
	"serene/internal/slack"
)

// runFyersWatch supervises `serene fyers sync` until it finishes: it keeps one
// Slack message (openDownloadSlack) updated with the sync's latest log line every
// --every, restarts the sync when it exits with an error (backing off from 1 to
// 15 minutes), and posts when it completes. A sync already running, such as
// one started before the watch, is waited out first and then run once more,
// which finishes quickly when nothing is left and proves the store complete.
func runFyersWatch(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("fyers watch", flag.ContinueOnError)
	every := fs.Duration("every", 5*time.Minute, "how often to update the Slack status")
	if err := fs.Parse(args); err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(ctx, syscall.SIGTERM, syscall.SIGHUP)
	defer stop()
	c, channel, err := openDownloadSlack(ctx)
	if err != nil {
		return err
	}
	w := &fyersWatch{c: c, channel: channel, start: time.Now(), every: *every}
	if w.ts, err = c.PostTS(ctx, channel, "Fyers download: watch started"); err != nil {
		return fmt.Errorf("slack: %w", err)
	}
	stamp("watch: status in Slack every %s", *every)

	if pid, ok := fyersFetchRunning(); ok {
		w.state = fmt.Sprintf("waiting for the running sync (pid %d)", pid)
		stamp("watch: %s", w.state)
		if err := w.follow(ctx, newestFyersLog(), func() bool { return !pidAlive(pid) }); err != nil {
			return w.stopped(err)
		}
		w.reply(fmt.Sprintf("the earlier sync (pid %d) ended; starting a fresh one to finish and confirm", pid))
	}

	backoff := time.Minute
	for {
		began := time.Now()
		err := w.runOnce(ctx)
		if ctx.Err() != nil {
			return w.stopped(ctx.Err())
		}
		if err == nil {
			msg := fmt.Sprintf(":white_check_mark: Fyers download done in %s (%d restarts)\nlast: %s",
				since(w.start), w.restarts, w.last)
			w.update("done")
			if e := w.c.Post(context.Background(), w.channel, msg); e != nil {
				stamp("watch: slack: %v", e)
			}
			stamp("watch: sync finished")
			return nil
		}
		if time.Since(began) > 30*time.Minute {
			backoff = time.Minute
		}
		w.restarts++
		w.state = fmt.Sprintf("restart %d in %s after: %v", w.restarts, backoff, err)
		stamp("watch: %s", w.state)
		w.reply(fmt.Sprintf(":warning: sync exited: %v\nlast: %s\nrestarting in %s", err, w.last, backoff))
		w.update(w.state)
		select {
		case <-ctx.Done():
			return w.stopped(ctx.Err())
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, 15*time.Minute)
	}
}

// openDownloadSlack opens the channel for the Fyers download's messages:
// SLACK_ALERT_CHANNEL, or SLACK_CHANNEL without it.
func openDownloadSlack(ctx context.Context) (*slack.Client, string, error) {
	if err := auth.LoadDotEnv(".env"); err != nil {
		return nil, "", err
	}
	env := "SLACK_ALERT_CHANNEL"
	if os.Getenv(env) == "" {
		env = "SLACK_CHANNEL"
	}
	return openSlackChannel(ctx, env)
}

type fyersWatch struct {
	c        *slack.Client
	channel  string
	ts       string
	start    time.Time
	every    time.Duration
	restarts int
	state    string
	last     string
}

// runOnce runs one `serene fyers sync`, appending to the day's log, and
// returns its exit error.
func (w *fyersWatch) runOnce(ctx context.Context) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	if err := os.MkdirAll("logs", 0o755); err != nil {
		return err
	}
	logPath := filepath.Join("logs", "fyers-all-"+market.DateOf(time.Now()).String()+".log")
	log, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	defer log.Close()
	cmd := exec.Command(exe, "fyers", "sync")
	cmd.Stdout, cmd.Stderr = log, log
	if err := cmd.Start(); err != nil {
		return err
	}
	w.state = fmt.Sprintf("running (pid %d)", cmd.Process.Pid)
	stamp("watch: sync %s, log %s", w.state, logPath)
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	var exit error
	ferr := w.follow(ctx, logPath, func() bool {
		select {
		case exit = <-done:
			return true
		default:
			return false
		}
	})
	if ferr != nil { // stopping: let the sync stop cleanly
		cmd.Process.Signal(os.Interrupt)
		select {
		case <-done:
		case <-time.After(30 * time.Second):
			cmd.Process.Kill()
			<-done
		}
		return ferr
	}
	w.last = lastLogLine(logPath)
	return exit
}

// follow updates the status from logPath every w.every until finished
// reports true (checked every 10s) or ctx ends.
func (w *fyersWatch) follow(ctx context.Context, logPath string, finished func() bool) error {
	w.last = lastLogLine(logPath)
	w.update(w.state)
	poll := time.NewTicker(10 * time.Second)
	defer poll.Stop()
	status := time.NewTicker(w.every)
	defer status.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-poll.C:
			if finished() {
				return nil
			}
		case <-status.C:
			w.last = lastLogLine(logPath)
			w.update(w.state)
		}
	}
}

func (w *fyersWatch) update(state string) {
	text := fmt.Sprintf("Fyers download: %s\nwatching %s, %d restarts, updated %s\nlast: %s",
		state, since(w.start), w.restarts, time.Now().In(market.IST).Format("15:04"), w.last)
	if err := w.c.Update(context.Background(), w.channel, w.ts, text); err != nil {
		stamp("watch: slack: %v", err)
	}
}

func (w *fyersWatch) reply(text string) {
	if err := w.c.Reply(context.Background(), w.channel, w.ts, text); err != nil {
		stamp("watch: slack: %v", err)
	}
}

func (w *fyersWatch) stopped(err error) error {
	w.update("watch stopped")
	w.reply(":octagonal_sign: watch stopped before the download finished")
	stamp("watch: stopped: %v", err)
	if errors.Is(err, context.Canceled) {
		return nil
	}
	return err
}

func since(t time.Time) string { return time.Since(t).Round(time.Minute).String() }

func pidAlive(pid int) bool {
	_, err := os.Stat(fmt.Sprintf("/proc/%d", pid))
	return err == nil
}

// newestFyersLog is the most recently written logs/fyers-all-*.log.
func newestFyersLog() string {
	paths, _ := filepath.Glob(filepath.Join("logs", "fyers-all-*.log"))
	sort.Slice(paths, func(i, j int) bool {
		a, _ := os.Stat(paths[i])
		b, _ := os.Stat(paths[j])
		return a != nil && b != nil && a.ModTime().After(b.ModTime())
	})
	if len(paths) == 0 {
		return ""
	}
	return paths[0]
}

// lastLogLine is the last non-empty line of path, read from its last 8 KiB.
func lastLogLine(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return "(no log)"
	}
	defer f.Close()
	if st, err := f.Stat(); err == nil && st.Size() > 8192 {
		f.Seek(-8192, io.SeekEnd)
	}
	b, _ := io.ReadAll(f)
	lines := strings.Split(strings.TrimRight(string(b), "\n"), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if s := strings.TrimSpace(lines[i]); s != "" {
			return s
		}
	}
	return "(empty log)"
}
