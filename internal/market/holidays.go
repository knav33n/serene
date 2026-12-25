package market

import "time"

// NSEHolidaysThrough is the last date the built-in NSE list covers. Each year's
// list comes out in December: add it here, or to serene.market_holidays
// (internal/holidaydb), which replaces these lists year by year.
var NSEHolidaysThrough = Date{2027, time.December, 31}

// nseHolidays are the weekdays NSE equity derivatives did not trade. Up to
// 2026-11-06 they are the weekdays missing from NSE's index history in
// data/market, which agree with NSE's published 2026 list; the rest of 2026
// comes from that list (nseindia.com/api/holiday-master?type=trading, FO). 2027 is
// NSE circular FAOP78112 of 2026-12-22. The names of 2024 and 2025 aren't kept.
var nseHolidays = map[Date]string{
	{2024, time.January, 22}:   "",
	{2024, time.January, 26}:   "",
	{2024, time.March, 8}:      "",
	{2024, time.March, 25}:     "",
	{2024, time.March, 29}:     "",
	{2024, time.April, 11}:     "",
	{2024, time.April, 17}:     "",
	{2024, time.May, 1}:        "",
	{2024, time.May, 20}:       "",
	{2024, time.June, 17}:      "",
	{2024, time.July, 17}:      "",
	{2024, time.August, 15}:    "",
	{2024, time.October, 2}:    "",
	{2024, time.November, 15}:  "",
	{2024, time.November, 20}:  "",
	{2024, time.December, 25}:  "",
	{2025, time.February, 26}:  "",
	{2025, time.March, 14}:     "",
	{2025, time.March, 31}:     "",
	{2025, time.April, 10}:     "",
	{2025, time.April, 14}:     "",
	{2025, time.April, 18}:     "",
	{2025, time.May, 1}:        "",
	{2025, time.August, 15}:    "",
	{2025, time.August, 27}:    "",
	{2025, time.October, 2}:    "",
	{2025, time.October, 22}:   "",
	{2025, time.November, 5}:   "",
	{2025, time.December, 25}:  "",
	{2026, time.January, 15}:   "Municipal Corporation Election - Maharashtra",
	{2026, time.January, 26}:   "Republic Day",
	{2026, time.March, 3}:      "Holi",
	{2026, time.March, 26}:     "Shri Ram Navami",
	{2026, time.March, 31}:     "Shri Mahavir Jayanti",
	{2026, time.April, 3}:      "Good Friday",
	{2026, time.April, 14}:     "Dr. Baba Saheb Ambedkar Jayanti",
	{2026, time.May, 1}:        "Maharashtra Day",
	{2026, time.May, 28}:       "Bakri Id",
	{2026, time.June, 26}:      "Muharram",
	{2026, time.September, 14}: "Ganesh Chaturthi",
	{2026, time.October, 2}:    "Mahatma Gandhi Jayanti",
	{2026, time.October, 20}:   "Dussehra",
	{2026, time.November, 10}:  "Diwali-Balipratipada",
	{2026, time.November, 24}:  "Prakash Gurpurb Sri Guru Nanak Dev",
	{2026, time.December, 25}:  "Christmas",
	{2027, time.January, 26}:   "Republic Day",
	{2027, time.March, 10}:     "Id-Ul-Fitr (Ramadan Eid)",
	{2027, time.March, 22}:     "Holi",
	{2027, time.March, 26}:     "Good Friday",
	{2027, time.April, 14}:     "Dr. Baba Saheb Ambedkar Jayanti",
	{2027, time.April, 15}:     "Shri Ram Navami",
	{2027, time.April, 19}:     "Shri Mahavir Jayanti",
	{2027, time.May, 17}:       "Bakri Id",
	{2027, time.June, 16}:      "Muharram",
	{2027, time.October, 29}:   "Diwali Laxmi Pujan",
}

// NSETradingDay reports whether d is a weekday NSE is open. Weekend special
// sessions, such as a Sunday budget or Muhurat trading, are not counted.
func NSETradingDay(d Date) bool {
	w := d.Weekday()
	_, holiday := nseHolidays[d]
	return w != time.Saturday && w != time.Sunday && !holiday
}
