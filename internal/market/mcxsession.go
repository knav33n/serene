package market

import "time"

// MCXHolidaysThrough is the last date the MCX holiday list covers; the list
// starts in 2027. On other weekdays both sessions count as open.
var MCXHolidaysThrough = Date{2027, time.December, 31}

// mcxHours says which sessions a holiday keeps: the morning runs 09:00 to
// 17:00, the evening 17:00 to 23:30 or 23:55.
type mcxHours struct {
	morning, evening bool
	name             string
}

// mcxHolidays is MCX circular MCX/TRD/719/2026 of 2026-12-22. 2027-10-29 has a
// Muhurat session, its times not yet published; it counts as closed.
var mcxHolidays = map[Date]mcxHours{
	{2027, time.January, 1}:  {morning: true, name: "New Year Day"},
	{2027, time.January, 26}: {name: "Republic Day"},
	{2027, time.March, 10}:   {evening: true, name: "Id-Ul-Fitr (Ramadan Eid)"},
	{2027, time.March, 22}:   {evening: true, name: "Holi (2nd day)"},
	{2027, time.March, 26}:   {name: "Good Friday"},
	{2027, time.April, 14}:   {evening: true, name: "Dr. Baba Saheb Ambedkar Jayanti"},
	{2027, time.April, 15}:   {evening: true, name: "Shri Ram Navami"},
	{2027, time.April, 19}:   {evening: true, name: "Shri Mahavir Jayanti"},
	{2027, time.May, 17}:     {evening: true, name: "Bakri Id"},
	{2027, time.June, 16}:    {evening: true, name: "Muharram"},
	{2027, time.October, 29}: {name: "Diwali Laxmi Pujan"},
}

// MCXSession returns when MCX opens and closes on d: 09:00 to 23:30 while the
// US is on daylight saving time, to 23:55 otherwise, less any session a
// holiday closes. ok is false when it doesn't open at all; the times are then
// an ordinary day's.
func MCXSession(d Date) (open, close time.Time, ok bool) {
	open, close = d.At(9, 0), d.At(23, 55)
	if d.At(12, 0).In(ET).IsDST() {
		close = d.At(23, 30)
	}
	if w := d.Weekday(); w == time.Saturday || w == time.Sunday {
		return open, close, false
	}
	h, holiday := mcxHolidays[d]
	switch {
	case !holiday:
	case h.morning:
		close = d.At(17, 0)
	case h.evening:
		open = d.At(17, 0)
	default:
		return open, close, false
	}
	return open, close, true
}
