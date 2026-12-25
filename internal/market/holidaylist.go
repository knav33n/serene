package market

import (
	"sort"
	"time"
)

// Holiday is a weekday an exchange closes for all or part of. Morning and
// Evening say which sessions still trade. NSE holidays close the whole day.
type Holiday struct {
	Exchange string // NSE, MCX or NYSE
	Date     Date
	Name     string
	Morning  bool
	Evening  bool
}

// nyseHolidays is nyse.com/trade/hours-calendars, read 2026-12-25. It is for
// reference: the US jobs take trading days and early closes from Alpaca.
var nyseHolidays = []Holiday{
	{"NYSE", Date{2027, time.January, 1}, "New Year's Day", false, false},
	{"NYSE", Date{2027, time.January, 18}, "Martin Luther King, Jr. Day", false, false},
	{"NYSE", Date{2027, time.February, 15}, "Washington's Birthday", false, false},
	{"NYSE", Date{2027, time.March, 26}, "Good Friday", false, false},
	{"NYSE", Date{2027, time.May, 31}, "Memorial Day", false, false},
	{"NYSE", Date{2027, time.June, 18}, "Juneteenth (observed)", false, false},
	{"NYSE", Date{2027, time.July, 5}, "Independence Day (observed)", false, false},
	{"NYSE", Date{2027, time.September, 6}, "Labor Day", false, false},
	{"NYSE", Date{2027, time.November, 25}, "Thanksgiving Day", false, false},
	{"NYSE", Date{2027, time.November, 26}, "Day after Thanksgiving (closes 13:00 ET)", true, false},
	{"NYSE", Date{2027, time.December, 24}, "Christmas Day (observed)", false, false},
}

// Holidays returns the lists in use, by exchange and date.
func Holidays() []Holiday {
	out := append([]Holiday(nil), nyseHolidays...)
	for d, name := range nseHolidays {
		out = append(out, Holiday{Exchange: "NSE", Date: d, Name: name})
	}
	for d, h := range mcxHolidays {
		out = append(out, Holiday{"MCX", d, h.name, h.morning, h.evening})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Exchange != out[j].Exchange {
			return out[i].Exchange < out[j].Exchange
		}
		return out[i].Date.Before(out[j].Date)
	})
	return out
}

// SetHolidays replaces the NSE and MCX lists for each year hs has any of that
// exchange's holidays in; other years keep the built-in ones. Call it before
// anything asks for trading days: it is not safe alongside them.
func SetHolidays(hs []Holiday) {
	type key struct {
		exchange string
		year     int
	}
	years := map[key]bool{}
	for _, h := range hs {
		years[key{h.Exchange, h.Date.Year}] = true
	}
	nse, mcx := map[Date]string{}, map[Date]mcxHours{}
	for d, n := range nseHolidays {
		if !years[key{"NSE", d.Year}] {
			nse[d] = n
		}
	}
	for d, h := range mcxHolidays {
		if !years[key{"MCX", d.Year}] {
			mcx[d] = h
		}
	}
	for _, h := range hs {
		switch h.Exchange {
		case "NSE":
			nse[h.Date] = h.Name
		case "MCX":
			mcx[h.Date] = mcxHours{h.Morning, h.Evening, h.Name}
		}
	}
	nseHolidays, mcxHolidays = nse, mcx
}
