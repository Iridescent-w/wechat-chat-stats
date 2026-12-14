package main

import (
	"archive/zip"
	"bufio"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const backupFormat = "wechat-stats-backup"
const maxBackupBytes int64 = 16 << 30

var errDataBusy = errors.New("正在导入、备份或恢复，请等待完成")

type backupManifest struct {
	Format     string `json:"format"`
	Version    int    `json:"version"`
	AppVersion string `json:"app_version"`
	CreatedAt  string `json:"created_at"`
	Count      int64  `json:"count"`
	SHA256     string `json:"sha256"`
}

type backupRow struct {
	MinuteOnly bool    `json:"minute_only,omitempty"`
	Occurrence int     `json:"occurrence,omitempty"`
	Name       string  `json:"name"`
	ChatKey    string  `json:"chat_key"`
	IsSelf     *int    `json:"is_self"`
	TS         *int64  `json:"ts"`
	Type       *string `json:"type"`
	Content    *string `json:"content"`
}

type backupReader interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

// Restoring uses the transaction's connection to save the original rows before publication.
func writeBackupLocked(ctx context.Context, db backupReader, destination io.Writer) (backupManifest, error) {
	manifest := backupManifest{Format: backupFormat, Version: 1, AppVersion: version, CreatedAt: time.Now().UTC().Format(time.RFC3339)}
	archive := zip.NewWriter(destination)
	body, err := archive.Create("messages.jsonl")
	if err != nil {
		return manifest, err
	}
	hash := sha256.New()
	encoder := json.NewEncoder(io.MultiWriter(body, hash))
	rows, err := db.QueryContext(ctx, "SELECT COALESCE(name,''),"+chatKeyExpr+",is_self,ts,COALESCE(type,''),COALESCE(content,''),minute_only,COALESCE(sig,'') FROM msgs ORDER BY id")
	if err != nil {
		return manifest, err
	}
	for rows.Next() {
		var row backupRow
		var self int
		var ts int64
		var sig string
		if err := rows.Scan(&row.Name, &row.ChatKey, &self, &ts, &row.Type, &row.Content, &row.MinuteOnly, &sig); err != nil {
			rows.Close()
			return manifest, err
		}
		row.IsSelf, row.TS = &self, &ts
		row.Occurrence = signatureOccurrence(sig)
		if row.MinuteOnly || row.Occurrence > 1 {
			manifest.Version = 2
		}
		if err := encoder.Encode(row); err != nil {
			rows.Close()
			return manifest, err
		}
		manifest.Count++
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return manifest, err
	}
	manifest.SHA256 = hex.EncodeToString(hash.Sum(nil))
	header, err := archive.Create("manifest.json")
	if err != nil {
		return manifest, err
	}
	if err := json.NewEncoder(header).Encode(manifest); err != nil {
		return manifest, err
	}
	return manifest, archive.Close()
}

func (d *DB) WriteBackup(ctx context.Context, destination io.Writer) (backupManifest, error) {
	if !d.indexMu.TryLock() {
		return backupManifest{}, errDataBusy
	}
	defer d.indexMu.Unlock()
	d.mu.RLock()
	defer d.mu.RUnlock()
	return writeBackupLocked(ctx, d.conn, destination)
}

func saveBeforeRestore(ctx context.Context, tx *sql.Tx, dir string) (string, error) {
	if dir == "" {
		return "", errors.New("缺少恢复前备份目录")
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return "", err
	}
	safety, err := os.CreateTemp(dir, "before-restore-"+time.Now().Format("20060102-150405")+"-*.tmp")
	if err != nil {
		return "", err
	}
	defer os.Remove(safety.Name())
	_, err = writeBackupLocked(ctx, tx, safety)
	if err == nil {
		err = safety.Sync()
	}
	closeErr := safety.Close()
	if err != nil || closeErr != nil {
		return "", errors.New("恢复前备份写入失败，当前记录未改变")
	}
	path := strings.TrimSuffix(safety.Name(), ".tmp") + ".wechatstats"
	if err := os.Rename(safety.Name(), path); err != nil {
		return "", err
	}
	return path, nil
}

func readBackupManifest(archive *zip.Reader) (backupManifest, *zip.File, error) {
	var manifest backupManifest
	var messages, header *zip.File
	if len(archive.File) != 2 {
		return manifest, nil, errors.New("备份必须只包含清单和消息文件")
	}
	for _, file := range archive.File {
		switch file.Name {
		case "manifest.json":
			if header != nil || file.UncompressedSize64 > 65536 {
				return manifest, nil, errors.New("备份清单无效")
			}
			header = file
		case "messages.jsonl":
			if messages != nil || file.UncompressedSize64 > uint64(maxBackupBytes) {
				return manifest, nil, errors.New("备份消息文件过大或重复")
			}
			messages = file
		default:
			return manifest, nil, errors.New("备份包含不支持的文件")
		}
	}
	if header == nil || messages == nil {
		return manifest, nil, errors.New("备份缺少清单或消息文件")
	}
	reader, err := header.Open()
	if err != nil {
		return manifest, nil, err
	}
	defer reader.Close()
	decoder := json.NewDecoder(io.LimitReader(reader, 65537))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&manifest); err != nil {
		return manifest, nil, fmt.Errorf("备份清单无法读取: %w", err)
	}
	var extra interface{}
	if err := decoder.Decode(&extra); err != io.EOF {
		return manifest, nil, errors.New("备份清单尾部无效或已损坏")
	}
	digest, err := hex.DecodeString(manifest.SHA256)
	if manifest.Format != backupFormat || (manifest.Version != 1 && manifest.Version != 2) || manifest.Count < 0 || err != nil || len(digest) != 32 {
		return manifest, nil, errors.New("备份格式、版本、数量或校验信息无效")
	}
	return manifest, messages, nil
}

