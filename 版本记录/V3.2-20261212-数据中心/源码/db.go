package main

import (
	"bufio"
	"bytes"
	"crypto/sha1"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	_ "modernc.org/sqlite"
)

// DB SQLite 索引封装
type DB struct {
	conn        *sql.DB
	mu          sync.RWMutex
	indexMu     sync.Mutex
	indexing    atomic.Bool
	statusMu    sync.RWMutex
	importState ImportState
	source      string
	count       int64
}

type ImportState struct {
	Indexing      bool   `json:"indexing"`
	Processed     int64  `json:"processed"`
	Estimated     int64  `json:"estimated"`
	Valid         int64  `json:"valid"`
	Imported      int64  `json:"imported"`
	Duplicates    int64  `json:"duplicates"`
	Invalid       int64  `json:"invalid"`
	MissingTS     int64  `json:"missing_timestamp"`
	MissingSender int64  `json:"missing_sender"`
	Count         int64  `json:"count"`
	Oldest        int64  `json:"oldest"`
	Newest        int64  `json:"newest"`
	StartedAt     string `json:"started_at,omitempty"`
	FinishedAt    string `json:"finished_at,omitempty"`
	Error         string `json:"error,omitempty"`
}

func (d *DB) addImportCount(update func(*ImportState)) {
	d.statusMu.Lock()
	update(&d.importState)
	d.statusMu.Unlock()
}

func (d *DB) setImportError(message string) {
	d.addImportCount(func(state *ImportState) { state.Error = message })
}

func OpenDB(path string) (*DB, error) {
	conn, err := sql.Open("sqlite", path+"?_pragma=journal_mode(WAL)&_pragma=busy_timeout(10000)")
	if err != nil {
		return nil, err
	}
	conn.SetMaxOpenConns(1) // 单写
	d := &DB{conn: conn}
	var ftsTableExists int
	if err := conn.QueryRow("SELECT COUNT(*) FROM sqlite_master WHERE name='msgs_fts'").Scan(&ftsTableExists); err != nil {
		conn.Close()
		return nil, err
	}
	for _, query := range []string{
		"CREATE TABLE IF NOT EXISTS msgs(id INTEGER PRIMARY KEY AUTOINCREMENT, name TEXT, is_self INTEGER, ts INTEGER, type TEXT, content TEXT, sig TEXT UNIQUE)",
		"CREATE INDEX IF NOT EXISTS idx_name ON msgs(name)",
		"CREATE INDEX IF NOT EXISTS idx_ts ON msgs(ts)",
		"CREATE TABLE IF NOT EXISTS meta(k TEXT PRIMARY KEY, v TEXT)",
		"CREATE VIRTUAL TABLE IF NOT EXISTS msgs_fts USING fts5(content, name, tokenize='trigram')",
	} {
		if _, err := conn.Exec(query); err != nil {
			conn.Close()
			return nil, err
		}
	}
	if ftsTableExists == 0 {
		if _, err := conn.Exec("DELETE FROM meta WHERE k IN ('fts_done','fts_cursor')"); err != nil {
			conn.Close()
			return nil, err
		}
	}
	d.mu.RLock()
	row := d.conn.QueryRow("SELECT COUNT(*) FROM msgs")
	if err := row.Scan(&d.count); err != nil {
		d.count = 0
	}
	d.mu.RUnlock()
	d.source = d.metaGet("last_import_source")
	return d, nil
}

func (d *DB) Close() {
	if d.conn != nil {
		d.conn.Close()
	}
}
func (d *DB) Exists() bool {
	return d.Count() > 0
}
func (d *DB) Count() int64 {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.count
}
func (d *DB) Source() string {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.source
}
func (d *DB) Indexing() bool {
	return d.indexing.Load()
}

func (d *DB) ImportStatus() ImportState {
	d.statusMu.RLock()
	state := d.importState
	d.statusMu.RUnlock()
	state.Indexing = d.indexing.Load()
	if !state.Indexing {
		state.Count = d.Count()
	}
	return state
}

// ---------------- 多源合并去重导入 ----------------

// JSONLSource 一个聊天记录数据源
type JSONLSource struct {
	Path    string `json:"path"`
	Size    int64  `json:"size"`
	Est     int64  `json:"est_lines"` // 估算消息数（采样）
	ModTime string `json:"mtime"`
}

