package fyers

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

// share is a request budget kept in a file, so that separate processes on one
// login stay under Fyers' caps together: each one's own limiter can't see the
// others' bursts.
type share struct {
	path   string
	limits Limits
}

// ShareWith makes the limiter also keep to limits (per second and per minute)
// counted over every process that shares path.
func (l *Limiter) ShareWith(path string, limits Limits) error {
	if limits.PerSecond <= 0 || limits.PerMinute <= 0 {
		return errors.New("a shared budget needs a per-second and a per-minute cap")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	l.share = &share{path: path, limits: limits}
	return nil
}

// take counts a request and returns 0, or counts nothing and returns how long
// to wait before asking again. It reads the clock once it has the lock: a time
// from before could be earlier than one another process has just written.
func (s *share) take(clock func() time.Time) (time.Duration, error) {
	f, err := os.OpenFile(s.path, os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		return 0, err
	}
	defer f.Close() // also drops the lock
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		return 0, fmt.Errorf("lock %s: %w", s.path, err)
	}
	now := clock()
	b, err := io.ReadAll(f)
	if err != nil {
		return 0, err
	}
	var sent []time.Time
	if json.Unmarshal(b, &sent) != nil {
		sent = nil // cut short by a crash: it holds only the last minute anyway
	}
	recent := within(sent, now)
	if w := s.limits.wait(recent, now); w > 0 {
		return w, nil
	}
	if b, err = json.Marshal(append(recent, now)); err != nil {
		return 0, err
	}
	if err := f.Truncate(0); err != nil {
		return 0, err
	}
	_, err = f.WriteAt(b, 0)
	return 0, err
}

// within keeps the times in the minute before now. One after now, left by a
// clock that was set back, is dropped.
func within(sent []time.Time, now time.Time) []time.Time {
	keep := sent[:0]
	for _, t := range sent {
		if d := now.Sub(t); d >= 0 && d < time.Minute {
			keep = append(keep, t)
		}
	}
	return keep
}

// wait is how long until one more request fits the per-second and per-minute
// caps, given the last minute's, oldest first.
func (l Limits) wait(recent []time.Time, now time.Time) time.Duration {
	wait := time.Duration(0)
	n := len(recent)
	if n >= l.PerMinute {
		wait = recent[n-l.PerMinute].Add(time.Minute).Sub(now)
	}
	if n >= l.PerSecond {
		wait = max(wait, recent[n-l.PerSecond].Add(time.Second).Sub(now))
	}
	return wait
}