// The backup is never extracted. Validation and publication share one transaction.
func (d *DB) RestoreBackup(ctx context.Context, archive *zip.Reader, expectedCount int64, safetyDir string) (backupManifest, string, error) {
	manifest, messages, err := readBackupManifest(archive)
	if err != nil {
		return manifest, "", err
	}
	if !d.indexMu.TryLock() {
		return manifest, "", errDataBusy
	}
	defer d.indexMu.Unlock()
	d.mu.Lock()
	defer d.mu.Unlock()
	if expectedCount != d.count {
		return manifest, "", errors.New("当前记录数量已改变，请刷新后重新确认恢复")
	}
	var safetyPath string
	tx, err := d.conn.BeginTx(ctx, nil)
	if err != nil {
		return manifest, safetyPath, err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, "CREATE TEMP TABLE restore_msgs(name TEXT,chat_key TEXT,is_self INTEGER,ts INTEGER,type TEXT,content TEXT,sig TEXT UNIQUE,minute_only INTEGER)"); err != nil {
		return manifest, safetyPath, err
	}
	stmt, err := tx.PrepareContext(ctx, "INSERT INTO restore_msgs(name,chat_key,is_self,ts,type,content,sig,minute_only) VALUES(?,?,?,?,?,?,?,?)")
	if err != nil {
		return manifest, safetyPath, err
	}
	defer stmt.Close()
	input, err := messages.Open()
	if err != nil {
		return manifest, safetyPath, err
	}
	defer input.Close()
	hash := sha256.New()
	limited := &io.LimitedReader{R: input, N: maxBackupBytes + 1}
	scanner := bufio.NewScanner(io.TeeReader(limited, hash))
	scanner.Buffer(make([]byte, 64*1024), 8<<20)
	var count int64
	for scanner.Scan() {
		if err := ctx.Err(); err != nil {
			return manifest, safetyPath, err
		}
		var row backupRow
		if err := json.Unmarshal(scanner.Bytes(), &row); err != nil {
			return manifest, safetyPath, fmt.Errorf("备份第 %d 行无效", count+1)
		}
		keyOK := row.ChatKey == stableChatKey("", row.Name) || (strings.HasPrefix(row.ChatKey, "user:") && len(row.ChatKey) > len("user:"))
		if row.Name == "" || !keyOK || row.Type == nil || row.Content == nil ||
			row.IsSelf == nil || (*row.IsSelf != 0 && *row.IsSelf != 1) || row.TS == nil {
			return manifest, safetyPath, fmt.Errorf("备份第 %d 行字段不完整", count+1)
		}
		if (manifest.Version == 1 && (row.MinuteOnly || row.Occurrence != 0)) || row.Occurrence < 0 || row.Occurrence == 1 || row.Occurrence > maxPasteRows || (row.MinuteOnly && (*row.TS <= 0 || *row.TS%60 != 0)) {
			return manifest, safetyPath, fmt.Errorf("备份第 %d 行时间精度或序号不正确", count+1)
		}
		if _, err := stmt.ExecContext(ctx, row.Name, row.ChatKey, *row.IsSelf, *row.TS, *row.Type, *row.Content, occurrenceSig(row.ChatKey, *row.IsSelf, *row.TS, *row.Type, *row.Content, row.Occurrence), row.MinuteOnly); err != nil {
			return manifest, safetyPath, fmt.Errorf("备份第 %d 行重复或无法写入", count+1)
		}
		count++
		if count > manifest.Count {
			return manifest, safetyPath, errors.New("备份消息数量超过清单")
		}
	}
	if err := scanner.Err(); err != nil {
		return manifest, safetyPath, fmt.Errorf("备份消息无法完整读取: %w", err)
	}
	if limited.N == 0 || count != manifest.Count || hex.EncodeToString(hash.Sum(nil)) != strings.ToLower(manifest.SHA256) {
		return manifest, safetyPath, errors.New("备份数量或 SHA256 校验失败")
	}
	if d.count > 0 {
		safetyPath, err = saveBeforeRestore(ctx, tx, safetyDir)
		if err != nil {
			return manifest, "", err
		}
	}
	for _, query := range []string{
		"DELETE FROM msgs",
		"INSERT INTO msgs(name,chat_key,is_self,ts,type,content,sig,minute_only) SELECT name,chat_key,is_self,ts,type,content,sig,minute_only FROM restore_msgs ORDER BY rowid",
		"DROP TABLE restore_msgs",
		"DELETE FROM msgs_fts",
		"DELETE FROM meta WHERE k IN ('source_sig','last_import_source','source_lines','last_import_summary')",
	} {
		if _, err := tx.ExecContext(ctx, query); err != nil {
			return manifest, safetyPath, err
		}
	}
	for key, value := range map[string]string{
		"fts_cursor": "0", "fts_done": "0", "fts_reset": "1", "skip_auto_import": "1",
		"last_import_at": time.Now().Format(time.RFC3339), "last_restore_at": time.Now().Format(time.RFC3339),
	} {
		if _, err := tx.ExecContext(ctx, "INSERT OR REPLACE INTO meta(k,v) VALUES(?,?)", key, value); err != nil {
			return manifest, safetyPath, err
		}
	}
	if err := tx.Commit(); err != nil {
		return manifest, safetyPath, err
	}
	d.count, d.source = count, ""
	d.statusMu.Lock()
	d.importState = ImportState{Count: count}
	d.statusMu.Unlock()
	return manifest, safetyPath, nil
}

