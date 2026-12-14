package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func pasteNow() time.Time { return time.Date(2026, 12, 13, 12, 0, 0, 0, time.Local) }

func parsePasteTest(t *testing.T, text string) pastePreview {
	t.Helper()
	p, err := parsePaste(pasteRequest{Text: text}, pasteNow(), false)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestPasteMultiLineAndDates(t *testing.T) {
	text := "\ufeff甲和乙的聊天记录如下：\r\n2026年12月12日\r\n甲 23:59:58\r\n第一行\r\n第二行：保留冒号\r\n\r\n乙 23:59:59\r\n好\r\n2026/12/13\r\n[00:00:01] 甲：跨天\r\n乙 (2026.12.13 00:00:02)\r\n[图片]"
	p := parsePasteTest(t, text)
	if len(p.Rows) != 4 || len(p.People) != 2 || p.Issue != "" || p.NeedsDate {
		t.Fatalf("wrong parse: %+v", p)
	}
	if p.Rows[0].Content != "第一行\n第二行：保留冒号" || p.Rows[3].Type != "图片" {
		t.Fatalf("lost body or media: %+v", p.Rows)
	}
	if p.Rows[2].When != "2026-12-13 00:00:01" || p.MinuteOnly != 0 {
		t.Fatalf("wrong clock: %+v", p)
	}
}

func TestPasteMinuteDateConfirmationAndRelativeClock(t *testing.T) {
	req := pasteRequest{Text: "我 12:30\n好\n朋友 12:31\n好的"}
	p, err := parsePaste(req, pasteNow(), false)
	if err != nil || !p.NeedsDate || p.Issue == "" || p.Rows[0].ts != 0 {
		t.Fatalf("date was guessed: %+v %v", p, err)
	}
	req.Date = "2026-12-12"
	p, err = parsePaste(req, pasteNow(), false)
	if err != nil || p.Issue != "" || p.Rows[0].When != "2026-12-12 12:30" || p.MinuteOnly != 2 {
		t.Fatalf("date confirmation: %+v %v", p, err)
	}
	for _, entry := range []struct{ stamp, want string }{
		{"昨天 下午3:04", "2026-12-12 15:04"}, {"今天 上午12:04:01", "2026-12-13 00:04:01"}, {"前天 中午12:30", "2026-12-11 12:30"},
	} {
		r := parsePasteTest(t, "我 "+entry.stamp+"\n文字")
		if r.Rows[0].When != entry.want {
			t.Fatalf("%s: %+v", entry.stamp, r)
		}
	}
	p = parsePasteTest(t, "我 2026-12-12 23:59\n好\n朋友 2026-12-12 00:01\n好")
	if p.Issue == "" {
		t.Fatal("reversed dates were accepted")
	}
}

func TestPasteRejectsInvalidOrTruncatedInput(t *testing.T) {
	for _, text := range []string{
		"", "  ", "hello\x00", "我 2026-02-30 12:30\n文字", "我 2026-12-13 25:00\n文字",
		"我 2026-12-13 12:70\n文字", "我 2026-12-13 下午15:30\n文字",
		"被截掉头部的消息\n我 2026-12-13 12:30\n文字", "我 2026-12-13 12:30",
		strings.Repeat("x", maxPasteBytes+1),
	} {
		if _, err := parsePaste(pasteRequest{Text: text}, pasteNow(), false); err == nil {
			t.Errorf("accepted invalid input %q", text[:min(len(text), 100)])
		}
	}
}

func TestPasteNoTimestampStaysAnalysisOnly(t *testing.T) {
	for _, text := range []string{"我：你好\n朋友：多行\n第二行", "正文而已\n下一行内容"} {
		req := pasteRequest{Text: text, Self: "我", Name: "朋友"}
		p, err := parsePaste(req, pasteNow(), true)
		if err != nil || p.Issue == "" || p.Characters == 0 {
			t.Fatalf("%+v %v", p, err)
		}
		d := testDB(t)
		if _, err := d.importPaste(context.Background(), req, p); err == nil || d.Count() != 0 {
			t.Fatal("missing time was saved")
		}
	}
}

func TestPasteExplicitSenderAndContact(t *testing.T) {
	text := "小甲 2026-12-13 12:30:00\n你好\n小乙 2026-12-13 12:30:10\n你好"
	p := parsePasteTest(t, text)
	d := testDB(t)
	for _, req := range []pasteRequest{
		{Name: "朋友"}, {Name: "朋友", Self: "未知"}, {Name: "朋友", Self: "小甲", NoSelf: true}, {Self: "小甲"}, {Chat: "user:missing", Self: "小甲"},
	} {
		if _, err := d.importPaste(context.Background(), req, p); err == nil || d.Count() != 0 {
			t.Fatalf("accepted invalid mapping %+v", req)
		}
	}
	res, err := d.importPaste(context.Background(), pasteRequest{Name: "朋友", Self: "小甲"}, p)
	if err != nil || res.State.Imported != 2 || d.Chats2(1, 0)[0].Self != 1 {
		t.Fatalf("mapping failed %+v %v", res, err)
	}
	if _, err := d.importPaste(context.Background(), pasteRequest{Name: "朋友", Self: "小甲"}, p); err == nil {
		t.Fatal("new same-name chat merged silently")
	}
	res, err = d.importPaste(context.Background(), pasteRequest{Chat: "name:朋友", Self: "小甲"}, p)
	if err != nil || res.State.Duplicates != 2 || d.Count() != 2 {
		t.Fatalf("repeat failed %+v %v", res, err)
	}
}

func TestPasteRepeatMultiplicityBackupAndMerge(t *testing.T) {
	d := testDB(t)
	p := parsePasteTest(t, "我 2026-12-13 12:30\n好\n我 2026-12-13 12:30\n好\n朋友 2026-12-13 12:30\n好的")
	req := pasteRequest{Self: "我", Name: "Clipboard"}
	res, err := d.importPaste(context.Background(), req, p)
	if err != nil || res.State.Imported != 3 {
		t.Fatalf("same-minute multiplicity: %+v %v", res, err)
	}
	req.Chat = res.Chat
	for i := 0; i < 2; i++ {
		res, err = d.importPaste(context.Background(), req, p)
		if err != nil || res.State.Duplicates != 3 || d.Count() != 3 {
			t.Fatalf("repeated paste: %+v %v", res, err)
		}
	}
	backup := backupFixture(t, d)
	manifest, _, err := readBackupManifest(backup)
	if err != nil || manifest.Version != 2 {
		t.Fatalf("precision needs v2: %+v %v", manifest, err)
	}
	target := testDB(t)
	if _, _, err := target.RestoreBackup(context.Background(), backup, 0, ""); err != nil || target.Count() != 3 {
		t.Fatalf("backup lost duplicate: %v", err)
	}
	q := identitySource(t, identityRow("next", "Unrelated", 1700000000, "history"))
	target.indexMu.Lock()
	target.importFilesLocked([]string{q}, nil, true, true)
	if target.Count() != 4 {
		t.Fatal("file merge lost repeated paste messages")
	}
	stats := target.Stats("name:Clipboard")
	timing := stats["reply_timing"].(map[string]interface{})
	if timing["samples"] != int64(0) || timing["minute_only_messages"] != int64(3) {
		t.Fatalf("minute precision misrepresented: %+v", timing)
	}
}

func TestPasteDuplicateAcrossOriginalSecondsAndMinute(t *testing.T) {
	d := testDB(t)
	ts := time.Date(2026, 12, 13, 12, 30, 12, 0, time.Local).Unix()
	row := identityRow("friend", "Friend", ts, "好")
	d.EnsureIndex(identitySource(t, row), nil)
	p := parsePasteTest(t, "我 2026-12-13 12:30\n好\n我 2026-12-13 12:30\n好")
	req := pasteRequest{Chat: "user:friend", Self: "我"}
	res, err := d.importPaste(context.Background(), req, p)
	if err != nil || d.Count() != 2 || res.State.Imported != 1 || res.State.Duplicates != 1 {
		t.Fatalf("cross-format repeat: %+v %v", res, err)
	}
}

func TestPasteTransactionRollbackAndIndexCursor(t *testing.T) {
	d := testDB(t)
	d.EnsureIndex(identitySource(t, identityRow("history", "Before", 1700000000, "original text")), nil)
	fillFTS(t, d)
	cursor := d.metaGet("fts_cursor")
	beforeSource := d.Source()
	_, err := d.conn.Exec("CREATE TRIGGER reject_paste BEFORE INSERT ON msgs WHEN NEW.content='fail' BEGIN SELECT RAISE(ABORT,'fixture'); END")
	if err != nil {
		t.Fatal(err)
	}
	p := parsePasteTest(t, "我 2026-12-13 12:30:00\nfirst\n朋友 2026-12-13 12:30:10\nfail")
	req := pasteRequest{Name: "New", Self: "我"}
	if _, err := d.importPaste(context.Background(), req, p); err == nil || d.Count() != 1 {
		t.Fatal("partial import published")
	}
	if got := d.SearchMessages("first", 1, 30, 0, 0, true)["total"]; got != int64(0) {
		t.Fatal("partial message survived rollback")
	}
	if d.metaGet("fts_cursor") != cursor || d.Source() != beforeSource {
		t.Fatal("failed paste changed index metadata")
	}
	_, _ = d.conn.Exec("DROP TRIGGER reject_paste")
	if _, err := d.importPaste(context.Background(), req, p); err != nil {
		t.Fatal(err)
	}
	if d.metaGet("fts_cursor") != cursor || d.Source() != beforeSource {
		t.Fatal("paste reset old index")
	}
	if got := d.SearchMessages("first", 1, 30, 0, 0, true)["total"]; got != int64(1) {
		t.Fatal("new messages missing before FTS")
	}
	fillFTS(t, d)
	if got := d.SearchMessages("first", 1, 30, 0, 0, true)["total"]; got != int64(1) {
		t.Fatal("new messages missing after FTS")
	}
}

func TestPasteFollowedByOriginalExportUpgradesPrecision(t *testing.T) {
	for _, seconds := range []int64{0, 12} {
		d := testDB(t)
		p := parsePasteTest(t, "我 2026-12-13 12:30\n好\n我 2026-12-13 12:30\n好")
		_, err := d.importPaste(context.Background(), pasteRequest{Name: "Friend", Self: "我"}, p)
		if err != nil {
			t.Fatal(err)
		}
		ts := time.Date(2026, 12, 13, 12, 30, 0, 0, time.Local).Unix()
		row := identityRow("friend", "Friend", ts+seconds, "好")
		path := identitySource(t, row, row)
		for i := 0; i < 2; i++ {
			d.indexMu.Lock()
			d.importFilesLocked([]string{path}, nil, true, true)
			var exact, minute int
			if err := d.conn.QueryRow("SELECT SUM(minute_only=0),SUM(minute_only=1) FROM msgs").Scan(&exact, &minute); err != nil {
				t.Fatal(err)
			}
			if d.Count() != 2 || exact != 1 || minute != 1 {
				t.Fatalf("lost repeated copy or failed precision upgrade: %d %d %d", d.Count(), exact, minute)
			}
		}
	}
}

func TestPasteAPIPreviewGuardAndLocalOnly(t *testing.T) {
	old, dir := GDB, dataDir
	GDB, dataDir = testDB(t), t.TempDir()
	t.Cleanup(func() { GDB, dataDir = old, dir })
	body := map[string]interface{}{"text": "我 昨天 12:30:00\n文字", "self": "我", "name": "New"}
	call := func(route, method, origin string) *httptest.ResponseRecorder {
		t.Helper()
		raw, _ := json.Marshal(body)
		req := httptest.NewRequest(method, "http://127.0.0.1:17899/api/"+route, bytes.NewReader(raw))
		req.RemoteAddr = "127.0.0.1:5151"
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		w := httptest.NewRecorder()
		apiHandler(w, req)
		return w
	}
	if call("paste_import", "GET", "").Code != http.StatusMethodNotAllowed {
		t.Fatal("GET accepted")
	}
	if call("paste_preview", "POST", "http://evil.example").Code != http.StatusForbidden {
		t.Fatal("foreign origin accepted")
	}
	preview := call("paste_preview", "POST", "")
	var data map[string]interface{}
	_ = json.Unmarshal(preview.Body.Bytes(), &data)
	if preview.Code != 200 || data["preview"] == "" {
		t.Fatal(preview.Body.String())
	}
	body["preview"] = "stale"
	if call("paste_import", "POST", "").Code != http.StatusConflict || GDB.Count() != 0 {
		t.Fatal("stale preview was saved")
	}
	body["preview"] = data["preview"]
	save := call("paste_import", "POST", "")
	if save.Code != 200 || GDB.Count() != 1 {
		t.Fatal(save.Body.String())
	}
	path := filepath.Join(dataDir, "chats.db")
	if strings.Contains(GDB.Source(), path) {
		t.Fatal("source unexpectedly changed")
	}
}
