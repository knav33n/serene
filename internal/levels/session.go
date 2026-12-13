package levels

import (
	"time"

	"serene/internal/market"
)

// Session is a market's regular hours in its own time zone. Days, weeks and
// months start at midnight there, and 4h bars come in two blocks a day: the
// open to Split, then Split to the close.
type Session struct {
	Loc                *time.Location
	Open, Split, Close int // minutes after midnight
}

// NSE is 09:15–15:30 IST, 4h blocks from 09:15 and 13:15.
var NSE = Session{Loc: market.IST, Open: 9*60 + 15, Split: 13*60 + 15, Close: 15*60 + 30}

// US is 09:30–16:00 New York time, 4h blocks from 09:30 and 13:30.
var US = Session{Loc: market.ET, Open: 9*60 + 30, Split: 13*60 + 30, Close: 16 * 60}

// Date is t's date in the session's zone.
func (s Session) Date(t time.Time) market.Date { return market.DateIn(t, s.Loc) }

// At is minute-of-day m of d in the session's zone.
func (s Session) At(d market.Date, m int) time.Time { return d.AtIn(s.Loc, m/60, m%60) }

// Midnight is the start of t's day in the session's zone.
func (s Session) Midnight(t time.Time) time.Time { return s.At(s.Date(t), 0) }

// OpenAt and CloseAt are d's regular open and close.
func (s Session) OpenAt(d market.Date) time.Time  { return s.At(d, s.Open) }
func (s Session) CloseAt(d market.Date) time.Time { return s.At(d, s.Close) }

func (s Session) dayOf(t time.Time) string { return t.In(s.Loc).Format(time.DateOnly) }

// FourHour builds 4h bars from 1h bars in the session's two blocks.
func (s Session) FourHour(h1 []Bar) []Bar {
	return aggregate(h1, func(t time.Time) time.Time {
		t = t.In(s.Loc)
		d := s.Date(t)
		if t.Hour()*60+t.Minute() < s.Split {
			return s.At(d, s.Open)
		}
		return s.At(d, s.Split)
	})
}

// Daily builds days from intraday bars.
func (s Session) Daily(bars []Bar) []Bar { return aggregate(bars, s.Midnight) }

// Weekly builds weeks (Monday to Sunday) from daily bars.
func (s Session) Weekly(d []Bar) []Bar { return aggregate(d, s.WeekStart) }

// Monthly builds calendar months from daily bars.
func (s Session) Monthly(d []Bar) []Bar {
	return aggregate(d, func(t time.Time) time.Time {
		t = t.In(s.Loc)
		return time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, s.Loc)
	})
}

// WeekStart is midnight of the Monday of t's week.
func (s Session) WeekStart(t time.Time) time.Time {
	m := s.Midnight(t)
	return m.AddDate(0, 0, -((int(m.Weekday()) + 6) % 7))
}

// Bucket is the start and end of the bar of length d holding t, aligned to
// the open and cut at the close.
func (s Session) Bucket(t time.Time, d time.Duration) (start, end time.Time) {
	day := s.Date(t)
	open := s.OpenAt(day)
	start = open.Add(t.Sub(open) / d * d)
	end = start.Add(d)
	if c := s.CloseAt(day); end.After(c) {
		end = c
	}
	return start, end
}

// Resample groups intraday bars into bars of length d aligned to the open,
// dropping bars outside regular hours.
func (s Session) Resample(bars []Bar, d time.Duration) []Bar {
	var in []Bar
	for _, b := range bars {
		day := s.Date(b.Time)
		if !b.Time.Before(s.OpenAt(day)) && b.Time.Before(s.CloseAt(day)) {
			in = append(in, b)
		}
	}
	return aggregate(in, func(t time.Time) time.Time {
		start, _ := s.Bucket(t, d)
		return start
	})
}
