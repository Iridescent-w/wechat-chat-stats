package main

import (
	"reflect"
	"strings"
	"testing"
)

func TestTextCharactersAndTurns(t *testing.T) {
	a := textAnalysis{}
	a.add(1, 1000, "文本", "你🙂 !", 5)
	a.add(1, 1010, "图片", "ignored", 5)
	a.add(1, 1020, "文本", "abcdef", 5)
	a.add(0, 1030, "图片", "", 5)
	a.add(1, 1040, "文本", "a", 5)
	a.add(1, 2840, "文本", "ab", 5)
	a.add(1, 2841, "文本", "", 5)
	a.add(0, 2842, "系统消息", "ignored", 5)
	a.add(2, 2843, "文本", "ignored", 5)
	r := a.report("test", 5)
	s := r["self"].(map[string]interface{})
	for k, want := range map[string]interface{}{"messages": 4, "characters": 13, "mean": 3.25, "median": float64(3), "turns": 3, "turn_median": float64(2), "long_messages": 1} {
		if s[k] != want {
			t.Fatalf("%s got %v want %v", k, s[k], want)
		}
	}
	if r["other"].(map[string]interface{})["mean"] != nil {
		t.Fatal("empty mean must be null")
	}
}

func TestTextBinsComparisonAndDateFilter(t *testing.T) {
	d := testDB(t)
	for i, n := range []int{5, 6, 20, 21, 50, 51, 100, 101, 300, 301} {
		_, err := d.conn.Exec("INSERT INTO msgs(name,is_self,ts,type,content,sig) VALUES(?,?,?,?,?,?)", "A", 1, 1000+i, "文本", strings.Repeat("字", n), i)
		if err != nil {
			t.Fatal(err)
		}
	}
	_, err := d.conn.Exec("INSERT INTO msgs(name,is_self,ts,type,content,sig) VALUES(?,?,?,?,?,?)", "B", 0, 2000, "文本", "好", 100)
	if err != nil {
		t.Fatal(err)
	}
	single := d.TextStats("A", 100)
	s := single["self"].(map[string]interface{})
	if !reflect.DeepEqual(s["bins"], []int{1, 2, 2, 2, 2, 1}) || s["long_messages"] != 3 {
		t.Fatalf("wrong bins: %+v", s)
	}
	all := d.TextStats("", 100)["items"].([]map[string]interface{})
	if len(all) != 2 || !reflect.DeepEqual(all[0], single) {
		t.Fatal("comparison differs from detail")
	}
	daily := single["daily"].([]textDay)
	if len(daily) != 1 || daily[0].Self != s["characters"] || daily[0].Other != 0 {
		t.Fatalf("wrong daily character totals: %+v", daily)
	}
	changed := d.TextStats("A", 300)["self"].(map[string]interface{})
	if changed["long_messages"] != 1 || changed["mean"] != s["mean"] {
		t.Fatal("threshold affected other statistics")
	}
	filtered := d.TextStats("A", 100, 1009, 1010)["self"].(map[string]interface{})
	if filtered["messages"] != 1 || filtered["characters"] != 301 || filtered["turns"] != 1 {
		t.Fatalf("wrong date bounds: %+v", filtered)
	}
}