// SourceInfos 返回全部已知 JSONL 数据源（含大小/估算条数）
func SourceInfos() []JSONLSource {
	outs := []JSONLSource{}
	files, _ := filepath.Glob(filepath.Join(dataDir, "*.jsonl"))
	for _, f := range files {
		st, err := os.Stat(f)
		if err != nil {
			continue
		}
		outs = append(outs, JSONLSource{
			Path:    f,
			Size:    st.Size(),
			Est:     estJSONLLines(f),
			ModTime: st.ModTime().Format("2006-01-02 15:04"),
		})
	}
	sort.Slice(outs, func(i, j int) bool { return outs[i].Size > outs[j].Size })
	return outs
}

func SourcePathsInDataDir() []string {
	files, _ := filepath.Glob(filepath.Join(dataDir, "*.jsonl"))
	sort.Strings(files)
	return files
}

func uniquePaths(paths []string) []string {
	seen := make(map[string]bool, len(paths))
	unique := make([]string, 0, len(paths))
	for _, path := range paths {
		clean := filepath.Clean(path)
		key := strings.ToLower(clean)
		if !seen[key] {
			seen[key] = true
			unique = append(unique, clean)
		}
	}
	return unique
}

// estJSONLLines 采样估算 JSONL 行数（读前 20 万行算平均行字节）
func estJSONLLines(path string) int64 {
	f, err := os.Open(path)
	if err != nil {
		return 0
	}
	defer f.Close()
	var n, bytes int64
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1024*1024), 1024*1024)
	for sc.Scan() {
		bytes += int64(len(sc.Bytes()))
		n++
		if n >= 200000 {
			break
		}
	}
	if n == 0 {
		return 0
	}
	if st, err := os.Stat(path); err == nil {
		return int64(float64(st.Size()) * float64(n) / float64(bytes))
	}
	return n
}

// EnsureIndex 单文件导入（兼容旧调用），内部走多源合并
func (d *DB) EnsureIndex(jsonl string, progress func(done, total int64)) {
	d.EnsureIndexMulti([]string{jsonl}, progress)
}

func (d *DB) StartIndexMulti(files []string) bool {
	return d.StartIndexMultiOptions(files, false)
}

func (d *DB) StartIndexMultiOptions(files []string, force bool) bool {
	if !d.indexMu.TryLock() {
		return false
	}
	d.indexing.Store(true)
	d.statusMu.Lock()
	d.importState = ImportState{Indexing: true, Count: d.Count(), StartedAt: time.Now().Format(time.RFC3339)}
	d.statusMu.Unlock()
	go d.ensureIndexMultiLocked(files, nil, force)
	return true
}

// flexBool 兼容 JSON 中 is_self 的 true/false 与 1/0 两种写法
type flexBool bool

func (b *flexBool) UnmarshalJSON(data []byte) error {
	switch string(data) {
	case "true":
		*b = true
		return nil
	case "false":
		*b = false
		return nil
	}
	var x int
	if err := json.Unmarshal(data, &x); err != nil {
		return err
	}
	*b = x != 0
	return nil
}

// JSONLRow 聊天记录导出行（兼容字段缺失）
type JSONLRow struct {
	Name    string    `json:"name"`
	User    string    `json:"user"`
	IsSelf  *flexBool `json:"is_self"`
	TS      int64     `json:"ts"`
	Type    string    `json:"type"`
	Content string    `json:"content"`
}

// parseRow 解析一行；失败时打印采样（前 5 个）便于排查数据格式问题
func parseRow(line []byte, errs *int) (JSONLRow, bool) {
	var r JSONLRow
	line = bytes.TrimPrefix(line, []byte{0xEF, 0xBB, 0xBF})
	if json.Unmarshal(line, &r) != nil {
		if errs != nil && *errs < 5 {
			*errs++
			fmt.Println("JSONL 行解析失败（已隐藏消息内容）")
		}
		return r, false
	}
	return r, true
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}

// EnsureIndexMulti 从多个 JSONL 合并建立索引，按内容+时间+会话去重
func (d *DB) EnsureIndexMulti(files []string, progress func(done, total int64)) {
	d.indexMu.Lock()
	d.ensureIndexMultiLocked(files, progress, false)
}

