// Package dates is calendar dates, and dates and times as people read them, in
// their language: "Today", "Thu", "Tue 3 Mar", "5:30 pm", "in 2 weeks".
//
// A Day is a date without a time zone ("2026-03-03"): a due date, a birthday, the
// day something was done. Which day it is now depends on where you are, so Of
// takes a location (a household's, a user's). Embed the zone database in the
// binary (`import _ "time/tzdata"`, which cmd/app does) so every zone loads.
//
// The words come from this package's messages, so a locale adds a messages/<locale>.json
// beside en.json (de is there). Formats are messages too: "{day} {month}" in
// English, "{day}. {month}" in German, so each language orders its own parts.
// That's enough for dates in an interface, without x/text's 2.5 MB of tables.
package dates

import (
	"context"
	"fmt"
	"strconv"
	"time"

	"github.com/aaronl1011/letterbox/internal/platform/i18n"
)

// Day is a calendar date. The zero Day is no date.
type Day struct{ t time.Time } // midnight UTC

// Layout is how a Day is written in data: "2026-03-03".
const Layout = time.DateOnly

// Date is the day y-m-d (normalised: 31 February is 3 March).
func Date(y int, m time.Month, d int) Day { return Day{time.Date(y, m, d, 0, 0, 0, 0, time.UTC)} }

// Of is the date it is at t, in loc.
func Of(t time.Time, loc *time.Location) Day {
	y, m, d := t.In(loc).Date()
	return Date(y, m, d)
}

// Parse reads "2026-03-03". An empty string is the zero Day.
func Parse(s string) (Day, error) {
	if s == "" {
		return Day{}, nil
	}
	t, err := time.Parse(Layout, s)
	if err != nil {
		return Day{}, fmt.Errorf("dates: %q isn't a date (YYYY-MM-DD)", s)
	}
	return Day{t}, nil
}

// String is "2026-03-03", or "" for the zero Day.
func (d Day) String() string {
	if d.IsZero() {
		return ""
	}
	return d.t.Format(Layout)
}

// IsZero reports whether d is no date.
func (d Day) IsZero() bool { return d.t.IsZero() }

// Date is its year, month and day.
func (d Day) Date() (int, time.Month, int) { return d.t.Date() }

// Weekday is its day of the week.
func (d Day) Weekday() time.Weekday { return d.t.Weekday() }

// AddDays is n days later (earlier if n < 0).
func (d Day) AddDays(n int) Day { return Day{d.t.AddDate(0, 0, n)} }

// Sub is the number of days from o to d.
func (d Day) Sub(o Day) int { return int(d.t.Sub(o.t).Hours() / 24) }

// Before, After and Equal compare days.
func (d Day) Before(o Day) bool { return d.t.Before(o.t) }
func (d Day) After(o Day) bool  { return d.t.After(o.t) }
func (d Day) Equal(o Day) bool  { return d.t.Equal(o.t) }

// At is the instant of hh:mm on d in loc. A time a clock change skips is moved on
// by the gap, as time.Date does.
func (d Day) At(hh, mm int, loc *time.Location) time.Time {
	y, m, day := d.t.Date()
	return time.Date(y, m, day, hh, mm, 0, 0, loc)
}

// Start is the first instant of d in loc.
func (d Day) Start(loc *time.Location) time.Time { return d.At(0, 0, loc) }

// WeekStart is the first day of d's week, for weeks starting on first.
func (d Day) WeekStart(first time.Weekday) Day {
	return d.AddDays(-((int(d.Weekday()) - int(first) + 7) % 7))
}

// ---- Reading them out ----

// Weekday is the day's short name: "Tue".
func Weekday(ctx context.Context, wd time.Weekday) string { return i18n.T(ctx, weekdays[wd]()) }

// WeekdayName is its full name: "Tuesday".
func WeekdayName(ctx context.Context, wd time.Weekday) string { return i18n.T(ctx, weekdayNames[wd]()) }

// Month is the month's short name: "Mar".
func Month(ctx context.Context, m time.Month) string { return i18n.T(ctx, months[m-1]()) }

// MonthName is its full name: "March".
func MonthName(ctx context.Context, m time.Month) string { return i18n.T(ctx, monthNames[m-1]()) }

