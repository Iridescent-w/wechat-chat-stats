package main

import (
	"math"
	"testing"
)

func TestInteractionCountsAndBoundaries(t *testing.T) {
	d := testDB(t)
	for i, m := range []struct {
		self         int
		ts           int64
		typ, content string
	}{
		{1, 1000, "文本", "你好"}, {1, 1010, "文本", "在吗"},
		{0, 1020, "图片", ""}, {1, 1030, "文本", "abc"},
		{0, 2829, "系统消息", "提示"},
		{0, 2830, "文本", "好"}, // Exactly 30 minutes starts another segment.
		{0, 2840, "文本", "嗯"},
		{1, 4640, "文本", "晚安"},
		{0, 4641, "撤回", "提示"},
		{2, 4642, "图片", ""}, {1, 0, "图片", ""},
	} {
		if _, err := d.conn.Exec("INSERT INTO msgs(name,is_self,ts,type,content,sig) VALUES(?,?,?,?,?,?)",
			"interaction", m.self, m.ts, m.typ, m.content, i); err != nil {
			t.Fatal(err)
		}
	}
	stats := d.Stats("interaction")
	x := stats["interaction"].(map[string]interface{})
	for key, want := range map[string]int64{
		"sessions": 3, "both_sides_sessions": 1, "self_starts": 2, "other_starts": 1,
		"self_turns": 3, "other_turns": 2, "self_messages": 4, "other_messages": 3,
		"self_text_chars": 9, "other_text_chars": 2,
	} {
		if x[key] != want {
			t.Fatalf("%s: got %v want %d (%+v)", key, x[key], want, x)
		}
	}
	if stats["sessions"] != x["sessions"] {
		t.Fatal("summary and interaction segment counts differ")
	}
	if stats["actual_active_days"] != 1 {
		t.Fatalf("unexpected active days: %v", stats["actual_active_days"])
	}
	daily := stats["daily_messages"].([]dayMessageCount)
	if len(daily) != 1 || daily[0].Date != "1970-01-01" || daily[0].Count != 10 || daily[0].Self != 4 || daily[0].Other != 6 {
		t.Fatalf("unexpected daily message counts: %+v", daily)
	}
	for _, gap := range []int{1, 60} {
		changed := d.Stats("interaction", gap)["interaction"].(map[string]interface{})
		if changed["sessions"] != x["sessions"] {
			t.Fatal("reply cutoff must not change segmentation")
		}
	}
}

func TestReplyQuantilesAndEmpty(t *testing.T) {
	var r replyTiming
	if r.report()["median_seconds"] != nil {
		t.Fatal("no samples must be null")
	}
	ts := int64(1000)
	r.add(1, ts, "文本")
	for i, gap := range []int64{0, 10, 20, 30, 1800} {
		ts += gap
		r.add(i%2, ts, "文本")
	}
	report := r.report()
	if report["median_seconds"] != float64(15) || math.Abs(report["p90_seconds"].(float64)-27) > 1e-9 {
		t.Fatalf("unexpected interpolated quantiles: %+v", report)
	}
	if report["samples"] != int64(4) {
		t.Fatal("threshold boundary should be excluded")
	}
}