func (d *DB) ensureIndexMultiLocked(files []string, progress func(done, total int64), force bool) {
	defer d.indexMu.Unlock()
	d.indexing.Store(true)
	d.statusMu.Lock()
	d.importState = ImportState{Indexing: true, Count: d.Count(), StartedAt: time.Now().Format(time.RFC3339)}
	d.statusMu.Unlock()
	defer func() {
		d.statusMu.Lock()
		d.importState.Indexing = false
		d.importState.FinishedAt = time.Now().Format(time.RFC3339)
		d.statusMu.Unlock()
		d.indexing.Store(false)
	}()

	// 过滤存在的文件，按大小排序（大文件在前）
	exist := []string{}
	for _, f := range uniquePaths(files) {
		if st, err := os.Stat(f); err == nil && st.Size() > 0 {
			exist = append(exist, f)
		}
	}
	if len(exist) == 0 {
		d.setImportError("没有可导入的非空 JSONL 数据")
		return
	}
	sort.Strings(exist)

	// 复用检查：DB 有数据 且 已导入的文件集合(含 mtime)与当前一致
	sig := sourceSig(exist)
	d.mu.Lock()
	defer d.mu.Unlock()
	has := d.count > 0
	prev := d.metaGet("source_sig")
	if has && prev == sig && !force {
		d.source = strings.Join(exist, "|")
		var oldest, newest int64
		_ = d.conn.QueryRow("SELECT COALESCE(MIN(NULLIF(ts,0)),0),COALESCE(MAX(NULLIF(ts,0)),0) FROM msgs").Scan(&oldest, &newest)
		d.statusMu.Lock()
		d.importState.Oldest = oldest
		d.importState.Newest = newest
		d.importState.Valid = d.count
		d.statusMu.Unlock()
		fmt.Printf("复用已有索引（%d 条），数据源未变化\n", d.count)
		return
	}

	fmt.Println("构建聊天索引（多源合并去重）:", exist)
	t0 := time.Now()

	var total, done int64
	for _, f := range exist {
		if st, err := os.Stat(f); err == nil {
			total += estJSONLLines(f)
			_ = st
		}
	}
	if total == 0 {
		total = 1
	}
	d.statusMu.Lock()
	d.importState.Estimated = total
	d.statusMu.Unlock()

	// Publish messages and invalidate FTS together; a failed import keeps the old data.
	tx, err := d.conn.Begin()
	if err != nil {
		fmt.Printf("Begin 失败: %v\n", err)
		d.setImportError(err.Error())
		return
	}
	defer tx.Rollback()
	if _, err := tx.Exec("DROP TABLE IF EXISTS staged_msgs"); err != nil {
		d.setImportError(err.Error())
		return
	}
	if _, err := tx.Exec("CREATE TEMP TABLE staged_msgs(name TEXT, is_self INTEGER, ts INTEGER, type TEXT, content TEXT, sig TEXT UNIQUE)"); err != nil {
		d.setImportError(err.Error())
		return
	}
	stmt, err := tx.Prepare("INSERT OR IGNORE INTO staged_msgs(name,is_self,ts,type,content,sig) VALUES(?,?,?,?,?,?)")
	if err != nil {
		fmt.Printf("Prepare 失败: %v\n", err)
		return
	}
	defer stmt.Close()
	ins := func(path string) (int64, error) {
		f, err := os.Open(path)
		if err != nil {
			return 0, err
		}
		defer f.Close()
		var n int64
		var processed int64
		var local ImportState
		flush := func() {
			d.addImportCount(func(s *ImportState) {
				s.Processed += local.Processed
				s.Valid += local.Valid
				s.Imported += local.Imported
				s.Duplicates += local.Duplicates
				s.Invalid += local.Invalid
				s.MissingTS += local.MissingTS
				s.MissingSender += local.MissingSender
				if local.Oldest > 0 && (s.Oldest == 0 || local.Oldest < s.Oldest) {
					s.Oldest = local.Oldest
				}
				if local.Newest > s.Newest {
					s.Newest = local.Newest
				}
			})
			local = ImportState{}
		}
		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 1024*1024), 1024*1024)
		var parseErrs int
		for sc.Scan() {
			line := sc.Bytes()
			if len(line) < 2 {
				continue
			}
			processed++
			local.Processed++
			r, ok := parseRow(line, &parseErrs)
			if !ok {
				local.Invalid++
				if local.Processed%1000 == 0 {
					flush()
				}
				continue
			}
			name := r.Name
			if name == "" {
				name = r.User
			}
			if name == "" {
				name = "?"
			}
			ts := r.TS
			if ts <= 0 {
				local.MissingTS++
				if local.Processed%1000 == 0 {
					flush()
				}
				continue
			}
			if r.IsSelf == nil {
				local.MissingSender++
				if local.Processed%1000 == 0 {
					flush()
				}
				continue
			}
			local.Valid++
			if local.Oldest == 0 || ts < local.Oldest {
				local.Oldest = ts
			}
			if ts > local.Newest {
				local.Newest = ts
			}
			self := 0
			if bool(*r.IsSelf) {
				self = 1
			}
			sig := msgSig(name, self, ts, r.Type, r.Content)
			res, err := stmt.Exec(name, self, ts, r.Type, r.Content, sig)
			if err != nil {
				return n, err
			}
			if aff, _ := res.RowsAffected(); aff > 0 {
				n++
				local.Imported++
			} else {
				local.Duplicates++
			}
			if local.Processed%1000 == 0 {
				flush()
				if progress != nil {
					progress(done+n, total)
				}
			}
		}
		flush()
		return n, sc.Err()
	}

	for _, f := range exist {
		fmt.Println("导入:", f)
		n, err := ins(f)
		if err != nil {
			fmt.Printf("导入失败，保留原有索引: %v\n", err)
			d.setImportError(err.Error())
			return
		}
		done += n
		fmt.Printf("  本文件 %d 条（累计去重后 %d 条）\n", n, done)
	}

	if sourceSig(exist) != sig {
		fmt.Println("导入期间数据源发生变化，保留原有索引，请等待导出完成后重试")
		d.setImportError("数据源在导入期间发生变化；旧索引已保留，请等待导出完成后重试")
		return
	}
	d.statusMu.RLock()
	validRows := d.importState.Valid
	d.statusMu.RUnlock()
	if validRows == 0 {
		d.setImportError("没有可用记录：需要有效时间和明确的发送方字段；旧索引已保留")
		return
	}
	if _, err := tx.Exec("DELETE FROM msgs"); err != nil {
		fmt.Printf("重建索引失败: %v\n", err)
		d.setImportError(err.Error())
		return
	}
	if _, err := tx.Exec("INSERT INTO msgs(name,is_self,ts,type,content,sig) SELECT name,is_self,ts,type,content,sig FROM staged_msgs"); err != nil {
		d.setImportError(err.Error())
		return
	}
	if _, err := tx.Exec("DELETE FROM msgs_fts"); err != nil {
		fmt.Printf("全文索引重置失败: %v\n", err)
		d.setImportError(err.Error())
		return
	}
	importedAt := time.Now().Format(time.RFC3339)
	for key, value := range map[string]string{
		"source_sig":         sig,
		"fts_cursor":         "0",
		"fts_done":           "0",
		"fts_reset":          "1",
		"last_import_at":     importedAt,
		"last_import_source": strings.Join(exist, "|"),
	} {
		if _, err := tx.Exec("INSERT OR REPLACE INTO meta(k,v) VALUES(?,?)", key, value); err != nil {
			fmt.Printf("更新索引状态失败: %v\n", err)
			return
		}
	}
	if err := tx.Commit(); err != nil {
		fmt.Printf("提交索引失败，保留原有数据: %v\n", err)
		return
	}
	d.count = done
	d.source = strings.Join(exist, "|")
	d.statusMu.Lock()
	d.importState.Count = done
	d.importState.Imported = done
	d.statusMu.Unlock()
	fmt.Printf("索引完成: 去重后 %d 条，耗时 %s\n", done, time.Since(t0).Round(time.Second))
}

