package dates_test

import (
	"context"
	"testing"
	"time"

	"github.com/aaronl1011/letterbox/internal/platform/dates"
	"github.com/aaronl1011/letterbox/internal/platform/i18n"
)

func in(locale string) context.Context {
	return i18n.With(context.Background(), i18n.Default.Locale(locale))
}

func day(s string) dates.Day {
	d, err := dates.Parse(s)
	if err != nil {
		panic(err)
	}
	return d
}

func TestDays(t *testing.T) {
	d := day("2026-02-28")
	if got := d.AddDays(1).String(); got != "2026-03-01" {
		t.Errorf("28 Feb + 1 = %s", got)
	}
	if n := day("2026-03-29").Sub(day("2026-03-01")); n != 28 {
		t.Errorf("days in between = %d", n)
	}
	if got := day("2026-03-05").WeekStart(time.Monday).String(); got != "2026-03-02" {
		t.Errorf("week of Thu 5 Mar starts %s", got)
	}
	if got := day("2026-03-01").WeekStart(time.Monday).String(); got != "2026-02-23" {
		t.Errorf("week of Sun 1 Mar starts %s", got)
	}
	if got := day("2026-03-01").WeekStart(time.Sunday).String(); got != "2026-03-01" {
		t.Errorf("Sunday week of Sun 1 Mar starts %s", got)
	}
	if _, err := dates.Parse("3 March"); err == nil {
		t.Error("parsed a non-date")
	}
	if z, _ := dates.Parse(""); !z.IsZero() || z.String() != "" {
		t.Error("empty isn't the zero day")
	}
}

// Which day it is depends on where you are, and a day's start moves with summer time.
func TestOfAndAt(t *testing.T) {
	auckland, err := time.LoadLocation("Pacific/Auckland")
	if err != nil {
		t.Fatal(err)
	}
	utc := time.Date(2026, 3, 2, 12, 0, 0, 0, time.UTC) // 1 am on the 3rd in Auckland
	if got := dates.Of(utc, auckland).String(); got != "2026-03-03" {
		t.Errorf("Auckland's date = %s", got)
	}
	// 5 Apr 2026: summer time ends in Auckland, so the day is 25 hours long.
	d := day("2026-04-05")
	if h := d.AddDays(1).Start(auckland).Sub(d.Start(auckland)).Hours(); h != 25 {
		t.Errorf("5 Apr in Auckland lasts %v hours", h)
	}
}

func TestWords(t *testing.T) {
	today := day("2026-03-03") // a Tuesday
	en, de := in("en"), in("de")
	for _, c := range []struct {
		got, want string
	}{
		{dates.Relative(en, today, today), "Today"},
		{dates.Relative(en, today.AddDays(1), today), "Tomorrow"},
		{dates.Relative(en, today.AddDays(-1), today), "Yesterday"},
		{dates.Relative(en, day("2026-03-05"), today), "Thu"},
		{dates.Relative(en, day("2026-03-14"), today), "Sat 14 Mar"},
		{dates.Relative(en, day("2026-02-20"), today), "Fri 20 Feb"},
		{dates.Relative(en, day("2027-01-02"), today), "2 Jan 2027"},
		{dates.Relative(de, day("2026-03-14"), today), "Sa., 14. März"},
		{dates.Relative(de, today.AddDays(1), today), "Morgen"},
		{dates.Short(en, day("2026-04-03"), today), "3 Apr"},
		{dates.Short(de, day("2026-04-03"), today), "3. Apr."},
		{dates.Long(en, today, today), "Tuesday 3 March"},
		{dates.Long(de, today, today), "Dienstag, 3. März"},
		{dates.Long(en, day("2027-05-01"), today), "Saturday 1 May 2027"},
		{dates.Clock(en, 17, 30), "5:30 pm"},
		{dates.Clock(en, 0, 5), "12:05 am"},
		{dates.Clock(en, 12, 0), "12:00 pm"},
		{dates.Clock(de, 17, 30), "17:30"},
		{dates.Clock(de, 9, 0), "09:00"},
		{dates.Distance(en, day("2026-03-06"), today), "in 3 days"},
		{dates.Distance(en, day("2026-03-04"), today), "in 1 day"},
		{dates.Distance(en, day("2026-03-17"), today), "in 2 weeks"},
		{dates.Distance(en, day("2026-07-03"), today), "in 4 months"},
		{dates.Distance(en, day("2026-02-24"), today), "7 days ago"},
		{dates.Distance(en, day("2026-02-10"), today), "3 weeks ago"},
		{dates.Distance(de, day("2026-03-06"), today), "in 3 Tagen"},
	} {
		if c.got != c.want {
			t.Errorf("got %q, want %q", c.got, c.want)
		}
	}
	if hh, mm, err := dates.ParseClock("17:30"); err != nil || hh != 17 || mm != 30 {
		t.Errorf("ParseClock = %d %d %v", hh, mm, err)
	}
	if _, _, err := dates.ParseClock("5pm"); err == nil {
		t.Error("parsed 5pm")
	}
}
