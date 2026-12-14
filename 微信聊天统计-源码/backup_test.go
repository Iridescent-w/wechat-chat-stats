package main

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func backupFixture(t *testing.T, d *DB) *zip.Reader {
	t.Helper()
	var buf bytes.Buffer
	manifest, err := d.WriteBackup(context.Background(), &buf)
	if err != nil || manifest.Count != d.Count() {
		t.Fatalf("backup: %v %+v", err, manifest)
	}
	reader, err := zip.NewReader(bytes.NewReader(buf.Bytes()), int64(buf.Len()))
	if err != nil {
		t.Fatal(err)
	}
	return reader
}

func TestBackupRoundTripKeepsIdentityAndHistory(t *testing.T) {
	ctx := context.Background()
	d := testDB(t)
	d.EnsureIndex(identitySource(t, identityRow("a", "Old", 1700000000, "shared text"),
		identityRow("a", "Same", 1700000001, "new name\nwith content"),
		identityRow("b", "Same", 1700000002, "shared text")), nil)
	if _, err := d.conn.Exec("UPDATE msgs SET ts=0 WHERE ts=1700000000"); err != nil {
		t.Fatal(err)
	}
	archive := backupFixture(t, d)
	dir := t.TempDir()
	dbFile := filepath.Join(dir, "target.db")
	target, err := OpenDB(dbFile)
	if err != nil {
		t.Fatal(err)
	}
	defer target.Close()
	target.EnsureIndex(identitySource(t, identityRow("c", "Before", 1700000000, "only before restore")), nil)
	fillFTS(t, target)
	manifest, previous, err := target.RestoreBackup(ctx, archive, 1, dir)
	if err != nil || manifest.Count != 3 || target.DataSummary().UnknownTS != 1 || target.Source() != "" {
		t.Fatalf("restore: %v, %+v", err, manifest)
	}
	old, err := zip.OpenReader(previous)
	if err != nil {
		t.Fatal(err)
	}
	defer old.Close()
	undo := testDB(t)
	if _, _, err := undo.RestoreBackup(ctx, &old.Reader, 0, ""); err != nil || undo.Stats("Before")["total"] != int64(1) {
		t.Fatalf("pre-restore backup not usable: %v", err)
	}
	for i := 0; i < 2; i++ {
		if target.SearchMessages("shared text", 1, 30, 0, 0, true)["total"] != int64(2) ||
			target.SearchMessages("only before restore", 1, 30, 0, 0, true)["total"] != int64(0) {
			t.Fatal("stale or missing search results")
		}
		fillFTS(t, target)
	}
	if _, _, err := target.RestoreBackup(ctx, archive, 3, dir); err != nil || target.Count() != 3 {
		t.Fatalf("second restore: %v", err)
	}
	target.Close()
	reopened, err := OpenDB(dbFile)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if reopened.metaGet("skip_auto_import") != "1" || reopened.Source() != "" || len(reopened.Chats2(1, 0)) != 2 ||
		reopened.Stats("user:a")["total"] != int64(2) || reopened.Stats("user:b")["total"] != int64(1) {
		t.Fatal("restart failed to retain the restored index")
	}
	extra := identitySource(t, identityRow("a", "Same", 1700000001, "new name\nwith content"), identityRow("b", "Same", 1700000003, "next message"))
	reopened.indexMu.Lock()
	reopened.importFilesLocked([]string{extra}, nil, true, true)
	if reopened.Count() != 4 || reopened.DataSummary().UnknownTS != 1 || reopened.metaGet("skip_auto_import") != "1" {
		t.Fatal("merge after restore lost history or re-enabled stale sources")
	}
}

func craftedBackup(t *testing.T, body string, mutate func(*backupManifest), extra bool) *zip.Reader {
	t.Helper()
	var buf bytes.Buffer
	z := zip.NewWriter(&buf)
	sum := sha256.Sum256([]byte(body))
	m := backupManifest{Format: backupFormat, Version: 1, Count: 1, SHA256: hex.EncodeToString(sum[:])}
	if mutate != nil {
		mutate(&m)
	}
	msgs, err := z.Create("messages.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := msgs.Write([]byte(body)); err != nil {
		t.Fatal(err)
	}
	header, err := z.Create("manifest.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := json.NewEncoder(header).Encode(m); err != nil {
		t.Fatal(err)
	}
	if extra {
		if _, err := z.Create("unexpected.txt"); err != nil {
			t.Fatal(err)
		}
	}
	if err := z.Close(); err != nil {
		t.Fatal(err)
	}
	reader, err := zip.NewReader(bytes.NewReader(buf.Bytes()), int64(buf.Len()))
	if err != nil {
		t.Fatal(err)
	}
	return reader
}