type DataSummary struct {
	Count      int64  `json:"count"`
	Oldest     int64  `json:"oldest"`
	Newest     int64  `json:"newest"`
	UnknownTS  int64  `json:"unknown_timestamp"`
	LastImport string `json:"last_import"`
}

func (d *DB) DataSummary() DataSummary {
	d.mu.RLock()
	defer d.mu.RUnlock()
	var summary DataSummary
	_ = d.conn.QueryRow("SELECT COUNT(*),COALESCE(MIN(NULLIF(ts,0)),0),COALESCE(MAX(NULLIF(ts,0)),0),COALESCE(SUM(CASE WHEN ts<=0 THEN 1 ELSE 0 END),0) FROM msgs").Scan(&summary.Count, &summary.Oldest, &summary.Newest, &summary.UnknownTS)
	summary.LastImport = d.metaGet("last_import_at")
	return summary
}

func msgSig(name string, self int, ts int64, typ, content string) string {
	h := sha1.Sum([]byte(fmt.Sprintf("%s|%d|%d|%s|%s", name, self, ts, typ, content)))
	return hex.EncodeToString(h[:])
}

func sourceSig(files []string) string {
	var b strings.Builder
	for _, f := range files {
		st, err := os.Stat(f)
		if err != nil {
			continue
		}
		b.WriteString(f)
		b.WriteString(":")
		b.WriteString(fmt.Sprintf("%d", st.Size()))
		b.WriteString(":")
		b.WriteString(fmt.Sprintf("%d", st.ModTime().UnixNano()))
		b.WriteString(";")
	}
	h := sha1.Sum([]byte(b.String()))
	return hex.EncodeToString(h[:])
}