// Short is "3 Mar", with the year when it isn't this year's: "3 Mar 2027".
func Short(ctx context.Context, d, today Day) string {
	y, m, day := d.Date()
	if ty, _, _ := today.Date(); y != ty {
		return i18n.T(ctx, msg.ShortYear(day, Month(ctx, m), y))
	}
	return i18n.T(ctx, msg.Short(day, Month(ctx, m)))
}

// Long is "Tuesday 3 March", with the year when it isn't this year's.
func Long(ctx context.Context, d, today Day) string {
	y, m, day := d.Date()
	wd := WeekdayName(ctx, d.Weekday())
	if ty, _, _ := today.Date(); y != ty {
		return i18n.T(ctx, msg.LongYear(wd, day, MonthName(ctx, m), y))
	}
	return i18n.T(ctx, msg.Long(wd, day, MonthName(ctx, m)))
}

// Relative is a date as seen from today: "Today", "Tomorrow", "Yesterday", a
// weekday in the coming week ("Thu"), then "Sat 14 Mar" (or "14 Mar 2027" in
// another year).
func Relative(ctx context.Context, d, today Day) string {
	switch n := d.Sub(today); {
	case n == 0:
		return i18n.T(ctx, msg.Today())
	case n == 1:
		return i18n.T(ctx, msg.Tomorrow())
	case n == -1:
		return i18n.T(ctx, msg.Yesterday())
	case n > 1 && n < 7:
		return Weekday(ctx, d.Weekday())
	}
	y, m, day := d.Date()
	if ty, _, _ := today.Date(); y != ty {
		return i18n.T(ctx, msg.ShortYear(day, Month(ctx, m), y))
	}
	return i18n.T(ctx, msg.WeekdayShort(Weekday(ctx, d.Weekday()), day, Month(ctx, m)))
}

// Distance is how far d is from today, roughly: "in 3 days", "in 2 weeks",
// "in 4 months", "3 days ago"; "Today" for today.
func Distance(ctx context.Context, d, today Day) string {
	n := d.Sub(today)
	ahead := n >= 0
	if !ahead {
		n = -n
	}
	var m i18n.Msg
	switch {
	case n == 0:
		m = msg.Today()
	case n < 14 && ahead:
		m = msg.InDays(n)
	case n < 14:
		m = msg.AgoDays(n)
	case n < 60 && ahead:
		m = msg.InWeeks(n / 7)
	case n < 60:
		m = msg.AgoWeeks(n / 7)
	case ahead:
		m = msg.InMonths(n / 30)
	default:
		m = msg.AgoMonths(n / 30)
	}
	return i18n.T(ctx, m)
}

// Clock is a time of day: "5:30 pm" in English, "17:30" in German.
func Clock(ctx context.Context, hh, mm int) string {
	minute := fmt.Sprintf("%02d", mm)
	if i18n.T(ctx, msg.Clock24()) == "yes" {
		return i18n.T(ctx, msg.Clock(fmt.Sprintf("%02d", hh), minute, ""))
	}
	half := msg.Am()
	if hh >= 12 {
		half = msg.Pm()
	}
	h12 := hh % 12
	if h12 == 0 {
		h12 = 12
	}
	return i18n.T(ctx, msg.Clock(strconv.Itoa(h12), minute, i18n.T(ctx, half)))
}

// ParseClock reads "17:30" (or "5:30"): hours and minutes.
func ParseClock(s string) (hh, mm int, err error) {
	t, err := time.Parse("15:04", s)
	if err != nil {
		return 0, 0, fmt.Errorf("dates: %q isn't a time (HH:MM)", s)
	}
	return t.Hour(), t.Minute(), nil
}

var (
	weekdays = [7]func() i18n.Msg{
		msg.Sun, msg.Mon, msg.Tue, msg.Wed, msg.Thu, msg.Fri, msg.Sat,
	}
	weekdayNames = [7]func() i18n.Msg{
		msg.Sunday, msg.Monday, msg.Tuesday, msg.Wednesday, msg.Thursday, msg.Friday, msg.Saturday,
	}
	months = [12]func() i18n.Msg{
		msg.Jan, msg.Feb, msg.Mar, msg.Apr, msg.May, msg.Jun, msg.Jul, msg.Aug, msg.Sep, msg.Oct, msg.Nov, msg.Dec,
	}
	monthNames = [12]func() i18n.Msg{
		msg.January, msg.February, msg.March, msg.April, msg.MayLong, msg.June, msg.July, msg.August,
		msg.September, msg.October, msg.November, msg.December,
	}
)
