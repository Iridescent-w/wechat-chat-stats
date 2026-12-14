package main

import (
	"crypto/md5"
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"unicode/utf16"
)

func TestConfiguredWeChatRoot(t *testing.T) {
	appData := t.TempDir()
	dir := filepath.Join(appData, "Tencent", "xwechat", "config")
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	ini := filepath.Join(dir, fmt.Sprintf("%x.ini", md5.Sum([]byte("KEY_LAST_XWEACHAT_FILE_DIR"))))
	docs := filepath.Join(t.TempDir(), "Documents")
	base := filepath.Join(t.TempDir(), "聊天")
	encoded := []byte{0xff, 0xfe}
	for _, unit := range utf16.Encode([]rune(base)) {
		encoded = binary.LittleEndian.AppendUint16(encoded, unit)
	}
	for _, tc := range []struct {
		contents []byte
		want     string
	}{
		{[]byte("\xef\xbb\xbf" + base + "\r\n"), filepath.Join(base, "xwechat_files")},
		{encoded, filepath.Join(base, "xwechat_files")},
		{[]byte("MyDocument:5"), filepath.Join(docs, "xwechat_files")},
		{[]byte("relative\\dir"), ""},
		{[]byte(`\\server\share`), ""},
		{[]byte("\xff\xfe\x00"), ""},
	} {
		if err := os.WriteFile(ini, tc.contents, 0600); err != nil {
			t.Fatal(err)
		}
		if got := configuredWeChatRoot(appData, docs); got != tc.want {
			t.Errorf("got %q, want %q", got, tc.want)
		}
	}
}

func TestNestedWeChatRoot(t *testing.T) {
	base := filepath.Join(t.TempDir(), "WeChat")
	root := filepath.Join(base, "xwechat_files")
	account := filepath.Join(root, "wxid_example_abcd", "db_storage", "message")
	if err := os.MkdirAll(account, 0755); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, candidate := range wechatRootCandidates(base) {
		if d := analyzeWeChatRoot(candidate); d != nil && d.Path == root {
			found = d.Format == "new" && d.Accounts == 1
		}
	}
	if !found {
		t.Fatal("nested xwechat_files account not discovered")
	}
}

func TestWeChatRootCandidatesIncludeExistingRoot(t *testing.T) {
	root := filepath.Join(t.TempDir(), "xwechat_files")
	if candidates := wechatRootCandidates(root); candidates[0] != root {
		t.Fatal("explicit data root must remain a candidate")
	}
}

func TestCountMessageDBsExcludesSidecars(t *testing.T) {
	root := t.TempDir()
	messageDir := filepath.Join(root, "wxid_example_abcd", "db_storage", "message")
	if err := os.MkdirAll(messageDir, 0755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"message_0.db", "message_1.db", "message_0.db-wal", "media_0.db", "message_fts.db", "notes.txt"} {
		if err := os.WriteFile(filepath.Join(messageDir, name), []byte("x"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if got := countMessageDBs(root, []string{"wxid_example_abcd"}, "new"); got != 2 {
		t.Fatalf("got %d message databases, want 2", got)
	}
}