// ---------------- meta 键值 ----------------

func (d *DB) metaGet(k string) string {
	var v string
	err := d.conn.QueryRow("SELECT v FROM meta WHERE k=?", k).Scan(&v)
	if err != nil {
		return ""
	}
	return v
}

func (d *DB) metaSet(k, v string) {
	d.conn.Exec("CREATE TABLE IF NOT EXISTS meta(k TEXT PRIMARY KEY, v TEXT)")
	d.conn.Exec("INSERT OR REPLACE INTO meta(k,v) VALUES(?,?)", k, v)
}

// ---------------- 查询 ----------------

type ChatInfo struct {
	Name  string `json:"name"`
	Total int64  `json:"total"`
	Self  int64  `json:"self"`
	Other int64  `json:"other"`
}

// Chats 会话列表（兼容旧签名：默认 >=30 条、最多 500 个）
func (d *DB) Chats() []ChatInfo {
	return d.Chats2(30, 500)
}

// Chats2 会话列表（minMsgs=最小条数过滤，limit<=0 表示不限）
func (d *DB) Chats2(minMsgs, limit int) []ChatInfo {
	q := "SELECT name, COUNT(*), SUM(is_self) FROM msgs GROUP BY name HAVING COUNT(*) >= ? ORDER BY COUNT(*) DESC"
	args := []interface{}{minMsgs}
	if limit > 0 {
		q += " LIMIT ?"
		args = append(args, limit)
	}
	rows, err := d.conn.Query(q, args...)
	if err != nil {
		return []ChatInfo{}
	}
	defer rows.Close()
	chats := []ChatInfo{}
	for rows.Next() {
		var c ChatInfo
		var s sql.NullInt64
		if rows.Scan(&c.Name, &c.Total, &s) == nil {
			c.Self = s.Int64
			c.Other = c.Total - c.Self
			chats = append(chats, c)
		}
	}
	return chats
}

// ensureFTS 确保 FTS5 虚拟表存在（trigram tokenizer 支持中文 3 字子串匹配）
func (d *DB) ensureFTSLocked() error {
	var exists int
	if err := d.conn.QueryRow("SELECT COUNT(*) FROM sqlite_master WHERE name='msgs_fts'").Scan(&exists); err != nil {
		return err
	}
	if exists == 0 {
		if _, err := d.conn.Exec("CREATE VIRTUAL TABLE msgs_fts USING fts5(content, name, tokenize='trigram')"); err != nil {
			return err
		}
		_, err := d.conn.Exec("DELETE FROM meta WHERE k IN ('fts_done','fts_cursor')")
		return err
	}
	return nil
}

func (d *DB) ensureFTS() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.ensureFTSLocked()
}

