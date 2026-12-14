package main

import (
	"bytes"
	"context"
	"image"
	"image/png"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

func TestScreenPNGInput(t *testing.T) {
	for _, size := range []image.Point{{120, 50}, {1, 1}, {4001, 40}, {3000, 3000}} {
		var data bytes.Buffer
		if err := png.Encode(&data, image.NewGray(image.Rectangle{Max: size})); err != nil {
			t.Fatal(err)
		}
		raw := data.Bytes()
		_, err := readScreenPNG(bytes.NewReader(raw))
		if (err == nil) != (size.X == 120) {
			t.Fatalf("unexpected validation for %v: %v", size, err)
		}
		if _, err := readScreenPNG(bytes.NewReader(raw[:len(raw)/2])); err == nil {
			t.Fatal("truncated PNG accepted")
		}
	}
}

func TestScreenRequestGuard(t *testing.T) {
	call := func(method, origin, selected string) int {
		r := httptest.NewRequest(method, "http://127.0.0.1:17899/api/screen_text", strings.NewReader("not an image"))
		r.RemoteAddr = "127.0.0.1:5151"
		r.Header.Set("Origin", origin)
		r.Header.Set("Content-Type", "image/png")
		r.Header.Set("X-Chat-Selection", selected)
		w := httptest.NewRecorder()
		apiHandler(w, r)
		return w.Code
	}
	const local = "http://127.0.0.1:17899"
	if call("GET", local, "1") != http.StatusMethodNotAllowed || call("POST", "http://other.example", "1") != http.StatusForbidden ||
		call("POST", local, "") != http.StatusBadRequest || call("POST", local, "1") != http.StatusBadRequest {
		t.Fatal("unconfirmed, foreign or invalid screen image accepted")
	}
}

func TestScreenWindowsFixture(t *testing.T) {
	path := os.Getenv("WECHAT_QA_OCR_PNG")
	if path == "" {
		t.Skip("optional local OCR fixture")
	}
	file, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	img, err := readScreenPNG(file)
	if err != nil {
		t.Fatal(err)
	}
	result, err := recognizeScreen(context.Background(), img)
	if err != nil || len(result.Lines) == 0 {
		t.Fatalf("no recognized text: %v", err)
	}
	t.Logf("recognized %d lines", len(result.Lines))
}

func TestScreenAnalysisDoesNotInventTimestamps(t *testing.T) {
	d := testDB(t)
	body := "原文\n朋友 昨天 12:30\n2026-12-12\n保留这一行"
	req := pasteRequest{
		Screen: []screenMessage{{"我", "", body}, {"对方", "13:19", "好"}},
		Date:   "2026-12-13", Name: "朋友", Self: "我",
	}
	p, err := parsePaste(req, pasteNow(), true)
	if err != nil || len(p.Rows) != 2 || p.Rows[0].Content != body || p.Rows[0].ts != 0 ||
		p.MinuteOnly != 1 || p.NeedsDate || p.Issue == "" || len(p.Han) == 0 || len(p.People) != 2 {
		t.Fatalf("unexpected partial preview %+v %v", p, err)
	}
	if _, err := d.importPaste(context.Background(), req, p); err == nil || d.Count() != 0 {
		t.Fatal("partially timed screen persisted")
	}
	req.Screen[0].Clock = "13:18"
	req.Date = ""
	p, err = parsePaste(req, pasteNow(), false)
	if err != nil || !p.NeedsDate || p.Issue == "" || p.Rows[0].ts != 0 || p.validate(req) == nil {
		t.Fatal("date was guessed")
	}
	req.Date = "2026-12-13"
	req.Screen[0].Clock = "13:20"
	p, err = parsePaste(req, pasteNow(), false)
	if err != nil || p.validate(req) == nil {
		t.Fatal("reversed times not blocked")
	}
}

func TestScreenStrictInputs(t *testing.T) {
	for i, req := range []pasteRequest{
		{Screen: []screenMessage{}},
		{Screen: make([]screenMessage, 501)},
		{Screen: []screenMessage{{"我", "08:02", "好"}}, Text: "mixed"},
		{Screen: []screenMessage{{"", "", "好"}}},
		{Screen: []screenMessage{{"我", "24:00", "好"}}},
		{Screen: []screenMessage{{"我", "08:33:00", "好"}}},
		{Screen: []screenMessage{{"我", "", "\x00"}}},
		{Screen: []screenMessage{{"我", "", "  "}}},
		{Screen: []screenMessage{{"我", "", strings.Repeat("a", maxPasteBytes+1)}}},
		{Screen: []screenMessage{{"对方", "08:02", "好"}}, Date: "2026-02-29"},
	} {
		if _, err := parsePaste(req, pasteNow(), false); err == nil {
			t.Errorf("invalid screen request %d accepted", i)
		}
	}
}

func TestScreenSideRepeatAndBackup(t *testing.T) {
	d := testDB(t)
	req := pasteRequest{
		Screen: []screenMessage{{"对方", "10:08", "可以"}, {"我", "10:09", "可以"}, {"我", "10:09", "可以"}},
		Date:   "2026-12-13", Name: "朋友", Self: "对方",
	}
	p, err := parsePaste(req, pasteNow(), false)
	if err != nil || p.validate(req) == nil {
		t.Fatalf("reversed mapping accepted: %+v %v", p, err)
	}
	req.Self, req.NoSelf = "", true
	if p.validate(req) == nil {
		t.Fatal("self was silently dropped")
	}
	req.Self, req.NoSelf = "我", false
	res, err := d.importPaste(context.Background(), req, p)
	if err != nil || res.State.Imported != 3 || res.State.Kind != "screen" {
		t.Fatalf("unexpected screen result: %+v %v", res, err)
	}
	req.Chat = res.Chat
	res, err = d.importPaste(context.Background(), req, p)
	if err != nil || res.State.Duplicates != 3 || d.Count() != 3 {
		t.Fatal("repeat screen added messages")
	}
	target := testDB(t)
	if _, _, err := target.RestoreBackup(context.Background(), backupFixture(t, d), 0, ""); err != nil {
		t.Fatal(err)
	}
	if target.Count() != 3 || target.Chats2(1, 0)[0].Self != 2 ||
		target.Stats(req.Chat)["reply_timing"].(map[string]interface{})["minute_only_messages"] != int64(3) {
		t.Fatal("backup did not preserve directions, repeats or timestamp precision")
	}
	req.Screen = req.Screen[:1]
	req.Self, req.NoSelf = "", true
	p, err = parsePaste(req, pasteNow(), false)
	if err != nil || p.validate(req) != nil {
		t.Fatal("all incoming messages should be accepted")
	}
}
