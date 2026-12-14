package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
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

func TestFailedImportKeepsOldDataAndSearch(t *testing.T) {
	d := testDB(t)
	path := filepath.Join(t.TempDir(), "chat.jsonl")
	writeSource(t, path, "已有记录保留下来")
	d.EnsureIndex(path, nil)
	fillFTS(t, d)
	before := d.metaGet("source_sig")
	writeSource(t, path, "替换尚未完成", strings.Repeat("x", 2<<20))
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