func TestFailedBackupRestoreNeverPublishesPartialData(t *testing.T) {
	d := testDB(t)
	d.EnsureIndex(identitySource(t, identityRow("orig", "Before", 1700000000, "saved original")), nil)
	fillFTS(t, d)
	source := d.Source()
	storage := t.TempDir()
	row := `{"name":"New","chat_key":"user:next","ts":1700000000,"is_self":1,"type":"文本","content":"replacement"}` + "\n"
	for _, archive := range []*zip.Reader{
		craftedBackup(t, row, func(m *backupManifest) { m.Version = 99 }, false),
		craftedBackup(t, row, func(m *backupManifest) { m.SHA256 = strings.Repeat("a", 64) }, false),
		craftedBackup(t, row, func(m *backupManifest) { m.Count++ }, false),
		craftedBackup(t, row, nil, true),
		craftedBackup(t, row+"{", nil, false),
		craftedBackup(t, row+row, func(m *backupManifest) { m.Count = 2 }, false),
		craftedBackup(t, strings.Replace(row, `"is_self":1`, `"is_self":null`, 1), nil, false),
		craftedBackup(t, strings.Replace(row, `"content":"replacement"`, `"content":null`, 1), nil, false),
	} {
		if _, _, err := d.RestoreBackup(context.Background(), archive, 1, storage); err == nil {
			t.Fatal("accepted a corrupt backup")
		}
		if d.Count() != 1 || d.Source() != source || d.metaGet("fts_done") != "1" ||
			d.SearchMessages("saved original", 1, 1, 0, 0, true)["total"] != int64(1) {
			t.Fatal("failed restore changed the original index")
		}
	}
	entries, err := os.ReadDir(storage)
	if err != nil || len(entries) != 0 {
		t.Fatal("corrupt file caused unwanted disk copies")
	}
	valid := craftedBackup(t, row, nil, false)
	if _, _, err := d.RestoreBackup(context.Background(), valid, 0, storage); err == nil {
		t.Fatal("ignored a stale confirmation")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, err := d.RestoreBackup(ctx, valid, 1, storage); err == nil || d.Count() != 1 {
		t.Fatal("cancellation changed index")
	}
	d.indexMu.Lock()
	defer d.indexMu.Unlock()
	if _, _, err := d.RestoreBackup(context.Background(), valid, 1, storage); !errors.Is(err, errDataBusy) {
		t.Fatal("concurrent restore not rejected")
	}
	if _, err := d.WriteBackup(context.Background(), &bytes.Buffer{}); !errors.Is(err, errDataBusy) {
		t.Fatal("concurrent backup not rejected")
	}
}

func TestBackupRequiresLocalSameOriginPost(t *testing.T) {
	for _, action := range []string{"backup", "restore", "reindex", "import", "import_upload", "export"} {
		for _, method := range []string{http.MethodGet, http.MethodPost} {
			req := httptest.NewRequest(method, "http://127.0.0.1:7861/api/"+action, nil)
			req.RemoteAddr = "127.0.0.1:12345"
			req.Header.Set("Origin", "http://127.0.0.1:7862")
			response := httptest.NewRecorder()
			apiHandler(response, req)
			if method == http.MethodGet && response.Code != http.StatusMethodNotAllowed ||
				method == http.MethodPost && response.Code != http.StatusForbidden {
				t.Fatalf("unexpected response: %s %s %d", method, action, response.Code)
			}
		}
	}
}

func TestNumericTypeImport(t *testing.T) {
	for _, code := range []string{"42", "66", "1"} {
		row, ok := parseRow([]byte(`{"user":"a","name":"same","ts":1700000000,"is_self":false,"type":`+code+`,"content":"test"}`), nil)
		if !ok || row.Name != "same" || row.Type == "" || row.IsSelf == nil || bool(*row.IsSelf) {
			t.Fatalf("numeric message failed: %s", code)
		}
	}
}
