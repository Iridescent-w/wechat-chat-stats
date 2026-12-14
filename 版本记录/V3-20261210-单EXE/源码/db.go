package main

import (
	"bufio"
	"crypto/sha1"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	_ "modernc.org/sqlite"
)

// DB SQLite 索引封装
type DB struct {
	conn     *sql.DB
	mu       sync.RWMutex
	indexMu  sync.Mutex
	indexing atomic.Bool
	source   string
	count    int64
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
	Name    string   `json:"name"`
	User    string   `json:"user"`
	IsSelf  flexBool `json:"is_self"`
	TS      int64    `json:"ts"`
	Type    string   `json:"type"`
	Content string   `json:"content"`
}

// parseRow 解析一行；失败时打印采样（前 5 个）便于排查数据格式问题
func parseRow(line []byte, errs *int) (JSONLRow, bool) {
	var r JSONLRow
	if json.Unmarshal(line, &r) != nil {
		if errs != nil && *errs < 5 {
			*errs++
			fmt.Printf("JSONL 行解析失败(前%d字节): %s\n", 80, string(line[:min(80, len(line))]))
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
	if !d.indexMu.TryLock() {
		return
	}
	defer d.indexMu.Unlock()
	d.indexing.Store(true)
	defer d.indexing.Store(false)

	// 过滤存在的文件，按大小排序（大文件在前）
	exist := []string{}
	for _, f := range files {
		if st, err := os.Stat(f); err == nil && st.Size() > 0 {
			exist = append(exist, f)
		}
	}
	if len(exist) == 0 {
		fmt.Println("没有可导入的 JSONL 数据")
		return
	}
	sort.Strings(exist)

	// 复用检查：DB 有数据 且 已导入的文件集合(含 mtime)与当前一致
	sig := sourceSig(exist)
	d.mu.Lock()
	defer d.mu.Unlock()
	has := d.count > 0
	prev := d.metaGet("source_sig")
	if has && prev == sig {
		d.source = strings.Join(exist, "|")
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

	// Publish messages and invalidate FTS together; a failed import keeps the old data.
	tx, err := d.conn.Begin()
	if err != nil {
		fmt.Printf("Begin 失败: %v\n", err)
		return
	}
	defer tx.Rollback()
	if _, err := tx.Exec("DELETE FROM msgs"); err != nil {
		fmt.Printf("重建索引失败: %v\n", err)
		return
	}
	stmt, err := tx.Prepare("INSERT OR IGNORE INTO msgs(name,is_self,ts,type,content,sig) VALUES(?,?,?,?,?,?)")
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
		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 1024*1024), 1024*1024)
		batch := 0
		var parseErrs int
		for sc.Scan() {
			line := sc.Bytes()
			if len(line) < 2 {
				continue
			}
			r, ok := parseRow(line, &parseErrs)
			if !ok {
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
			if ts == 0 {
				ts = time.Now().Unix()
			}
			self := 0
			if r.IsSelf {
				self = 1
			}
			sig := msgSig(name, self, ts, r.Type, r.Content)
			res, err := stmt.Exec(name, self, ts, r.Type, r.Content, sig)
			if err != nil {
				return n, err
			}
			if aff, _ := res.RowsAffected(); aff > 0 {
				n++
			}
			batch++
			if batch >= 20000 {
				batch = 0
				if progress != nil {
					progress(done+n, total)
				}
			}
		}
		return n, sc.Err()
	}

	for _, f := range exist {
		fmt.Println("导入:", f)
		n, err := ins(f)
		if err != nil {
			fmt.Printf("导入失败，保留原有索引: %v\n", err)
			return
		}
		done += n
		fmt.Printf("  本文件 %d 条（累计去重后 %d 条）\n", n, done)
	}

	if sourceSig(exist) != sig {
		fmt.Println("导入期间数据源发生变化，保留原有索引，请等待导出完成后重试")
		return
	}
	for key, value := range map[string]string{
		"source_sig": sig,
		"fts_cursor": "0",
		"fts_done":   "0",
		"fts_reset":  "1",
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
	fmt.Printf("索引完成: 去重后 %d 条，耗时 %s\n", done, time.Since(t0).Round(time.Second))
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
		b.WriteString(fmt.Sprintf("%d", st.ModTime().Unix()))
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
	if page < 1 {
		page = 1
	}
	if pageSize <= 0 {
		pageSize = 50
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
	if onlyText {
		where += " AND type='文本'"
	}
	if fromTs > 0 {
		where += " AND ts >= ?"
		args = append(args, fromTs)
	}
	if toTs > 0 {
		where += " AND ts <= ?"
		args = append(args, toTs)
	}
	var total int64
	d.conn.QueryRow("SELECT COUNT(*) FROM msgs "+where, args...).Scan(&total)

	offset := (page - 1) * pageSize
	q := "SELECT is_self, ts, type, content FROM msgs " + where + " ORDER BY ts DESC LIMIT ? OFFSET ?"
	args = append(args, pageSize, offset)
	rows, err := d.conn.Query(q, args...)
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
		if rows.Scan(&self, &m.TS, &m.Type, &m.Content) == nil {
			m.Self = self == 1
			msgs = append(msgs, m)
		}
	}
	pages := int(total / int64(pageSize))
	if total%int64(pageSize) != 0 {
		pages++
	}
	return map[string]interface{}{
		"total":  total,
		"page":   page,
		"pages":  pages,
		"msgs":   msgs,
		"method": method,
	}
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
