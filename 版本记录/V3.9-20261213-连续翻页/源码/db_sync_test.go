package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func testDB(t *testing.T) *DB {
	t.Helper()
	d, err := OpenDB(filepath.Join(t.TempDir(), "chats.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(d.Close)
	return d
}

func TestSearchMessagesFilteredAndReadable(t *testing.T) {
	d := testDB(t)
	jan := time.Date(2026, 1, 5, 12, 0, 0, 0, time.Local).Unix()
	feb := time.Date(2026, 2, 5, 12, 0, 0, 0, time.Local).Unix()
	rows := []struct {
		name string
		self int
		ts   int64
		typ  string
		text string
	}{
		{"Alice", 1, jan, "文本", "我们讨论了蓝色房子和装修计划"},
		{"Alice", 0, jan + 30, "文本", "我也喜欢蓝色房子"},
		{"Bob", 0, feb, "文本", "那个蓝色房子不错"},
		{"Alice", 0, feb + 30, "文件/链接/卡片", "<msg><title>蓝色房子合同</title><url>https://example.test/a&amp;b</url></msg>"},
		{"Alice", 0, feb + 60, "图片", "<msg><img>蓝色房子</img></msg>"},
	}
	for i, row := range rows {
		if _, err := d.conn.Exec("INSERT INTO msgs(name,is_self,ts,type,content,sig) VALUES(?,?,?,?,?,?)", row.name, row.self, row.ts, row.typ, row.text, i); err != nil {
			t.Fatal(err)
		}
	}
	fillFTS(t, d)
	got := d.SearchMessagesFiltered("蓝色房子", "Alice", "文本", 1, 1, 1, jan, feb)
	if got["total"] != int64(1) || got["pages"] != 1 {
		t.Fatalf("filtered results are wrong: %#v", got)
	}
	encoded, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	var payload struct {
		Msgs []map[string]interface{} `json:"msgs"`
	}
	if err := json.Unmarshal(encoded, &payload); err != nil {
		t.Fatal(err)
	}
	msgs := payload.Msgs
	if len(msgs) != 1 || msgs[0]["chat"] != "Alice" || msgs[0]["self"] != true || msgs[0]["content"] != nil || msgs[0]["excerpt"] == "" || !strings.Contains(msgs[0]["readable"].(string), "装修计划") {
		t.Fatalf("search result fields are not readable: %#v", got["msgs"])
	}
	analysis := got["analysis"].(map[string]interface{})
	if analysis["total"] != int64(1) || analysis["self"] != int64(1) || analysis["chat_count"] != 1 {
		t.Fatalf("search analysis does not follow filters: %#v", analysis)
	}
	all := d.SearchMessagesFiltered("蓝色房子", "", "", -1, 1, 100, 0, 0)
	if all["total"] != int64(5) {
		t.Fatalf("expected text and structured-card matches, got %#v", all["total"])
	}
	allAnalysis := all["analysis"].(map[string]interface{})
	if allAnalysis["total"] != int64(5) || allAnalysis["chat_count"] != 2 {
		t.Fatalf("unexpected global analysis: %#v", allAnalysis)
	}
	var allPayload struct {
		Msgs []map[string]interface{} `json:"msgs"`
	}
	encoded, err = json.Marshal(all)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(encoded, &allPayload); err != nil {
		t.Fatal(err)
	}
	allMsgs := allPayload.Msgs
	for _, message := range allMsgs {
		if message["type"] == "文件/链接/卡片" && !strings.Contains(message["readable"].(string), "蓝色房子合同") {
			t.Fatalf("XML card content was not decoded: %#v", message)
		}
	}
}

func TestSearchExcerptCentersKeywordAndBoundsSize(t *testing.T) {
	content := strings.Repeat("前", 300) + "目标词" + strings.Repeat("后", 500)
	got := searchExcerpt(content, "目标词")
	if len([]rune(got)) > 422 || !strings.Contains(got, "目标词") || !strings.HasPrefix(got, "…") || !strings.HasSuffix(got, "…") {
		t.Fatalf("excerpt should be bounded and centered: %d %q", len([]rune(got)), got)
	}
	if got := searchReadableContent("文件/链接/卡片", `<msg><title>装修</title><url>https://example.test/?a=1&amp;b=2</url></msg>`); !strings.Contains(got, "装修") || !strings.Contains(got, "a=1&b=2") || strings.Contains(got, "<msg>") {
		t.Fatalf("structured XML should become readable text, got %q", got)
	}
}

func TestParseSearchDateIncludesSelectedEndDate(t *testing.T) {
	start, err := parseSearchDate("2026-06-01", false)
	if err != nil {
		t.Fatal(err)
	}
	end, err := parseSearchDate("2026-06-01", true)
	if err != nil {
		t.Fatal(err)
	}
	if time.Unix(start, 0).Format("2006-01-02") != "2026-06-01" || time.Unix(end-1, 0).Format("2006-01-02") != "2026-06-01" {
		t.Fatalf("date bounds do not cover the whole selected day: %d %d", start, end)
	}
	if _, err := parseSearchDate("2026-13-01", false); err == nil {
		t.Fatal("invalid dates must be rejected")
	}
}

func TestParseRowAcceptsUTF8BOMAtLineStart(t *testing.T) {
	row, ok := parseRow(append([]byte{0xEF, 0xBB, 0xBF}, []byte(`{"name":"contact","is_self":true,"ts":1700000000,"type":"文本","content":"有效"}`)...), nil)
	if !ok || row.Name != "contact" || row.TS != 1700000000 || row.IsSelf == nil || !bool(*row.IsSelf) {
		t.Fatalf("UTF-8 BOM row was not parsed: %+v, %v", row, ok)
	}
}

func writeSource(t *testing.T, path string, contents ...string) {
	t.Helper()
	var data []byte
	for i, content := range contents {
		row, err := json.Marshal(map[string]interface{}{
			"name": "contact", "is_self": i%2 == 0,
			"ts": 1700000000 + i, "type": "文本", "content": content,
		})
		if err != nil {
			t.Fatal(err)
		}
		data = append(append(data, row...), '\n')
	}
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
}

func fillFTS(t *testing.T, d *DB) {
	t.Helper()
	for i := 0; i < 100; i++ {
		if !d.ensureFTSBatch() {
			if d.metaGet("fts_done") != "1" {
				t.Fatal("FTS did not finish")
			}
			return
		}
	}
	t.Fatal("FTS did not terminate")
}

func TestFirstStartAndMissingFTSTable(t *testing.T) {
	d := testDB(t)
	fillFTS(t, d)
	path := filepath.Join(t.TempDir(), "chat.jsonl")
	writeSource(t, path, "启动搜索正常")
	d.EnsureIndex(path, nil)
	fillFTS(t, d)
	if _, err := d.conn.Exec("DROP TABLE msgs_fts"); err != nil {
		t.Fatal(err)
	}
	fillFTS(t, d)
	got := d.SearchMessages("搜索正常", 1, 50, 0, 0, true)
	if got["total"] != int64(1) || got["method"] != "fts" {
		t.Fatalf("missing index was not recovered: %v", got)
	}
}

func TestRepeatedSyncRefreshesSearch(t *testing.T) {
	d := testDB(t)
	path := filepath.Join(t.TempDir(), "chat.jsonl")
	writeSource(t, path, "过期内容只在旧库")
	d.EnsureIndex(path, nil)
	fillFTS(t, d)
	writeSource(t, path, "最新内容现在可以搜索", "新增的消息")
	d.EnsureIndex(path, nil)
	if d.metaGet("fts_done") == "1" {
		t.Fatal("sync did not invalidate old search index")
	}
	fillFTS(t, d)
	if d.Count() != 2 {
		t.Fatalf("count = %d", d.Count())
	}
	if got := d.SearchMessages("最新内容", 1, 50, 0, 0, true); got["total"] != int64(1) {
		t.Fatalf("new message missing: %v", got)
	}
	if got := d.SearchMessages("过期内容", 1, 50, 0, 0, true); got["total"] != int64(0) {
		t.Fatalf("stale search result: %v", got)
	}
	d.EnsureIndex(path, nil)
	if d.Count() != 2 || d.metaGet("fts_done") != "1" {
		t.Fatal("unchanged source should reuse existing indexes")
	}
}

func TestImportRejectsUnknownDirectionAndTimestampWithoutGuessing(t *testing.T) {
	d := testDB(t)
	path := filepath.Join(t.TempDir(), "chat.jsonl")
	good, _ := json.Marshal(map[string]interface{}{"name": "contact", "is_self": false, "ts": 1700000000, "type": "文本", "content": "有效消息"})
	missingSender, _ := json.Marshal(map[string]interface{}{"name": "contact", "ts": 1700000001, "type": "文本", "content": "方向未知"})
	missingTime, _ := json.Marshal(map[string]interface{}{"name": "contact", "is_self": true, "type": "文本", "content": "时间未知"})
	if err := os.WriteFile(path, append(append(append(good, '\n'), missingSender...), append([]byte{'\n'}, append(missingTime, '\n')...)...), 0600); err != nil {
		t.Fatal(err)
	}
	d.EnsureIndex(path, nil)
	if d.Count() != 1 {
		t.Fatalf("only fully attributed rows should be indexed; got %d", d.Count())
	}
	status := d.ImportStatus()
	if status.Valid != 1 || status.Imported != 1 || status.MissingSender != 1 || status.MissingTS != 1 || status.Error != "" {
		t.Fatalf("unexpected quality counters: %+v", status)
	}
	if summary := d.DataSummary(); summary.Oldest != 1700000000 || summary.Newest != 1700000000 {
		t.Fatalf("unexpected coverage: %+v", summary)
	}
}

func TestImportWithNoUsableRowsKeepsOldIndex(t *testing.T) {
	d := testDB(t)
	goodPath := filepath.Join(t.TempDir(), "good.jsonl")
	writeSource(t, goodPath, "previous index")
	d.EnsureIndex(goodPath, nil)
	badPath := filepath.Join(t.TempDir(), "bad.jsonl")
	line, _ := json.Marshal(map[string]interface{}{"name": "contact", "type": "文本", "content": "no time or sender"})
	if err := os.WriteFile(badPath, append(line, '\n'), 0600); err != nil {
		t.Fatal(err)
	}
	d.EnsureIndex(badPath, nil)
	if d.Count() != 1 || d.SearchMessages("previous index", 1, 10, 0, 0, true)["total"] != int64(1) {
		t.Fatal("source with no usable records must not replace the previous index")
	}
	if d.ImportStatus().Error == "" {
		t.Fatal("failed import should provide an actionable error")
	}
}

func TestUniquePathsAndImportCompletionCoverage(t *testing.T) {
	d := testDB(t)
	path := filepath.Join(t.TempDir(), "chat.jsonl")
	writeSource(t, path, "one", "two")
	d.EnsureIndexMulti([]string{path, path}, nil)
	if d.Count() != 2 {
		t.Fatalf("duplicate source path was imported twice: %d", d.Count())
	}
	state := d.ImportStatus()
	if state.Imported != 2 || state.Valid != 2 || state.Oldest == 0 || state.Newest <= state.Oldest {
		t.Fatalf("completion status lacks coverage: %+v", state)
	}
	if d.DataSummary().LastImport == "" {
		t.Fatal("successful import time not persisted")
	}
}

func TestFailedImportKeepsOldDataAndSearch(t *testing.T) {
	d := testDB(t)
	path := filepath.Join(t.TempDir(), "chat.jsonl")
	writeSource(t, path, "已有记录保留下来")
	d.EnsureIndex(path, nil)
	fillFTS(t, d)
	before := d.metaGet("source_sig")
	if err := os.WriteFile(path, []byte("{invalid\n"), 0600); err != nil {
		t.Fatal(err)
	}
	d.EnsureIndex(path, nil)
	var count int64
	if err := d.conn.QueryRow("SELECT COUNT(*) FROM msgs").Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 1 || d.Count() != 1 || before != d.metaGet("source_sig") {
		t.Fatal("failed import changed the existing database")
	}
	if got := d.SearchMessages("保留下来", 1, 50, 0, 0, true); got["total"] != int64(1) {
		t.Fatalf("old search index was lost: %v", got)
	}
}

func TestFTSPrepareFailureDoesNotPanicOrAdvanceCursor(t *testing.T) {
	d := testDB(t)
	path := filepath.Join(t.TempDir(), "chat.jsonl")
	writeSource(t, path, "测试写入失败")
	d.EnsureIndex(path, nil)
	if _, err := d.conn.Exec("DROP TABLE msgs_fts"); err != nil {
		t.Fatal(err)
	}
	if _, err := d.conn.Exec("CREATE TABLE msgs_fts(wrong_column TEXT)"); err != nil {
		t.Fatal(err)
	}
	d.ensureFTSBatch()
	if d.metaGet("fts_cursor") != "0" || d.metaGet("fts_done") == "1" {
		t.Fatal("failed batch must remain pending")
	}
	if _, err := d.conn.Exec("DROP TABLE msgs_fts"); err != nil {
		t.Fatal(err)
	}
	fillFTS(t, d)
}

func TestImportAndFTSCanRunTogether(t *testing.T) {
	d := testDB(t)
	path := filepath.Join(t.TempDir(), "chat.jsonl")
	writeSource(t, path, "并行同步完成后可以搜索")
	var jobs sync.WaitGroup
	jobs.Add(2)
	go func() {
		defer jobs.Done()
		for i := 0; i < 5; i++ {
			d.EnsureIndex(path, nil)
		}
	}()
	go func() {
		defer jobs.Done()
		for i := 0; i < 15; i++ {
			d.ensureFTSBatch()
		}
	}()
	jobs.Wait()
	fillFTS(t, d)
	if got := d.SearchMessages("并行同步", 1, 50, 0, 0, true); got["total"] != int64(1) {
		t.Fatalf("concurrent sync lost the index: %v", got)
	}
}
