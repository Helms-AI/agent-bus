package router

import (
	"testing"
	"time"
)

func TestOvernightHoursAttributeMondayBeforeDawnToSunday(t *testing.T) {
	sunday := time.Date(2026, 1, 4, 23, 59, 54, 0, time.UTC)
	monday := sunday.Add(6 * time.Second)
	spec := &HoursSpec{Days: []int{7}, TZ: "UTC", Start: "22:00", End: "06:00"}
	for _, tc := range []struct {
		at      time.Time
		allowed bool
		day     string
	}{
		{sunday, true, "2026-01-04"},
		{monday, true, "2026-01-04"},
		{monday.Add(6*time.Hour - time.Minute), true, "2026-01-04"},
		{monday.Add(6 * time.Hour), false, "2026-01-05"},
		{monday.Add(23 * time.Hour), false, "2026-01-05"},
		{monday.Add(25 * time.Hour), false, "2026-01-05"},
	} {
		if allowed, date := WithinHours(spec, tc.at), LocalDay(spec, tc.at); allowed != tc.allowed || date != tc.day {
			t.Errorf("at %s: allowed %t, day %s; want %t, %s", tc.at, allowed, date, tc.allowed, tc.day)
		}
	}
	next := sunday.AddDate(0, 0, 7).Truncate(24 * time.Hour).Add(22 * time.Hour)
	if got := NextOpen(spec, monday.Add(8*time.Hour+5*time.Second)); !got.Equal(next) {
		t.Fatalf("next Sunday opening = %s, want %s", got, next)
	}
}

func TestReachabilityDefaultsAndExactOpeningMinute(t *testing.T) {
	at := time.Date(2026, 1, 5, 5, 59, 45, 0, time.UTC)
	fallback := &HoursSpec{TZ: "Invalid/Fixture", Start: "broken", End: "x:00"}
	if !WithinHours(fallback, at) || LocalDay(nil, at) != "2026-01-05" || !NextOpen(nil, at).Equal(at) {
		t.Fatal("invalid timezone or absent hours did not use UTC fallback")
	}
	allDay := &HoursSpec{Days: []int{1}, Start: "00:00", End: "00:00"}
	if !WithinHours(allDay, at) || WithinHours(allDay, at.AddDate(0, 0, 1)) {
		t.Fatal("equal start and end should be open only on configured days")
	}
	window := &HoursSpec{Start: "06:00", End: "07:00"}
	if got := NextOpen(window, at); !got.Equal(at.Add(15 * time.Second)) {
		t.Fatalf("partial minute rounded past opening: %s", got)
	}
	if got := LocalDay(&HoursSpec{Start: "05:00", End: "07:00"}, at); got != "2026-01-05" {
		t.Fatalf("ordinary early opening claimed previous date: %s", got)
	}
}