// ensureFTSBatch incrementally fills FTS, serialized with imports.
// 只索引文本消息（type='文本'，长度 3-500，排除图片/语音占位与超长文档）
// 返回是否还有更多待回填；游标存 meta(fts_cursor)，完成置 meta(fts_done)=1
func (d *DB) ensureFTSBatch() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.conn == nil {
		return false
	}
	if err := d.ensureFTSLocked(); err != nil {
		fmt.Printf("全文索引暂不可用，将重试: %v\n", err)
		return false
	}
	var done string
	d.conn.QueryRow("SELECT v FROM meta WHERE k='fts_done'").Scan(&done)
	if done == "1" {
		return false
	}
	if d.metaGet("fts_reset") == "1" {
		if _, err := d.conn.Exec("DELETE FROM msgs_fts"); err != nil {
			return false
		}
		d.metaSet("fts_reset", "0")
	}
	var last int64
	d.conn.QueryRow("SELECT v FROM meta WHERE k='fts_cursor'").Scan(&last)
	rows, err := d.conn.Query("SELECT id, content, name FROM msgs WHERE id > ? AND type='文本' AND length(content) BETWEEN 3 AND 500 ORDER BY id LIMIT 5000", last)
	if err != nil {
		return false
	}
	type frow struct {
		id int64
		c  string
		n  string
	}
	items := []frow{}
	maxID := last
	for rows.Next() {
		var f frow
		if rows.Scan(&f.id, &f.c, &f.n) == nil {
			items = append(items, f)
			if f.id > maxID {
				maxID = f.id
			}
		}
	}
	readErr := rows.Err()
	rows.Close()
	if readErr != nil {
		return false
	}
	if len(items) == 0 {
		d.metaSet("fts_done", "1")
		fmt.Printf("FTS 回填完成\n")
		return false
	}
	tx, err := d.conn.Begin()
	if err != nil {
		return false
	}
	defer tx.Rollback()
	stmt, err := tx.Prepare("INSERT OR REPLACE INTO msgs_fts(rowid, content, name) VALUES(?,?,?)")
	if err != nil {
		fmt.Printf("全文索引写入失败，将重试: %v\n", err)
		return false
	}
	defer stmt.Close()
	for _, f := range items {
		if _, err := stmt.Exec(f.id, f.c, f.n); err != nil {
			return false
		}
	}
	if _, err := tx.Exec("INSERT OR REPLACE INTO meta(k,v) VALUES('fts_cursor',?)", maxID); err != nil {
		return false
	}
	if err := tx.Commit(); err != nil {
		return false
	}
	return true
}

// SearchMessages 全文搜索（FTS5 trigram + 分页 + 时间范围 + 类型过滤）
// kw=关键词（3 字以上且 FTS 已回填完成走 FTS，否则 LIKE 回退），page 从 1 开始
func (d *DB) SearchMessages(kw string, page, pageSize int, fromTs, toTs int64, onlyText bool) map[string]interface{} {
	messageType := ""
	if onlyText {
		messageType = "文本"
	}
	return d.SearchMessagesFiltered(kw, "", messageType, -1, page, pageSize, fromTs, toTs)
}

func (d *DB) SearchMessagesFiltered(kw, chat, messageType string, sender, page, pageSize int, fromTs, toTs int64) map[string]interface{} {
	if page < 1 {
		page = 1
	}
	if pageSize < 1 {
		pageSize = 25
	}
	if pageSize > 100 {
		pageSize = 100
	}
	if sender < -1 || sender > 1 {
		return map[string]interface{}{"error": "发送方筛选无效"}
	}
	if err := d.ensureFTS(); err != nil {
		return map[string]interface{}{"error": err.Error()}
	}
	d.mu.RLock()
	defer d.mu.RUnlock()

	kw = strings.TrimSpace(kw)
	where := "WHERE 1=1"
	args := []interface{}{}
	method := "like"
	if kw != "" {
		r := []rune(kw)
		if len(r) >= 3 {
			var ftsDone string
			d.conn.QueryRow("SELECT v FROM meta WHERE k='fts_done'").Scan(&ftsDone)
			if ftsDone == "1" {
				method = "fts"
				where += " AND id IN (SELECT rowid FROM msgs_fts WHERE msgs_fts MATCH ?)"
				args = append(args, "\""+strings.ReplaceAll(kw, "\"", "")+"\"")
			} else {
				where += " AND content LIKE ?"
				args = append(args, "%"+kw+"%")
			}
		} else {
			where += " AND content LIKE ?"
			args = append(args, "%"+kw+"%")
		}
	}
	if chat != "" {
		where += " AND name = ?"
		args = append(args, chat)
	}
	if messageType != "" {
		where += " AND type = ?"
		args = append(args, messageType)
	}
	if sender >= 0 {
		where += " AND is_self = ?"
		args = append(args, sender)
	}
	if fromTs > 0 {
		where += " AND ts >= ?"
		args = append(args, fromTs)
	}
	if toTs > 0 {
		where += " AND ts < ?"
		args = append(args, toTs)
	}
	var total int64
	d.conn.QueryRow("SELECT COUNT(*) FROM msgs "+where, args...).Scan(&total)

	offset := (page - 1) * pageSize
	q := "SELECT name, is_self, ts, type, content FROM msgs " + where + " ORDER BY ts DESC, id DESC LIMIT ? OFFSET ?"
	args = append(args, pageSize, offset)
	rows, err := d.conn.Query(q, args...)
	if err != nil {
		return map[string]interface{}{"error": err.Error()}
	}
	defer rows.Close()
	type msg struct {
		Chat     string `json:"chat"`
		Self     bool   `json:"self"`
		TS       int64  `json:"ts"`
		Type     string `json:"type"`
		Content  string `json:"-"`
		Excerpt  string `json:"excerpt"`
		Readable string `json:"readable"`
	}
	msgs := []msg{}
	for rows.Next() {
		var m msg
		var self int
		if rows.Scan(&m.Chat, &self, &m.TS, &m.Type, &m.Content) == nil {
			m.Self = self == 1
			m.Excerpt = searchExcerpt(m.Content, kw)
			m.Readable = searchReadableContent(m.Type, m.Excerpt)
			msgs = append(msgs, m)
		}
	}
	pages := int(total / int64(pageSize))
	if total%int64(pageSize) != 0 {
		pages++
	}
	return map[string]interface{}{
		"total":    total,
		"page":     page,
		"pages":    pages,
		"msgs":     msgs,
		"method":   method,
		"filters":  map[string]interface{}{"chat": chat, "type": messageType, "sender": sender, "from": fromTs, "to": toTs},
		"analysis": d.searchAnalysis(kw, chat, messageType, sender, fromTs, toTs),
	}
}