func handleBackupAPI(w http.ResponseWriter, r *http.Request, action string) {
	fail := func(err error, code int) {
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		fail(errors.New("备份和恢复需要 POST 请求"), http.StatusMethodNotAllowed)
		return
	}
	if !isLocalRequest(r) {
		fail(errors.New("备份和恢复只能从本机同一地址的统计网页发起"), http.StatusForbidden)
		return
	}
	if action == "backup" {
		file, err := os.CreateTemp(dataDir, ".download-*.tmp")
		if err != nil {
			fail(err, http.StatusInternalServerError)
			return
		}
		defer os.Remove(file.Name())
		defer file.Close()
		if _, err := GDB.WriteBackup(r.Context(), file); err != nil {
			code := http.StatusInternalServerError
			if errors.Is(err, errDataBusy) {
				code = http.StatusConflict
			}
			fail(err, code)
			return
		}
		info, err := file.Stat()
		if err != nil {
			fail(err, http.StatusInternalServerError)
			return
		}
		if _, err := file.Seek(0, io.SeekStart); err != nil {
			fail(err, http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/zip")
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Disposition", `attachment; filename="wechat-stats-`+time.Now().Format("20060102-150405")+`.wechatstats"`)
		w.Header().Set("Content-Length", strconv.FormatInt(info.Size(), 10))
		_, _ = io.Copy(w, file)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 8<<30)
	if err := r.ParseMultipartForm(32 << 20); err != nil {
		fail(errors.New("备份文件上传失败或超过 8 GiB"), http.StatusBadRequest)
		return
	}
	if r.MultipartForm != nil {
		defer r.MultipartForm.RemoveAll()
	}
	expected, err := strconv.ParseInt(r.FormValue("expected_count"), 10, 64)
	if err != nil || expected < 0 {
		fail(errors.New("请先确认要恢复的当前索引"), http.StatusBadRequest)
		return
	}
	file, header, err := r.FormFile("file")
	if err != nil {
		fail(errors.New("请选择 .wechatstats 备份文件"), http.StatusBadRequest)
		return
	}
	defer file.Close()
	archive, err := zip.NewReader(file, header.Size)
	if err != nil {
		fail(errors.New("备份压缩包无法读取"), http.StatusBadRequest)
		return
	}
	manifest, safetyPath, err := GDB.RestoreBackup(r.Context(), archive, expected, filepath.Join(dataDir, "backups"))
	if err != nil {
		code := http.StatusBadRequest
		if errors.Is(err, errDataBusy) {
			code = http.StatusConflict
		}
		fail(err, code)
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]interface{}{"ok": true, "count": manifest.Count, "safety_backup": safetyPath})
}
