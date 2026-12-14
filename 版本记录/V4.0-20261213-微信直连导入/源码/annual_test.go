package main

import (
	"reflect"
	"testing"
	"time"
)

func TestAnnualStatsYearBoundariesAndAggregates(t *testing.T) {
	d := testDB(t)
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.Local)
	s, next, end := start.Unix(), start.AddDate(0, 0, 1).Unix(), start.AddDate(1, 0, 0).Unix()
	rows := []struct {
		self int
		ts   int64
		typ  string
		text string
	}{
		{1, s - 1, "文本", "outside previous year"},
		{1, s, "文本", "你好"},
		{0, s + 10, "文本", "世界"},
		{0, next, "图片", ""},
		{0, next + 10, "文本", "新年"},
		{1, end, "文本", "outside next year"},
	}
	for i, row := range rows {
		if _, err := d.conn.Exec("INSERT INTO msgs(name,is_self,ts,type,content,sig) VALUES(?,?,?,?,?,?)", "annual", row.self, row.ts, row.typ, row.text, i); err != nil {
			t.Fatal(err)
		}
	}
	got := d.AnnualStats("annual", 2026, 30)
	if got["error"] != nil {
		t.Fatal(got["error"])
	}
	if got["total"] != int64(4) || got["self"] != int64(1) || got["other"] != int64(3) {
		t.Fatalf("unexpected annual totals: %+v", got)
	}
	if got["text_messages"] != int64(3) || got["text_characters"] != int64(6) || got["active_days"] != 2 {
		t.Fatalf("unexpected annual text/day stats: %+v", got)
	}
	interaction := got["interaction"].(map[string]int64)
	if interaction["sessions"] != 2 || interaction["self_starts"] != 1 || interaction["other_starts"] != 1 || interaction["both_sides_sessions"] != 1 {
		t.Fatalf("unexpected annual interaction stats: %+v", interaction)
	}
	months := got["months"].([]annualMonth)
	if len(months) != 1 || months[0].Month != "2026-01" || months[0].Messages != 4 || months[0].ActiveDays != 2 {
		t.Fatalf("unexpected month aggregation: %+v", months)
	}
}

func TestAnnualStatsSessionsAndStreakRange(t *testing.T) {
	d := testDB(t)
	base := time.Date(2026, 2, 1, 10, 0, 0, 0, time.Local)
	rows := []struct {
		self   int
		offset time.Duration
	}{
		{1, 0}, {0, 5 * time.Minute},
		{0, 24*time.Hour + 2*time.Hour}, {1, 24*time.Hour + 2*time.Hour + 5*time.Minute},
	}
	for i, row := range rows {
		if _, err := d.conn.Exec("INSERT INTO msgs(name,is_self,ts,type,content,sig) VALUES(?,?,?,?,?,?)", "rhythm", row.self, base.Add(row.offset).Unix(), "文本", "x", i); err != nil {
			t.Fatal(err)
		}
	}
	got := d.AnnualStats("rhythm", 2026, 30)
	interaction := got["interaction"].(map[string]int64)
	if interaction["sessions"] != 2 || interaction["self_starts"] != 1 || interaction["other_starts"] != 1 || interaction["both_sides_sessions"] != 2 {
		t.Fatalf("unexpected sessions: %+v", interaction)
	}
	if got["longest_streak"] != 2 || got["longest_streak_start"] != "2026-02-01" || got["longest_streak_end"] != "2026-02-02" {
		t.Fatalf("unexpected streak range: %+v", got)
	}
}

func TestAnnualStatsRejectsInvalidYear(t *testing.T) {
	d := testDB(t)
	if d.AnnualStats("annual", 1800, 30)["error"] == nil {
		t.Fatal("expected invalid year to be rejected")
	}
}

func TestAnnualCallsAndYearSelection(t *testing.T) {
	d := testDB(t)
	for i, year := range []int{2025, 2026} {
		ts := time.Date(year, 6, 1, 0, 0, 0, 0, time.Local).Unix()
		if _, err := d.conn.Exec("INSERT INTO msgs(name,is_self,ts,type,content,sig) VALUES(?,?,?,?,?,?)", "calls", i, ts, "音视频通话", "<msg><![CDATA[通话时长 8:05:12]]></msg>", i); err != nil {
			t.Fatal(err)
		}
	}
	if got := d.AnnualYears("calls"); !reflect.DeepEqual(got, []int{2026, 2025}) {
		t.Fatalf("unexpected years: %v", got)
	}
	got := d.AnnualStats("calls", 2026, 30)
	if got["call_rows"] != int64(1) || got["timed_calls"] != int64(1) || got["call_seconds"] != int64(29112) {
		t.Fatalf("unexpected call totals: %v", got)
	}
	if got := d.AnnualStats("missing", 2026, 30)["total"]; got != int64(0) {
		t.Fatalf("unexpected missing conversation total: %v", got)
	}
}