type searchMonth struct {
	Month string `json:"month"`
	Count int64  `json:"count"`
}

type searchTypeCount struct {
	Type  string `json:"type"`
	Count int64  `json:"count"`
}

type searchChatCount struct {
	Chat  string `json:"chat"`
	Count int64  `json:"count"`
}

func (d *DB) searchAnalysis(kw, chat, messageType string, sender int, fromTs, toTs int64) map[string]interface{} {
	where := "WHERE 1=1"
	args := []interface{}{}
	if kw != "" {
		if len([]rune(kw)) >= 3 {
			var ftsDone string
			d.conn.QueryRow("SELECT v FROM meta WHERE k='fts_done'").Scan(&ftsDone)
			if ftsDone == "1" {
				where += " AND id IN (SELECT rowid FROM msgs_fts WHERE msgs_fts MATCH ?)"
				args = append(args, "\""+strings.ReplaceAll(kw, "\"", "")+"\"")
			} else {
				where += " AND content LIKE ?"
				args = append(args, "%"+kw+"%")
			}
		} else {
			where += " AND content LIKE ?"
			args = append(args, "%"+kw+"%")
		}
	}
	if chat != "" {
		where += " AND name = ?"
		args = append(args, chat)
	}
	if messageType != "" {
		where += " AND type = ?"
		args = append(args, messageType)
	}
	if sender >= 0 {
		where += " AND is_self = ?"
		args = append(args, sender)
	}
	if fromTs > 0 {
		where += " AND ts >= ?"
		args = append(args, fromTs)
	}
	if toTs > 0 {
		where += " AND ts < ?"
		args = append(args, toTs)
	}
	typeCounts := map[string]int64{}
	chatCounts := map[string]int64{}
	monthCounts := map[string]int64{}
	var selfCount, otherCount, firstTs, lastTs int64
	rows, err := d.conn.Query("SELECT name,is_self,ts,type FROM msgs "+where, args...)
	if err != nil {
		return map[string]interface{}{"error": err.Error()}
	}
	var total int64
	for rows.Next() {
		var name, typ string
		var isSelf int
		var ts int64
		if rows.Scan(&name, &isSelf, &ts, &typ) != nil {
			continue
		}
		total++
		if isSelf == 1 {
			selfCount++
		} else {
			otherCount++
		}
		typeCounts[typ]++
		chatCounts[name]++
		if ts > 0 {
			monthCounts[timeUnix(ts).Format("2006-01")]++
			if firstTs == 0 || ts < firstTs {
				firstTs = ts
			}
			if ts > lastTs {
				lastTs = ts
			}
		}
	}
	rows.Close()
	months := make([]searchMonth, 0, len(monthCounts))
	for month, count := range monthCounts {
		months = append(months, searchMonth{month, count})
	}
	sort.Slice(months, func(i, j int) bool { return months[i].Month < months[j].Month })
	types := make([]searchTypeCount, 0, len(typeCounts))
	for typ, count := range typeCounts {
		types = append(types, searchTypeCount{typ, count})
	}
	sort.Slice(types, func(i, j int) bool {
		if types[i].Count == types[j].Count {
			return types[i].Type < types[j].Type
		}
		return types[i].Count > types[j].Count
	})
	chats := make([]searchChatCount, 0, len(chatCounts))
	for name, count := range chatCounts {
		chats = append(chats, searchChatCount{name, count})
	}
	sort.Slice(chats, func(i, j int) bool {
		if chats[i].Count == chats[j].Count {
			return chats[i].Chat < chats[j].Chat
		}
		return chats[i].Count > chats[j].Count
	})
	if len(chats) > 8 {
		chats = chats[:8]
	}
	return map[string]interface{}{"total": total, "self": selfCount, "other": otherCount, "months": months, "types": types, "chats": chats, "chat_count": len(chatCounts), "first": firstTs, "last": lastTs}
}

