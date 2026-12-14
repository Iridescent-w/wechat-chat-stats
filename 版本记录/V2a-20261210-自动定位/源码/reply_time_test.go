package main

import (
	"math"
	"testing"
)

func TestReplyTimingTurnsAndSessionBoundary(t *testing.T) {
	var r replyTiming
	for _, m := range []struct {
		self int
		ts   int64
		typ  string
	}{
		{1, 1000, "文本"}, {1, 1010, "文本"}, {0, 1070, "图片"},
		{0, 1080, "文本"}, {1, 1200, "语音"}, {0, 1200, "文本"},
		{1, 3000, "文本"},   // Exactly 30 minutes starts a new session.
		{0, 3001, "文本"},   // The next reply is valid.
		{1, 3002, "系统消息"}, // System events do not interrupt a turn.
		{1, 3011, "文本"},
	} {
		r.add(m.self, m.ts, m.typ)
	}
	got := r.report()
	if got["samples"] != int64(5) || math.Abs(got["average_seconds"].(float64)-38.2) > 1e-9 {
		t.Fatalf("wrong timing: %+v", got)
	}
	if got["self_samples"] != int64(2) || got["self_average_seconds"] != float64(65) {
		t.Fatalf("wrong self attribution: %+v", got)
	}
}

func TestReplyTimingNoSamplesAndZeroSeconds(t *testing.T) {
	var r replyTiming
	r.add(1, 1000, "文本")
	r.add(1, 1010, "文本")
	r.add(0, 0, "文本")
	if r.report()["average_seconds"] != nil {
		t.Fatal("missing samples must be null")
	}
	r.add(0, 1010, "文本")
	if r.report()["average_seconds"] != float64(0) || r.count != 1 {
		t.Fatal("zero-second reply must remain valid")
	}
}

func TestReplyTimingConfigurableLimit(t *testing.T) {
	for _, tc := range []struct {
		limit int64
		want  int64
	}{
		{1800, 0}, {2400, 0}, {3600, 1},
	} {
		r := replyTiming{gapSeconds: tc.limit}
		r.add(1, 1000, "文本")
		r.add(0, 3400, "文本")
		report := r.report()
		if report["samples"] != tc.want || report["session_gap_seconds"] != tc.limit {
			t.Fatalf("limit %d: %+v", tc.limit, report)
		}
	}
}

func TestReplyTimingCurveAndDistribution(t *testing.T) {
	r := replyTiming{gapSeconds: 600}
	for _, m := range []struct {
		sender int
		ts     int64
	}{
		{1, 1000}, {0, 1030}, // 30 seconds
		{0, 1030}, {1, 1150}, // 2 minutes
		{1, 1150}, {0, 1450}, // 5 minutes
		{0, 1450}, {1, 2050}, // 10 minutes, excluded at exact cutoff
		{1, 2050}, {0, 5650}, // 1 hour
	} {
		r.add(m.sender, m.ts, "文本")
	}
	report := r.report()
	curve := report["curve"].([]replyCurvePoint)
	var at5, at10 *replyCurvePoint
	for i := range curve {
		switch curve[i].LimitMinutes {
		case 5:
			at5 = &curve[i]
		case 10:
			at10 = &curve[i]
		}
	}
	if at5 == nil || at5.Samples != 2 || at10 == nil || at10.Samples != 3 {
		t.Fatalf("unexpected threshold curve: %+v", curve)
	}
	if at10.Average != report["average_seconds"] || at10.SelfAverage != report["self_average_seconds"] ||
		at10.OtherAverage != report["other_average_seconds"] {
		t.Fatal("curve at selected cutoff must match the summary, including weighted combined average")
	}
	if at10.Average.(float64) < at5.Average.(float64) {
		t.Fatalf("mean should not fall when slower observations are included: 5m=%v 10m=%v", at5.Average, at10.Average)
	}
	bins := report["distribution"].([]replyBin)
	var sum int64
	for _, bin := range bins {
		sum += bin.Samples
	}
	if sum != 5 || bins[0].Samples != 1 || bins[1].Samples != 1 || bins[2].Samples != 1 || bins[3].Samples != 1 || bins[5].Samples != 1 {
		t.Fatalf("distribution should retain all direction changes: %+v", bins)
	}
}

func TestStatsReplyTimeSortsByTimestamp(t *testing.T) {
	d := testDB(t)
	for i, m := range []struct {
		self int
		ts   int64
	}{
		{0, 1120}, {1, 1000}, {1, 1060}, {1, 1180},
	} {
		if _, err := d.conn.Exec("INSERT INTO msgs(name,is_self,ts,type,content,sig) VALUES(?,?,?,?,?,?)",
			"reply", m.self, m.ts, "文本", "测试", i); err != nil {
			t.Fatal(err)
		}
	}
	report := d.Stats("reply")["reply_timing"].(map[string]interface{})
	if report["samples"] != int64(2) || report["average_seconds"] != float64(60) {
		t.Fatalf("import order affected reply time: %+v", report)
	}
}
