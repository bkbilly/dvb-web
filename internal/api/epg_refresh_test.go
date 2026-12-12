package api

import (
	"testing"
	"time"
)

func TestShouldRunAutoEPGRefresh(t *testing.T) {
	loc := time.Local
	// Wednesday, 2026-12-09 03:05:00
	wed0305 := time.Date(2026, 12, 9, 3, 5, 0, 0, loc)
	// Wednesday, 2026-12-09 02:59:00
	wed0259 := time.Date(2026, 12, 9, 2, 59, 0, 0, loc)
	// Wednesday, 2026-12-09 03:20:00 (past 15-min window)
	wed0320 := time.Date(2026, 12, 9, 3, 20, 0, 0, loc)

	if shouldRunAutoEPGRefresh(wed0305, "", "03:00", "0", time.Time{}) {
		t.Fatal("expected empty mode to not run")
	}
	if shouldRunAutoEPGRefresh(wed0305, "disabled", "03:00", "0", time.Time{}) {
		t.Fatal("expected disabled mode to not run")
	}

	// Daily
	if shouldRunAutoEPGRefresh(wed0259, "daily", "03:00", "0", time.Time{}) {
		t.Fatal("expected daily not to run before scheduled time")
	}
	if !shouldRunAutoEPGRefresh(wed0305, "daily", "03:00", "0", time.Time{}) {
		t.Fatal("expected daily to run at scheduled time with no prior run")
	}
	if shouldRunAutoEPGRefresh(wed0320, "daily", "03:00", "0", time.Time{}) {
		t.Fatal("expected daily not to run outside 15m window")
	}
	if shouldRunAutoEPGRefresh(wed0305, "daily", "03:00", "0", wed0305.Add(-2*time.Minute)) {
		t.Fatal("expected daily not to run twice on the same day")
	}
	if !shouldRunAutoEPGRefresh(wed0305, "daily", "03:00", "0", wed0305.Add(-24*time.Hour)) {
		t.Fatal("expected daily to run on next day")
	}

	// Every 2 days
	if shouldRunAutoEPGRefresh(wed0305, "every_2_days", "03:00", "0", wed0305.Add(-24*time.Hour)) {
		t.Fatal("expected every_2_days not to run after 1 day")
	}
	if !shouldRunAutoEPGRefresh(wed0305, "every_2_days", "03:00", "0", wed0305.Add(-48*time.Hour)) {
		t.Fatal("expected every_2_days to run after 2 days")
	}

	// Every 3 days
	if shouldRunAutoEPGRefresh(wed0305, "every_3_days", "03:00", "0", wed0305.Add(-48*time.Hour)) {
		t.Fatal("expected every_3_days not to run after 2 days")
	}
	if !shouldRunAutoEPGRefresh(wed0305, "every_3_days", "03:00", "0", wed0305.Add(-72*time.Hour)) {
		t.Fatal("expected every_3_days to run after 3 days")
	}

	// Weekly (wed0305 is Wednesday = 3)
	if shouldRunAutoEPGRefresh(wed0305, "weekly", "03:00", "0", time.Time{}) {
		t.Fatal("expected weekly Sunday not to run on Wednesday")
	}
	if !shouldRunAutoEPGRefresh(wed0305, "weekly", "03:00", "3", time.Time{}) {
		t.Fatal("expected weekly Wednesday to run on Wednesday")
	}
	if shouldRunAutoEPGRefresh(wed0305, "weekly", "03:00", "3", wed0305.Add(-1*time.Minute)) {
		t.Fatal("expected weekly not to run twice on the same day")
	}
}
