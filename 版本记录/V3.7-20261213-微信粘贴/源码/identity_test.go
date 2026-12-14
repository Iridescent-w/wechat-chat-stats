package main

import (
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func identitySource(t *testing.T, rows ...JSONLRow) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "identity.jsonl")
	file, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	encoder := json.NewEncoder(file)
	for _, row := range rows {
		if err := encoder.Encode(row); err != nil {
			t.Fatal(err)
		}
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	return path
}

func identityRow(user, name string, ts int64, content string) JSONLRow {
	self := flexBool(true)
	return JSONLRow{User: user, Name: name, TS: ts, IsSelf: &self, Type: "文本", Content: content}
}

func TestStableIdentityAcrossStatistics(t *testing.T) {
	d := testDB(t)
	ts := time.Date(2026, 1, 1, 12, 0, 0, 0, time.Local).Unix()
	call := identityRow("a", "Same", ts+60, "<msg><![CDATA[通话时长 01:00]]></msg>")
	call.Type = "音视频通话"
	d.EnsureIndex(identitySource(t,
		identityRow("a", "Old", ts, "keyword one"),
		identityRow("a", "Same", ts, "keyword one"),
		identityRow("a", "Same", ts+10, "keyword two"),
		identityRow("b", "Same", ts+20, "keyword three"), call,
	), nil)
	if d.Count() != 4 {
		t.Fatalf("renamed duplicates not removed: %d", d.Count())
	}
	chats := d.Chats2(1, 0)
	if len(chats) != 2 || chats[0].Name != "Same" || chats[1].Name != "Same" {
		t.Fatalf("wrong chat labels: %+v", chats)
	}
	if d.Stats("user:a")["total"] != int64(3) || d.Stats("user:b")["total"] != int64(1) {
		t.Fatal("stats mixed identities")
	}
	if d.Stats("Same")["error"] == nil {
		t.Fatal("ambiguous name must be rejected")
	}
	if d.Stats("Old")["total"] != int64(3) {
		t.Fatal("unique historical name did not resolve")
	}
	if d.AnnualStats("user:a", 2026, 1)["total"] != int64(3) {
		t.Fatal("annual stats mixed identities")
	}
	text := d.TextStats("", 100)["items"].([]map[string]interface{})
	if len(text) != 2 || text[0]["chat_id"] != "user:a" || text[0]["self"].(map[string]interface{})["messages"] != 2 {
		t.Fatalf("text analysis mixed identities: %#v", text)
	}
	calls := d.CallStats("", 30)
	recent := calls["recent"].([]callRecord)
	if len(recent) != 1 || recent[0].Before != 2 || recent[0].ChatID != "user:a" {
		t.Fatalf("call context crossed identities: %+v", recent)
	}
	fillFTS(t, d)
	search := d.SearchMessages("keyword", 1, 20, 0, 0, true)
	if search["analysis"].(map[string]interface{})["chat_count"] != 2 {
		t.Fatal("search merged same-name conversations")
	}
	options := d.SearchFilterOptions()["chats"].([]ChatFilterOption)
	if len(options) != 2 || options[0].Name != "Same" || options[1].Name != "Same" {
		t.Fatalf("bad filter names: %+v", options)
	}
}

func TestSourceCountsAndImportSummarySurviveRestart(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "chats.db")
	d, err := OpenDB(path)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	source := filepath.Join(dir, "counts.jsonl")
	first := `{"user":"a","name":"A","is_self":true,"ts":1700000000,"type":"text","content":"first"}`
	text := first + "\n\n \n" + first + "\nx\n" +
		`{"user":"a","name":"A","is_self":2,"ts":1700000001,"type":"text","content":"bad sender"}` + "\n"
	if err := os.WriteFile(source, []byte(text), 0600); err != nil {
		t.Fatal(err)
	}
	d.EnsureIndex(source, nil)
	state := d.ImportStatus()
	if state.Error != "" || state.Estimated != 4 || state.Processed != 4 ||
		state.Valid != 2 || state.Duplicates != 1 || state.Invalid != 2 || state.Count != 1 {
		t.Fatalf("wrong counters: %+v", state)
	}
	var counts map[string]int64
	if err := json.Unmarshal([]byte(d.metaGet("source_lines")), &counts); err != nil || counts[sourceSig([]string{source})] != 4 {
		t.Fatalf("source counts: %v %+v", err, counts)
	}
	d.Close()
	d, err = OpenDB(path)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	reloaded := d.ImportStatus()
	if reloaded.Processed != 4 || reloaded.Invalid != 2 || reloaded.Count != 1 || reloaded.Indexing || reloaded.FinishedAt == "" {
		t.Fatalf("lost import summary: %+v", reloaded)
	}
	d.EnsureIndex(source, nil)
	if d.ImportStatus().Duplicates != 1 || d.ImportStatus().Invalid != 2 {
		t.Fatal("unchanged source cleared successful import details")
	}
	if err := os.WriteFile(source, []byte(text+"\n \n"), 0600); err != nil {
		t.Fatal(err)
	}
	if counts[sourceSig([]string{source})] != 0 {
		t.Fatal("changed file inherited stale line count")
	}
}