func searchExcerpt(content, keyword string) string {
	content = strings.TrimSpace(content)
	if content == "" {
		return ""
	}
	runes := []rune(content)
	const limit = 420
	if len(runes) <= limit {
		return content
	}
	position := 0
	if keyword != "" {
		position = strings.Index(strings.ToLower(content), strings.ToLower(keyword))
		if position < 0 {
			position = 0
		}
		position = utf8.RuneCountInString(content[:position])
	}
	start := max(0, position-limit/3)
	end := min(len(runes), start+limit)
	if end-start < limit {
		start = max(0, end-limit)
	}
	result := string(runes[start:end])
	if start > 0 {
		result = "…" + result
	}
	if end < len(runes) {
		result += "…"
	}
	return result
}

func searchReadableContent(messageType, content string) string {
	content = strings.TrimSpace(content)
	if content == "" {
		return ""
	}
	if messageType == "文本" {
		return content
	}
	decoder := xml.NewDecoder(strings.NewReader(content))
	var text strings.Builder
	for {
		token, err := decoder.Token()
		if err != nil {
			break
		}
		if chars, ok := token.(xml.CharData); ok {
			text.Write([]byte(chars))
			text.WriteByte(' ')
		}
	}
	readable := strings.Join(strings.Fields(text.String()), " ")
	if readable != "" {
		return searchExcerpt(readable, "")
	}
	if strings.Contains(content, "<msg") || strings.Contains(content, "<appmsg") {
		return "此类消息包含结构化内容，已隐藏原始数据"
	}
	return searchExcerpt(content, "")
}

func (d *DB) SearchFilterOptions() map[string]interface{} {
	d.mu.RLock()
	defer d.mu.RUnlock()
	names, types := []string{}, []string{}
	for _, item := range []struct {
		query  string
		target *[]string
	}{
		{"SELECT DISTINCT name FROM msgs WHERE name<>'' ORDER BY name COLLATE NOCASE", &names},
		{"SELECT DISTINCT type FROM msgs WHERE type<>'' ORDER BY type COLLATE NOCASE", &types},
	} {
		rows, err := d.conn.Query(item.query)
		if err != nil {
			continue
		}
		for rows.Next() {
			var value string
			if rows.Scan(&value) == nil {
				*item.target = append(*item.target, value)
			}
		}
		rows.Close()
	}
	return map[string]interface{}{"chats": names, "types": types}
}

// Export 导出会话
func (d *DB) Export(chat, format string) map[string]interface{} {
	rows, err := d.conn.Query("SELECT is_self, ts, type, content FROM msgs WHERE name=? ORDER BY id", chat)
	if err != nil {
		return map[string]interface{}{"error": err.Error()}
	}
	defer rows.Close()
	type msg struct {
		Self    bool   `json:"self"`
		TS      int64  `json:"ts"`
		Type    string `json:"type"`
		Content string `json:"content"`
	}
	msgs := []msg{}
	for rows.Next() {
		var m msg
		var self int
		rows.Scan(&self, &m.TS, &m.Type, &m.Content)
		m.Self = self == 1
		msgs = append(msgs, m)
	}
	// 写出文件
	out := filepath.Join(dataDir, fmt.Sprintf("export_%s.%s", safeName(chat), format))
	data, _ := json.MarshalIndent(msgs, "", "  ")
	if format == "json" {
		os.WriteFile(out, data, 0644)
	}
	return map[string]interface{}{"count": len(msgs), "file": out}
}

func safeName(s string) string {
	out := make([]rune, 0, len(s))
	for _, r := range s {
		if r == '/' || r == '\\' || r == ':' || r == '*' || r == '?' || r == '"' || r == '<' || r == '>' || r == '|' {
			out = append(out, '_')
		} else {
			out = append(out, r)
		}
	}
	return string(out)
}