func TestIdentityInferenceAndMergePreservesIndexOnlyHistory(t *testing.T) {
	d := testDB(t)
	ts := int64(1700000000)
	d.EnsureIndex(identitySource(t, identityRow("", "Unique", ts, "old"), identityRow("", "Conflict", ts, "unresolved")), nil)
	file := identitySource(t, identityRow("a", "Unique", ts+1, "new"), identityRow("b", "Conflict", ts+2, "b"), identityRow("c", "Conflict", ts+3, "c"))
	d.indexMu.Lock()
	d.importFilesLocked([]string{file}, nil, true, true)
	if d.Count() != 5 || d.Stats("user:a")["total"] != int64(2) || d.Stats("name:Conflict")["total"] != int64(1) {
		t.Fatalf("merge or inference failed: %d", d.Count())
	}
	d.indexMu.Lock()
	d.importFilesLocked([]string{file}, nil, true, true)
	if d.Count() != 5 {
		t.Fatalf("repeated merge duplicated rows: %d", d.Count())
	}
	bad := identityRow("d", "Unique", 0, "bad identity evidence")
	bad.IsSelf = nil
	d.indexMu.Lock()
	d.importFilesLocked([]string{identitySource(t, bad, identityRow("", "Unique", ts+5, "inferred"))}, nil, true, true)
	if d.Stats("user:a")["total"] != int64(3) {
		t.Fatal("invalid row polluted identity inference")
	}
	d.EnsureIndexMulti([]string{file, filepath.Join(t.TempDir(), "missing.jsonl")}, nil)
	if d.Count() != 6 || d.ImportStatus().Error == "" {
		t.Fatal("missing source replaced existing history")
	}
}

func TestLegacyDatabaseUpgradeAndIdentityRuleVersion(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy.db")
	conn, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	_, err = conn.Exec("CREATE TABLE msgs(id INTEGER PRIMARY KEY,name TEXT,is_self INTEGER,ts INTEGER,type TEXT,content TEXT,sig TEXT UNIQUE); INSERT INTO msgs VALUES(1,'Legacy',1,1700000000,'文本','old','old')")
	conn.Close()
	if err != nil {
		t.Fatal(err)
	}
	d, err := OpenDB(path)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if d.Stats("Legacy")["total"] != int64(1) {
		t.Fatal("legacy index unreadable")
	}
	file := identitySource(t, identityRow("a", "Legacy", 1700000000, "old"))
	d.metaSet("source_sig", "old-signature")
	d.EnsureIndex(file, nil)
	if d.DataSummary().Identified != 1 {
		t.Fatal("old identity rules were reused")
	}
}

func TestSearchCoverageStableBeforeAndAfterFTS(t *testing.T) {
	d := testDB(t)
	long := "keyword " + strings.Repeat("x", 600)
	d.EnsureIndex(identitySource(t, identityRow("a", "keyword name", 1700000000, "no match"), identityRow("a", "keyword name", 1700000001, long), identityRow("a", "keyword name", 1700000002, "literal %_ value")), nil)
	before := d.SearchMessages("keyword", 1, 25, 0, 0, false)["total"]
	fillFTS(t, d)
	after := d.SearchMessages("keyword", 1, 25, 0, 0, false)["total"]
	if before != int64(1) || after != before {
		t.Fatalf("FTS changed coverage: %v %v", before, after)
	}
	if d.SearchMessages("%_", 1, 25, 0, 0, false)["total"] != int64(1) {
		t.Fatal("literal search treated wildcard as operator")
	}
}

func TestConflictingLegacyDuplicatesAndUnmatchedRows(t *testing.T) {
	d := testDB(t)
	ts := int64(1700000000)
	d.EnsureIndex(identitySource(t, identityRow("", "Same", ts, "included"), identityRow("", "Same", ts+1, "unmatched")), nil)
	file := identitySource(t, identityRow("a", "Same", ts, "included"), identityRow("b", "Same", ts+2, "new"))
	d.indexMu.Lock()
	d.importFilesLocked([]string{file}, nil, true, true)
	if d.Count() != 3 || d.Stats("name:Same")["total"] != int64(1) || d.ImportStatus().Imported != 1 {
		t.Fatalf("legacy duplicate counted or unmatched history lost: %+v", d.ImportStatus())
	}
}
